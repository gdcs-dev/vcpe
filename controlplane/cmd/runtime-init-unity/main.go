// Command runtime-init-unity is the unity service image's entrypoint. It
// writes Unity's vCPE layers and moves the health network into its own netns
// with vcpe-healthd (internal/runtimeinit/unityboot), then hands PID 1 to
// unity-container-start, which runs unityd with those layers.
package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/gdcs-dev/vcpe/controlplane/internal/runtimeinit/servicecmd"
	"github.com/gdcs-dev/vcpe/controlplane/internal/runtimeinit/unityboot"
)

const (
	healthd = "/usr/local/bin/vcpe-healthd"
	probe   = "/usr/local/bin/unity-health-probe"
)

// checks are vcpe-healthd's readiness probes, each a unity-health-probe check.
var checks = []string{"unityd", "config", "upstream", "home"}

func main() {
	ctx := context.Background()
	if err := prepare(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "runtime-init-unity:", err)
		os.Exit(1)
	}
	err := servicecmd.Run(ctx, servicecmd.Config{
		Service:     "unity",
		DefaultExec: []string{"/usr/sbin/unity-container-start", "--layers", unityboot.LayerDir},
	}, os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func prepare(ctx context.Context) error {
	links, err := unityboot.ReadLinks("/sys/class/net")
	if err != nil {
		return err
	}
	plan, err := unityboot.MakePlan(unityboot.ParseEnv(os.Environ()), links)
	if err != nil {
		return err
	}
	for _, port := range unityboot.Ports {
		if name, ok := plan.PortLinks[port]; ok {
			fmt.Printf("runtime-init-unity: port %s is %s\n", port, name)
		}
	}
	if plan.Health != "" {
		// Read before anything touches the link: a link set down loses its routes.
		health, err := unityboot.ReadHealth(ctx, unityboot.ExecRunner, plan.Health)
		if err != nil {
			return err
		}
		if err := unityboot.MoveHealth(ctx, unityboot.ExecRunner, plan.Health, health); err != nil {
			return err
		}
		fmt.Printf("runtime-init-unity: health %s via %s in netns %s (from %s)\n", health.Address, health.Gateway, unityboot.HealthNetns, plan.Health)
		if err := startHealthd(); err != nil {
			return err
		}
	}
	return unityboot.WriteLayers(unityboot.LayerDir, plan)
}

// startHealthd starts vcpe-healthd in the health netns. It is not waited
// for: it outlives this process, which becomes unityd by exec.
func startHealthd() error {
	if err := os.MkdirAll("/run/unity", 0o755); err != nil {
		return err
	}
	args := []string{"netns", "exec", unityboot.HealthNetns, healthd}
	for _, check := range checks {
		args = append(args, fmt.Sprintf("--probe=%s=%s %s", check, probe, check))
	}
	cmd := exec.Command("ip", args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start vcpe-healthd: %w", err)
	}
	fmt.Printf("runtime-init-unity: vcpe-healthd started (%s)\n", strings.Join(checks, ", "))
	return nil
}
