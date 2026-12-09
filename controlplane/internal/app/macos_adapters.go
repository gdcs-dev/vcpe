package app

import (
	"context"
	"os"
	"path/filepath"
	"runtime"

	"github.com/gdcs-dev/vcpe/controlplane/internal/macosnet"
	"github.com/gdcs-dev/vcpe/controlplane/internal/manifest"
)

// ensureMacAdapters, on macOS, brings into the Podman machine each Mac
// adapter that the manifest's macvlan and ipvlan networks name as parent
// (macosnet.Ensure), before anything is created on them. It is a variable so
// tests can replace it.
var ensureMacAdapters = func(ctx context.Context, doc manifest.Document, allowDisruptive bool) error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	adapters, err := macosnet.FromNetworks(doc.Spec.Networks, macosnet.IsMacAdapter)
	if err != nil || len(adapters) == 0 {
		return err
	}
	hint := filepath.Join("platform", "macos", "install-socket-vmnet.sh")
	if root, err := resolveRepoRoot(); err == nil {
		hint = filepath.Join(root, hint)
	}
	cfg, err := macosnet.DefaultConfig(hint, allowDisruptive, os.Stderr)
	if err != nil {
		return err
	}
	return macosnet.Ensure(ctx, cfg, adapters)
}
