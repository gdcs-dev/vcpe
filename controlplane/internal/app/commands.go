package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/gdcs-dev/vcpe/controlplane/internal/app/wizard"
	"github.com/gdcs-dev/vcpe/controlplane/internal/daemon"
	"github.com/gdcs-dev/vcpe/controlplane/internal/hwsim"
	"github.com/gdcs-dev/vcpe/controlplane/internal/manifest"
	"github.com/gdcs-dev/vcpe/controlplane/internal/persist"
	"github.com/gdcs-dev/vcpe/controlplane/internal/planner"
	"github.com/gdcs-dev/vcpe/controlplane/internal/secrets"
	"github.com/gdcs-dev/vcpe/controlplane/internal/state"
	"github.com/gdcs-dev/vcpe/controlplane/internal/typeregistry"
	"gopkg.in/yaml.v3"
)

// osExecutable is a package-level variable so tests can inject a fake.
var osExecutable = os.Executable

// runPlan validates and resolves a manifest, reporting the intended deployment
// shape without mutating runtime resources or persisted state.
func runPlan(opts Options) (daemon.CommandResponse, error) {
	doc, err := manifest.Load(opts.ManifestPath)
	if err != nil {
		return daemon.CommandResponse{}, err
	}
	if err := Preflight(doc); err != nil {
		return daemon.CommandResponse{}, err
	}
	resolved, err := planner.Build(doc, nil)
	if err != nil {
		return daemon.CommandResponse{}, err
	}

	ps, err := persist.Open(opts.StateRoot)
	if err != nil {
		return daemon.CommandResponse{}, err
	}
	defer ps.Close()

	disruptive, reasons, err := classifyDisruptive(ps, doc)
	if err != nil {
		return daemon.CommandResponse{}, err
	}

	var b strings.Builder
	fmt.Fprintf(&b, "plan for deployment %q\n", doc.Metadata.Name)
	fmt.Fprintf(&b, "  networks: %d\n", len(resolved.Networks))
	fmt.Fprintf(&b, "  services: %d\n", len(resolved.Services))
	for _, w := range UnusedNetworkWarnings(doc) {
		fmt.Fprintf(&b, "  warning: %s\n", w)
	}
	if disruptive {
		b.WriteString("  disruptive: yes\n")
		for _, r := range reasons {
			fmt.Fprintf(&b, "    - %s\n", r)
		}
		if !opts.AllowDisruptive {
			b.WriteString("  (re-run apply with --allow-disruptive to proceed)\n")
		}
	} else {
		b.WriteString("  disruptive: no\n")
	}
	return daemon.CommandResponse{Message: strings.TrimRight(b.String(), "\n")}, nil
}

// runManifest dispatches vcpe manifest <subcommand>.
func runManifest(opts Options) (daemon.CommandResponse, error) {
	if len(opts.CommandArgs) == 0 {
		return daemon.CommandResponse{}, fmt.Errorf("manifest requires a subcommand; try `vcpe manifest list`")
	}
	switch opts.CommandArgs[0] {
	case "list":
		return runManifestList(opts)
	case "build":
		return runManifestBuild(opts)
	default:
		return daemon.CommandResponse{}, fmt.Errorf("unknown manifest subcommand %q; run `vcpe manifest --help`", opts.CommandArgs[0])
	}
}

// runService dispatches vcpe service <subcommand>.
func runService(opts Options) (daemon.CommandResponse, error) {
	if len(opts.CommandArgs) == 0 {
		return daemon.CommandResponse{}, fmt.Errorf("service requires a subcommand; try `vcpe service types`")
	}
	switch opts.CommandArgs[0] {
	case "types":
		return runServiceTypes(opts)
	default:
		return daemon.CommandResponse{}, fmt.Errorf("unknown service subcommand %q; run `vcpe service --help`", opts.CommandArgs[0])
	}
}

