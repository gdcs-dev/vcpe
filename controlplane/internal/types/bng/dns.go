package bng

import (
	"fmt"
	"net"
	"regexp"
	"strings"
)

// DNS is a BNG's optional zone: names it answers itself, domains it answers
// only from those names (never forwarded), and domains forwarded to their
// own servers. It renders after the generated dnsmasq.conf, so a BNG without
// it renders exactly as before.
type DNS struct {
	Hosts        []DNSHost    `yaml:"hosts,omitempty"`
	LocalDomains []string     `yaml:"localDomains,omitempty"`
	Forward      []DNSForward `yaml:"forward,omitempty"`
}

// DNSHost is one name and its IPv4 address (dnsmasq host-record).
type DNSHost struct {
	Name    string `yaml:"name"`
	Address string `yaml:"address"`
}

// DNSForward sends a domain's queries to its servers, in order.
type DNSForward struct {
	Domain  string   `yaml:"domain"`
	Servers []string `yaml:"servers"`
}

var dnsName = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.)*[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

func ipv4(s string) bool {
	ip := net.ParseIP(s)
	return ip != nil && ip.To4() != nil && !strings.Contains(s, ":")
}

func (d *DNS) validate() error {
	if d == nil {
		return nil
	}
	for _, h := range d.Hosts {
		if !dnsName.MatchString(h.Name) {
			return fmt.Errorf("host %q: not a DNS name", h.Name)
		}
		if !ipv4(h.Address) {
			return fmt.Errorf("host %q: address %q is not IPv4", h.Name, h.Address)
		}
	}
	for _, l := range d.LocalDomains {
		if !dnsName.MatchString(l) {
			return fmt.Errorf("localDomains: %q is not a DNS name", l)
		}
	}
	for _, f := range d.Forward {
		if !dnsName.MatchString(f.Domain) {
			return fmt.Errorf("forward: %q is not a DNS name", f.Domain)
		}
		if len(f.Servers) == 0 {
			return fmt.Errorf("forward %q: no servers", f.Domain)
		}
		for _, s := range f.Servers {
			if !ipv4(s) {
				return fmt.Errorf("forward %q: server %q is not IPv4", f.Domain, s)
			}
		}
	}
	return nil
}

// render returns the dnsmasq lines for the zone, or "" without one.
func (d *DNS) render() string {
	if d == nil || (len(d.Hosts) == 0 && len(d.LocalDomains) == 0 && len(d.Forward) == 0) {
		return ""
	}
	var b strings.Builder
	b.WriteString("# the manifest's dns section\n")
	for _, l := range d.LocalDomains {
		fmt.Fprintf(&b, "local=/%s/\n", l)
	}
	for _, h := range d.Hosts {
		fmt.Fprintf(&b, "host-record=%s,%s\n", h.Name, h.Address)
	}
	for _, f := range d.Forward {
		for _, s := range f.Servers {
			fmt.Fprintf(&b, "server=/%s/%s\n", f.Domain, s)
		}
	}
	return b.String()
}
