// Package unity implements the unity service type: Unity's home-router daemon,
// unityd, from meta-unity's unity-container-image, running as a gateway.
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
// ports of meta-unity's container board layer.
const WANPort = "wan"

var LANPorts = []string{"lan1", "lan2", "lan3"}

// Unity's own defaults for the router product's home network, which a lan
// override is checked against when it changes only part of them.
var defaultLANAddress = netip.MustParsePrefix("192.168.1.1/24")

var leasePattern = regexp.MustCompile(`^[1-9][0-9]*[smhd]$`)

// Config is the typed configuration for a unity service.
type Config struct {
	// Product is the Unity product the container runs. Only "router" (the
	// default) is supported for now.
	Product string `yaml:"product,omitempty"`
	// LAN overrides the router product's home network.
	LAN *LANConfig `yaml:"lan,omitempty"`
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

// DefaultImage is empty: the image is built locally from meta-unity's
// unity-container-image and is not published.
func (serviceType) DefaultImage() string { return "" }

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

// ValidateNetworks requires every network a unity service attaches to to be
// container-managed (ipamDriver: none): Unity leases its wan address and
// serves its lan itself, and Podman addresses would compete with its own.
func ValidateNetworks(svc manifest.Service, networks []manifest.Network) error {
	byRole := make(map[string]manifest.Network, len(networks))
	for _, network := range networks {
		byRole[network.Role] = network
	}
	for _, iface := range svc.Interfaces {
		network, ok := byRole[iface.Role]
		if ok && network.IPAMDriver != "none" {
			return fmt.Errorf("interface %q: network %q must set ipamDriver: none; Unity addresses its own interfaces", iface.Role, iface.Role)
		}
	}
	return nil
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
	return cfg, nil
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
	env = append(env, render.SortedEnv(cfg.Env)...)
	return render.Result{
		Artifacts: []render.Artifact{
			{Key: "compose.env", Content: strings.Join(env, "\n") + "\n"},
			{Key: "compose.yaml", Content: renderCompose(input, instance)},
		},
	}, nil
}

// renderCompose generates the container's compose.yaml: each interface pinned
// by MAC only (Unity addresses them), privileged (links, nftables, writable
// network sysctls), and /run memory-backed (unityd's runtime directory).
func renderCompose(input render.Input, inst plan.Instance) string {
	svc, topNets := servicetemplate.BuildComposeService(input, inst, servicetemplate.MACOnlyAttachment)
	svc["privileged"] = true
	svc["cap_add"] = []string{"NET_ADMIN", "NET_RAW"}
	svc["tmpfs"] = []string{"/run"}
	if volumes := append([]string(nil), input.Service.Volumes...); len(volumes) > 0 {
		svc["volumes"] = volumes
	}
	if ports := append([]string(nil), input.Service.Ports...); len(ports) > 0 {
		svc["ports"] = ports
	}
	svcNets, _ := svc["networks"].(map[string]any)
	servicetemplate.AttachHealthPublication(input, inst, input.HealthPorts[inst.Index], 9878, topNets, svcNets, svc)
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