// runServiceTypes lists all registered service types. With --json it emits a
// structured JSON object; otherwise it prints a human-readable table.
func runServiceTypes(opts Options) (daemon.CommandResponse, error) {
	names := typeregistry.Registered()

	if opts.OutputJSON {
		type roleJSON struct {
			Role     string `json:"role"`
			Required bool   `json:"required"`
		}
		type typeJSON struct {
			Name              string     `json:"name"`
			Description       string     `json:"description"`
			DefaultPullPolicy string     `json:"defaultPullPolicy"`
			DefaultImage      string     `json:"defaultImage"`
			ExpectedRoles     []roleJSON `json:"expectedRoles"`
		}
		types := make([]typeJSON, 0, len(names))
		for _, name := range names {
			st, _ := typeregistry.Lookup(name)
			roles := make([]roleJSON, 0, len(st.ExpectedRoles()))
			for _, r := range st.ExpectedRoles() {
				roles = append(roles, roleJSON{Role: r.Role, Required: r.Required})
			}
			types = append(types, typeJSON{
				Name:              st.Type(),
				Description:       st.Description(),
				DefaultPullPolicy: st.DefaultImagePolicy(),
				DefaultImage:      st.DefaultImage(),
				ExpectedRoles:     roles,
			})
		}
		out := map[string]interface{}{"types": types}
		b, err := json.Marshal(out)
		if err != nil {
			return daemon.CommandResponse{}, fmt.Errorf("marshal service types: %w", err)
		}
		return daemon.CommandResponse{Message: string(b)}, nil
	}

	if len(names) == 0 {
		return daemon.CommandResponse{Message: "no service types registered"}, nil
	}

	// Build aligned table: NAME  PULL_POLICY  DESCRIPTION
	const minPad = 2
	maxName, maxPolicy := len("NAME"), len("PULL_POLICY")
	for _, name := range names {
		if len(name) > maxName {
			maxName = len(name)
		}
		st, _ := typeregistry.Lookup(name)
		if len(st.DefaultImagePolicy()) > maxPolicy {
			maxPolicy = len(st.DefaultImagePolicy())
		}
	}
	colName := maxName + minPad
	colPolicy := maxPolicy + minPad

	var b strings.Builder
	fmt.Fprintf(&b, "%-*s%-*s%s\n", colName, "NAME", colPolicy, "PULL_POLICY", "DESCRIPTION")
	for _, name := range names {
		st, _ := typeregistry.Lookup(name)
		fmt.Fprintf(&b, "%-*s%-*s%s\n", colName, name, colPolicy, st.DefaultImagePolicy(), st.Description())
	}
	return daemon.CommandResponse{Message: strings.TrimRight(b.String(), "\n")}, nil
}

// runManifestBuild runs the interactive manifest builder wizard.
func runManifestBuild(opts Options) (daemon.CommandResponse, error) {
	path, err := wizard.Run(context.Background(), wizard.Opts{
		ExistingPath: opts.ManifestPath,
		OutputPath:   opts.OutputPath,
	})
	if err != nil {
		return daemon.CommandResponse{}, err
	}
	return daemon.CommandResponse{Message: "manifest written to " + path}, nil
}

// runManifestList discovers and prints all available manifest files.
func runManifestList(opts Options) (daemon.CommandResponse, error) {
	dirs := manifest.SearchDirs(osExecutable)
	entries, err := manifest.FindAll(dirs)
	if err != nil {
		return daemon.CommandResponse{}, fmt.Errorf("manifest discovery: %w", err)
	}

	if opts.OutputJSON {
		type entry struct {
			Name        string `json:"name"`
			Path        string `json:"path"`
			Description string `json:"description"`
		}
		out := make([]entry, len(entries))
		for i, e := range entries {
			out[i] = entry{Name: e.Name, Path: e.Path, Description: e.Description}
		}
		b, err := json.Marshal(out)
		if err != nil {
			return daemon.CommandResponse{}, fmt.Errorf("marshal manifest list: %w", err)
		}
		return daemon.CommandResponse{Message: string(b)}, nil
	}

	if len(entries) == 0 {
		return daemon.CommandResponse{Message: "no manifests found in search path"}, nil
	}

	// Build aligned table: NAME  PATH  DESCRIPTION
	const minPad = 2
	maxName, maxPath := len("NAME"), len("PATH")
	for _, e := range entries {
		if len(e.Name) > maxName {
			maxName = len(e.Name)
		}
		if len(e.Path) > maxPath {
			maxPath = len(e.Path)
		}
	}
	colName := maxName + minPad
	colPath := maxPath + minPad

	var b strings.Builder
	fmt.Fprintf(&b, "%-*s%-*s%s\n", colName, "NAME", colPath, "PATH", "DESCRIPTION")
	for _, e := range entries {
		desc := e.Description
		if desc == "" {
			desc = "(no description)"
		}
		fmt.Fprintf(&b, "%-*s%-*s%s\n", colName, e.Name, colPath, e.Path, desc)
	}
	return daemon.CommandResponse{Message: strings.TrimRight(b.String(), "\n")}, nil
}

