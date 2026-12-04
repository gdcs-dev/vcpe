// Command runtime-init-unity is the unity service image's entrypoint. Once the
// startup contract's radios are attached, it writes Unity's vCPE layers, its
// Wi-Fi secrets, and moves the health network into its own netns with
// vcpe-healthd (internal/runtimeinit/unityboot); then it hands PID 1 to
// unity-container-start, which runs unityd with those layers.
package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/gdcs-dev/vcpe/controlplane/internal/runtimeinit/servicecmd"
	"github.com/gdcs-dev/vcpe/controlplane/internal/runtimeinit/unityboot"
)

const (
	healthd = "/usr/local/bin/vcpe-healthd"
	probe   = "/usr/local/bin/unity-health-probe"
)

// baseChecks are vcpe-healthd's readiness probes, each a unity-health-probe
// check; a service with radios adds "wifi".
var baseChecks = []string{"unityd", "config", "upstream", "home"}

func main() {
	ctx := context.Background()
	err := servicecmd.Run(ctx, servicecmd.Config{
		Service:     "unity",
		DefaultExec: []string{"/usr/sbin/unity-container-start", "--layers", unityboot.LayerDir},
		// After the startup contract's radios are attached: the Wi-Fi layer
		// and the board's radios are written from them.
		RunCommand: func(ctx context.Context, argv []string) error {
			extra, err := prepare(ctx)
			if err != nil {
				return err
			}
			return execCommand(append(argv, extra...))
		},
	}, os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "runtime-init-unity:", err)
		os.Exit(1)
	}
}

// prepare writes Unity's layers and secrets and starts the health endpoint.
// It returns the further arguments for unity-container-start.
func prepare(ctx context.Context) ([]string, error) {
	links, err := unityboot.ReadLinks("/sys/class/net")
	if err != nil {
		return nil, err
	}
	plan, err := unityboot.MakePlan(unityboot.ParseEnv(os.Environ()), links)
	if err != nil {
		return nil, err
	}
	for _, port := range unityboot.Ports {
		if name, ok := plan.PortLinks[port]; ok {
			fmt.Printf("runtime-init-unity: port %s is %s\n", port, name)
		}
	}
	for _, radio := range plan.Radios {
		fmt.Printf("runtime-init-unity: radio %s is %s (%s channel %d): SSID %q on network %s\n", radio.Name, radio.Device, radio.Band, radio.Channel, radio.SSID, radio.Bridge)
	}
	if plan.Health != "" {
		// Read before anything touches the link: a link set down loses its routes.
		health, err := unityboot.ReadHealth(ctx, unityboot.ExecRunner, plan.Health)
		if err != nil {
			return nil, err
		}
		if err := unityboot.MoveHealth(ctx, unityboot.ExecRunner, plan.Health, health); err != nil {
			return nil, err
		}
		fmt.Printf("runtime-init-unity: health %s via %s in netns %s (from %s)\n", health.Address, health.Gateway, unityboot.HealthNetns, plan.Health)
		checks := baseChecks
		if len(plan.Radios) > 0 {
			checks = append(append([]string(nil), baseChecks...), "wifi")
		}
		if err := startHealthd(checks); err != nil {
			return nil, err
		}
	}
	if err := unityboot.WriteLayers(unityboot.LayerDir, plan); err != nil {
		return nil, err
	}
	if len(plan.Secrets) == 0 {
		return nil, nil
	}
	if err := unityboot.WriteSecrets(unityboot.SecretsDir, plan.Secrets); err != nil {
		return nil, err
	}
	return []string{"--secrets", unityboot.SecretsDir}, nil
}

// startHealthd starts vcpe-healthd in the health netns. It is not waited
// for: it outlives this process, which becomes unityd by exec.
func startHealthd(checks []string) error {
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

// execCommand replaces this process (PID 1) with argv.
func execCommand(argv []string) error {
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return fmt.Errorf("exec %s: %w", argv[0], err)
	}
	if err := syscall.Exec(path, argv, os.Environ()); err != nil {
		return fmt.Errorf("exec %s: %w", strings.Join(argv, " "), err)
	}
	return nil
}
