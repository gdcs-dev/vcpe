// Package unityboot prepares the unity service's container before unityd
// starts: it writes the board layer that points Unity's ports at the
// interfaces Podman made, writes the lan override layer, and moves the health
// network out of Unity's reach.
//
// Nothing is renamed: netavark tears each veth down by the name it gave it,
// and a renamed one makes `podman stop` fail. Each interface is found by its
// MAC (IFACE_<ROLE>_MAC), and its device (IFACE_<ROLE>_DEVICE) names the Unity
// port it is.
//
// Unity's firewall drops input on every interface it does not manage and
// removes rules it did not write, so the health endpoint cannot share its
// network namespace. The health network's interface (the one whose MAC no
// IFACE_* names) keeps its name and loses its address; an L2 ipvlan child of
// it, with that address and default route, goes into netns vcpe-health, where
// vcpe-healthd serves. This mirrors meta-unity's BPI-R4 board, whose
// management port lives in a netns of its own.
package unityboot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	// LayerDir is where the generated layers go; unity-container-start gets it
	// as an extra --layers directory.
	LayerDir = "/run/vcpe/unity-layers"
	// HealthNetns is the network namespace vcpe-healthd serves from.
	HealthNetns = "vcpe-health"
	// HealthLink is the ipvlan child in HealthNetns.
	HealthLink = "vcpe-health0"

	// SecretsDir holds the Wi-Fi passphrases as unityd's factory secrets.
	SecretsDir = "/run/vcpe/unity-secrets"

	boardLayer    = "020-board-vcpe.toml"
	lanLayer      = "200-vcpe-lan.toml"
	wifiLayerFile = "210-vcpe-wifi.toml"
)

// Ports are the ports of meta-rdk-container's container board layer. A port no
// interface names is pointed at an interface name that cannot exist, so the
// board layer's own eth* match cannot claim a NIC Podman made.
var Ports = []string{"wan", "lan1", "lan2", "lan3"}

// Link is a network interface in the container's namespace.
type Link struct {
	Name string
	MAC  string
	// Wireless is true for a radio's interface (it has a phy80211).
	Wireless bool
}

// Env is the container environment, as KEY=VALUE pairs.
type Env map[string]string

// ParseEnv turns os.Environ() into an Env.
func ParseEnv(environ []string) Env {
	env := Env{}
	for _, kv := range environ {
		if key, value, ok := strings.Cut(kv, "="); ok {
			env[key] = value
		}
	}
	return env
}

// PortMACs returns each Unity port's MAC from the IFACE_<ROLE>_DEVICE and
// IFACE_<ROLE>_MAC pairs, MACs in lower case.
func (env Env) PortMACs() (map[string]string, error) {
	ports := map[string]string{}
	for key, device := range env {
		if !strings.HasPrefix(key, "IFACE_") || !strings.HasSuffix(key, "_DEVICE") {
			continue
		}
		mac := strings.ToLower(env[strings.TrimSuffix(key, "_DEVICE")+"_MAC"])
		if mac == "" {
			return nil, fmt.Errorf("%s=%s has no MAC", key, device)
		}
		if !isPort(device) {
			return nil, fmt.Errorf("%s=%s is not a Unity port (wan, lan1, lan2, lan3)", key, device)
		}
		if _, dup := ports[device]; dup {
			return nil, fmt.Errorf("two interfaces name Unity port %s", device)
		}
		ports[device] = mac
	}
	if _, ok := ports["wan"]; !ok {
		return nil, errors.New("no interface names Unity's wan port")
	}
	return ports, nil
}

func isPort(name string) bool {
	for _, port := range Ports {
		if port == name {
			return true
		}
	}
	return false
}

// Plan is what Prepare does, worked out from the links and environment alone.
type Plan struct {
	// PortLinks maps each Unity port to the interface Podman made for it.
	PortLinks map[string]string
	// Health is the health network's interface, or "" when there is none.
	Health string
	// BoardLayer, LANLayer and WifiLayer are the generated layer files;
	// LANLayer is "" without a lan override, WifiLayer without radios.
	BoardLayer string
	LANLayer   string
	WifiLayer  string
	// Radios are the access-point radios vCPE attaches.
	Radios []Radio
	// Secrets maps each Unity secret the Wi-Fi layer names (wifi/<network>)
	// to the file holding its passphrase.
	Secrets map[string]string
}