// runList enumerates all known deployments in the state store.
func runList(opts Options) (daemon.CommandResponse, error) {
	ps, err := persist.Open(opts.StateRoot)
	if err != nil {
		return daemon.CommandResponse{}, err
	}
	defer ps.Close()

	names, err := ps.ListKnownDeployments()
	if err != nil {
		return daemon.CommandResponse{}, err
	}

	if opts.OutputJSON {
		type listJSON struct {
			Deployments []string `json:"deployments"`
		}
		out := listJSON{Deployments: names}
		if out.Deployments == nil {
			out.Deployments = []string{}
		}
		b, err := json.Marshal(out)
		if err != nil {
			return daemon.CommandResponse{}, fmt.Errorf("marshal list output: %w", err)
		}
		return daemon.CommandResponse{Message: string(b)}, nil
	}

	if len(names) == 0 {
		return daemon.CommandResponse{Message: "no deployments"}, nil
	}
	return daemon.CommandResponse{Message: strings.Join(names, "\n")}, nil
}

// runDown tears down a deployment selected by --name (or --manifest, from which
// the name is read). If neither is given and exactly one deployment exists it is
// selected automatically. If multiple deployments exist the names are listed and
// the user is asked to re-run with --name.
func runDown(opts Options) (daemon.CommandResponse, error) {
	lock, err := state.AcquireWriterLock(opts.StateRoot)
	if err != nil {
		return daemon.CommandResponse{}, err
	}
	defer lock.Release()

	ps, err := persist.Open(opts.StateRoot)
	if err != nil {
		return daemon.CommandResponse{}, err
	}
	defer ps.Close()

	// Derive the deployment name from --manifest when --name was not given.
	if opts.Name == "" && opts.ManifestPath != "" {
		doc, err := manifest.Load(opts.ManifestPath)
		if err != nil {
			return daemon.CommandResponse{}, fmt.Errorf("read manifest: %w", err)
		}
		opts.Name = doc.Metadata.Name
	}

	if opts.Name == "" {
		names, err := ps.ListKnownDeployments()
		if err != nil {
			return daemon.CommandResponse{}, err
		}
		switch len(names) {
		case 0:
			return daemon.CommandResponse{}, fmt.Errorf("no active deployments")
		case 1:
			opts.Name = names[0]
		default:
			return daemon.CommandResponse{}, fmt.Errorf(
				"multiple deployments active; specify one with --name:\n  %s",
				strings.Join(names, "\n  "),
			)
		}
	}

	exists, err := ps.CustomerExists(opts.Name)
	if err != nil {
		return daemon.CommandResponse{}, err
	}
	if !exists {
		return daemon.CommandResponse{}, fmt.Errorf("unknown deployment %q", opts.Name)
	}

	// Derive service names from the last desired snapshot so compose.Down
	// targets the exact projects that were brought up.
	serviceNames, err := serviceNamesFromSnapshot(ps, opts.Name)
	if err != nil {
		return daemon.CommandResponse{}, err
	}
	var previous manifest.Document
	if raw, exists, err := ps.LatestDesiredSnapshot(opts.Name); err != nil {
		return daemon.CommandResponse{}, err
	} else if exists {
		if err := yaml.Unmarshal(raw, &previous); err != nil {
			return daemon.CommandResponse{}, fmt.Errorf("decode deployment RF snapshot %s: %w", opts.Name, err)
		}
	}

	opID, err := ps.StartOperation(opts.Command, "")
	if err != nil {
		return daemon.CommandResponse{}, err
	}

	if !skipRuntime() {
		radios, err := ps.ListWirelessRadios(opts.Name)
		if err != nil {
			_ = ps.FinishOperation(opID, "failed", err.Error())
			return daemon.CommandResponse{}, err
		}
		// Release radios while their containers still run. The manager finds a
		// radio only in the live namespace it recorded or in the machine
		// namespace. A stopped container's namespace can outlive the container
		// for minutes (sockets and other references keep it until the kernel
		// frees it), hiding the radio: a release then reports it already
		// absent and drops the record, and the PHY later reappears in the
		// machine namespace, untracked, with all its interfaces.
		var manager wirelessRadioManager
		if len(radios) > 0 {
			manager, err = newWirelessManager(context.Background())
			if err != nil {
				_ = ps.FinishOperation(opID, "failed", err.Error())
				return daemon.CommandResponse{}, err
			}
			if err := releaseDeploymentRadios(context.Background(), ps, opts.Name, manager); err != nil {
				_ = ps.FinishOperation(opID, "failed", err.Error())
				return daemon.CommandResponse{}, err
			}
		}
		if err := teardownComposeLifecycle(context.Background(), opts.StateRoot, opts.Name, serviceNames); err != nil {
			_ = ps.FinishOperation(opID, "failed", err.Error())
			return daemon.CommandResponse{}, err
		}
		if err := secrets.RemoveDeploymentCredentials(opts.StateRoot, opts.Name); err != nil {
			_ = ps.FinishOperation(opID, "failed", err.Error())
			return daemon.CommandResponse{}, err
		}
		if manager != nil {
			// Delete any of this deployment's radios already back in the
			// machine namespace without a record, such as one a container
			// that had stopped before this teardown left behind.
			names := make([]string, 0, len(radios))
			for _, radio := range radios {
				names = append(names, radio.ManagerName)
			}
			if err := reclaimOrphanedRadios(context.Background(), manager, names); err != nil {
				_ = ps.FinishOperation(opID, "failed", err.Error())
				return daemon.CommandResponse{}, err
			}
		}
		// Remove Podman networks after all containers are stopped. Failures are
		// best-effort — a warning is logged and teardown continues.
		teardownNetworks(context.Background(), ps, opts.Name, newNetworkProvisioner())
	} else if err := secrets.RemoveDeploymentCredentials(opts.StateRoot, opts.Name); err != nil {
		_ = ps.FinishOperation(opID, "failed", err.Error())
		return daemon.CommandResponse{}, err
	}
	if !skipRuntime() {
		plans, err := rfBaselinePlansAfterDown(ps, opts.Name)
		if err == nil {
			err = reconcileRFAfterDown(context.Background(), plans, len(previous.Spec.WirelessScenarios) > 0, newRFBaselineInstaller(), newHWSIMClient)
		}
		if err != nil {
			_ = ps.FinishOperation(opID, "failed", err.Error())
			return daemon.CommandResponse{}, fmt.Errorf("reconcile RF after down %s: %w", opts.Name, err)
		}
	}

	if err := ps.DeleteWirelessRadios(opts.Name); err != nil {
		_ = ps.FinishOperation(opID, "failed", err.Error())
		return daemon.CommandResponse{}, err
	}
	if err := ps.ReleaseWirelessGroup(opts.Name); err != nil {
		_ = ps.FinishOperation(opID, "failed", err.Error())
		return daemon.CommandResponse{}, err
	}
	if err := ps.ReplaceCustomerLeases(opts.Name, nil); err != nil {
		_ = ps.FinishOperation(opID, "failed", err.Error())
		return daemon.CommandResponse{}, err
	}
	if err := ps.DeleteDeploymentSnapshot(opts.Name); err != nil {
		_ = ps.FinishOperation(opID, "failed", err.Error())
		return daemon.CommandResponse{}, err
	}
	// Clear persisted replica counts so a future apply starts fresh.
	_ = ps.DeleteReplicaCounts(opts.Name)
	_ = ps.DeletePendingCredentialRecreate(opts.Name)
	if err := ps.DeleteHealthEndpoints(opts.Name); err != nil {
		_ = ps.FinishOperation(opID, "failed", err.Error())
		return daemon.CommandResponse{}, err
	}
	if err := ps.FinishOperation(opID, "succeeded", "deployment torn down"); err != nil {
		return daemon.CommandResponse{}, err
	}
	return daemon.CommandResponse{Message: fmt.Sprintf("tore down deployment %q (operation %s)", opts.Name, opID)}, nil
}

