// Package unity implements the unity service type: Unity's home-router daemon,
// unityd, from meta-rdk-container's unity-container-image, running as a gateway.
//
// Unity matches its ports (wan, lan1..lan3) to interfaces by name through a
// board layer. vCPE renames nothing: netavark tears each veth down by the
// name it gave it, so a renamed veth fails `podman stop`. Instead each
// manifest interface's device names the Unity port it is, and the image's
// runtime-init (cmd/runtime-init-unity) finds each interface by MAC and writes
// a board layer pointing the port at the name Podman gave it.
package unity

import (
	"context"
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/gdcs-dev/vcpe/controlplane/internal/manifest"
	"github.com/gdcs-dev/vcpe/controlplane/internal/plan"
	"github.com/gdcs-dev/vcpe/controlplane/internal/render"
	"github.com/gdcs-dev/vcpe/controlplane/internal/render/servicetemplate"
	"github.com/gdcs-dev/vcpe/controlplane/internal/typeregistry"
	"gopkg.in/yaml.v3"
)

// TypeName is the manifest discriminator for unity.
const TypeName = "unity"

// ProductRouter is Unity's home-router product, the only role vCPE runs today.
const ProductRouter = "router"

// WANPort is Unity's upstream port; LANPorts are its home-network ports, the
// ports of meta-rdk-container's container board layer.
const WANPort = "wan"

var LANPorts = []string{"lan1", "lan2", "lan3"}

// Unity's own defaults for the router product's home network, which a lan
// override is checked against when it changes only part of them.
var defaultLANAddress = netip.MustParsePrefix("192.168.1.1/24")

var leasePattern = regexp.MustCompile(`^[1-9][0-9]*[smhd]$`)

// BoardHostname is the name the runtime gives the container: the BPI-R4's
// (the BSP's /etc/hostname), which the OpenWrt image keeps. An image with
// the RDK-B configuration (meta-rdk-container's unity-container-image) renames
// itself as it starts, as the XB10 does, from utopia's system defaults'
// $hostname (runtime-init-unity; unityboot.RDKHostname): Docsis-Gateway.
const BoardHostname = "Filogic-GW"

// startupContractPath is where the container finds its startup contract.
const startupContractPath = "/etc/vcpe/startup-contract.json"

// healthdPort is vcpe-healthd's port in the container's health netns, which
// config.web's unity-web shares.
const healthdPort = 9878

// Config is the typed configuration for a unity service.
type Config struct {
	// Product is the Unity product the container runs. Only "router" (the
	// default) is supported for now.
	Product string `yaml:"product,omitempty"`
	// LAN overrides the router product's home network.
	LAN *LANConfig `yaml:"lan,omitempty"`
	// Web publishes Unity's browser UI (unity-web) on the host.
	Web *WebConfig `yaml:"web,omitempty"`
	// Env adds environment variables to the container.
	Env map[string]string `yaml:"env,omitempty"`
}

// LANConfig overrides Unity's home network: its own address and its DHCP pool.
type LANConfig struct {
	// IPv4 is the router's address with the network's prefix, e.g.
	// "192.168.10.1/24". It requires dhcpStart and dhcpEnd in the new network.
	IPv4      string `yaml:"ipv4,omitempty"`
	DHCPStart string `yaml:"dhcpStart,omitempty"`
	DHCPEnd   string `yaml:"dhcpEnd,omitempty"`
	// LeaseTime is a Unity duration: a whole number of s, m, h or d ("12h").
	LeaseTime string `yaml:"leaseTime,omitempty"`
}

// WebConfig publishes unity-web, the image's browser UI, on the host's
// loopback: http://localhost:<port>. The image's own unity-web serves Unity's
// home network only (192.168.1.1:8080), which the host cannot reach, so
// runtime-init-unity runs a second one in the health netns, listening on
// port, published as 127.0.0.1:<port>:<port>. The same port on both sides
// keeps unity-web's Host check: it answers localhost:<port>, nothing else.
type WebConfig struct {
	// Port is the host port, 1-65535: also unity-web's port in the health
	// netns, so not vcpe-healthd's 9878.
	Port int `yaml:"port"`
}

