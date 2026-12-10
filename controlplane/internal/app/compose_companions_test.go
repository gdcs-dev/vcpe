package app

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func writeCompose(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "compose.yaml")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWithCompanionsAddsANamespaceSharingSidecar(t *testing.T) {
	path := writeCompose(t, `
services:
  bng-1:
    image: bng
  bng-1-lab:
    image: bng
    network_mode: service:bng-1
    depends_on: [bng-1]
  bng-2:
    image: bng
  bng-2-lab:
    image: bng
    network_mode: service:bng-2
`)
	got := withCompanions(path, []string{"bng-1"})
	if want := []string{"bng-1", "bng-1-lab"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestWithCompanionsFollowsMapFormDependsOnTransitively(t *testing.T) {
	path := writeCompose(t, `
services:
  a-1: { image: x }
  b:
    image: x
    depends_on: { a-1: { condition: service_started } }
  c:
    image: x
    depends_on: [b]
  d: { image: x }
`)
	got := withCompanions(path, []string{"a-1"})
	if want := []string{"a-1", "b", "c"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestWithCompanionsLeavesNamesAloneWithoutCompanionsOrFile(t *testing.T) {
	path := writeCompose(t, "services:\n  lan-1: { image: x }\n  lan-2: { image: x }\n")
	if got := withCompanions(path, []string{"lan-2"}); !reflect.DeepEqual(got, []string{"lan-2"}) {
		t.Fatalf("got %v", got)
	}
	if got := withCompanions(filepath.Join(t.TempDir(), "absent.yaml"), []string{"x-1"}); !reflect.DeepEqual(got, []string{"x-1"}) {
		t.Fatalf("got %v", got)
	}
}
