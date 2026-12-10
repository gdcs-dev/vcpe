package unityboot

// The RDK-B configuration's hostname. On the XB10, utopia names the gateway
// as it boots: syscfg's hostname, whose default is utopia's system defaults'
// $hostname (Docsis-Gateway), goes to the kernel and /etc/hostname
// (hostname_functions.sh). meta-rdk-container's unity-container-image carries
// that configuration without utopia, so runtime-init-unity does the same with
// it, before systemd starts: the unity container is named as the XB10 is. An
// image without it (OpenWrt) keeps the name the runtime gave the container.

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// RDKSystemDefaults is utopia's system defaults, where the RDK-B
// configuration names the gateway ($hostname).
const RDKSystemDefaults = "/etc/utopia/system_defaults"

var hostnamePattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// RDKHostname is the hostname the image's RDK-B configuration names
// ($hostname in utopia's system defaults under root), or "" when the image
// has none. A $hostname that is not a host name is an error.
func RDKHostname(root string) (string, error) {
	f, err := os.Open(filepath.Join(root, RDKSystemDefaults))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	name := ""
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if value, ok := strings.CutPrefix(strings.TrimSpace(scanner.Text()), "$hostname="); ok {
			name = strings.TrimSpace(value)
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	if name != "" && !hostnamePattern.MatchString(name) {
		return "", fmt.Errorf("%s: $hostname %q is not a host name", RDKSystemDefaults, name)
	}
	return name, nil
}

// RenameHosts is the hosts file with old, as a whole name, replaced by name:
// the runtime's entry for the container's own address names it by the
// hostname it gave the container.
func RenameHosts(hosts, old, name string) string {
	if old == "" || old == name {
		return hosts
	}
	lines := strings.SplitAfter(hosts, "\n")
	for i, line := range lines {
		body, comment, hasComment := strings.Cut(strings.TrimSuffix(line, "\n"), "#")
		fields := strings.Fields(body)
		if len(fields) < 2 {
			continue
		}
		changed := false
		for j := 1; j < len(fields); j++ {
			if fields[j] == old {
				fields[j], changed = name, true
			}
		}
		if !changed {
			continue
		}
		out := strings.Join(fields, "\t")
		if hasComment {
			out += " #" + comment
		}
		if strings.HasSuffix(line, "\n") {
			out += "\n"
		}
		lines[i] = out
	}
	return strings.Join(lines, "")
}
