package app

import (
	"os"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// withCompanions returns names plus every other service of composeFile that
// goes with one of them: one sharing a listed service's network namespace
// (network_mode: service:<name>) or depending on one (depends_on). A compose
// up limited to some replicas would otherwise leave such companions, like a
// BNG's isp-lab sidecar, uncreated until a later full up. On any read or
// parse failure names is returned unchanged.
func withCompanions(composeFile string, names []string) []string {
	data, err := os.ReadFile(composeFile)
	if err != nil {
		return names
	}
	var doc struct {
		Services map[string]struct {
			NetworkMode string    `yaml:"network_mode"`
			DependsOn   yaml.Node `yaml:"depends_on"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return names
	}
	in := make(map[string]bool, len(names))
	for _, n := range names {
		in[n] = true
	}
	out := append([]string(nil), names...)
	var extra []string
	for changed := true; changed; {
		changed = false
		for name, svc := range doc.Services {
			if in[name] {
				continue
			}
			goes := in[strings.TrimPrefix(svc.NetworkMode, "service:")] && strings.HasPrefix(svc.NetworkMode, "service:")
			for _, dep := range dependsOn(svc.DependsOn) {
				goes = goes || in[dep]
			}
			if goes {
				in[name] = true
				extra = append(extra, name)
				changed = true
			}
		}
	}
	sort.Strings(extra)
	return append(out, extra...)
}

// dependsOn reads depends_on in either of Compose's forms: a list of names
// or a map from name to conditions.
func dependsOn(n yaml.Node) []string {
	var names []string
	switch n.Kind {
	case yaml.SequenceNode:
		for _, c := range n.Content {
			names = append(names, c.Value)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			names = append(names, n.Content[i].Value)
		}
	}
	return names
}
