package app

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/gdcs-dev/vcpe/controlplane/internal/macosnet"
)

// runRelay is `vcpe relay --adapter <name>`: the relay between a Mac
// adapter's socket_vmnet bridge and the Podman machine's NIC on it. vcpe up
// runs it as a launchd agent (macosnet.Ensure); it is not meant to be run by
// hand, so it stays out of the command list and help.
func runRelay(args []string) error {
	fs := flag.NewFlagSet("vcpe relay", flag.ContinueOnError)
	adapter := fs.String("adapter", "", "the Mac adapter, for example en13")
	dir := fs.String("dir", "", "where the relay's socket and status go (default ~/.local/share/vcpe-macos)")
	vmnet := fs.String("vmnet", "", "socket_vmnet's socket (default /var/run/socket_vmnet.bridged.<adapter>)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *adapter == "" || fs.NArg() != 0 {
		return fmt.Errorf("usage: vcpe relay --adapter <name> [--dir <path>] [--vmnet <socket>]")
	}
	if !macosnet.ValidAdapter(*adapter) {
		// It names the relay's socket and status files.
		return fmt.Errorf("vcpe relay: --adapter %q is not an enN name", *adapter)
	}
	if *dir == "" {
		d, err := macosnet.DefaultDir()
		if err != nil {
			return err
		}
		*dir = d
	}
	if *vmnet == "" {
		*vmnet = macosnet.VMNetPath(*adapter)
	}
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log.SetFlags(log.LstdFlags)
	r := &macosnet.Relay{
		Listen: macosnet.SocketPath(*dir, *adapter),
		VMNet:  *vmnet,
		Status: macosnet.StatusPath(*dir, *adapter),
	}
	return r.Run(ctx)
}