type serviceType struct{ typeregistry.BaseServiceType }

var _ typeregistry.ServiceType = serviceType{}

func (serviceType) Type() string { return TypeName }

func (serviceType) ValidateConfig(node yaml.Node) error {
	_, err := decodeConfig(node)
	return err
}

func (serviceType) Renderer() render.Renderer {
	return servicetemplate.New(servicetemplate.Hooks[Config]{
		Name:           "unity-renderer",
		Mode:           servicetemplate.PerInstance,
		DecodeConfig:   decodeConfig,
		RenderInstance: renderInstance,
	})
}

func (serviceType) ExpectedRoles() []typeregistry.RoleRequirement {
	return []typeregistry.RoleRequirement{
		{Role: "wan", Required: false},
		{Role: "lan-p1", Required: false},
	}
}

func (serviceType) Description() string {
	return "Unity home router (unityd) as a gateway"
}

// DefaultImage is the unity image's repository, as the other types' are:
// built from services/unity on localhost/unity-base (meta-rdk-container's
// unity-container-image, imported into Podman), as xb10's is on
// localhost/xb10-dev.
func (serviceType) DefaultImage() string { return "ghcr.io/gdcs-dev/unity" }

// ValidateInterfaces requires each interface's device to name a Unity port:
// exactly one wan, taking its address by DHCP (Unity has no static
// upstream), and up to three of lan1..lan3, which Unity bridges and serves.
func (serviceType) ValidateInterfaces(interfaces []manifest.Interface) error {
	seen := map[string]string{}
	for _, iface := range interfaces {
		port := iface.Device
		if !isPort(port) {
			return fmt.Errorf("interface %q: device %q must name a Unity port (wan, lan1, lan2 or lan3)", iface.Role, port)
		}
		if other, dup := seen[port]; dup {
			return fmt.Errorf("interfaces %q and %q both name Unity port %q", other, iface.Role, port)
		}
		seen[port] = iface.Role
		if iface.Bridge != "" {
			return fmt.Errorf("interface %q: bridge is not supported; Unity bridges its lan ports itself", iface.Role)
		}
		if iface.IPv4 != "" || iface.IPv6 != "" || (iface.Addressing != "" && iface.Addressing != manifest.AddressingDHCP) {
			return fmt.Errorf("interface %q: Unity configures its own addresses; remove ipv4, ipv6 and static addressing", iface.Role)
		}
		if port != WANPort && iface.DefaultRoute {
			return fmt.Errorf("interface %q: defaultRoute is only for the wan port", iface.Role)
		}
	}
	if _, ok := seen[WANPort]; !ok {
		return fmt.Errorf("one interface must have device %q, Unity's upstream port", WANPort)
	}
	return nil
}

