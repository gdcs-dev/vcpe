package bng_test

import (
	"context"
	"strings"
	"testing"

	"github.com/gdcs-dev/vcpe/controlplane/internal/manifest"
	"github.com/gdcs-dev/vcpe/controlplane/internal/plan"
	"github.com/gdcs-dev/vcpe/controlplane/internal/render"
	"github.com/gdcs-dev/vcpe/controlplane/internal/typeregistry"
	"github.com/gdcs-dev/vcpe/controlplane/internal/types/bng"
	"gopkg.in/yaml.v3"
)

const rigAccess = `
access:
  - role: wan
    dhcp4:
      subnet: 10.42.0.0/24
      ranges:
        - { start: 10.42.0.2, end: 10.42.0.2 }
      options:
        routers: 10.42.0.254
`

const rigDNS = `
dns:
  localDomains: [isp.test]
  hosts:
    - { name: controller.isp.test, address: 10.42.0.1 }
    - { name: media.isp.test, address: 10.42.0.253 }
  forward:
    - { domain: test, servers: [10.42.1.53, 10.42.1.54] }
`

const rigLab = `
lab:
  iperf3: true
  webFaults: true
  diagPort: 47901
  wag: { peer: 10.42.0.2, vlan: 102, session: 120 }
`

func node(t *testing.T, text string) yaml.Node {
	t.Helper()
	var n yaml.Node
	if err := yaml.Unmarshal([]byte(text), &n); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return *n.Content[0]
}

func renderRig(t *testing.T, cfg string) (render.Result, error) {
	t.Helper()
	return renderRigWithMgmt(t, cfg, "10.10.20.10")
}

// renderRigWithMgmt renders the rig's BNG with mgmtIPv4 on its management
// interface ("" for none).
func renderRigWithMgmt(t *testing.T, cfg, mgmtIPv4 string) (render.Result, error) {
	t.Helper()
	bng.Register()
	dep := plan.Deployment{
		Name: "boardrig",
		Networks: []plan.Network{
			{Role: "mgmt", Bridge: "boardrig-mgmt", IPv4: &plan.Family{CIDR: "10.10.20.0/24", Gateway: "10.10.20.1"}},
			{Role: "wan", Bridge: "boardrig-wan", IPv4: &plan.Family{CIDR: "10.42.0.0/24", Gateway: "10.42.0.254"}},
		},
	}
	svc := plan.Service{
		Name:   "bng",
		Type:   "bng",
		Image:  manifest.Image{Repository: "ghcr.io/gdcs-dev/bng", Tag: "dev"},
		Config: node(t, cfg),
		Instances: []plan.Instance{{
			Index: 0,
			Interfaces: []plan.Interface{
				{Role: "mgmt", Network: "boardrig-mgmt", Device: "mgmt0", MAC: "02:00:00:00:00:01", IPv4: mgmtIPv4},
				{Role: "wan", Network: "boardrig-wan", Device: "wan0", MAC: "02:00:00:00:00:02", IPv4: "10.42.0.254", Addressing: "static"},
			},
		}},
	}
	st, _ := typeregistry.Lookup("bng")
	return st.Renderer().Render(context.Background(), render.Input{Deployment: dep, Service: svc})
}

func mustRenderRig(t *testing.T, cfg string) render.Result {
	t.Helper()
	r, err := renderRig(t, cfg)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	return r
}

