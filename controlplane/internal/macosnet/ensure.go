package macosnet

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	toml "github.com/pelletier/go-toml/v2"
)

// Host runs commands on the Mac; tests replace it.
type Host interface {
	// Run runs a program, with stdin if not nil, and returns its combined
	// output.
	Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)
	// ProcessStart returns when a process started.
	ProcessStart(pid int) (time.Time, error)
}

// Config is where Ensure puts things and how it reaches them.
type Config struct {
	Dir             string // relay sockets, status, logs, the adapter list, bin/vfkit
	ContainersConf  string // ~/.config/containers/containers.conf
	LaunchAgents    string // ~/Library/LaunchAgents
	Executable      string // the vcpe the relay agents run
	UID             int
	VMNet           func(adapter string) string // socket_vmnet's socket
	InstallHint     string                      // the socket_vmnet installer, as the user should run it
	VfkitDirs       []string                    // where Podman's own vfkit may be, after containers.conf's
	AllowDisruptive bool
	Out             io.Writer
	Host            Host
	Wait            time.Duration // for relays and NICs to appear
	Poll            time.Duration
}

// DefaultVfkitDirs are where Podman's installers put vfkit.
var DefaultVfkitDirs = []string{
	"/opt/homebrew/opt/podman/libexec/podman",
	"/usr/local/opt/podman/libexec/podman",
	"/opt/podman/bin",
	"/usr/local/libexec/podman",
	"/usr/libexec/podman",
}

// DefaultConfig is the Config for this user and this vcpe binary.
func DefaultConfig(installHint string, allowDisruptive bool, out io.Writer) (Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Config{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		return Config{}, err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	dir, err := DefaultDir()
	if err != nil {
		return Config{}, err
	}
	return Config{
		Dir:             dir,
		ContainersConf:  filepath.Join(home, ".config", "containers", "containers.conf"),
		LaunchAgents:    filepath.Join(home, "Library", "LaunchAgents"),
		Executable:      exe,
		UID:             os.Getuid(),
		VMNet:           VMNetPath,
		InstallHint:     installHint,
		VfkitDirs:       DefaultVfkitDirs,
		AllowDisruptive: allowDisruptive,
		Out:             out,
		Host:            systemHost{},
		Wait:            90 * time.Second,
		Poll:            time.Second,
	}, nil
}

// goRunBinary reports whether path is a binary `go run` built: one in a
// go-build work directory, removed when the command exits.
func goRunBinary(path string) bool {
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if strings.HasPrefix(part, "go-build") {
			return true
		}
	}
	return false
}

// Label is the launchd label of an adapter's relay agent.
func Label(adapter string) string { return "dev.vcpe.relay." + adapter }

func (c Config) say(format string, args ...any) {
	if c.Out != nil {
		fmt.Fprintf(c.Out, format+"\n", args...)
	}
}

