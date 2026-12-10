package app

import (
	"strings"
	"testing"
)

func TestRunRelayRefusesAnAdapterThatIsNotEnN(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"../x", "en1/../x", "lo0", "en1000"} {
		err := runRelay([]string{"--adapter", name, "--dir", dir})
		if err == nil || !strings.Contains(err.Error(), "not an enN name") {
			t.Fatalf("--adapter %q: err = %v", name, err)
		}
	}
}
