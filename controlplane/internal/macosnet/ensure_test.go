package macosnet

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gdcs-dev/vcpe/controlplane/internal/manifest"
)

func TestFromNetworksTakesMacParentsAndTheirVLANs(t *testing.T) {
	nets := []manifest.Network{
		{Role: "wan", Driver: "macvlan", DriverOptions: map[string]string{"parent": "en10"}},
		{Role: "lan", Driver: "macvlan", DriverOptions: map[string]string{"parent": "en13"}},
		{Role: "lan40", Driver: "macvlan", DriverOptions: map[string]string{"parent": "en13.40"}},
		{Role: "lan20", Driver: "ipvlan", DriverOptions: map[string]string{"parent": "en13.20"}},
		{Role: "again", Driver: "macvlan", DriverOptions: map[string]string{"parent": "en13.20"}},
		{Role: "vm", Driver: "macvlan", DriverOptions: map[string]string{"parent": "enp0s1"}},
		{Role: "br", DriverOptions: map[string]string{"parent": "en12"}},
	}
	isMac := func(n string) bool { return n == "en10" || n == "en12" || n == "en13" }
	got, err := FromNetworks(nets, isMac)
	if err != nil {
		t.Fatal(err)
	}
	want := []Adapter{
		{Name: "en10", MAC: "02:76:63:70:65:0a"},
		{Name: "en13", MAC: "02:76:63:70:65:0d", VLANs: []int{20, 40}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if ifs := got[1].Interfaces(); !reflect.DeepEqual(ifs, []string{"en13", "en13.20", "en13.40"}) {
		t.Fatalf("interfaces %v", ifs)
	}
	if _, err := FromNetworks([]manifest.Network{{Role: "x", Driver: "macvlan", DriverOptions: map[string]string{"parent": "en13.5000"}}}, isMac); err == nil {
		t.Fatal("VLAN 5000 accepted")
	}
}

// fakeHost plays podman, ps and launchctl. Relays it is asked to start are
// real ones, run in-process, so their sockets and status files appear.
type fakeHost struct {
	t         *testing.T
	dir       string
	links     []string // the machine's interfaces
	linksErr  error    // listing them fails with this, when set
	afterBoot []string // its interfaces after a restart
	vmStart   time.Time
	agents    map[string]int // label -> pid
	calls     []string
	script    string
	cancel    []context.CancelFunc
}

func (h *fakeHost) ProcessStart(pid int) (time.Time, error) { return h.vmStart, nil }

func (h *fakeHost) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	call := name + " " + strings.Join(args, " ")
	h.calls = append(h.calls, call)
	switch {
	case call == "podman machine inspect":
		return []byte(`[{"Name":"podman-machine-default","State":"running"}]`), nil
	case strings.HasPrefix(call, "ps "):
		return []byte(" 99 /opt/x/vfkit --cpus 4 --bootloader efi,variable-store=/m/podman-machine-default-efi --device virtio-rng\n"), nil
	case call == "podman machine ssh -- ip -j link show":
		if h.linksErr != nil {
			return []byte("ssh: connection refused"), h.linksErr
		}
		var out []map[string]string
		for _, l := range h.links {
			out = append(out, map[string]string{"ifname": l})
		}
		return json.Marshal(out)
	case strings.HasPrefix(call, "podman machine ssh -- sudo -n sh -s"):
		h.script = string(stdin)
		return nil, nil
	case strings.HasPrefix(call, "launchctl print "):
		label := filepath.Base(args[1])
		if pid, ok := h.agents[label]; ok {
			return []byte(fmt.Sprintf("%s = {\n\tstate = running\n\tpid = %d\n}\n", args[1], pid)), nil
		}
		return []byte("Could not find service"), fmt.Errorf("exit status 113")
	case strings.HasPrefix(call, "launchctl bootout "):
		return nil, nil
	case strings.HasPrefix(call, "launchctl bootstrap "):
		label := strings.TrimSuffix(filepath.Base(args[2]), ".plist")
		adapter := strings.TrimPrefix(label, "dev.vcpe.relay.")
		r := &Relay{Listen: SocketPath(h.dir, adapter), VMNet: filepath.Join(h.dir, "vmnet-"+adapter), Status: StatusPath(h.dir, adapter), Logf: h.t.Logf}
		rctx, cancel := context.WithCancel(context.Background())
		h.cancel = append(h.cancel, cancel)
		go r.Run(rctx)
		h.agents[label] = os.Getpid()
		return nil, nil
	case call == "podman ps --format {{.Names}}":
		return []byte("bng-1\nlan-1\n"), nil
	case strings.HasPrefix(call, "podman machine stop"), strings.HasPrefix(call, "podman start "):
		return nil, nil
	case strings.HasPrefix(call, "podman machine start"):
		h.links = h.afterBoot
		return nil, nil
	}
	h.t.Fatalf("unexpected command %q", call)
	return nil, nil
}

func (h *fakeHost) stop() {
	for _, c := range h.cancel {
		c()
	}
}

type rig struct {
	cfg  Config
	host *fakeHost
	dir  string
}

func newRig(t *testing.T, adapters ...string) rig {
	t.Helper()
	dir := shortDir(t)
	podmanDir := filepath.Join(dir, "podman")
	if err := os.MkdirAll(podmanDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(podmanDir, "vfkit"), []byte{0xcf, 0xfa, 0xed, 0xfe}, 0o755); err != nil {
		t.Fatal(err)
	}
	// socket_vmnet's sockets.
	for _, a := range adapters {
		ln, err := net.Listen("unix", filepath.Join(dir, "vmnet-"+a))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
	}
	host := &fakeHost{t: t, dir: dir, vmStart: time.Now().Add(-time.Hour), agents: map[string]int{}}
	t.Cleanup(host.stop)
	cfg := Config{
		Dir:            dir,
		ContainersConf: filepath.Join(dir, "home", "containers.conf"),
		LaunchAgents:   filepath.Join(dir, "home", "LaunchAgents"),
		Executable:     "/opt/vcpe/bin/vcpe",
		UID:            501,
		VMNet:          func(a string) string { return filepath.Join(dir, "vmnet-"+a) },
		InstallHint:    "platform/macos/install-socket-vmnet.sh",
		VfkitDirs:      []string{podmanDir},
		Host:           host,
		Wait:           5 * time.Second,
		Poll:           10 * time.Millisecond,
	}
	return rig{cfg: cfg, host: host, dir: dir}
}

func (r rig) count(prefix string) int {
	n := 0
	for _, c := range r.host.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

var en13 = []Adapter{{Name: "en13", MAC: "02:76:63:70:65:0d", VLANs: []int{40}}}

func TestEnsureNamesTheInstallerWhenTheBridgeIsAbsent(t *testing.T) {
	r := newRig(t)
	err := Ensure(context.Background(), r.cfg, en13)
	if err == nil || !strings.Contains(err.Error(), "sudo platform/macos/install-socket-vmnet.sh en13") {
		t.Fatalf("err = %v", err)
	}
	if len(r.host.calls) != 0 {
		t.Fatalf("ran %v", r.host.calls)
	}
}

func TestEnsureRefusesARestartWithoutConsentAndChangesNothing(t *testing.T) {
	r := newRig(t, "en13")
	r.host.links = []string{"lo", "enp0s1"}
	err := Ensure(context.Background(), r.cfg, en13)
	if err == nil || !strings.Contains(err.Error(), "the machine has no en13 NIC") || !strings.Contains(err.Error(), "--allow-disruptive") {
		t.Fatalf("err = %v", err)
	}
	if r.count("launchctl bootstrap") != 0 || r.count("podman machine stop") != 0 || r.host.script != "" {
		t.Fatalf("changed things: %v", r.host.calls)
	}
	if _, err := os.Stat(filepath.Join(r.dir, "bin", "vfkit")); !os.IsNotExist(err) {
		t.Fatalf("wrapper written: %v", err)
	}
}

func TestEnsureWithConsentSetsUpAndRestartsTheMachine(t *testing.T) {
	r := newRig(t, "en13")
	r.cfg.AllowDisruptive = true
	r.host.links = []string{"lo", "enp0s1"}
	r.host.afterBoot = []string{"lo", "enp0s1", "en13", "en13.40"}
	if err := os.MkdirAll(filepath.Dir(r.cfg.ContainersConf), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.cfg.ContainersConf, []byte("[containers]\nlog_size_max = 1\n\n[engine]\nhelper_binaries_dir = [\""+filepath.Join(r.dir, "podman")+"\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Ensure(context.Background(), r.cfg, en13); err != nil {
		t.Fatal(err)
	}

	conf, _ := os.ReadFile(r.cfg.ContainersConf)
	wantLine := fmt.Sprintf("helper_binaries_dir = [%q, %q]", filepath.Join(r.dir, "bin"), filepath.Join(r.dir, "podman"))
	if !strings.Contains(string(conf), wantLine) || !strings.Contains(string(conf), "log_size_max = 1") {
		t.Fatalf("containers.conf:\n%s", conf)
	}
	wrapper, _ := os.ReadFile(filepath.Join(r.dir, "bin", "vfkit"))
	if !strings.Contains(string(wrapper), "REAL='"+filepath.Join(r.dir, "podman", "vfkit")+"'") {
		t.Fatalf("wrapper:\n%s", wrapper)
	}
	if list, _ := os.ReadFile(filepath.Join(r.dir, "adapters")); string(list) != "en13=02:76:63:70:65:0d\n" {
		t.Fatalf("adapters %q", list)
	}
	plist, _ := os.ReadFile(filepath.Join(r.cfg.LaunchAgents, "dev.vcpe.relay.en13.plist"))
	for _, want := range []string{"<string>/opt/vcpe/bin/vcpe</string>", "<string>relay</string>", "<string>en13</string>", "<key>KeepAlive</key>", "<string>Interactive</string>"} {
		if !strings.Contains(string(plist), want) {
			t.Fatalf("plist lacks %s:\n%s", want, plist)
		}
	}
	for _, want := range []string{"link en13 02:76:63:70:65:0d", "profile en13\n", "profile en13.40 en13 40"} {
		if !strings.Contains(r.host.script, want) {
			t.Fatalf("machine script lacks %q:\n%s", want, r.host.script)
		}
	}
	if r.count("podman machine stop") != 1 || r.count("podman machine start") != 1 || r.count("podman start bng-1 lan-1") != 1 {
		t.Fatalf("restart: %v", r.host.calls)
	}
	// vcpe's wrapper is first now; Podman's vfkit is still found behind it.
	if err := os.WriteFile(filepath.Join(r.dir, "bin", "vfkit"), wrapper, 0o755); err != nil {
		t.Fatal(err)
	}

	// A second up: the relay is running and older than the VM is not true
	// here (it just started), so mark the VM as booted after it.
	r.host.vmStart = time.Now()
	r.host.calls = nil
	r.cfg.AllowDisruptive = false
	if err := Ensure(context.Background(), r.cfg, en13); err != nil {
		t.Fatalf("second up: %v", err)
	}
	if r.count("launchctl bootstrap") != 0 || r.count("podman machine stop") != 0 {
		t.Fatalf("second up changed things: %v", r.host.calls)
	}
}

func TestEnsureSeesARelayNewerThanTheVM(t *testing.T) {
	r := newRig(t, "en13")
	r.host.links = []string{"en13", "en13.40"}
	r.host.afterBoot = r.host.links
	r.cfg.AllowDisruptive = true
	if err := Ensure(context.Background(), r.cfg, en13); err != nil { // starts the relay, restarts
		t.Fatal(err)
	}
	r.host.vmStart = time.Now().Add(-time.Hour) // the VM predates the relay
	r.cfg.AllowDisruptive = false
	err := Ensure(context.Background(), r.cfg, en13)
	if err == nil || !strings.Contains(err.Error(), "en13's relay started after the machine") {
		t.Fatalf("err = %v", err)
	}
}

func TestSetEngineKey(t *testing.T) {
	line := `helper_binaries_dir = ["/a"]`
	cases := map[string]string{
		"":                      "[engine]\n" + line + "\n",
		"[machine]\ncpus = 2\n": "[machine]\ncpus = 2\n\n[engine]\n" + line + "\n",
		"[engine]\nx = 1\n":     "[engine]\n" + line + "\nx = 1\n",
		"[engine]\nhelper_binaries_dir = [\"/b\"]\n": "[engine]\n" + line + "\n",
	}
	for in, want := range cases {
		got, err := setEngineKey(in, "helper_binaries_dir", line)
		if err != nil || got != want {
			t.Errorf("setEngineKey(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := setEngineKey("[engine]\nhelper_binaries_dir = [\n \"/b\",\n]\n", "helper_binaries_dir", line); err == nil {
		t.Error("a multi-line value was rewritten")
	}
}

func TestMACIsOneAddressForEachAdapter(t *testing.T) {
	if got := MAC("en13"); got != "02:76:63:70:65:0d" {
		t.Fatalf("MAC(en13) = %s", got)
	}
	seen := map[string]string{}
	for n := 0; n <= 999; n++ {
		name := fmt.Sprintf("en%d", n)
		mac := MAC(name)
		if other, ok := seen[mac]; ok {
			t.Fatalf("%s and %s share %s", other, name, mac)
		}
		seen[mac] = name
	}
	if mac := MAC("bridge0"); seen[mac] != "" {
		t.Fatalf("MAC(bridge0) = %s, en's %s", mac, seen[mac])
	}
}

func TestEnsureRefusesAGoRunBinary(t *testing.T) {
	r := newRig(t, "en13")
	r.cfg.Executable = "/var/folders/xy/T/go-build123456/b001/exe/vcpe"
	err := Ensure(context.Background(), r.cfg, en13)
	if err == nil || !strings.Contains(err.Error(), "go build -o bin/vcpe") {
		t.Fatalf("err = %v", err)
	}
	if len(r.host.calls) != 0 {
		t.Fatalf("ran %v", r.host.calls)
	}
}

func TestWaitForInterfacesReportsTheListingError(t *testing.T) {
	r := newRig(t, "en13")
	r.host.linksErr = fmt.Errorf("exit status 255")
	r.cfg.Wait = 50 * time.Millisecond
	err := r.cfg.waitForInterfaces(context.Background(), en13)
	if err == nil || !strings.Contains(err.Error(), "exit status 255") || strings.Contains(err.Error(), "has no :") {
		t.Fatalf("err = %v", err)
	}
}

func TestWriteIfChangedKeepsASymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "dotfiles", "containers.conf")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "containers.conf")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := writeIfChanged(link, []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link was replaced: %v %v", fi, err)
	}
	if data, _ := os.ReadFile(target); string(data) != "new\n" {
		t.Fatalf("target = %q", data)
	}
}