// ValidateService checks what a unity service needs of the deployment:
//   - every network it attaches to is container-managed (ipamDriver: none):
//     Unity leases its wan address and serves its lan itself, and Podman
//     addresses would compete with its own;
//   - its bridges name Unity's networks (home, the router's), with nothing
//     else set: Unity makes and addresses them (config.lan for home);
//   - its radios are access points with one SSID each, in VAP slot 0 on a
//     bridge it declares: Unity serves a radio's first SSID on the radio's own
//     interface, whose MAC is the BSSID vCPE plans for slot 0, and gives any
//     further SSID a BSSID of its own, which no client could expect;
//   - their wireless networks are WPA2 or WPA3 Personal (Unity serves no open
//     network), and every name is a Unity instance name.
//   - config.web publishes a fixed host port, so the service has one replica.
func ValidateService(svc manifest.Service, spec manifest.Spec) error {
	if cfg, err := decodeConfig(svc.Config); err == nil && cfg.Web != nil && svc.Replicas > 1 {
		return fmt.Errorf("config.web publishes host port %d, which only one replica can have; set replicas: 1", cfg.Web.Port)
	}
	byRole := make(map[string]manifest.Network, len(spec.Networks))
	for _, network := range spec.Networks {
		byRole[network.Role] = network
	}
	for _, iface := range svc.Interfaces {
		network, ok := byRole[iface.Role]
		if ok && network.IPAMDriver != "none" {
			return fmt.Errorf("interface %q: network %q must set ipamDriver: none; Unity addresses its own interfaces", iface.Role, iface.Role)
		}
	}
	bridges := map[string]bool{}
	for _, bridge := range svc.Bridges {
		if !unityNetworks[bridge.Name] {
			return fmt.Errorf("bridge %q: a unity bridge names a Unity network (%s)", bridge.Name, strings.Join(sortedKeys(unityNetworks), ", "))
		}
		if bridge.IPv4 != "" || bridge.IPv6 != "" || bridge.DHCPStart != "" || bridge.DHCPEnd != "" {
			return fmt.Errorf("bridge %q: Unity addresses its networks itself; set the home network with config.lan", bridge.Name)
		}
		bridges[bridge.Name] = true
	}
	profiles := make(map[string]manifest.WirelessNetwork, len(spec.WirelessNetworks))
	for _, profile := range spec.WirelessNetworks {
		profiles[profile.Name] = profile
	}
	for _, radio := range svc.Radios {
		if radio.Mode != manifest.RadioModeAP {
			return fmt.Errorf("radio %q: only access-point radios are supported (mode ap)", radio.Name)
		}
		if !instanceName.MatchString(radio.Name) {
			return fmt.Errorf("radio %q: the name must match %s, Unity's names", radio.Name, instanceName)
		}
		for _, vap := range radio.VAPs {
			if vap.Slot != 0 {
				return fmt.Errorf("radio %q: only VAP slot 0 is supported; Unity gives a radio's further SSIDs BSSIDs of its own", radio.Name)
			}
			if !bridges[vap.Bridge] {
				return fmt.Errorf("radio %q: VAP bridge %q must be one of the service's bridges, named for a Unity network", radio.Name, vap.Bridge)
			}
			if !instanceName.MatchString(vap.Network) {
				return fmt.Errorf("radio %q: wireless network %q must match %s, Unity's names", radio.Name, vap.Network, instanceName)
			}
			if profile, ok := profiles[vap.Network]; ok && securityMode(profile.Security) == "" {
				return fmt.Errorf("radio %q: wireless network %q is %s; Unity serves only wpa2-personal and wpa3-personal", radio.Name, vap.Network, profile.Security)
			}
		}
	}
	return nil
}

// unityNetworks are the networks of the products vCPE runs: the router's.
var unityNetworks = map[string]bool{"home": true}

