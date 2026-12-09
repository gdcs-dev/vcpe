package manifest

import (
	"bytes"
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// APIVersion and Kind identify the only manifest schema this control plane
// understands. Manifests declaring any other apiVersion/kind are rejected.
const (
	APIVersion = "vcpe.dev/v1"
	Kind       = "Deployment"
)

// AddressingDHCP, AddressingStatic and AddressingNone are the only valid
// values for Interface.Addressing. AddressingDHCP is also the default applied
// when the field is left empty. AddressingNone leaves the interface up with no
// address and no DHCP client, for the container's own use (a switch port);
// only generic containers accept it, since only their entrypoint honours it.
const (
	AddressingDHCP       = "dhcp"
	AddressingStatic     = "static"
	AddressingNone       = "none"
	WirelessOpen         = "open"
	WirelessWPA2Personal = "wpa2-personal"
	WirelessWPA3Personal = "wpa3-personal"
	RadioModeAP          = "ap"
	RadioModeStation     = "station"
	RadioModeMesh        = "mesh"
)

// Document is the top-level desired-state manifest. The deployment identity is
// metadata.name; there is no first-class customer concept. A "customer" is at
// most an opaque label under metadata.labels.
type Document struct {
	APIVersion string   `json:"apiVersion" yaml:"apiVersion"`
	Kind       string   `json:"kind" yaml:"kind"`
	Metadata   Metadata `json:"metadata" yaml:"metadata"`
	Spec       Spec     `json:"spec" yaml:"spec"`
}

type Metadata struct {
	Name        string            `json:"name" yaml:"name"`
	Labels      map[string]string `json:"labels,omitempty" yaml:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty" yaml:"annotations,omitempty"`
}

type Spec struct {
	Networks              []Network          `json:"networks" yaml:"networks"`
	WirelessMedia         []WirelessMedium   `json:"wirelessMedia,omitempty" yaml:"wirelessMedia,omitempty"`
	WirelessNetworks      []WirelessNetwork  `json:"wirelessNetworks,omitempty" yaml:"wirelessNetworks,omitempty"`
	WirelessScenarios     []WirelessScenario `json:"wirelessScenarios,omitempty" yaml:"wirelessScenarios,omitempty"`
	Services              []Service          `json:"services" yaml:"services"`
	Secrets               []SecretRef        `json:"secrets,omitempty" yaml:"secrets,omitempty"`
	MaxReplicasPerService int                `json:"maxReplicasPerService,omitempty" yaml:"maxReplicasPerService,omitempty"`
	MaxActiveDeployments  int                `json:"maxActiveDeployments,omitempty" yaml:"maxActiveDeployments,omitempty"`
}

type WirelessMedium struct {
	Name     string `json:"name" yaml:"name"`
	Band     string `json:"band" yaml:"band"`
	Channel  int    `json:"channel" yaml:"channel"`
	WidthMHz int    `json:"widthMHz" yaml:"widthMHz"`
}

// WirelessNetwork declares reusable WLAN profile policy. It is not
// a Podman network and does not participate in control-plane IPAM.
type WirelessNetwork struct {
	Name                string `json:"name" yaml:"name"`
	SSID                string `json:"ssid" yaml:"ssid"`
	Security            string `json:"security" yaml:"security"`
	PassphraseSecretRef string `json:"passphraseSecretRef,omitempty" yaml:"passphraseSecretRef,omitempty"`
}

// Network declares a host-attached L2/L3 segment by role. Bridge defaults to
// "<metadata.name>-<role>" (subject to interface-name length limits). Address
// families are optional and dual-stack: a network may carry ipv4, ipv6, both,
// or neither (pure L2).
type Network struct {
	Role     string         `json:"role" yaml:"role"`
	Bridge   string         `json:"bridge,omitempty" yaml:"bridge,omitempty"`
	NAT      bool           `json:"nat,omitempty" yaml:"nat,omitempty"`
	Firewall bool           `json:"firewall,omitempty" yaml:"firewall,omitempty"`
	IPv4     *AddressFamily `json:"ipv4,omitempty" yaml:"ipv4,omitempty"`
	IPv6     *AddressFamily `json:"ipv6,omitempty" yaml:"ipv6,omitempty"`
	// Driver selects the Podman network driver. Empty means the Podman default
	// (bridge). Supported values include "macvlan" and "ipvlan".
	Driver string `json:"driver,omitempty" yaml:"driver,omitempty"`
	// DriverOptions are driver-specific options passed as -o key=val to
	// podman network create. macvlan and ipvlan require "parent".
	DriverOptions map[string]string `json:"driverOptions,omitempty" yaml:"driverOptions,omitempty"`
	// IPAMDriver selects an alternative IPAM driver. Passed through to
	// podman network create --ipam-driver. Not integrated with vcpe's pool IPAM.
	IPAMDriver string `json:"ipamDriver,omitempty" yaml:"ipamDriver,omitempty"`
}

type AddressFamily struct {
	CIDR    string `json:"cidr" yaml:"cidr"`
	Gateway string `json:"gateway,omitempty" yaml:"gateway,omitempty"`
	Pool    *Pool  `json:"pool,omitempty" yaml:"pool,omitempty"`
}

type Pool struct {
	Start string `json:"start" yaml:"start"`
	End   string `json:"end" yaml:"end"`
}

// Service is a workload to reconcile. Type selects the registered ServiceType
// that validates Config and provides the renderer. Config is an opaque YAML
// subtree decoded strictly by the per-type validator.
type Service struct {
	Name       string       `json:"name" yaml:"name"`
	Type       string       `json:"type" yaml:"type"`
	Replicas   int          `json:"replicas" yaml:"replicas"`
	Image      Image        `json:"image" yaml:"image"`
	DependsOn  []string     `json:"dependsOn,omitempty" yaml:"dependsOn,omitempty"`
	Interfaces []Interface  `json:"interfaces,omitempty" yaml:"interfaces,omitempty"`
	Radios     []Radio      `json:"radios,omitempty" yaml:"radios,omitempty"`
	Bridges    []BridgeSpec `json:"bridges,omitempty" yaml:"bridges,omitempty"`
	Ports      []string     `json:"ports,omitempty" yaml:"ports,omitempty"`
	Volumes    []string     `json:"volumes,omitempty" yaml:"volumes,omitempty"`
	Config     yaml.Node    `json:"-" yaml:"config,omitempty"`
}

// Radio declares a late-attached wireless device for each service replica.
// Machine-level identities and namespace placement remain planner-owned.
type Radio struct {
	Name         string   `json:"name" yaml:"name"`
	Medium       string   `json:"medium" yaml:"medium"`
	Network      string   `json:"network,omitempty" yaml:"network,omitempty"`
	Device       string   `json:"device" yaml:"device"`
	Mode         string   `json:"mode" yaml:"mode"`
	VAPs         []VAP    `json:"vaps,omitempty" yaml:"vaps,omitempty"`
	Mesh         *Mesh    `json:"mesh,omitempty" yaml:"mesh,omitempty"`
	Roaming      *Roaming `json:"roaming,omitempty" yaml:"roaming,omitempty"`
	Addressing   string   `json:"addressing,omitempty" yaml:"addressing,omitempty"`
	DefaultRoute bool     `json:"defaultRoute,omitempty" yaml:"defaultRoute,omitempty"`
}

type Mesh struct {
	ID           string `json:"id" yaml:"id"`
	Bridge       string `json:"bridge" yaml:"bridge"`
	SAESecretRef string `json:"saeSecretRef" yaml:"saeSecretRef"`
}

type Roaming struct {
	Media []string `json:"media" yaml:"media"`
}

type RadioReference struct {
	Service string `json:"service" yaml:"service"`
	Replica int    `json:"replica" yaml:"replica"`
	Radio   string `json:"radio" yaml:"radio"`
}

type VAPReference struct {
	Service string `json:"service" yaml:"service"`
	Replica int    `json:"replica" yaml:"replica"`
	Radio   string `json:"radio" yaml:"radio"`
	Slot    *int   `json:"slot" yaml:"slot"`
}

type RFStep struct {
	AtMs  *int         `json:"atMs" yaml:"atMs"`
	AP    VAPReference `json:"ap" yaml:"ap"`
	SNRDb *int         `json:"snrDb" yaml:"snrDb"`
}

type RoamAssertions struct {
	InitialAP VAPReference `json:"initialAp" yaml:"initialAp"`
	FinalAP   VAPReference `json:"finalAp" yaml:"finalAp"`
	SameIPv4  bool         `json:"sameIPv4" yaml:"sameIPv4"`
	MaxRoamMs int          `json:"maxRoamMs" yaml:"maxRoamMs"`
	MaxGapMs  int          `json:"maxGapMs" yaml:"maxGapMs"`
}

type WirelessScenario struct {
	Name       string         `json:"name" yaml:"name"`
	Station    RadioReference `json:"station" yaml:"station"`
	APs        []VAPReference `json:"aps" yaml:"aps"`
	Steps      []RFStep       `json:"steps" yaml:"steps"`
	Assertions RoamAssertions `json:"assertions" yaml:"assertions"`
}

type VAP struct {
	Slot    int    `json:"slot" yaml:"slot"`
	Network string `json:"network" yaml:"network"`
	Bridge  string `json:"bridge" yaml:"bridge"`
}

type Image struct {
	Repository    string   `json:"repository" yaml:"repository"`
	Tag           string   `json:"tag,omitempty" yaml:"tag,omitempty"`
	BuildContext  string   `json:"buildContext,omitempty" yaml:"buildContext,omitempty"`
	Containerfile string   `json:"containerfile,omitempty" yaml:"containerfile,omitempty"`
	PullPolicy    string   `json:"pullPolicy,omitempty" yaml:"pullPolicy,omitempty"`
	Platforms     []string `json:"platforms,omitempty" yaml:"platforms,omitempty"`
}

// Interface attaches a service to a network role. Device/MAC/addresses are
// optional: when omitted and replicas==1 the control plane derives stable,
// deterministic values; IPAM remains the sole authority for IP assignment.
type Interface struct {
	Role         string `json:"role" yaml:"role"`
	Device       string `json:"device,omitempty" yaml:"device,omitempty"`
	Bridge       string `json:"bridge,omitempty" yaml:"bridge,omitempty"`
	MAC          string `json:"mac,omitempty" yaml:"mac,omitempty"`
	IPv4         string `json:"ipv4,omitempty" yaml:"ipv4,omitempty"`
	IPv6         string `json:"ipv6,omitempty" yaml:"ipv6,omitempty"`
	DefaultRoute bool   `json:"defaultRoute,omitempty" yaml:"defaultRoute,omitempty"`
	// Addressing selects how this interface obtains its address at runtime:
	// "dhcp" (the default, applied when empty) runs a real DHCP client
	// against the interface's device; "static" applies the manifest's ipv4/
	// ipv6 directly. static requires ipv4 and/or ipv6 to be set; dhcp forbids
	// them. Ignored entirely on interfaces that also set Bridge.
	Addressing string `json:"addressing,omitempty" yaml:"addressing,omitempty"`
}

// BridgeSpec declares a container-internal bridge to create for a service.
// The bridge name, IPv4, and IPv6 are manifest-driven and emitted as
// BRIDGE_<NAME>_{NAME,IPV4,IPV6,DHCP_START,DHCP_END} env vars consumed by the
// container entrypoint. Interfaces referencing this bridge via their bridge
// field will be enslaved to it by the entrypoint's generic bridge-creation loop.
// DHCPStart and DHCPEnd, when both set, cause the entrypoint to start a dnsmasq
// DHCP server on this bridge.
type BridgeSpec struct {
	Name      string `json:"name" yaml:"name"`
	IPv4      string `json:"ipv4,omitempty" yaml:"ipv4,omitempty"`
	IPv6      string `json:"ipv6,omitempty" yaml:"ipv6,omitempty"`
	DHCPStart string `json:"dhcpStart,omitempty" yaml:"dhcpStart,omitempty"`
	DHCPEnd   string `json:"dhcpEnd,omitempty" yaml:"dhcpEnd,omitempty"`
}

type SecretRef struct {
	Name     string `json:"name" yaml:"name"`
	Provider string `json:"provider" yaml:"provider"`
	Key      string `json:"key,omitempty" yaml:"key,omitempty"`
	Value    string `json:"value,omitempty" yaml:"value,omitempty"`
}

// Load reads and strictly decodes a manifest. YAML is a superset of JSON, so a
// single YAML decoder handles both .yaml and .json inputs. KnownFields(true)
// rejects unknown top-level keys; per-service Config is captured as an opaque
// node and validated later by the owning ServiceType.
func Load(path string) (Document, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Document{}, fmt.Errorf("read manifest: %w", err)
	}
	return Parse(b)
}

// Parse strictly decodes one manifest from YAML or JSON bytes.
func Parse(data []byte) (Document, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	var doc Document
	if err := dec.Decode(&doc); err != nil {
		return Document{}, fmt.Errorf("parse manifest: %w", err)
	}
	return doc, nil
}
