// Command runtime-init-unity is the unity service image's entrypoint. Once the
// startup contract's radios are attached, it writes Unity's vCPE layers, its
// Wi-Fi secrets, and moves the health network into its own netns with
// vcpe-healthd, and unity-web beside it when UNITY_WEB_PORT is set
// (internal/runtimeinit/unityboot); then it hands PID 1 to
// systemd, as on the board. unityd.service runs unity-container-start, which
// takes UNITY_ARGS (the layers and secrets above) from PID 1's environment.
//
// On an OpenWrt image (the openwrt-unity feed's packages) PID 1 goes to procd
// instead: the layers and secrets are written into /etc/config/unityd, and
// vcpe-healthd and the host's unity-web are procd services.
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
	// unityWeb is the image's unity-web (meta-rdk-container's unity-web recipe).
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
			openwrt := unityboot.IsOpenWrt("/")
			extra, err := prepare(ctx, openwrt)
			if err != nil {
				return err
			}
			if openwrt {
				return execCommand(argv)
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
func prepare(ctx context.Context, openwrt bool) ([]string, error) {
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
		if openwrt {
			// procd's /tmp (and so /var/run/netns) is mounted at boot: the
			// move is an init script, run before unityd starts.
			script := unityboot.HealthNetnsScript(unityboot.HealthSteps(plan.Health, health))
			if err := unityboot.WriteInitScript("/", "vcpe-health", script, unityboot.OpenWrtHealthStart); err != nil {
				return nil, err
			}
		} else if err := unityboot.MoveHealth(ctx, unityboot.ExecRunner, plan.Health, health); err != nil {
			return nil, err
		}
		fmt.Printf("runtime-init-unity: health %s via %s in netns %s (from %s)\n", health.Address, health.Gateway, unityboot.HealthNetns, plan.Health)
		checks := baseChecks
		if len(plan.Radios) > 0 {
			checks = append(append([]string(nil), baseChecks...), "wifi")
		}
		// vcpe-healthd runs under systemd, as everything on the board does:
		// a process started here would not outlive the hand-over to systemd
		// (it releases the console, and the hangup ends the session). On
		// OpenWrt, under procd.
		if openwrt {
			service := unityboot.ProcdService("vCPE's health endpoint, out of Unity's firewall",
				unityboot.HealthdArgv(healthd, probe, checks), map[string]string{"UNITY_SOCKET": unityboot.OpenWrtSocket})
			if err := unityboot.WriteInitScript("/", "vcpe-healthd", service, unityboot.OpenWrtServiceStart); err != nil {
				return nil, err
			}
		} else if err := unityboot.WriteHealthdUnit(unityboot.HealthdUnitDir, unityboot.HealthdUnit(healthd, probe, checks)); err != nil {
			return nil, err
		}
		fmt.Printf("runtime-init-unity: vcpe-healthd service written (%s)\n", strings.Join(checks, ", "))
	}
	if webPort != 0 {
		// The published port reaches the health netns only.
		if plan.Health == "" {
			return nil, fmt.Errorf("UNITY_WEB_PORT is set, but the container has no health network to publish unity-web through")
		}
		if _, err := os.Stat(unityWeb); err != nil {
			return nil, fmt.Errorf("UNITY_WEB_PORT is set, but the image has no %s: rebuild localhost/unity-base from meta-rdk-container's unity-container-image with unity-web", unityWeb)
		}
		if openwrt {
			service := unityboot.ProcdService("unity-web for the host (config.web), out of Unity's firewall",
				unityboot.WebArgv(unityWeb, webPort), nil)
			if err := unityboot.WriteInitScript("/", "vcpe-unity-web", service, unityboot.OpenWrtServiceStart); err != nil {
				return nil, err
			}
		} else if err := unityboot.WriteUnit(unityboot.HealthdUnitDir, unityboot.WebUnitName, unityboot.WebUnit(unityWeb, webPort)); err != nil {
			return nil, err
		}
		fmt.Printf("runtime-init-unity: unity-web for the host written (port %d in netns %s)\n", webPort, unityboot.HealthNetns)
	}
	if err := unityboot.WriteLayers(unityboot.LayerDir, plan); err != nil {
		return nil, err
	}
	secrets := ""
	if len(plan.Secrets) > 0 {
		if err := unityboot.WriteSecrets(unityboot.SecretsDir, plan.Secrets); err != nil {
			return nil, err
		}
		secrets = unityboot.SecretsDir
	}
	if err := setRDKHostname(); err != nil {
		return nil, err
	}
	if openwrt {
		product, err := unityboot.OpenWrtProduct("/", os.Getenv("UNITY_PRODUCT"))
		if err != nil {
			return nil, err
		}
		uci := unityboot.UnitydUCI(unityboot.OpenWrtLayers(product), secrets, os.Getenv("UNITY_LOG"))
		if err := os.WriteFile(unityboot.UnitydConfig, []byte(uci), 0o644); err != nil {
			return nil, err
		}
		fmt.Printf("runtime-init-unity: %s written (product %s)\n", unityboot.UnitydConfig, product)
		return nil, nil
	}
	if secrets == "" {
		return nil, nil
	}
	return []string{"--secrets", secrets}, nil
}

// setRDKHostname names the container as the image's RDK-B configuration
// names the gateway, as the XB10's utopia does at boot (unityboot.RDKHostname):
// the kernel's hostname, /etc/hostname (which systemd reads), and the
// runtime's /etc/hosts entry for the container's own address. An image whose
// configuration names none keeps the runtime's name.
func setRDKHostname() error {
	name, err := unityboot.RDKHostname("/")
	if err != nil || name == "" {
		return err
	}
	old, err := os.Hostname()
	if err != nil {
		return err
	}
	if err := sethostname(name); err != nil {
		return fmt.Errorf("set the hostname to %s (%s): %w", name, unityboot.RDKSystemDefaults, err)
	}
	if err := os.WriteFile("/etc/hostname", []byte(name+"\n"), 0o644); err != nil {
		return err
	}
	if hosts, err := os.ReadFile("/etc/hosts"); err == nil {
		if renamed := unityboot.RenameHosts(string(hosts), old, name); renamed != string(hosts) {
			if err := os.WriteFile("/etc/hosts", []byte(renamed), 0o644); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	fmt.Printf("runtime-init-unity: hostname %s (was %s), from %s\n", name, old, unityboot.RDKSystemDefaults)
	return nil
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