// Radio is one access-point radio from the RADIO_<NAME>_* contract, with the
// one SSID Unity serves on it (VAP slot 0).
type Radio struct {
	Name, Device, Band, Width string
	Channel                   int
	Network, SSID, Security   string
	// Bridge is the Unity network the SSID's clients join.
	Bridge         string
	PassphraseFile string
}

// BoardRadios are the radios of meta-rdk-container's container board layer.
var BoardRadios = []string{"radio0", "radio1"}

// Radios reads the access-point radios from RADIO_<KEY>_MODE=ap and the rest
// of their RADIO_<KEY>_* contract, sorted by name. A radio's name is its key
// in lower case with hyphens for underscores: the manifest's radio name. Only
// a radio's own key ends in _MODE (no VAP or candidate key does), whatever
// the name holds: a radio named ap-vap is RADIO_AP_VAP_MODE.
func (env Env) Radios() ([]Radio, error) {
	var radios []Radio
	for key, mode := range env {
		if !strings.HasPrefix(key, "RADIO_") || !strings.HasSuffix(key, "_MODE") {
			continue
		}
		prefix := strings.TrimSuffix(key, "MODE")
		if mode != "ap" {
			return nil, fmt.Errorf("%s=%s: Unity's radios are access points", key, mode)
		}
		radio := Radio{
			Name:           strings.ReplaceAll(strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(prefix, "RADIO_"), "_")), "_", "-"),
			Device:         env[prefix+"DEVICE"],
			Network:        env[prefix+"VAP_0_NETWORK"],
			SSID:           env[prefix+"VAP_0_SSID"],
			Bridge:         env[prefix+"VAP_0_BRIDGE"],
			PassphraseFile: env[prefix+"VAP_0_PASSPHRASE_FILE"],
		}
		var ok bool
		if radio.Band, ok = bands[env[prefix+"BAND"]]; !ok {
			return nil, fmt.Errorf("%sBAND=%q is not a band Unity knows", prefix, env[prefix+"BAND"])
		}
		if radio.Width, ok = widths[env[prefix+"WIDTH_MHZ"]]; !ok {
			return nil, fmt.Errorf("%sWIDTH_MHZ=%q is not a width Unity knows", prefix, env[prefix+"WIDTH_MHZ"])
		}
		if _, err := fmt.Sscanf(env[prefix+"CHANNEL"], "%d", &radio.Channel); err != nil || radio.Channel <= 0 {
			return nil, fmt.Errorf("%sCHANNEL=%q is not a channel", prefix, env[prefix+"CHANNEL"])
		}
		if radio.Security, ok = securities[env[prefix+"VAP_0_SECURITY"]]; !ok {
			return nil, fmt.Errorf("%sVAP_0_SECURITY=%q: Unity serves wpa2-personal and wpa3-personal", prefix, env[prefix+"VAP_0_SECURITY"])
		}
		if radio.Device == "" || radio.Network == "" || radio.SSID == "" || radio.Bridge == "" || radio.PassphraseFile == "" {
			return nil, fmt.Errorf("radio %s: its device and VAP slot 0's network, SSID, bridge and passphrase file are required", radio.Name)
		}
		radios = append(radios, radio)
	}
	sort.Slice(radios, func(i, j int) bool { return radios[i].Name < radios[j].Name })
	return radios, nil
}

var (
	bands  = map[string]string{"2.4ghz": "ghz2", "5ghz": "ghz5", "6ghz": "ghz6"}
	widths = map[string]string{"20": "mhz20", "40": "mhz40", "80": "mhz80", "160": "mhz160", "320": "mhz320"}
	// wpa3-personal is Unity's wpa3-transition, the router product's own
	// mode, as on the board: WPA3 (SAE) with WPA2 beside it, and WPA3 alone
	// on a 6 GHz radio, which Unity applies itself.
	securities = map[string]string{"wpa2-personal": "wpa2", "wpa3-personal": "wpa3-transition"}
)

