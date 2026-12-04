// Command runtime-init-unity is the unity service image's entrypoint. Once the
// startup contract's radios are attached, it writes Unity's vCPE layers, its
// Wi-Fi secrets, and moves the health network into its own netns with
// vcpe-healthd, and unity-web beside it when UNITY_WEB_PORT is set
// (internal/runtimeinit/unityboot); then it hands PID 1 to
// systemd, as on the board. unityd.service runs unity-container-start, which
// takes UNITY_ARGS (the layers and secrets above) from PID 1's environment.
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
	// unityWeb is the image's unity-web (meta-unity's unity-web recipe).
	unityWeb = "/usr/bin/unity-web"
)

// baseChecks are vcpe-healthd's readiness probes, each a unity-health-probe
// check; a service with radios adds "wifi".
var baseChecks = []string{"unityd", "config", "upstream", "home"}

func main() {
	ctx := context.Background()
	err := servicecmd.Run(ctx, servicecmd.Config{
		Service:     "unity",
		DefaultExec: []string{"/sbin/init"},
		// After the startup contract's radios are attached: the Wi-Fi layer
		// and the board's radios are written from them.
		RunCommand: func(ctx context.Context, argv []string) error {
			extra, err := prepare(ctx)
			if err != nil {
				return err
			}
			args := append([]string{"--layers", unityboot.LayerDir}, extra...)
			return execCommand(argv, "UNITY_ARGS="+strings.Join(args, " "))
		},
	}, os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "runtime-init-unity:", err)
		os.Exit(1)
	}
}

// prepare writes Unity's layers and secrets and starts the health endpoint.
// It returns the further arguments for unityd besides the layers.
func prepare(ctx context.Context) ([]string, error) {
	links, err := unityboot.ReadLinks("/sys/class/net")
	if err != nil {
		return nil, err
	}
	plan, err := unityboot.MakePlan(unityboot.ParseEnv(os.Environ()), links)
	if err != nil {
		return nil, err
	}
	webPort, err := unityboot.WebPort(os.Getenv("UNITY_WEB_PORT"))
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
		// vcpe-healthd runs under systemd, as everything on the board does:
		// a process started here would not outlive the hand-over to systemd
		// (it releases the console, and the hangup ends the session).
		if err := unityboot.WriteHealthdUnit(unityboot.HealthdUnitDir, unityboot.HealthdUnit(healthd, probe, checks)); err != nil {
			return nil, err
		}
		fmt.Printf("runtime-init-unity: vcpe-healthd.service written (%s)\n", strings.Join(checks, ", "))
	}
	if webPort != 0 {
		// The published port reaches the health netns only.
		if plan.Health == "" {
			return nil, fmt.Errorf("UNITY_WEB_PORT is set, but the container has no health network to publish unity-web through")
		}
		if _, err := os.Stat(unityWeb); err != nil {
			return nil, fmt.Errorf("UNITY_WEB_PORT is set, but the image has no %s: rebuild localhost/unity-base from meta-unity's unity-container-image with unity-web", unityWeb)
		}
		if err := unityboot.WriteUnit(unityboot.HealthdUnitDir, unityboot.WebUnitName, unityboot.WebUnit(unityWeb, webPort)); err != nil {
			return nil, err
		}
		fmt.Printf("runtime-init-unity: %s written (port %d in netns %s)\n", unityboot.WebUnitName, webPort, unityboot.HealthNetns)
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

// execCommand replaces this process (PID 1) with argv.
func execCommand(argv []string, env ...string) error {
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return fmt.Errorf("exec %s: %w", argv[0], err)
	}
	if err := syscall.Exec(path, argv, append(os.Environ(), env...)); err != nil {
		return fmt.Errorf("exec %s: %w", strings.Join(argv, " "), err)
	}
	return nil
}