func TestBNGDNSZoneRendersAfterTheGeneratedConf(t *testing.T) {
	plain, _ := artifact(mustRenderRig(t, rigAccess), "etc/dnsmasq.conf")
	zoned, _ := artifact(mustRenderRig(t, rigAccess+rigDNS), "etc/dnsmasq.conf")
	if !strings.HasPrefix(zoned, plain) {
		t.Fatalf("the zone changed the generated lines:\n%s", zoned)
	}
	want := "# the manifest's dns section\n" +
		"local=/isp.test/\n" +
		"host-record=controller.isp.test,10.42.0.1\n" +
		"host-record=media.isp.test,10.42.0.253\n" +
		"server=/test/10.42.1.53\n" +
		"server=/test/10.42.1.54\n"
	if got := strings.TrimPrefix(zoned, plain); got != want {
		t.Fatalf("zone lines:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(plain, "isp.test") {
		t.Fatal("a BNG without dns rendered the zone")
	}
}

func TestBNGLabAddsANamespaceSharingSidecar(t *testing.T) {
	r := mustRenderRig(t, rigAccess+rigLab)
	compose, _ := artifact(r, "compose.yaml")
	var doc struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(compose), &doc); err != nil {
		t.Fatalf("compose: %v", err)
	}
	lab, ok := doc.Services["bng-1-lab"]
	if !ok {
		t.Fatalf("no bng-1-lab sidecar:\n%s", compose)
	}
	if lab["network_mode"] != "service:bng-1" || lab["image"] != doc.Services["bng-1"]["image"] || lab["privileged"] != true {
		t.Fatalf("sidecar: %v", lab)
	}
	if ep, _ := lab["entrypoint"].([]any); len(ep) != 3 || ep[2] != "/usr/local/bin/isp-lab" {
		t.Fatalf("entrypoint: %v", lab["entrypoint"])
	}
	if hc, _ := lab["healthcheck"].(map[string]any); hc["disable"] != true {
		t.Fatalf("the sidecar keeps the BNG's healthcheck: %v", lab["healthcheck"])
	}
	if !strings.Contains(compose, "127.0.0.1:47901:7000") {
		t.Fatalf("diagnostics port not published by the BNG:\n%s", compose)
	}
	env, ok := artifact(r, "etc/isp-lab.env")
	if !ok {
		t.Fatal("no isp-lab.env")
	}
	for _, line := range []string{"LAB_DEV=wan0", "LAB_ADDR=10.42.0.254", "LAB_MGMT_ADDR=10.10.20.10", "LAB_IPERF3=1", "LAB_WEBFAULTS=1", "LAB_WAG=1", "LAB_DIAG_PORT=7000", "WAG_PEER=10.42.0.2", "WAG_VLAN=102", "WAG_KEY=", "WAG_SESSION=120"} {
		if !strings.Contains(env, line+"\n") {
			t.Errorf("isp-lab.env lacks %q:\n%s", line, env)
		}
	}
}

func TestBNGWithoutLabHasNoSidecar(t *testing.T) {
	r := mustRenderRig(t, rigAccess+rigDNS)
	compose, _ := artifact(r, "compose.yaml")
	if strings.Contains(compose, "-lab") || strings.Contains(compose, ":7000") {
		t.Fatalf("sidecar rendered without a lab:\n%s", compose)
	}
	if _, ok := artifact(r, "etc/isp-lab.env"); ok {
		t.Fatal("isp-lab.env rendered without a lab")
	}
}

func TestBNGLabNeedsAnAddressOnItsRole(t *testing.T) {
	if _, err := renderRig(t, rigAccess+"lab: { role: cm, iperf3: true }\n"); err == nil || !strings.Contains(err.Error(), `role "cm"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestBNGLabDiagPortNeedsAManagementAddress(t *testing.T) {
	if _, err := renderRigWithMgmt(t, rigAccess+"lab: { iperf3: true, diagPort: 47901 }\n", ""); err == nil || !strings.Contains(err.Error(), `role "mgmt"`) {
		t.Fatalf("err = %v", err)
	}
	if _, err := renderRigWithMgmt(t, rigAccess+"lab: { iperf3: true }\n", ""); err != nil {
		t.Fatalf("a lab without a diagnostics port needs no management address: %v", err)
	}
}

func TestBNGRejectsABadZoneOrLab(t *testing.T) {
	bng.Register()
	st, _ := typeregistry.Lookup("bng")
	for name, cfg := range map[string]string{
		"host address": "dns: { hosts: [ { name: a.test, address: 10.0.0.300 } ] }",
		"host name":    "dns: { hosts: [ { name: 'a b', address: 10.0.0.1 } ] }",
		"no servers":   "dns: { forward: [ { domain: test, servers: [] } ] }",
		"wag peer":     "lab: { wag: { vlan: 102 } }",
		"wag vlan":     "lab: { wag: { peer: 10.42.0.2, vlan: 5000 } }",
		"wag key":      "lab: { wag: { peer: 10.42.0.2, key: 'a b' } }",
		"diag port":    "lab: { diagPort: 70000 }",
	} {
		if err := st.ValidateConfig(node(t, rigAccess+cfg+"\n")); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := st.ValidateConfig(node(t, rigAccess+rigDNS+rigLab)); err != nil {
		t.Fatalf("the rig's config rejected: %v", err)
	}
}
