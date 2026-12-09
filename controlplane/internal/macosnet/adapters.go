package macosnet

import (
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/gdcs-dev/vcpe/controlplane/internal/manifest"
)

// Adapter is a Mac adapter that the machine needs a NIC on. The NIC has the
// adapter's name in the machine, and a VLAN V on it is <name>.<V>.
type Adapter struct {
	Name  string
	MAC   string
	VLANs []int
}

// adapterName is what a Mac Ethernet adapter is called, and all this package
// accepts: it goes into file names, launchd labels and shell commands.
var adapterName = regexp.MustCompile(`^en[0-9]{1,3}$`)

// IsMacAdapter reports whether the Mac has an Ethernet adapter of this name.
func IsMacAdapter(name string) bool {
	if !adapterName.MatchString(name) {
		return false
	}
	_, err := net.InterfaceByName(name)
	return err == nil
}

// MAC is the fixed address of the machine's NIC on an adapter:
// 02:76:63:70:65:NN ("vcpe" after the locally administered 02), NN being N of
// enN, so the machine's .link files can name the NIC whatever order vfkit adds
// it in.
func MAC(name string) string {
	last := byte(0)
	if n, err := strconv.Atoi(strings.TrimPrefix(name, "en")); err == nil && strings.HasPrefix(name, "en") && n >= 0 && n < 256 {
		last = byte(n)
	} else {
		last = sha256.Sum256([]byte(name))[0]
	}
	return fmt.Sprintf("02:76:63:70:65:%02x", last)
}

// FromNetworks returns the Mac adapters that a deployment's macvlan and
// ipvlan networks name as parent, as <adapter> or <adapter>.<vlan>, sorted by
// name. isMac says whether a name is a Mac adapter (IsMacAdapter); other
// parents are not this package's.
func FromNetworks(networks []manifest.Network, isMac func(string) bool) ([]Adapter, error) {
	byName := map[string]*Adapter{}
	for _, n := range networks {
		if n.Driver != "macvlan" && n.Driver != "ipvlan" {
			continue
		}
		parent := n.DriverOptions["parent"]
		base, vlan, tagged := strings.Cut(parent, ".")
		if !isMac(base) {
			continue
		}
		a := byName[base]
		if a == nil {
			a = &Adapter{Name: base, MAC: MAC(base)}
			byName[base] = a
		}
		if tagged {
			id, err := strconv.Atoi(vlan)
			if err != nil || id < 1 || id > 4094 {
				return nil, fmt.Errorf("network %q: parent %q: VLAN must be 1-4094", n.Role, parent)
			}
			a.VLANs = append(a.VLANs, id)
		}
	}
	out := make([]Adapter, 0, len(byName))
	for _, a := range byName {
		sort.Ints(a.VLANs)
		a.VLANs = uniqueInts(a.VLANs)
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func uniqueInts(in []int) []int {
	out := in[:0]
	for i, v := range in {
		if i == 0 || v != in[i-1] {
			out = append(out, v)
		}
	}
	return out
}

// Interfaces are the machine interfaces an adapter brings: the NIC and its
// VLANs.
func (a Adapter) Interfaces() []string {
	names := []string{a.Name}
	for _, v := range a.VLANs {
		names = append(names, fmt.Sprintf("%s.%d", a.Name, v))
	}
	return names
}

// DefaultDir is where the relays' sockets and the vfkit wrapper live.
func DefaultDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share", "vcpe-macos"), nil
}