var instanceName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// securityMode is Unity's security mode for a vCPE wireless network's
// security, or "" when Unity has none.
func securityMode(security string) string {
	switch security {
	case manifest.WirelessWPA2Personal:
		return "wpa2"
	case manifest.WirelessWPA3Personal:
		// The router product's own mode, as on the board: WPA3 with WPA2
		// beside it (WPA3 alone on 6 GHz, which Unity applies itself).
		return "wpa3-transition"
	}
	return ""
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func isPort(name string) bool {
	if name == WANPort {
		return true
	}
	for _, port := range LANPorts {
		if name == port {
			return true
		}
	}
	return false
}

func decodeConfig(node yaml.Node) (Config, error) {
	var cfg Config
	if node.Kind != 0 {
		if err := typeregistry.StrictDecode(node, &cfg); err != nil {
			return Config{}, err
		}
	}
	if cfg.Product == "" {
		cfg.Product = ProductRouter
	}
	if cfg.Product != ProductRouter {
		return Config{}, fmt.Errorf("product %q is not supported; only %q is", cfg.Product, ProductRouter)
	}
	if cfg.LAN != nil {
		if err := cfg.LAN.validate(); err != nil {
			return Config{}, fmt.Errorf("lan: %w", err)
		}
	}
	if web := cfg.Web; web != nil {
		if web.Port < 1 || web.Port > 65535 {
			return Config{}, fmt.Errorf("web: port %d must be 1-65535", web.Port)
		}
		if web.Port == healthdPort {
			return Config{}, fmt.Errorf("web: port %d is vcpe-healthd's, which unity-web shares a netns with; pick another", web.Port)
		}
	}
	for key := range cfg.Env {
		if reservedEnv[key] || strings.HasPrefix(key, "UNITY_LAN_") {
			return Config{}, fmt.Errorf("env: %s is set by the unity type (product, lan, web) and its runtime-init; set it there, not in env", key)
		}
	}
	return cfg, nil
}

// reservedEnv are the container variables the unity type and runtime-init-unity
// set: a later one in config.env would override them unchecked (the env file's
// last value wins). UNITY_LOG and others of unity-container-start's stay free.
var reservedEnv = map[string]bool{
	"UNITY_PRODUCT":  true, // config.product, validated
	"UNITY_ARGS":     true, // runtime-init-unity's layers and secrets
	"UNITY_WIFI":     true, // the product's Wi-Fi layer, beside vCPE's radios
	"UNITY_SECRETS":  true, // runtime-init-unity's secrets directory
	"UNITY_WEB_PORT": true, // config.web, validated
}

func (lan LANConfig) validate() error {
	address := defaultLANAddress
	if lan.IPv4 != "" {
		parsed, err := netip.ParsePrefix(lan.IPv4)
		if err != nil || !parsed.Addr().Is4() {
			return fmt.Errorf("ipv4 %q must be an IPv4 address with its prefix, e.g. 192.168.1.1/24", lan.IPv4)
		}
		if parsed.Bits() < 8 || parsed.Bits() > 30 {
			return fmt.Errorf("ipv4 %q: the prefix must be /8 to /30", lan.IPv4)
		}
		if parsed.Addr() == parsed.Masked().Addr() || parsed.Addr() == broadcast(parsed) {
			return fmt.Errorf("ipv4 %q is the network's own or broadcast address", lan.IPv4)
		}
		if lan.DHCPStart == "" || lan.DHCPEnd == "" {
			return fmt.Errorf("ipv4 %q needs dhcpStart and dhcpEnd in that network", lan.IPv4)
		}
		address = parsed
	}
	if (lan.DHCPStart == "") != (lan.DHCPEnd == "") {
		return fmt.Errorf("dhcpStart and dhcpEnd go together")
	}
	if lan.DHCPStart != "" {
		start, err := netip.ParseAddr(lan.DHCPStart)
		if err != nil || !start.Is4() {
			return fmt.Errorf("dhcpStart %q is not an IPv4 address", lan.DHCPStart)
		}
		end, err := netip.ParseAddr(lan.DHCPEnd)
		if err != nil || !end.Is4() {
			return fmt.Errorf("dhcpEnd %q is not an IPv4 address", lan.DHCPEnd)
		}
		network := address.Masked()
		for _, addr := range []netip.Addr{start, end} {
			if !network.Contains(addr) || addr == network.Addr() || addr == broadcast(address) {
				return fmt.Errorf("the DHCP pool %s-%s must be inside %s", start, end, network)
			}
		}
		if end.Less(start) {
			return fmt.Errorf("dhcpEnd %s is before dhcpStart %s", end, start)
		}
		if !address.Addr().Less(start) && !end.Less(address.Addr()) {
			return fmt.Errorf("the DHCP pool %s-%s includes the router's own address %s", start, end, address.Addr())
		}
	}
	if lan.LeaseTime != "" && !leasePattern.MatchString(lan.LeaseTime) {
		return fmt.Errorf("leaseTime %q must be a whole number of s, m, h or d, e.g. 12h", lan.LeaseTime)
	}
	return nil
}

func broadcast(prefix netip.Prefix) netip.Addr {
	b := prefix.Masked().Addr().As4()
	host := uint32(1)<<(32-prefix.Bits()) - 1
	value := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	value |= host
	return netip.AddrFrom4([4]byte{byte(value >> 24), byte(value >> 16), byte(value >> 8), byte(value)})
}

func renderInstance(_ context.Context, input render.Input, cfg Config) (render.Result, error) {
	instance := input.Service.Instances[0]
	env := render.IfaceEnv(input.Deployment, input.Service, instance)
	env = append(env, "UNITY_PRODUCT="+cfg.Product)
	if lan := cfg.LAN; lan != nil {
		if lan.IPv4 != "" {
			env = append(env, "UNITY_LAN_IPV4="+lan.IPv4)
		}
		if lan.DHCPStart != "" {
			env = append(env, "UNITY_LAN_DHCP_POOL="+lan.DHCPStart+"-"+lan.DHCPEnd)
		}
		if lan.LeaseTime != "" {
			env = append(env, "UNITY_LAN_LEASE="+lan.LeaseTime)
		}
	}
	if cfg.Web != nil {
		// runtime-init-unity runs unity-web in the health netns on this port.
		if input.HealthPorts[instance.Index] == 0 {
			return render.Result{}, fmt.Errorf("config.web: service %q has no health network, which unity-web is published through", input.Service.Name)
		}
		env = append(env, fmt.Sprintf("UNITY_WEB_PORT=%d", cfg.Web.Port))
	}
	if len(instance.Radios) > 0 {
		// runtime-init-unity waits for the late-attached radios before it
		// writes Unity's layers.
		env = append(env, "VCPE_STARTUP_CONTRACT="+startupContractPath)
	}
	env = append(env, render.SortedEnv(cfg.Env)...)
	return render.Result{
		Artifacts: []render.Artifact{
			{Key: "compose.env", Content: strings.Join(env, "\n") + "\n"},
			{Key: "compose.yaml", Content: renderCompose(input, instance, cfg)},
		},
	}, nil
}

// renderCompose generates the container's compose.yaml: each interface pinned
// by MAC only (Unity addresses them), privileged (links, nftables, writable
// network sysctls), and /run memory-backed (unityd's runtime directory).
func renderCompose(input render.Input, inst plan.Instance, cfg Config) string {
	svc, topNets := servicetemplate.BuildComposeService(input, inst, servicetemplate.MACOnlyAttachment)
	svc["privileged"] = true
	svc["cap_add"] = []string{"NET_ADMIN", "NET_RAW"}
	svc["tmpfs"] = []string{"/run"}
	svc["hostname"] = BoardHostname
	// systemd is PID 1, as on the board: with a terminal it has a console
	// (/dev/console), its boot and unityd's output (unityd.service's console
	// output) reach the container's log, as the board's serial console does.
	svc["tty"] = true
	volumes := append([]string(nil), input.Service.Volumes...)
	if len(inst.Radios) > 0 {
		// The startup contract names the radios to wait for, and the wireless
		// networks' passphrases are files (RADIO_*_PASSPHRASE_FILE), which
		// runtime-init-unity turns into Unity's secrets.
		volumes = append(volumes, "../startup-contracts/"+input.Service.Name+".json:"+startupContractPath+":ro")
		volumes = append(volumes, render.SecretFileMounts(input.WirelessCredentialFiles)...)
	}
	if len(volumes) > 0 {
		svc["volumes"] = volumes
	}
	ports := append([]string(nil), input.Service.Ports...)
	if cfg.Web != nil {
		// unity-web in the health netns, which the published port reaches
		// (the health network is the container's only Podman-addressed one).
		ports = append(ports, fmt.Sprintf("127.0.0.1:%d:%d", cfg.Web.Port, cfg.Web.Port))
	}
	if len(ports) > 0 {
		svc["ports"] = ports
	}
	svcNets, _ := svc["networks"].(map[string]any)
	servicetemplate.AttachHealthPublication(input, inst, input.HealthPorts[inst.Index], healthdPort, topNets, svcNets, svc)
	doc := map[string]any{
		"services": map[string]any{inst.ComposeServiceName(input.Service.Name): svc},
		"networks": topNets,
	}
	out, _ := yaml.Marshal(doc)
	return string(out)
}

// Register wires this service type into the global registry. It is idempotent.
func Register() { once.Do(func() { typeregistry.Register(serviceType{}) }) }

var once sync.Once