func releaseDeploymentRadios(ctx context.Context, store *persist.Store, deployment string, manager wirelessRadioManager) error {
	if store == nil || manager == nil {
		return fmt.Errorf("wireless release requires a store and manager")
	}
	radios, err := store.ListWirelessRadios(deployment)
	if err != nil {
		return err
	}
	for _, radio := range radios {
		if _, err := manager.Release(ctx, radio.ManagerName); err != nil && !hwsim.IsErrorCode(err, "not_managed") {
			_ = store.UpdateWirelessRadioStatus(deployment, radio.ManagerName, "release-failed: "+err.Error())
			return fmt.Errorf("release wireless radio %s: %w", radio.ManagerName, err)
		}
	}
	return nil
}

// serviceNamesFromSnapshot returns the ordered service names from the latest
// desired snapshot for a deployment. Falls back to an empty slice so the caller
// can proceed even if no snapshot is recorded yet.
func serviceNamesFromSnapshot(ps *persist.Store, name string) ([]string, error) {
	raw, ok, err := ps.LatestDesiredSnapshot(name)
	if err != nil || !ok {
		return nil, err
	}
	var doc manifest.Document
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse snapshot for %q: %w", name, err)
	}
	names := make([]string, 0, len(doc.Spec.Services))
	for _, svc := range doc.Spec.Services {
		if svc.Name != "" {
			names = append(names, svc.Name)
		}
	}
	return names, nil
}
