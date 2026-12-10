package unityboot

import (
	"os"
	"path/filepath"
	"testing"
)

func writeSystemDefaults(t *testing.T, root, content string) {
	t.Helper()
	path := filepath.Join(root, RDKSystemDefaults)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRDKHostname(t *testing.T) {
	root := t.TempDir()
	if name, err := RDKHostname(root); err != nil || name != "" {
		t.Fatalf("no system defaults: got %q, %v; want none", name, err)
	}
	writeSystemDefaults(t, root, "# current hostname is taken from syscfg\n@hostname=$hostname\n$lan_ipaddr=10.0.0.1\n$hostname=Docsis-Gateway\n")
	if name, err := RDKHostname(root); err != nil || name != "Docsis-Gateway" {
		t.Fatalf("got %q, %v; want Docsis-Gateway", name, err)
	}
	writeSystemDefaults(t, root, "$lan_ipaddr=10.0.0.1\n")
	if name, err := RDKHostname(root); err != nil || name != "" {
		t.Fatalf("no $hostname: got %q, %v; want none", name, err)
	}
	for _, bad := range []string{"-gw", "gw-", "a b", "gw.example", "gw_1"} {
		writeSystemDefaults(t, root, "$hostname="+bad+"\n")
		if name, err := RDKHostname(root); err == nil {
			t.Fatalf("$hostname=%s: got %q, want an error", bad, name)
		}
	}
}

func TestRenameHosts(t *testing.T) {
	hosts := "127.0.0.1\tlocalhost localhost.localdomain\n" +
		"192.168.127.254\thost.containers.internal host.docker.internal\n" +
		"10.89.3.2\tFilogic-GW unity-unity-1\n" +
		"10.89.3.9\tFilogic-GW-2 # not the container's\n"
	want := "127.0.0.1\tlocalhost localhost.localdomain\n" +
		"192.168.127.254\thost.containers.internal host.docker.internal\n" +
		"10.89.3.2\tDocsis-Gateway\tunity-unity-1\n" +
		"10.89.3.9\tFilogic-GW-2 # not the container's\n"
	if got := RenameHosts(hosts, "Filogic-GW", "Docsis-Gateway"); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if got := RenameHosts(hosts, "Filogic-GW", "Filogic-GW"); got != hosts {
		t.Fatal("renaming to the same name changed the file")
	}
}
