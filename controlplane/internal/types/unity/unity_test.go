package unity_test

import (
	"context"
	"strings"
	"testing"

	"github.com/gdcs-dev/vcpe/controlplane/internal/manifest"
	"github.com/gdcs-dev/vcpe/controlplane/internal/plan"
	"github.com/gdcs-dev/vcpe/controlplane/internal/render"
	"github.com/gdcs-dev/vcpe/controlplane/internal/typeregistry"
	"github.com/gdcs-dev/vcpe/controlplane/internal/types/unity"
	"gopkg.in/yaml.v3"
)

func lookup(t *testing.T) typeregistry.ServiceType {
	t.Helper()
	unity.Register()
	registered, ok := typeregistry.Lookup(unity.TypeName)
	if !ok {
		t.Fatal("unity is not registered")
	}
	return registered
}

func node(t *testing.T, text string) yaml.Node {
	t.Helper()
	var config yaml.Node
	if err := yaml.Unmarshal([]byte(text), &config); err != nil {
		t.Fatalf("unmarshal %q: %v", text, err)
	}
	return config
}

func TestValidateConfig(t *testing.T) {
	registered := lookup(t)
	if err := registered.ValidateConfig(yaml.Node{}); err != nil {
		t.Errorf("no config: %v", err)
	}
	for _, valid := range []string{
		"product: router",
		"lan: {ipv4: 192.168.10.1/24, dhcpStart: 192.168.10.100, dhcpEnd: 192.168.10.199, leaseTime: 1h}",
		"lan: {dhcpStart: 192.168.1.50, dhcpEnd: 192.168.1.60}",
		"env: {UNITY_LOG: debug}",
		"web: {port: 9090}",
	} {
		if err := registered.ValidateConfig(node(t, valid)); err != nil {
			t.Errorf("%s: %v", valid, err)
		}
	}
	for text, want := range map[string]string{
		"product: ap":              `product "ap" is not supported`,
		"lan: {ipv4: 10.0.0.1/24}": "needs dhcpStart and dhcpEnd",
		"lan: {ipv4: 10.0.0.0/24, dhcpStart: 10.0.0.10, dhcpEnd: 10.0.0.20}":   "network's own or broadcast",
		"lan: {ipv4: 10.0.0.1/24, dhcpStart: 10.0.1.10, dhcpEnd: 10.0.1.20}":   "must be inside 10.0.0.0/24",
		"lan: {ipv4: 10.0.0.1/24, dhcpStart: 10.0.0.20, dhcpEnd: 10.0.0.10}":   "is before dhcpStart",
		"lan: {ipv4: 10.0.0.50/24, dhcpStart: 10.0.0.10, dhcpEnd: 10.0.0.90}":  "includes the router's own address",
		"lan: {ipv4: 10.0.0.1/24, dhcpStart: 10.0.0.10, dhcpEnd: 10.0.0.255}":  "must be inside",
		"lan: {dhcpStart: 192.168.1.50}":                                       "go together",
		"lan: {ipv4: fd00::1/64, dhcpStart: 10.0.0.1, dhcpEnd: 10.0.0.2}":      "must be an IPv4 address",
		"lan: {dhcpStart: 192.168.1.50, dhcpEnd: 192.168.1.60, leaseTime: 90}": "leaseTime",
		"lan: {gateway: 10.0.0.1}":                                             "gateway",
		"env: {UNITY_PRODUCT: ap}":                                             "UNITY_PRODUCT is set by the unity type",
		"env: {UNITY_LAN_IPV4: 10.0.0.1/24}":                                   "UNITY_LAN_IPV4 is set by the unity type",
		"env: {UNITY_ARGS: --log debug}":                                       "UNITY_ARGS is set by the unity type",
		"env: {UNITY_WEB_PORT: \"9090\"}":                                      "UNITY_WEB_PORT is set by the unity type",
		"web: {}":                                                              "port 0 must be 1-65535",
		"web: {port: 70000}":                                                   "port 70000 must be 1-65535",
		"web: {port: 9878}":                                                    "vcpe-healthd's",
		"web: {port: 9090, address: any}":                                      "address",
	} {
		err := registered.ValidateConfig(node(t, text))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want it to contain %q", text, err, want)
		}
	}
}