// wifiLayer renders the radios' channels and one SSID per wireless network,
// on every radio that serves it, its passphrase the secret wifi/<network>.
func wifiLayer(radios []Radio) (string, map[string]string, error) {
	var layer strings.Builder
	layer.WriteString("# Generated by runtime-init-unity: the manifest's radios and their SSIDs.\n")
	for _, radio := range radios {
		fmt.Fprintf(&layer, "[wifi.radio.%s]\nchannel = %d\nwidth = %s\n", radio.Name, radio.Channel, tomlString(radio.Width))
	}
	byNetwork := map[string][]Radio{}
	var networks []string
	for _, radio := range radios {
		if _, seen := byNetwork[radio.Network]; !seen {
			networks = append(networks, radio.Network)
		}
		byNetwork[radio.Network] = append(byNetwork[radio.Network], radio)
	}
	sort.Strings(networks)
	secrets := map[string]string{}
	for _, network := range networks {
		serving := byNetwork[network]
		first := serving[0]
		names := make([]string, 0, len(serving))
		for _, radio := range serving {
			if radio.SSID != first.SSID || radio.Security != first.Security || radio.Bridge != first.Bridge {
				return "", nil, fmt.Errorf("wireless network %s differs between radios %s and %s", network, first.Name, radio.Name)
			}
			names = append(names, tomlString(radio.Name))
		}
		secret := "wifi/" + network
		secrets[secret] = first.PassphraseFile
		fmt.Fprintf(&layer, "[wifi.ssid.%s]\nname = %s\nnetwork = %s\nradios = [%s]\nsecurity = { mode = %s, passphrase = { secret = %s } }\n",
			network, tomlString(first.SSID), tomlString(first.Bridge), strings.Join(names, ", "), tomlString(first.Security), tomlString(secret))
	}
	return layer.String(), secrets, nil
}

// MakePlan matches the environment's ports to links by MAC and renders the
// layers.
func MakePlan(env Env, links []Link) (Plan, error) {
	portMACs, err := env.PortMACs()
	if err != nil {
		return Plan{}, err
	}
	byMAC := map[string]string{}
	for _, link := range links {
		byMAC[strings.ToLower(link.MAC)] = link.Name
	}
	plan := Plan{PortLinks: map[string]string{}}
	declared := map[string]bool{}
	for port, mac := range portMACs {
		name, ok := byMAC[mac]
		if !ok {
			return Plan{}, fmt.Errorf("no interface has port %s's MAC %s", port, mac)
		}
		plan.PortLinks[port] = name
		declared[mac] = true
	}
	var unclaimed []string
	for _, link := range links {
		// A radio's interface is Unity's, through the board layer's radios.
		if !declared[strings.ToLower(link.MAC)] && !link.Wireless {
			unclaimed = append(unclaimed, link.Name)
		}
	}
	sort.Strings(unclaimed)
	switch len(unclaimed) {
	case 0:
	case 1:
		plan.Health = unclaimed[0]
	default:
		return Plan{}, fmt.Errorf("interfaces %s match no IFACE_*_MAC; only the health network's may", strings.Join(unclaimed, ", "))
	}

	var board strings.Builder
	board.WriteString("# Generated by runtime-init-unity: Unity's ports on the interfaces Podman made.\n")
	for _, port := range Ports {
		name, ok := plan.PortLinks[port]
		if !ok {
			// At most 15 characters, an interface name Podman never makes.
			name = "absent-" + port
		}
		fmt.Fprintf(&board, "port.%s.match = { ifname = %s }\n", port, tomlString(name))
	}

	radios, err := env.Radios()
	if err != nil {
		return Plan{}, err
	}
	plan.Radios = radios
	named := map[string]bool{}
	for _, radio := range radios {
		named[radio.Name] = true
		fmt.Fprintf(&board, "radio.%s = { match = { ifname = %s }, band = %s }\n", radio.Name, tomlString(radio.Device), tomlString(radio.Band))
	}
	// The container board's own radios (wlan0, wlan1), unless a vCPE radio
	// takes the name: pointed at interfaces that cannot exist, so they claim
	// none of vCPE's.
	for _, name := range BoardRadios {
		if !named[name] {
			fmt.Fprintf(&board, "radio.%s.match = { ifname = %s }\n", name, tomlString("absent-"+name))
		}
	}
	plan.BoardLayer = board.String()
	if len(radios) > 0 {
		plan.WifiLayer, plan.Secrets, err = wifiLayer(radios)
		if err != nil {
			return Plan{}, err
		}
	}

	address, pool, lease := env["UNITY_LAN_IPV4"], env["UNITY_LAN_DHCP_POOL"], env["UNITY_LAN_LEASE"]
	if address != "" || pool != "" || lease != "" {
		var lan strings.Builder
		lan.WriteString("# Generated by runtime-init-unity: the manifest's lan override.\n[network.home]\n")
		if address != "" {
			fmt.Fprintf(&lan, "ipv4.address = %s\n", tomlString(address))
		}
		if pool != "" {
			fmt.Fprintf(&lan, "dhcp4.pool = %s\n", tomlString(pool))
		}
		if lease != "" {
			fmt.Fprintf(&lan, "dhcp4.lease = %s\n", tomlString(lease))
		}
		plan.LANLayer = lan.String()
	}
	return plan, nil
}

