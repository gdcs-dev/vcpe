package app

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCuratedComposeFile(t *testing.T) {
	root := t.TempDir()
	for _, serviceType := range []string{"bng", "event", "event-sink", "oktopus", "xb10"} {
		dir := filepath.Join(root, "services", serviceType)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services: {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A type directory without a compose file is never a candidate.
	if err := os.MkdirAll(filepath.Join(root, "services", "webconfig"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		service string
		want    string // type whose compose.yaml is chosen; "" for none
	}{
		{"oktopus", "oktopus"},
		{"oktopus-2", "oktopus"},
		{"bng", "bng"},
		{"event-sink", "event-sink"}, // longest matching type wins over "event"
		{"event-sink-1", "event-sink"},
		{"event-1", "event"},
		{"webconfig", ""},
		{"bngx", ""}, // a prefix must end at a "-"
	} {
		got := curatedComposeFile(root, tc.service)
		want := ""
		if tc.want != "" {
			want = filepath.Join(root, "services", tc.want, "compose.yaml")
		}
		if got != want {
			t.Errorf("curatedComposeFile(%q) = %q, want %q", tc.service, got, want)
		}
	}
}