// Ensure brings the adapters into the Podman machine: socket_vmnet must
// already bridge each; Ensure runs their relays as launchd agents, installs
// the vfkit wrapper that gives the machine its NICs at boot, and makes the
// NICs' names and VLANs in the machine. A NIC the running machine lacks, or
// one cut off by its relay restarting, needs the machine restarted: Ensure
// refuses without AllowDisruptive, changing nothing, and otherwise restarts
// it and starts again the containers that were running.
func Ensure(ctx context.Context, c Config, adapters []Adapter) error {
	if len(adapters) == 0 {
		return nil
	}
	for _, a := range adapters {
		if !adapterName.MatchString(a.Name) {
			return fmt.Errorf("Mac adapter %q: not an enN name", a.Name)
		}
	}
	if goRunBinary(c.Executable) {
		return fmt.Errorf("the relay agents would run %s, which `go run` deletes as it exits; build vcpe (cd controlplane && go build -o bin/vcpe ./cmd/vcpe) and run that", c.Executable)
	}

	var noBridge []string
	for _, a := range adapters {
		if fi, err := os.Stat(c.VMNet(a.Name)); err != nil || fi.Mode()&os.ModeSocket == 0 {
			noBridge = append(noBridge, a.Name)
		}
	}
	if len(noBridge) > 0 {
		return fmt.Errorf("socket_vmnet is not bridging %s (no %s); install its bridge once, as root:\n  sudo %s %s",
			strings.Join(noBridge, ", "), c.VMNet(noBridge[0]), c.InstallHint, strings.Join(noBridge, " "))
	}

	machine, err := c.machine(ctx)
	if err != nil {
		return err
	}
	vmStart, err := c.vmStart(ctx, machine)
	if err != nil {
		return err
	}
	links, err := c.machineLinks(ctx)
	if err != nil {
		return err
	}

	// What needs the machine restarted, decided before anything changes.
	var reasons []string
	plists := map[string][]byte{}
	var starts []Adapter
	for _, a := range adapters {
		plist := c.plist(a)
		plists[a.Name] = plist
		current, _ := os.ReadFile(c.plistPath(a))
		running := c.relayRunning(ctx, a)
		start := !bytes.Equal(current, plist) || !running
		if start {
			starts = append(starts, a)
		}
		status, statusErr := ReadStatus(StatusPath(c.Dir, a.Name))
		switch {
		case !links[a.Name]:
			reasons = append(reasons, fmt.Sprintf("the machine has no %s NIC", a.Name))
		case start:
			reasons = append(reasons, fmt.Sprintf("%s's relay must start, cutting off the machine's NIC on it", a.Name))
		case statusErr == nil && status.Started.After(vmStart):
			reasons = append(reasons, fmt.Sprintf("%s's relay started after the machine, so its NIC is cut off", a.Name))
		}
	}
	if len(reasons) > 0 && !c.AllowDisruptive {
		return fmt.Errorf("the Podman machine must restart to bring in its Mac adapters (%s); re-run with --allow-disruptive to restart it (every container on it stops, and those running are started again)",
			strings.Join(reasons, "; "))
	}

	realVfkit, err := c.ensureContainersConf()
	if err != nil {
		return err
	}
	wrapper, err := wrapperScript(realVfkit, c.Dir)
	if err != nil {
		return err
	}
	if err := writeIfChanged(filepath.Join(c.Dir, "bin", "vfkit"), wrapper, 0o755); err != nil {
		return err
	}
	if err := c.updateAdapterList(adapters); err != nil {
		return err
	}
	for _, a := range starts {
		if err := c.startRelay(ctx, a, plists[a.Name]); err != nil {
			return err
		}
	}
	if out, err := c.Host.Run(ctx, []byte(provisionScript(adapters)), "podman", "machine", "ssh", "--", "sudo", "-n", "sh", "-s"); err != nil {
		return fmt.Errorf("set up the machine's NICs: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if len(reasons) > 0 {
		c.say("restarting the Podman machine %s: %s", machine, strings.Join(reasons, "; "))
		if err := c.restartMachine(ctx, machine); err != nil {
			return err
		}
	}
	return c.waitForInterfaces(ctx, adapters)
}

func (c Config) machine(ctx context.Context) (string, error) {
	out, err := c.Host.Run(ctx, nil, "podman", "machine", "inspect")
	if err != nil {
		return "", fmt.Errorf("podman machine inspect: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	var machines []struct{ Name, State string }
	if err := json.Unmarshal(out, &machines); err != nil || len(machines) == 0 {
		return "", fmt.Errorf("podman machine inspect: no machine")
	}
	if machines[0].State != "running" {
		return "", fmt.Errorf("the Podman machine %s is %s; start it with `podman machine start`", machines[0].Name, machines[0].State)
	}
	return machines[0].Name, nil
}

// vmStart is when the machine's vfkit started: the NICs it has are those of
// relays that were running then.
func (c Config) vmStart(ctx context.Context, machine string) (time.Time, error) {
	out, err := c.Host.Run(ctx, nil, "ps", "-axo", "pid=,command=")
	if err != nil {
		return time.Time{}, fmt.Errorf("ps: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || filepath.Base(fields[1]) != "vfkit" || !strings.Contains(line, "--bootloader") || !strings.Contains(line, "/"+machine+"-") {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		return c.Host.ProcessStart(pid)
	}
	return time.Time{}, fmt.Errorf("no vfkit process for the Podman machine %s", machine)
}

func (c Config) machineLinks(ctx context.Context) (map[string]bool, error) {
	out, err := c.Host.Run(ctx, nil, "podman", "machine", "ssh", "--", "ip", "-j", "link", "show")
	if err != nil {
		return nil, fmt.Errorf("list the machine's interfaces: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	var links []struct {
		IfName string `json:"ifname"`
	}
	if err := json.Unmarshal(out, &links); err != nil {
		return nil, fmt.Errorf("list the machine's interfaces: %w", err)
	}
	names := map[string]bool{}
	for _, l := range links {
		names[l.IfName] = true
	}
	return names, nil
}

func (c Config) plistPath(a Adapter) string {
	return filepath.Join(c.LaunchAgents, Label(a.Name)+".plist")
}

func (c Config) plist(a Adapter) []byte {
	esc := func(s string) string {
		var b bytes.Buffer
		_ = xml.EscapeText(&b, []byte(s))
		return b.String()
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- Written by vcpe up: the relay between socket_vmnet's bridge on this adapter and the Podman machine's NIC on it. -->
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + esc(Label(a.Name)) + `</string>
	<key>ProgramArguments</key>
	<array>
`)
	for _, arg := range []string{c.Executable, "relay", "--adapter", a.Name, "--dir", c.Dir, "--vmnet", c.VMNet(a.Name)} {
		b.WriteString("\t\t<string>" + esc(arg) + "</string>\n")
	}
	b.WriteString(`	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ProcessType</key>
	<string>Interactive</string>
	<key>StandardOutPath</key>
	<string>` + esc(LogPath(c.Dir, a.Name)) + `</string>
	<key>StandardErrorPath</key>
	<string>` + esc(LogPath(c.Dir, a.Name)) + `</string>
</dict>
</plist>
`)
	return []byte(b.String())
}

var launchdPID = regexp.MustCompile(`(?m)^\s*pid = ([0-9]+)$`)

// relayRunning reports whether the adapter's agent is loaded and running the
// relay whose status file is there.
func (c Config) relayRunning(ctx context.Context, a Adapter) bool {
	out, err := c.Host.Run(ctx, nil, "launchctl", "print", fmt.Sprintf("gui/%d/%s", c.UID, Label(a.Name)))
	if err != nil {
		return false
	}
	m := launchdPID.FindSubmatch(out)
	if m == nil {
		return false
	}
	status, err := ReadStatus(StatusPath(c.Dir, a.Name))
	return err == nil && strconv.Itoa(status.PID) == string(m[1])
}

func (c Config) startRelay(ctx context.Context, a Adapter, plist []byte) error {
	if err := os.MkdirAll(c.Dir, 0o755); err != nil {
		return err
	}
	if err := writeIfChanged(c.plistPath(a), plist, 0o644); err != nil {
		return err
	}
	old, _ := ReadStatus(StatusPath(c.Dir, a.Name))
	domain := fmt.Sprintf("gui/%d", c.UID)
	_, _ = c.Host.Run(ctx, nil, "launchctl", "bootout", domain+"/"+Label(a.Name))
	if out, err := c.Host.Run(ctx, nil, "launchctl", "bootstrap", domain, c.plistPath(a)); err != nil {
		return fmt.Errorf("start %s's relay: launchctl bootstrap: %w (%s)", a.Name, err, strings.TrimSpace(string(out)))
	}
	c.say("started %s's relay (%s)", a.Name, Label(a.Name))
	return c.poll(ctx, fmt.Sprintf("%s's relay to start (see %s)", a.Name, LogPath(c.Dir, a.Name)), func() bool {
		s, err := ReadStatus(StatusPath(c.Dir, a.Name))
		if err != nil || s.PID == 0 || (s.PID == old.PID && s.Started.Equal(old.Started)) {
			return false
		}
		fi, err := os.Stat(SocketPath(c.Dir, a.Name))
		return err == nil && fi.Mode()&os.ModeSocket != 0
	})
}

func (c Config) poll(ctx context.Context, what string, ok func() bool) error {
	deadline := time.Now().Add(c.Wait)
	for !ok() {
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %s", what)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.Poll):
		}
	}
	return nil
}

// updateAdapterList adds the adapters to the list the wrapper reads. It only
// adds: another deployment may use an adapter this one does not.
func (c Config) updateAdapterList(adapters []Adapter) error {
	path := filepath.Join(c.Dir, "adapters")
	entries := map[string]string{}
	if data, err := os.ReadFile(path); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if name, mac, ok := strings.Cut(strings.TrimSpace(line), "="); ok && adapterName.MatchString(name) {
				entries[name] = mac
			}
		}
	}
	for _, a := range adapters {
		entries[a.Name] = a.MAC
	}
	names := make([]string, 0, len(entries))
	for n := range entries {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		fmt.Fprintf(&b, "%s=%s\n", n, entries[n])
	}
	return writeIfChanged(path, []byte(b.String()), 0o644)
}

// ensureContainersConf makes Podman run the wrapper: containers.conf's
// helper_binaries_dir must list <Dir>/bin first. It returns Podman's own
// vfkit, which the wrapper runs.
func (c Config) ensureContainersConf() (string, error) {
	ours := filepath.Join(c.Dir, "bin")
	data, err := os.ReadFile(c.ContainersConf)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var conf struct {
		Engine struct {
			HelperBinariesDir []string `toml:"helper_binaries_dir"`
		} `toml:"engine"`
	}
	if err := toml.Unmarshal(data, &conf); err != nil {
		return "", fmt.Errorf("read %s: %w", c.ContainersConf, err)
	}
	var dirs []string
	for _, d := range conf.Engine.HelperBinariesDir {
		if filepath.Clean(d) != ours {
			dirs = append(dirs, d)
		}
	}
	listed := len(dirs) > 0
	realVfkit := ""
	for _, d := range append(append([]string(nil), dirs...), c.VfkitDirs...) {
		if isRealVfkit(filepath.Join(d, "vfkit")) {
			realVfkit = filepath.Join(d, "vfkit")
			break
		}
	}
	if realVfkit == "" {
		return "", fmt.Errorf("no vfkit found in %s", strings.Join(append(dirs, c.VfkitDirs...), ", "))
	}
	if len(conf.Engine.HelperBinariesDir) > 0 && filepath.Clean(conf.Engine.HelperBinariesDir[0]) == ours {
		return realVfkit, nil
	}
	if !listed {
		// Setting helper_binaries_dir replaces Podman's default list, so the
		// new one carries the directories Podman's helpers are in.
		for _, d := range c.VfkitDirs {
			if fi, err := os.Stat(d); err == nil && fi.IsDir() {
				dirs = append(dirs, d)
			}
		}
	}
	quoted := make([]string, 0, len(dirs)+1)
	for _, d := range append([]string{ours}, dirs...) {
		quoted = append(quoted, strconv.Quote(d))
	}
	line := "helper_binaries_dir = [" + strings.Join(quoted, ", ") + "]"
	updated, err := setEngineKey(string(data), "helper_binaries_dir", line)
	if err != nil {
		return "", fmt.Errorf("%s: %w; set it to\n  %s", c.ContainersConf, err, line)
	}
	if err := writeIfChanged(c.ContainersConf, []byte(updated), 0o644); err != nil {
		return "", err
	}
	c.say("%s: Podman now runs vcpe's vfkit wrapper (%s)", c.ContainersConf, ours)
	return realVfkit, nil
}

// setEngineKey sets a one-line key of [engine], adding the table if absent.
func setEngineKey(text, key, line string) (string, error) {
	lines := strings.Split(text, "\n")
	keyLine := regexp.MustCompile(`^\s*` + regexp.QuoteMeta(key) + `\s*=`)
	table := regexp.MustCompile(`^\s*\[([^\]]*)\]\s*(#.*)?$`)
	current := ""
	engineAt := -1
	for i, l := range lines {
		if m := table.FindStringSubmatch(l); m != nil {
			current = strings.TrimSpace(m[1])
			if current == "engine" {
				engineAt = i
			}
			continue
		}
		if current == "engine" && keyLine.MatchString(l) {
			if strings.Count(l, "[") != strings.Count(l, "]") {
				return "", fmt.Errorf("%s spans lines", key)
			}
			lines[i] = line
			return strings.Join(lines, "\n"), nil
		}
	}
	if engineAt >= 0 {
		lines = append(lines[:engineAt+1], append([]string{line}, lines[engineAt+1:]...)...)
		return strings.Join(lines, "\n"), nil
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	if text != "" {
		text += "\n"
	}
	return text + "[engine]\n" + line + "\n", nil
}

// isRealVfkit: an executable that is not a script (the wrapper is one).
func isRealVfkit(path string) bool {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode()&0o111 == 0 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 2)
	n, _ := io.ReadFull(f, head)
	return !(n == 2 && string(head) == "#!")
}

func wrapperScript(realVfkit, dir string) ([]byte, error) {
	if strings.ContainsAny(realVfkit+dir, "'\n") {
		return nil, fmt.Errorf("paths with quotes are not supported: %s, %s", realVfkit, dir)
	}
	return []byte(`#!/bin/sh
# Written by vcpe up (controlplane/internal/macosnet); edits are lost.
#
# vfkit as Podman runs it, plus, when it boots the machine (--bootloader), a
# virtio-net NIC for each Mac adapter in adapters ("name=MAC" a line) whose
# relay socket is there. The machine names each NIC after its adapter by its
# MAC (/etc/systemd/network/10-vcpe-<adapter>.link).
REAL='` + realVfkit + `'
DIR='` + dir + `'
case " $* " in
*" --bootloader "*)
    if [ -f "$DIR/adapters" ]; then
        while IFS='=' read -r name mac; do
            [ -n "$name" ] && [ -n "$mac" ] || continue
            sock=$DIR/$name.sock
            if [ -S "$sock" ]; then
                set -- "$@" --device "virtio-net,unixSocketPath=$sock,mac=$mac"
            else
                echo "vcpe vfkit wrapper: $sock absent: no $name NIC this boot" >&2
            fi
        done < "$DIR/adapters"
    fi ;;
esac
exec "$REAL" "$@"
`), nil
}

// provisionScript, run as root in the machine, names each adapter's NIC and
// makes NetworkManager keep it and its VLANs up with no address. It changes
// only what differs.
func provisionScript(adapters []Adapter) string {
	var b strings.Builder
	b.WriteString(`set -e
link() {
    f=/etc/systemd/network/10-vcpe-$1.link
    want=$(printf '[Match]\nMACAddress=%s\n\n[Link]\nName=%s' "$2" "$1")
    if [ "$(cat "$f" 2>/dev/null)" != "$want" ]; then
        printf '%s\n' "$want" > "$f"
        echo "vcpe: $f"
    fi
}
profile() {
    con=vcpe-$1
    if [ -n "$2" ]; then want="$1 vlan $2 $3 "; else want="$1 802-3-ethernet "; fi
    have=$(nmcli -g connection.interface-name,connection.type,vlan.parent,vlan.id connection show "$con" 2>/dev/null | tr '\n' ' ' || true)
    if [ "$have" != "$want" ]; then
        nmcli connection delete "$con" >/dev/null 2>&1 || true
        if [ -n "$2" ]; then
            nmcli connection add type vlan con-name "$con" ifname "$1" dev "$2" id "$3" \
                ipv4.method disabled ipv6.method disabled connection.autoconnect yes connection.autoconnect-priority 100 >/dev/null
        else
            nmcli connection add type ethernet con-name "$con" ifname "$1" \
                ipv4.method disabled ipv6.method disabled connection.autoconnect yes connection.autoconnect-priority 100 >/dev/null
        fi
        echo "vcpe: NetworkManager profile $con"
    fi
    dev=${2:-$1}
    if ip link show "$dev" >/dev/null 2>&1 && ! ip link show "$1" up 2>/dev/null | grep -q .; then
        nmcli connection up "$con" >/dev/null 2>&1 || true
    fi
}
`)
	for _, a := range adapters {
		fmt.Fprintf(&b, "link %s %s\nprofile %s\n", a.Name, a.MAC, a.Name)
		for _, v := range a.VLANs {
			fmt.Fprintf(&b, "profile %s.%d %s %d\n", a.Name, v, a.Name, v)
		}
	}
	return b.String()
}

func (c Config) restartMachine(ctx context.Context, machine string) error {
	out, err := c.Host.Run(ctx, nil, "podman", "ps", "--format", "{{.Names}}")
	if err != nil {
		return fmt.Errorf("podman ps: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	running := strings.Fields(string(out))
	if out, err := c.Host.Run(ctx, nil, "podman", "machine", "stop", machine); err != nil {
		return fmt.Errorf("podman machine stop: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if out, err := c.Host.Run(ctx, nil, "podman", "machine", "start", machine); err != nil {
		return fmt.Errorf("podman machine start: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if len(running) > 0 {
		c.say("starting the %d containers that were running", len(running))
		if out, err := c.Host.Run(ctx, nil, "podman", append([]string{"start"}, running...)...); err != nil {
			// Not fatal: the apply recreates its own; others are reported.
			c.say("warning: podman start: %v (%s)", err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func (c Config) waitForInterfaces(ctx context.Context, adapters []Adapter) error {
	var want []string
	for _, a := range adapters {
		want = append(want, a.Interfaces()...)
	}
	var missing []string
	var listErr error
	err := c.poll(ctx, "the machine's adapter interfaces", func() bool {
		links, err := c.machineLinks(ctx)
		listErr = err
		if err != nil {
			return false
		}
		missing = missing[:0]
		for _, n := range want {
			if !links[n] {
				missing = append(missing, n)
			}
		}
		return len(missing) == 0
	})
	if err != nil && listErr != nil {
		return fmt.Errorf("%w (last: %v)", err, listErr)
	}
	if err != nil {
		return fmt.Errorf("the machine has no %s: %w", strings.Join(missing, ", "), err)
	}
	return nil
}

// writeIfChanged replaces path with data, unless it already holds them. A
// symbolic link (containers.conf kept in a dotfiles repository, say) stays
// one: what it points at is written.
func writeIfChanged(path string, data []byte, mode os.FileMode) error {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}
	if current, err := os.ReadFile(path); err == nil && bytes.Equal(current, data) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".vcpe-tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