// tomlString is s as a TOML basic string: in double quotes, with the quote and
// the backslash escaped, and the control characters TOML forbids written as
// \b, \t, \n, \f, \r or \uXXXX. (Go's %q is not TOML: it writes \x01, \a and \v,
// which a TOML parser refuses, so an SSID holding one would drop the layer.)
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// ReadLinks lists the interfaces in sysDir (normally /sys/class/net), leaving
// out the loopback and the kernel's tunnel pseudo-devices, whose address is
// all zeros.
func ReadLinks(sysDir string) ([]Link, error) {
	entries, err := os.ReadDir(sysDir)
	if err != nil {
		return nil, err
	}
	var links []Link
	for _, entry := range entries {
		raw, err := os.ReadFile(filepath.Join(sysDir, entry.Name(), "address"))
		if err != nil {
			continue
		}
		mac := strings.TrimSpace(string(raw))
		if strings.Trim(mac, "0:.") == "" {
			continue
		}
		_, err = os.Stat(filepath.Join(sysDir, entry.Name(), "phy80211"))
		links = append(links, Link{Name: entry.Name(), MAC: mac, Wireless: err == nil})
	}
	return links, nil
}

// Runner runs a command and returns its standard output.
type Runner func(ctx context.Context, argv ...string) (string, error)

// ExecRunner runs commands with os/exec.
func ExecRunner(ctx context.Context, argv ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s: %w: %s", strings.Join(argv, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// Health is the health network's address and default gateway.
type Health struct {
	Address string // with prefix, e.g. 10.250.0.3/24
	Gateway string // "" when the network gave no default route
}

// ReadHealth reads link's IPv4 address and default gateway. It must run
// before anything sets the link down, which drops its routes.
func ReadHealth(ctx context.Context, run Runner, link string) (Health, error) {
	out, err := run(ctx, "ip", "-4", "-o", "addr", "show", "dev", link)
	if err != nil {
		return Health{}, err
	}
	var health Health
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] == "inet" {
				health.Address = fields[i+1]
				break
			}
		}
		if health.Address != "" {
			break
		}
	}
	if health.Address == "" {
		return Health{}, fmt.Errorf("health interface %s has no IPv4 address", link)
	}
	out, err = run(ctx, "ip", "-4", "route", "show", "default", "dev", link)
	if err != nil {
		return Health{}, err
	}
	fields := strings.Fields(out)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == "via" {
			health.Gateway = fields[i+1]
			break
		}
	}
	return health, nil
}

// MoveHealth gives the health network to netns HealthNetns: an L2 ipvlan
// child of link there with health's address and default route, and link
// itself left in place, named as Podman named it, without an address.
func MoveHealth(ctx context.Context, run Runner, link string, health Health) error {
	for _, step := range HealthSteps(link, health) {
		if _, err := run(ctx, step...); err != nil {
			return err
		}
	}
	return nil
}

// HealthSteps are MoveHealth's commands, in order.
func HealthSteps(link string, health Health) [][]string {
	steps := [][]string{
		{"ip", "netns", "add", HealthNetns},
		{"ip", "link", "add", "link", link, "name", HealthLink, "type", "ipvlan", "mode", "l2"},
		{"ip", "link", "set", HealthLink, "netns", HealthNetns},
		{"ip", "addr", "flush", "dev", link},
		{"ip", "-n", HealthNetns, "link", "set", "lo", "up"},
		{"ip", "-n", HealthNetns, "addr", "add", health.Address, "dev", HealthLink},
		{"ip", "-n", HealthNetns, "link", "set", HealthLink, "up"},
	}
	if health.Gateway != "" {
		steps = append(steps, []string{"ip", "-n", HealthNetns, "route", "add", "default", "via", health.Gateway})
	}
	return steps
}