func TestValidateInterfaces(t *testing.T) {
	registered := lookup(t)
	valid := []manifest.Interface{
		{Role: "wan", Device: "wan", DefaultRoute: true},
		{Role: "lan-p1", Device: "lan1"},
		{Role: "lan-p3", Device: "lan3"},
	}
	if err := registered.ValidateInterfaces(valid); err != nil {
		t.Errorf("valid interfaces: %v", err)
	}
	for name, testCase := range map[string]struct {
		interfaces []manifest.Interface
		want       string
	}{
		"no wan":      {[]manifest.Interface{{Role: "lan-p1", Device: "lan1"}}, `device "wan"`},
		"not a port":  {[]manifest.Interface{{Role: "wan", Device: "eth0"}}, "must name a Unity port"},
		"no device":   {[]manifest.Interface{{Role: "wan"}}, "must name a Unity port"},
		"port twice":  {[]manifest.Interface{{Role: "wan", Device: "wan"}, {Role: "wan2", Device: "wan"}}, "both name Unity port"},
		"static wan":  {[]manifest.Interface{{Role: "wan", Device: "wan", Addressing: "static", IPv4: "10.0.0.2"}}, "configures its own addresses"},
		"bridged lan": {[]manifest.Interface{{Role: "wan", Device: "wan"}, {Role: "lan-p1", Device: "lan1", Bridge: "brlan0"}}, "bridge is not supported"},
		"lan route":   {[]manifest.Interface{{Role: "wan", Device: "wan"}, {Role: "lan-p1", Device: "lan1", DefaultRoute: true}}, "only for the wan port"},
	} {
		err := registered.ValidateInterfaces(testCase.interfaces)
		if err == nil || !strings.Contains(err.Error(), testCase.want) {
			t.Errorf("%s: error = %v, want it to contain %q", name, err, testCase.want)
		}
	}
}

func wifiService() (manifest.Service, manifest.Spec) {
	svc := manifest.Service{
		Name:       "unity",
		Interfaces: []manifest.Interface{{Role: "wan", Device: "wan"}, {Role: "lan-p1", Device: "lan1"}},
		Bridges:    []manifest.BridgeSpec{{Name: "home"}},
		Radios: []manifest.Radio{
			{Name: "ap24", Medium: "rf24", Device: "wlan0", Mode: manifest.RadioModeAP, VAPs: []manifest.VAP{{Slot: 0, Network: "home", Bridge: "home"}}},
			{Name: "ap5", Medium: "rf5", Device: "wlan1", Mode: manifest.RadioModeAP, VAPs: []manifest.VAP{{Slot: 0, Network: "home", Bridge: "home"}}},
		},
	}
	spec := manifest.Spec{
		Networks:         []manifest.Network{{Role: "wan", IPAMDriver: "none"}, {Role: "lan-p1", IPAMDriver: "none"}, {Role: "mgmt"}},
		WirelessNetworks: []manifest.WirelessNetwork{{Name: "home", SSID: "vcpe-unity", Security: manifest.WirelessWPA3Personal}},
	}
	return svc, spec
}

func TestValidateService(t *testing.T) {
	svc, spec := wifiService()
	if err := unity.ValidateService(svc, spec); err != nil {
		t.Errorf("valid service: %v", err)
	}
	for name, testCase := range map[string]struct {
		change func(*manifest.Service, *manifest.Spec)
		want   string
	}{
		"managed lan":      {func(_ *manifest.Service, s *manifest.Spec) { s.Networks[1].IPAMDriver = "" }, "ipamDriver: none"},
		"unknown bridge":   {func(v *manifest.Service, _ *manifest.Spec) { v.Bridges[0].Name = "brlan0" }, "names a Unity network"},
		"addressed bridge": {func(v *manifest.Service, _ *manifest.Spec) { v.Bridges[0].IPv4 = "10.0.0.1/24" }, "config.lan"},
		"station radio":    {func(v *manifest.Service, _ *manifest.Spec) { v.Radios[0].Mode = manifest.RadioModeStation }, "access-point radios"},
		"second slot": {func(v *manifest.Service, _ *manifest.Spec) {
			v.Radios[0].VAPs = append(v.Radios[0].VAPs, manifest.VAP{Slot: 1, Network: "home", Bridge: "home"})
		}, "only VAP slot 0"},
		"undeclared bridge": {func(v *manifest.Service, _ *manifest.Spec) { v.Radios[1].VAPs[0].Bridge = "guest" }, "one of the service's bridges"},
		"open network":      {func(_ *manifest.Service, s *manifest.Spec) { s.WirelessNetworks[0].Security = manifest.WirelessOpen }, "wpa2-personal and wpa3-personal"},
		"bad radio name":    {func(v *manifest.Service, _ *manifest.Spec) { v.Radios[0].Name = "AP_24" }, "Unity's names"},
		"web on two replicas": {func(v *manifest.Service, _ *manifest.Spec) {
			v.Config = node(t, "web: {port: 9090}")
			v.Replicas = 2
		}, "set replicas: 1"},
	} {
		svc, spec := wifiService()
		testCase.change(&svc, &spec)
		err := unity.ValidateService(svc, spec)
		if err == nil || !strings.Contains(err.Error(), testCase.want) {
			t.Errorf("%s: error = %v, want %q", name, err, testCase.want)
		}
	}
}