// WriteLayers writes the plan's layer files into dir.
func WriteLayers(dir string, plan Plan) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, boardLayer), []byte(plan.BoardLayer), 0o644); err != nil {
		return err
	}
	if plan.LANLayer != "" {
		if err := os.WriteFile(filepath.Join(dir, lanLayer), []byte(plan.LANLayer), 0o644); err != nil {
			return err
		}
	}
	if plan.WifiLayer != "" {
		if err := os.WriteFile(filepath.Join(dir, wifiLayerFile), []byte(plan.WifiLayer), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// WriteSecrets writes each secret into dir as unityd's factory secrets
// (--secrets): the directory mode 0700, a file per secret named for it with
// "." for "/" (wifi.home for wifi/home), mode 0600, in the store's form:
// "unity-secret 1", an empty line, then the value. A passphrase file's
// trailing newline is not part of the passphrase.
func WriteSecrets(dir string, secrets map[string]string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	for name, source := range secrets {
		raw, err := os.ReadFile(source)
		if err != nil {
			return fmt.Errorf("secret %s: %w", name, err)
		}
		value := strings.TrimRight(string(raw), "\r\n")
		if value == "" {
			return fmt.Errorf("secret %s: %s is empty", name, source)
		}
		path := filepath.Join(dir, strings.ReplaceAll(name, "/", "."))
		if err := os.WriteFile(path, []byte("unity-secret 1\n\n"+value), 0o600); err != nil {
			return err
		}
		if err := os.Chmod(path, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// HealthdUnitDir is systemd's runtime unit directory, read when systemd
// starts: runtime-init-unity writes vcpe-healthd.service there before it
// hands PID 1 to systemd.
const HealthdUnitDir = "/run/systemd/system"

// HealthdUnit is vcpe-healthd.service: the health endpoint in netns
// HealthNetns, under systemd as on the board, one readiness probe per check
// (probe CHECK). systemd joins the netns only, so the probes still reach
// unityd's socket in /run/unity.
func HealthdUnit(healthd, probe string, checks []string) string {
	var unit strings.Builder
	unit.WriteString("# Generated by runtime-init-unity: vCPE's health endpoint, out of Unity's firewall.\n")
	unit.WriteString("[Unit]\nDescription=vCPE health endpoint (netns " + HealthNetns + ")\n\n[Service]\n")
	unit.WriteString("NetworkNamespacePath=/run/netns/" + HealthNetns + "\n")
	unit.WriteString("ExecStart=" + healthd)
	for _, check := range checks {
		fmt.Fprintf(&unit, " \"--probe=%s=%s %s\"", check, probe, check)
	}
	unit.WriteString("\nRestart=always\nRestartSec=2\n")
	return unit.String()
}

// WriteHealthdUnit writes vcpe-healthd.service into dir and enables it for
// multi-user.target.
func WriteHealthdUnit(dir, unit string) error {
	return WriteUnit(dir, "vcpe-healthd.service", unit)
}

// WriteUnit writes the unit name into dir and enables it for
// multi-user.target.
func WriteUnit(dir, name, unit string) error {
	wants := filepath.Join(dir, "multi-user.target.wants")
	if err := os.MkdirAll(wants, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(unit), 0o644); err != nil {
		return err
	}
	link := filepath.Join(wants, name)
	_ = os.Remove(link)
	return os.Symlink("../"+name, link)
}

// WebUnitName is the unit of the unity type's config.web.
const WebUnitName = "vcpe-unity-web.service"

// WebPort is UNITY_WEB_PORT, the unity type's config.web port: 0 when unset.
func WebPort(value string) (int, error) {
	if value == "" {
		return 0, nil
	}
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("UNITY_WEB_PORT %q is not a port (1-65535)", value)
	}
	return port, nil
}

// WebUnit is vcpe-unity-web.service: a second unity-web (the image's own
// serves Unity's home network only), in netns HealthNetns on every address,
// on port, the host port vCPE publishes it on (127.0.0.1:port:port). The same
// port keeps unity-web's Host check: it answers localhost:port and
// 127.0.0.1:port only. It reaches unityd by its socket, as the probes do.
func WebUnit(web string, port int) string {
	var unit strings.Builder
	unit.WriteString("# Generated by runtime-init-unity: unity-web for the host (config.web), out of Unity's firewall.\n")
	unit.WriteString("[Unit]\nDescription=unity-web for the host (netns " + HealthNetns + ")\nAfter=unityd.service\nWants=unityd.service\n\n[Service]\n")
	unit.WriteString("NetworkNamespacePath=/run/netns/" + HealthNetns + "\n")
	fmt.Fprintf(&unit, "ExecStart=%s --socket /run/unity/api.sock --listen 0.0.0.0:%d\n", web, port)
	unit.WriteString("Restart=always\nRestartSec=5\n")
	return unit.String()
}