func TestRender(t *testing.T) {
	registered := lookup(t)
	service := plan.Service{
		Name:     "unity",
		Type:     unity.TypeName,
		Replicas: 1,
		Image:    manifest.Image{Repository: "ghcr.io/gdcs-dev/unity", Tag: "dev"},
		Config:   node(t, "lan: {ipv4: 192.168.10.1/24, dhcpStart: 192.168.10.100, dhcpEnd: 192.168.10.199, leaseTime: 1h}\nenv: {UNITY_LOG: debug}\n"),
		Instances: []plan.Instance{{Index: 0, Interfaces: []plan.Interface{
			{Role: "wan", Network: "edge-wan", Device: "wan", MAC: "02:00:00:00:00:01", Addressing: "dhcp", DefaultRoute: true},
			{Role: "lan-p1", Network: "edge-lan-p1", Device: "lan1", MAC: "02:00:00:00:00:02", Addressing: "dhcp"},
		}}},
	}
	result, err := registered.Renderer().Render(context.Background(), render.Input{
		Deployment: plan.Deployment{Name: "edge", Networks: []plan.Network{
			{Role: "wan", Bridge: "edge-wan", IPAMDriver: "none"},
			{Role: "lan-p1", Bridge: "edge-lan-p1", IPAMDriver: "none"},
		}},
		Service:     service,
		HealthPorts: map[int]int{0: 47000},
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if result.Renderer != "unity-renderer" {
		t.Errorf("renderer = %q", result.Renderer)
	}
	artifacts := map[string]string{}
	for _, artifact := range result.Artifacts {
		artifacts[artifact.Key] = artifact.Content
	}
	env := artifacts["compose.env"]
	for _, want := range []string{
		"IFACE_WAN_DEVICE=wan", "IFACE_WAN_MAC=02:00:00:00:00:01", "IFACE_LAN_P1_DEVICE=lan1",
		"UNITY_PRODUCT=router", "UNITY_LAN_IPV4=192.168.10.1/24",
		"UNITY_LAN_DHCP_POOL=192.168.10.100-192.168.10.199", "UNITY_LAN_LEASE=1h", "UNITY_LOG=debug",
	} {
		if !strings.Contains(env, want+"\n") {
			t.Errorf("compose.env missing %q:\n%s", want, env)
		}
	}

	var compose map[string]any
	if err := yaml.Unmarshal([]byte(artifacts["compose.yaml"]), &compose); err != nil {
		t.Fatalf("parse compose.yaml: %v", err)
	}
	workload := compose["services"].(map[string]any)["unity-1"].(map[string]any)
	if workload["privileged"] != true {
		t.Errorf("privileged = %#v", workload["privileged"])
	}
	if tmpfs, _ := workload["tmpfs"].([]any); len(tmpfs) != 1 || tmpfs[0] != "/run" {
		t.Errorf("tmpfs = %#v, want [/run]", workload["tmpfs"])
	}
	if workload["tty"] != true {
		t.Errorf("tty = %#v, want true: systemd's console is the container's log", workload["tty"])
	}
	if ports, _ := workload["ports"].([]any); len(ports) != 1 || ports[0] != "127.0.0.1:47000:9878" {
		t.Errorf("ports = %#v, want the health publication", workload["ports"])
	}
	networks := workload["networks"].(map[string]any)
	for _, role := range []string{"wan", "lan-p1"} {
		attachment := networks[role].(map[string]any)
		if attachment["mac_address"] == nil || attachment["ipv4_address"] != nil {
			t.Errorf("%s attachment = %#v, want MAC only", role, attachment)
		}
	}
	// Neither network is Podman-managed, so the health network is attached.
	if _, ok := networks["aa-health"]; !ok {
		t.Errorf("networks = %#v, want aa-health for the health publication", networks)
	}

	// Without a lan override, only the product is set.
	service.Config = yaml.Node{}
	result, err = registered.Renderer().Render(context.Background(), render.Input{Deployment: plan.Deployment{Name: "edge"}, Service: service})
	if err != nil {
		t.Fatalf("render without config: %v", err)
	}
	for _, artifact := range result.Artifacts {
		if artifact.Key == "compose.env" && (strings.Contains(artifact.Content, "UNITY_LAN_") || !strings.Contains(artifact.Content, "UNITY_PRODUCT=router")) {
			t.Errorf("compose.env without config:\n%s", artifact.Content)
		}
	}
}

func TestRenderWithRadios(t *testing.T) {
	registered := lookup(t)
	service := plan.Service{
		Name:  "unity",
		Type:  unity.TypeName,
		Image: manifest.Image{Repository: "ghcr.io/gdcs-dev/unity", Tag: "dev"},
		Instances: []plan.Instance{{Index: 0,
			Interfaces: []plan.Interface{{Role: "wan", Network: "edge-wan", Device: "wan", MAC: "02:00:00:00:00:01", Addressing: "dhcp"}},
			Radios:     []plan.Radio{{Name: "ap24", Medium: "rf24", Device: "wlan0", Mode: manifest.RadioModeAP}},
		}},
	}
	result, err := registered.Renderer().Render(context.Background(), render.Input{
		Deployment:  plan.Deployment{Name: "edge", Networks: []plan.Network{{Role: "wan", Bridge: "edge-wan", IPAMDriver: "none"}}},
		Service:     service,
		HealthPorts: map[int]int{0: 47000},
		WirelessCredentialFiles: map[string]render.SecretFileHandle{
			"home": {HostPath: "/state/edge/wireless/home/passphrase", ContainerPath: "/etc/vcpe/credentials/wireless/home/passphrase"},
		},
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	artifacts := map[string]string{}
	for _, artifact := range result.Artifacts {
		artifacts[artifact.Key] = artifact.Content
	}
	if !strings.Contains(artifacts["compose.env"], "VCPE_STARTUP_CONTRACT=/etc/vcpe/startup-contract.json\n") {
		t.Errorf("compose.env lacks the startup contract:\n%s", artifacts["compose.env"])
	}
	for _, want := range []string{
		"../startup-contracts/unity.json:/etc/vcpe/startup-contract.json:ro",
		"/state/edge/wireless/home/passphrase:/etc/vcpe/credentials/wireless/home/passphrase:ro",
	} {
		if !strings.Contains(artifacts["compose.yaml"], want) {
			t.Errorf("compose.yaml lacks volume %q:\n%s", want, artifacts["compose.yaml"])
		}
	}
}

// config.web: unity-web published on the host's loopback at the same port it
// listens on in the health netns, and the port passed to runtime-init-unity.
func TestRenderWeb(t *testing.T) {
	registered := lookup(t)
	service := plan.Service{
		Name:     "unity",
		Type:     unity.TypeName,
		Replicas: 1,
		Image:    manifest.Image{Repository: "ghcr.io/gdcs-dev/unity", Tag: "dev"},
		Config:   node(t, "web: {port: 9090}"),
		Instances: []plan.Instance{{Index: 0, Interfaces: []plan.Interface{
			{Role: "wan", Network: "edge-wan", Device: "wan", MAC: "02:00:00:00:00:01", Addressing: "dhcp", DefaultRoute: true},
		}}},
	}
	input := render.Input{
		Deployment: plan.Deployment{Name: "edge", Networks: []plan.Network{
			{Role: "wan", Bridge: "edge-wan", IPAMDriver: "none"},
		}},
		Service:     service,
		HealthPorts: map[int]int{0: 47000},
	}
	result, err := registered.Renderer().Render(context.Background(), input)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	artifacts := map[string]string{}
	for _, artifact := range result.Artifacts {
		artifacts[artifact.Key] = artifact.Content
	}
	if !strings.Contains(artifacts["compose.env"], "UNITY_WEB_PORT=9090\n") {
		t.Errorf("compose.env lacks UNITY_WEB_PORT=9090:\n%s", artifacts["compose.env"])
	}
	var compose map[string]any
	if err := yaml.Unmarshal([]byte(artifacts["compose.yaml"]), &compose); err != nil {
		t.Fatalf("parse compose.yaml: %v", err)
	}
	workload := compose["services"].(map[string]any)["unity-1"].(map[string]any)
	ports, _ := workload["ports"].([]any)
	if len(ports) != 2 || ports[0] != "127.0.0.1:9090:9090" || ports[1] != "127.0.0.1:47000:9878" {
		t.Errorf("ports = %#v, want unity-web's and the health publication", workload["ports"])
	}

	// Without a health network nothing reaches the health netns.
	input.HealthPorts = nil
	if _, err := registered.Renderer().Render(context.Background(), input); err == nil || !strings.Contains(err.Error(), "no health network") {
		t.Errorf("render without a health port: error = %v", err)
	}
}
