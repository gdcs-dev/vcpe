package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/gdcs-dev/vcpe/controlplane/internal/backend/podman"
	"github.com/gdcs-dev/vcpe/controlplane/internal/compose"
	"github.com/gdcs-dev/vcpe/controlplane/internal/daemon"
	"github.com/gdcs-dev/vcpe/controlplane/internal/hostnet"
	"github.com/gdcs-dev/vcpe/controlplane/internal/hwsim"
	"github.com/gdcs-dev/vcpe/controlplane/internal/image"
	"github.com/gdcs-dev/vcpe/controlplane/internal/ipam"
	"github.com/gdcs-dev/vcpe/controlplane/internal/manifest"
	"github.com/gdcs-dev/vcpe/controlplane/internal/observability"
	"github.com/gdcs-dev/vcpe/controlplane/internal/persist"
	"github.com/gdcs-dev/vcpe/controlplane/internal/plan"
	"github.com/gdcs-dev/vcpe/controlplane/internal/planner"
	"github.com/gdcs-dev/vcpe/controlplane/internal/render"
	"github.com/gdcs-dev/vcpe/controlplane/internal/rfmedium"
	"github.com/gdcs-dev/vcpe/controlplane/internal/runtimeinit/contract"
	"github.com/gdcs-dev/vcpe/controlplane/internal/secrets"
	"github.com/gdcs-dev/vcpe/controlplane/internal/state"
	"github.com/gdcs-dev/vcpe/controlplane/internal/typeregistry"
	"github.com/gdcs-dev/vcpe/controlplane/internal/types/genericcontainer"
	"gopkg.in/yaml.v3"
)

// failPhase reports whether the named phase is configured to fail via
// VCPE_FAIL_PHASE. It exists so integration tests can deterministically drive
// rollback paths without a Podman runtime.
func failPhase(name string) bool {
	return os.Getenv("VCPE_FAIL_PHASE") == name
}

// runApply executes the full reconcile pipeline for a v1 manifest. It is the
// single mutating path; phases are journaled. A failure before the compose
// lifecycle phase begins triggers a bounded reverse-order rollback of IPAM/
// state; a failure at or after that point preserves persisted state instead,
// since containers may have already been (partially) created, so `vcpe down`
// can still find and tear the deployment down.
func runApply(opts Options) (daemon.CommandResponse, error) {
	if opts.ManifestPath == "" {
		return daemon.CommandResponse{}, fmt.Errorf("apply requires --manifest <path>")
	}

	doc, err := manifest.Load(opts.ManifestPath)
	if err != nil {
		return daemon.CommandResponse{}, err
	}
	if err := Preflight(doc); err != nil {
		return daemon.CommandResponse{}, err
	}
	if !skipRuntime() {
		if err := requirePinnedMeshGatewayImages(doc); err != nil {
			return daemon.CommandResponse{}, err
		}
	}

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

	name := doc.Metadata.Name

	// Active-deployment cap: count distinct active deployments and reject a new
	// one that would exceed maxActiveDeployments.
	if err := enforceActiveDeploymentCap(ps, doc); err != nil {
		return daemon.CommandResponse{}, err
	}

	resolved, err := planner.Build(doc, previousReplicaCounts(ps, doc.Metadata.Name, doc.Spec.Services))
	if err != nil {
		return daemon.CommandResponse{}, err
	}
	var previousDesired manifest.Document
	previousDesiredRaw, hasPreviousDesired, err := ps.LatestDesiredSnapshot(name)
	if err != nil {
		return daemon.CommandResponse{}, err
	}
	if hasPreviousDesired {
		// An undecodable snapshot is treated as no snapshot, and said so:
		// every wireless network then counts as new, so its credentials are
		// rewritten and the services using them recreated.
		if err := yaml.Unmarshal(previousDesiredRaw, &previousDesired); err != nil {
			fmt.Fprintf(os.Stderr, "warn: previous desired snapshot of %q is unreadable (%v); treating every wireless network as new\n", name, err)
			previousDesired, hasPreviousDesired = manifest.Document{}, false
		}
	}
	// Guard: disruptive changes (CIDR modifications) are blocked unless the
	// operator explicitly opts in with --allow-disruptive.
	disruptive, reasons, err := classifyDisruptive(ps, doc)
	if err != nil {
		return daemon.CommandResponse{}, err
	}
	if disruptive && !opts.AllowDisruptive {
		return daemon.CommandResponse{}, fmt.Errorf("apply blocked: disruptive changes detected (%s); re-run with --allow-disruptive to proceed", strings.Join(reasons, "; "))
	}
	if !skipRuntime() {
		if err := ensureMacAdapters(context.Background(), doc, opts.AllowDisruptive); err != nil {
			return daemon.CommandResponse{}, fmt.Errorf("apply blocked: %w", err)
		}
	}

	opID, err := ps.StartOperation("apply", opts.ManifestPath)
	if err != nil {
		return daemon.CommandResponse{}, err
	}

	secretValues, err := secrets.Resolve(doc.Spec.Secrets)
	if err != nil {
		_ = ps.FinishOperation(opID, "failed", "secret resolution failed")
		return daemon.CommandResponse{}, err
	}
	if err := secrets.ValidateWirelessPassphrases(doc.Spec.WirelessNetworks, secretValues); err != nil {
		_ = ps.FinishOperation(opID, "failed", "wireless credential validation failed")
		return daemon.CommandResponse{}, err
	}
	if err := secrets.ValidateMeshPassphrases(doc.Spec.Services, secretValues); err != nil {
		_ = ps.FinishOperation(opID, "failed", "mesh credential validation failed")
		return daemon.CommandResponse{}, err
	}

	ctx := context.Background()
	allocated := false
	var rollbackWireless func() error
	var obsoleteRadios []persist.WirelessRadio
	// livePodmanState becomes true once the compose-lifecycle phase begins, the
	// point after which a failure may leave real containers/networks running.
	// From that point on, fail() must not erase persisted state (IPAM leases,
	// desired snapshot, health endpoints) — doing so would strand any
	// partially-created resources with no record for `vcpe down` to find and
	// tear down. Failures before that point are rolled back as before, since
	// nothing has touched Podman yet.
	livePodmanState := false
	createdCredentialNetworks := []string{}
	createdCredentialMeshes := []string{}
	fail := func(phase string, cause error) (daemon.CommandResponse, error) {
		cause = secrets.RedactError(cause, secretValues)
		_ = ps.RecordPhase(opID, phase, "failed", cause.Error())
		if livePodmanState {
			_ = ps.RecordPhase(opID, "rollback", "skipped", "compose lifecycle may have partially applied; state preserved so `vcpe down --name "+name+"` can tear it down")
		} else if allocated {
			if cleanupErr := cleanupCreatedWirelessCredentials(opts.StateRoot, name, createdCredentialNetworks); cleanupErr != nil {
				cause = errors.Join(cause, fmt.Errorf("rollback wireless credentials: %w", cleanupErr))
			}
			if cleanupErr := cleanupCreatedMeshCredentials(opts.StateRoot, name, createdCredentialMeshes); cleanupErr != nil {
				cause = errors.Join(cause, fmt.Errorf("rollback mesh credentials: %w", cleanupErr))
			}
			if rollbackWireless != nil {
				if rollbackErr := rollbackWireless(); rollbackErr != nil {
					cause = errors.Join(cause, fmt.Errorf("rollback wireless ownership: %w", rollbackErr))
				}
			}
			rollback(ps, opID, name)
		}
		_ = ps.FinishOperation(opID, "failed", cause.Error())
		observability.Log(observability.Event{Level: "ERROR", OperationID: opID, CustomerID: name, Phase: phase, Result: "failed", Message: cause.Error()})
		if livePodmanState {
			return daemon.CommandResponse{}, fmt.Errorf("apply %s: %s phase failed: %w (some containers may already be running; run `vcpe down --name %s` to tear it down)", name, phase, cause, name)
		}
		return daemon.CommandResponse{}, fmt.Errorf("apply %s: %s phase failed: %w", name, phase, cause)
	}

	// Phase: host-network preflight.
	intents := hostIntents(resolved)
	if os.Getenv("VCPE_SKIP_HOSTNET_PREFLIGHT") != "1" {
		if err := hostnet.New().Preflight(intents); err != nil {
			return fail("preflight", err)
		}
	}
	if failPhase("preflight") {
		return fail("preflight", fmt.Errorf("VCPE_FAIL_PHASE=preflight"))
	}
	_ = ps.RecordPhase(opID, "preflight", "succeeded", fmt.Sprintf("%d host-network intent(s)", len(intents)))

	// Phase: image lifecycle.
	if failPhase("images") {
		return fail("images", fmt.Errorf("VCPE_FAIL_PHASE=images"))
	}
	imgMgr := image.New(newImageBackend(""))
	if _, err := imgMgr.EnsureForApply(ctx, doc); err != nil && !skipRuntime() {
		return fail("images", err)
	}
	if !skipRuntime() {
		if err := verifyMeshGatewayImages(ctx, doc, newMeshGatewayImageVerifier()); err != nil {
			return fail("images", err)
		}
		if err := preflightWirelessForApply(ctx, ps, doc, resolved, newHWSIMClient, newRFBaselineInstaller()); err != nil {
			return fail("preflight", err)
		}
	}
	_ = ps.RecordPhase(opID, "images", "succeeded", "image lifecycle resolved")

	// Phase: IPAM allocation. This is the first persistent mutation; failures
	// after this point roll back the leases.
	conflicts, err := ipam.NewStore(ps).CheckConflicts(name, doc.Spec.Networks)
	if err != nil {
		return fail("allocation", err)
	}
	if err := ipam.NewStore(ps).Apply(name, doc.Spec.Networks); err != nil {
		return fail("allocation", err)
	}
	allocated = true
	if err := ipam.AllocateInterfaces(&resolved); err != nil {
		return fail("allocation", err)
	}
	rollbackWireless, obsoleteRadios, err = prepareWirelessOwnership(ps, &resolved)
	if err != nil {
		return fail("allocation", err)
	}
	if failPhase("allocation") {
		return fail("allocation", fmt.Errorf("VCPE_FAIL_PHASE=allocation"))
	}
	_ = ps.RecordPhase(opID, "allocation", "succeeded", fmt.Sprintf("%v", conflicts))

	// Save the desired snapshot as soon as real allocation happens, not only on
	// full apply success, so a later-phase failure still leaves `vcpe down`/
	// `vcpe list` able to identify and tear down this deployment.
	manifestRaw, _ := os.ReadFile(opts.ManifestPath)
	if err := ps.SaveDesiredSnapshot(name, manifestRaw); err != nil {
		return fail("allocation", err)
	}

	healthPorts, err := reserveHealthPorts(ps, resolved)
	if err != nil {
		return fail("health-endpoints", err)
	}
	_ = ps.RecordPhase(opID, "health-endpoints", "succeeded", "health endpoint ports reserved")

	// Phase: render typed artifacts.
	if failPhase("render") {
		return fail("render", fmt.Errorf("VCPE_FAIL_PHASE=render"))
	}
	if err := renderAll(ctx, opts.StateRoot, opID, resolved, healthPorts); err != nil {
		return fail("render", err)
	}
	_ = ps.RecordPhase(opID, "render", "succeeded", "typed artifacts rendered")

	// Phase: runtime-init contract generation + verification per service.
	contracts := contract.BuildForDeployment(opID, resolved)
	if err := writeStartupContracts(opts.StateRoot, opID, name, contracts); err != nil {
		return fail("runtime-init", err)
	}
	for _, svcName := range sortedKeys(contracts) {
		if err := contract.Validate(contracts[svcName]); err != nil {
			return fail("runtime-init", fmt.Errorf("service %s: %w", svcName, err))
		}
		_ = ps.RecordPhase(opID, "runtime-init:"+svcName, "succeeded", "startup contract generated")
	}
	if failPhase("runtime-init-verify") {
		return fail("runtime-init-verify", fmt.Errorf("VCPE_FAIL_PHASE=runtime-init-verify"))
	}
	_ = ps.RecordPhase(opID, "runtime-init-verify", "succeeded", "startup contracts verified")

	credentialChanges, err := prepareWirelessCredentials(opts.StateRoot, previousDesired, hasPreviousDesired, doc, resolved, secretValues)
	createdCredentialNetworks = credentialChanges.CreatedNetworks
	createdCredentialMeshes = credentialChanges.CreatedMeshIDs
	if err != nil {
		return fail("credentials", err)
	}
	if failPhase("credentials") {
		return fail("credentials", fmt.Errorf("VCPE_FAIL_PHASE=credentials"))
	}
	pendingServices, err := ps.PendingCredentialRecreate(name)
	if err != nil {
		return fail("credentials", err)
	}
	for _, service := range pendingServices {
		credentialChanges.ForceRecreate[service] = true
	}
	forcedServices := sortedTrueKeys(credentialChanges.ForceRecreate)
	if len(forcedServices) > 0 {
		if err := ps.SetPendingCredentialRecreate(name, forcedServices); err != nil {
			return fail("credentials", err)
		}
	}
	_ = ps.RecordPhase(opID, "credentials", "succeeded", fmt.Sprintf("%d service(s) require credential recreation", len(forcedServices)))

	// Phase: compose lifecycle. Beyond this point a failure may leave real
	// containers/networks created, so fail() stops rolling back persisted state.
	livePodmanState = true
	if failPhase("lifecycle") {
		return fail("lifecycle", fmt.Errorf("VCPE_FAIL_PHASE=lifecycle"))
	}
	if !skipRuntime() {
		if err := applyComposeLifecycle(ctx, opts.StateRoot, opID, resolved, credentialChanges.ForceRecreate); err != nil {
			return fail("lifecycle", err)
		}
	}
	_ = ps.RecordPhase(opID, "lifecycle", "succeeded", "compose lifecycle applied")
	if err := secrets.RemoveObsoleteWirelessCredentials(opts.StateRoot, name, desiredPersonalWirelessNetworks(doc)); err != nil {
		return fail("credentials-cleanup", err)
	}
	if err := secrets.RemoveObsoleteMeshCredentials(opts.StateRoot, name, desiredMeshIDs(doc)); err != nil {
		return fail("credentials-cleanup", err)
	}

	// Phase: late-attach wireless radios after target containers are running.
	if failPhase("wireless") {
		return fail("wireless", fmt.Errorf("VCPE_FAIL_PHASE=wireless"))
	}
	if !skipRuntime() && (radioCount(resolved) > 0 || len(obsoleteRadios) > 0) {
		client, err := newWirelessManager(ctx)
		if err != nil {
			return fail("wireless", err)
		}
		if err := reconcileWireless(ctx, ps, resolved, obsoleteRadios, client, newContainerPIDInspector()); err != nil {
			return fail("wireless", err)
		}
		if err := garbageCollectWireless(ctx, ps, client); err != nil {
			return fail("wireless", err)
		}
	}
	_ = ps.RecordPhase(opID, "wireless", "succeeded", fmt.Sprintf("%d radio(s) reconciled", radioCount(resolved)))
	if !skipRuntime() {
		inspector := newWirelessReadinessInspector()
		if err := waitForGatewayVAPs(ctx, resolved, inspector); err != nil {
			return fail("wireless-vaps", err)
		}
		_ = ps.RecordPhase(opID, "wireless-vaps", "succeeded", "all declared VAPs are ready")
		if err := waitForGatewayMeshes(ctx, resolved, inspector); err != nil {
			return fail("wireless-mesh", err)
		}
		_ = ps.RecordPhase(opID, "wireless-mesh", "succeeded", "all declared mesh peers are ready")
		if err := waitForWirelessAuthentication(ctx, resolved, inspector); err != nil {
			return fail("wireless-authentication", err)
		}
		if err := waitForRemoteMeshDHCP(ctx, resolved, inspector); err != nil {
			return fail("wireless-mesh-dhcp", err)
		}
	}
	_ = ps.RecordPhase(opID, "wireless-authentication", "succeeded", "personal wireless stations are ready")

	// Persist the applied replica count per service so future applies can
	// compute a delta instead of unconditionally re-deploying all replicas.
	for _, svc := range resolved.Services {
		if err := ps.SetReplicaCount(name, svc.Name, svc.Replicas); err != nil {
			return fail("record", fmt.Errorf("persist replica count for %s: %w", svc.Name, err))
		}
	}
	if err := ps.DeletePendingCredentialRecreate(name); err != nil {
		return fail("record", err)
	}

	if err := ps.FinishOperation(opID, "succeeded", "apply converged"); err != nil {
		return daemon.CommandResponse{}, err
	}
	observability.Log(observability.Event{OperationID: opID, CustomerID: name, Phase: "operation", Result: "succeeded", Message: "apply converged"})

	return daemon.CommandResponse{Message: fmt.Sprintf("applied deployment %q (operation %s)", name, opID)}, nil
}

func sortedTrueKeys(values map[string]bool) []string {
	keys := []string{}
	for key, value := range values {
		if value {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// rollback reverses the allocation phase. The journal/operation semantics are
// preserved from the existing engine; only the deployment key (metadata.name)
// changed.
func rollback(ps *persist.Store, opID, name string) {
	_ = ps.ReplaceCustomerLeases(name, nil)
	_ = ps.DeleteHealthEndpoints(name)
	_ = ps.DeleteDeploymentSnapshot(name)
	_ = ps.RecordPhase(opID, "rollback", "succeeded", "reverted allocation")
}

// removeIndexedOrphans removes containers from a compose project whose service
// label matches "{serviceName}-{n}" (e.g., bng-1, bng-2). These are orphaned
// from a previous broken deploy that incorrectly applied indexed naming to
// curated services. podman-compose exits 1 with a "missing services" warning
// when it encounters such containers, even without --remove-orphans.
// Failures are silently ignored — best-effort cleanup only.
func removeIndexedOrphans(projectName, serviceName string) {
	re := regexp.MustCompile(`^` + regexp.QuoteMeta(serviceName) + `-\d+$`)

	// List container IDs and their com.docker.compose.service label.
	out, err := exec.Command("podman", "ps", "-a",
		"--filter", "label=com.docker.compose.project="+projectName,
		"--format", "{{.ID}} {{index .Labels \"com.docker.compose.service\"}}",
	).Output()
	if err != nil || len(out) == 0 {
		return
	}
	var toRemove []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), " ", 2)
		if len(parts) == 2 && re.MatchString(parts[1]) {
			toRemove = append(toRemove, parts[0])
		}
	}
	if len(toRemove) > 0 {
		args := append([]string{"rm", "-f"}, toRemove...)
		_ = exec.Command("podman", args...).Run()
	}
}

// previousReplicaCounts reads the persisted replica counts for all services in
// a deployment, returning a map of service name → previous count. Services with
// no prior apply return 0.
func previousReplicaCounts(ps *persist.Store, deployment string, services []manifest.Service) map[string]int {
	counts := make(map[string]int, len(services))
	for _, svc := range services {
		n, err := ps.GetReplicaCount(deployment, svc.Name)
		if err != nil {
			n = 0 // fallback: treat as no prior apply
		}
		counts[svc.Name] = n
	}
	return counts
}

// enforceActiveDeploymentCap rejects a new deployment that would exceed
// spec.maxActiveDeployments distinct active metadata.name values.
func enforceActiveDeploymentCap(ps *persist.Store, doc manifest.Document) error {
	cap := doc.Spec.MaxActiveDeployments
	if cap <= 0 {
		return nil
	}
	known, err := ps.CountKnownCustomers()
	if err != nil {
		return err
	}
	exists, err := ps.CustomerExists(doc.Metadata.Name)
	if err != nil {
		return err
	}
	if !exists && known+1 > cap {
		return fmt.Errorf("applying deployment %q would exceed maxActiveDeployments %d (currently %d active)", doc.Metadata.Name, cap, known)
	}
	return nil
}

// hostIntents derives host-network intents from the resolved networks.
func hostIntents(dep plan.Deployment) []hostnet.Intent {
	intents := make([]hostnet.Intent, 0, len(dep.Networks))
	for _, n := range dep.Networks {
		// macvlan/ipvlan bypass the host network stack; NAT/firewall rules
		// on the host do not apply to traffic on non-bridge networks.
		requiresNAT := n.NAT
		requiresFirewall := n.Firewall
		if n.Driver != "" && n.Driver != "bridge" {
			requiresNAT = false
			requiresFirewall = false
		}
		intents = append(intents, hostnet.Intent{
			Role:             n.Role,
			Bridge:           n.Bridge,
			RequiresNAT:      requiresNAT,
			RequiresFirewall: requiresFirewall,
		})
	}
	return intents
}

// renderAll dispatches each service to its registered renderer, writes every
// artifact to <opArtifactsDir>/runtime/<serviceName>/<key>, and mirrors a copy
// to the deployment artifacts dir so the env files survive beyond the operation.
func renderAll(ctx context.Context, stateRoot, opID string, dep plan.Deployment, healthPorts map[string]map[int]int) error {
	opDir := state.OperationArtifactsDir(stateRoot, opID)
	depDir := state.DeploymentArtifactsDir(stateRoot, dep.Name)
	for _, svc := range dep.Services {
		if len(svc.Instances) == 0 {
			continue
		}
		st, ok := typeregistry.Lookup(svc.Type)
		if !ok {
			return fmt.Errorf("service %q has unregistered type %q", svc.Name, svc.Type)
		}
		result, err := st.Renderer().Render(ctx, render.Input{
			Deployment:              dep,
			Service:                 svc,
			HealthPorts:             healthPorts[svc.Name],
			WirelessCredentialFiles: wirelessCredentialFiles(stateRoot, dep, svc),
		})
		if err != nil {
			return fmt.Errorf("render service %q: %w", svc.Name, err)
		}
		producedKeys := map[string]bool{}
		for _, artifact := range result.Artifacts {
			producedKeys[artifact.Key] = true
			if artifact.Key == "vcpe-healthd.required" {
				if err := stageGenericHealthd(opDir, depDir, svc.Name); err != nil {
					return err
				}
				continue
			}
			for _, base := range []string{opDir, depDir} {
				dst := filepath.Join(base, "runtime", svc.Name, artifact.Key)
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					return fmt.Errorf("mkdir %s: %w", filepath.Dir(dst), err)
				}
				if err := os.WriteFile(dst, []byte(artifact.Content), 0o644); err != nil {
					return fmt.Errorf("write artifact %s: %w", dst, err)
				}
			}
		}
		// Remove stale compose.yaml from the deployment state when the renderer
		// no longer produces one (e.g. a service migrated from generic-container
		// to a curated type). Without this, teardown picks up the old file and
		// runs the wrong compose project.
		if !producedKeys["compose.yaml"] {
			stale := filepath.Join(depDir, "runtime", svc.Name, "compose.yaml")
			_ = os.Remove(stale)
		}
	}
	return nil
}

func wirelessCredentialFiles(stateRoot string, dep plan.Deployment, svc plan.Service) map[string]render.SecretFileHandle {
	handles := map[string]render.SecretFileHandle{}
	addProfile := func(profileName string) {
		if _, exists := handles[profileName]; exists {
			return
		}
		wireless := dep.WirelessNetwork(profileName)
		if wireless == nil || !isPersonalWireless(wireless.Security) {
			return
		}
		handles[profileName] = render.SecretFileHandle{
			HostPath:      secrets.WirelessCredentialPath(stateRoot, dep.Name, profileName),
			ContainerPath: secrets.WirelessCredentialContainerPath(profileName),
		}
	}
	for _, instance := range svc.Instances {
		for _, radio := range instance.Radios {
			if radio.Mesh != nil {
				meshID := radio.Mesh.ID
				handles["mesh:"+meshID] = render.SecretFileHandle{
					HostPath:      secrets.MeshCredentialPath(stateRoot, dep.Name, meshID),
					ContainerPath: secrets.MeshCredentialContainerPath(meshID),
				}
			}
			addProfile(radio.Network)
			for _, vap := range radio.VAPs {
				addProfile(vap.Network)
			}
		}
	}
	return handles
}

func healthNetworkName(deployment string) string {
	return deployment + "-00-health"
}

func healthNetworkRequired(dep plan.Deployment) (bool, error) {
	for _, svc := range dep.Services {
		required, err := serviceNeedsPrivateHealthNetwork(dep, svc)
		if err != nil {
			return false, err
		}
		if required {
			return true, nil
		}
	}
	return false, nil
}

func serviceNeedsPrivateHealthNetwork(dep plan.Deployment, svc plan.Service) (bool, error) {
	requiresHealth, err := serviceHealthTransportRequired(svc)
	if err != nil || !requiresHealth {
		return false, err
	}
	for _, iface := range svc.Instances[0].Interfaces {
		network := dep.Network(iface.Role)
		if network != nil && network.IPAMDriver != "none" {
			return false, nil
		}
	}
	return true, nil
}

// serviceHealthTransportRequired reports whether every instance of svc
// receives a reserved health endpoint: every registered type with valid
// health behavior, or a generic-container instance with a configured probe.
// Publication is automatic — it does not depend on any manifest-declared
// transport opt-in.
func serviceHealthTransportRequired(svc plan.Service) (bool, error) {
	st, ok := typeregistry.Lookup(svc.Type)
	if !ok || !st.Health().Valid() || len(svc.Instances) == 0 {
		return false, nil
	}
	if svc.Type != genericcontainer.TypeName {
		return true, nil
	}
	configured, err := genericcontainer.HasConfiguredHealth(svc.Config)
	if err != nil {
		return false, fmt.Errorf("parse generic-container health for %s: %w", svc.Name, err)
	}
	return configured, nil
}

// reserveHealthPorts allocates stable loopback ports for every instance of a
// type that implements the common health endpoint protocol.
func reserveHealthPorts(ps *persist.Store, dep plan.Deployment) (map[string]map[int]int, error) {
	ports := make(map[string]map[int]int)
	for _, svc := range dep.Services {
		required, err := serviceHealthTransportRequired(svc)
		if err != nil {
			return nil, err
		}
		if !required {
			continue
		}
		servicePorts := make(map[int]int, len(svc.Instances))
		for _, inst := range svc.Instances {
			endpoint, err := ps.ReserveHealthEndpoint(dep.Name, svc.Name, inst.Index)
			if err != nil {
				return nil, fmt.Errorf("reserve health endpoint for %s/%d: %w", svc.Name, inst.Index, err)
			}
			servicePorts[inst.Index] = endpoint.HostPort
		}
		ports[svc.Name] = servicePorts
	}
	return ports, nil
}

func stageGenericHealthd(opDir, depDir, service string) error {
	repoRoot, err := resolveRepoRoot()
	if err != nil {
		return err
	}
	source := filepath.Join(repoRoot, "services", "bng", "container", "platforms", "linux-"+runtime.GOARCH, "vcpe-healthd")
	binary, err := os.ReadFile(source)
	if err != nil {
		return fmt.Errorf("read staged vcpe-healthd: %w", err)
	}
	for _, base := range []string{opDir, depDir} {
		destination := filepath.Join(base, "runtime", service, "vcpe-healthd")
		if err := os.WriteFile(destination, binary, 0o755); err != nil {
			return fmt.Errorf("stage vcpe-healthd: %w", err)
		}
	}
	return nil
}

// applyComposeLifecycle brings up each service's Podman Compose project in
// dependency order. Curated types (bng, gateway, webpa) use the checked-in
// services/<type>/compose.yaml; services that render their own compose.yaml
// (generic-container) use the artifact from the render phase.
func applyComposeLifecycle(ctx context.Context, stateRoot, opID string, dep plan.Deployment, forceRecreate map[string]bool) error {
	repoRoot, err := resolveRepoRoot()
	if err != nil {
		return err
	}

	// Provision Podman networks for every network role in the deployment. The
	// compose.yaml references these as external networks; they must exist before
	// podman-compose up is called. podman.EnsureNetwork is idempotent.
	podmanAdapter := newNetworkProvisioner()
	for _, net := range dep.Networks {
		cidr := ""
		if net.IPv4 != nil {
			cidr = net.IPv4.CIDR
		}
		spec := podman.NetworkSpec{
			Name:          net.Bridge,
			Subnet:        cidr,
			HostGateway:   net.HostBridgeGateway,
			DNS:           net.PodmanDNS,
			Driver:        net.Driver,
			DriverOptions: net.DriverOptions,
			IPAMDriver:    net.IPAMDriver,
		}
		if err := podmanAdapter.EnsureNetwork(ctx, spec); err != nil {
			return fmt.Errorf("ensure podman network %s: %w", net.Bridge, err)
		}
	}
	needsHealthNetwork, err := healthNetworkRequired(dep)
	if err != nil {
		return err
	}
	if needsHealthNetwork {
		if err := podmanAdapter.EnsureNetwork(ctx, podman.NetworkSpec{Name: healthNetworkName(dep.Name)}); err != nil {
			return fmt.Errorf("ensure podman health network: %w", err)
		}
	}

	adapter := newComposeRunner()
	opDir := state.OperationArtifactsDir(stateRoot, opID)
	for _, svc := range dep.Services {
		envFile := filepath.Join(opDir, "runtime", svc.Name, "compose.env")
		// If the renderer produced a compose.yaml artifact, use it; otherwise
		// fall back to the curated services/<type>/compose.yaml.
		generated := filepath.Join(opDir, "runtime", svc.Name, "compose.yaml")
		composeFile := generated
		isCurated := false
		if _, err := os.Stat(generated); errors.Is(err, os.ErrNotExist) {
			composeFile = filepath.Join(repoRoot, "services", svc.Type, "compose.yaml")
			isCurated = true
		}
		// Curated compose.yaml files expect:
		//   - compose.env in the same directory as compose.yaml (env_file: compose.env)
		//   - runtime config tree at services/<type>/runtime/ (volume: ./runtime:/runtime-config)
		// Stage both from the rendered artifacts directory.
		if isCurated {
			curatedEnvDst := filepath.Join(repoRoot, "services", svc.Type, "compose.env")
			if data, err := os.ReadFile(envFile); err == nil {
				_ = os.WriteFile(curatedEnvDst, data, 0o644)
			}
			runtimeSrc := filepath.Join(opDir, "runtime", svc.Name)
			runtimeDst := filepath.Join(repoRoot, "services", svc.Type, "runtime")
			_ = stageRuntimeTree(runtimeSrc, runtimeDst)
		}
		// Generated Compose renderers name every replica {service}-{n}; checked-in
		// curated files retain their legacy singleton service name.
		usesIndexedNames := !isCurated

		req := compose.Request{
			ComposeGroup:  svc.Type,
			ProjectName:   dep.Name + "-" + svc.Name,
			WorkingDir:    repoRoot,
			ComposeFile:   composeFile,
			EnvFile:       envFile,
			Timeout:       2 * time.Minute,
			ForceRecreate: forceRecreate[svc.Name],
			// Only indexed-naming types (generic-container) need --remove-orphans
			// to clean up scaled-down replicas. Other types use plain service
			// names and orphan removal is handled by removeIndexedOrphans above.
			RemoveOrphans: usesIndexedNames,
		}
		// For types that use plain (non-indexed) service names, remove any
		// containers with indexed names (e.g., bng-1) left by a previous broken
		// deploy. podman-compose exits 1 with a "missing services" warning when
		// it encounters such orphans.
		if !usesIndexedNames {
			removeIndexedOrphans(req.ProjectName, svc.Name)
		}

		// Delta-aware compose up:
		//   - If only scale-up (no removals), pass new service names so compose
		//     only starts the new replicas; existing ones are untouched.
		//   - If unchanged, scale-down, or first deploy, run compose up with
		//     --remove-orphans to remove excess replicas and start missing ones.
		//     Compose leaves already-running unchanged containers in place.
		delta := svc.Delta
		if req.ForceRecreate && usesIndexedNames {
			replicas := make([]string, 0, len(svc.Instances))
			for _, instance := range svc.Instances {
				replicas = append(replicas, instance.ComposeServiceName(svc.Name))
			}
			req.Services = withCompanions(composeFile, replicas)
		} else if len(delta.ToRemove) == 0 && len(delta.ToAdd) > 0 && usesIndexedNames {
			// Scale-up only for indexed-naming types (generic-container): pass
			// just the new services so existing replicas are untouched.
			newServices := make([]string, 0, len(delta.ToAdd))
			for _, idx := range delta.ToAdd {
				newServices = append(newServices, fmt.Sprintf("%s-%d", svc.Name, idx+1))
			}
			// With their sidecars (a BNG's isp-lab): otherwise a first deploy
			// leaves them uncreated until the next full up.
			req.Services = withCompanions(composeFile, newServices)
		}
		// compose up handles --remove-orphans (for scale-down) and creates
		// missing services (for scale-up / first deploy).
		if _, err := adapter.Up(ctx, req); err != nil {
			return fmt.Errorf("compose up %s: %w", svc.Name, err)
		}
	}
	return nil
}

// stageRuntimeTree copies rendered runtime artifacts from src (the operation
// artifact directory for a service) into dst (services/<type>/runtime/),
// preserving the relative subdirectory layout. Only regular files are copied;
// compose.env is skipped (it is staged separately alongside compose.yaml).
func stageRuntimeTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if rel == "compose.env" || rel == "compose.yaml" {
			return nil
		}
		dstPath := filepath.Join(dst, rel)
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(dstPath, data, 0o644)
	})
}

// teardownNetworks removes the Podman networks created for a deployment. Bridge
// names are derived from the deployment's last saved manifest snapshot. Failures
// are treated as warnings — teardown always proceeds to state cleanup.
func teardownNetworks(ctx context.Context, ps *persist.Store, depName string, provisioner networkProvisioner) {
	raw, ok, err := ps.LatestDesiredSnapshot(depName)
	if err != nil || !ok {
		return // no snapshot — nothing to remove
	}
	var doc manifest.Document
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		fmt.Fprintf(os.Stderr, "warn: parse snapshot for network teardown of %q: %v\n", depName, err)
		return
	}
	dep, err := planner.Build(doc, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warn: plan networks for teardown of %q: %v\n", depName, err)
		return
	}
	for _, net := range dep.Networks {
		if err := provisioner.RemoveNetwork(ctx, net.Bridge); err != nil {
			fmt.Fprintf(os.Stderr, "warn: remove network %s: %v\n", net.Bridge, err)
		}
	}
	needsHealthNetwork, err := healthNetworkRequired(dep)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warn: determine health network for teardown of %q: %v\n", depName, err)
		return
	}
	if needsHealthNetwork {
		if err := provisioner.RemoveNetwork(ctx, healthNetworkName(depName)); err != nil {
			fmt.Fprintf(os.Stderr, "warn: remove health network %s: %v\n", healthNetworkName(depName), err)
		}
	}
}

// teardownComposeLifecycle stops all Compose projects for a deployment in
// reverse dependency order using the service names from the last snapshot.
func teardownComposeLifecycle(ctx context.Context, stateRoot, depName string, serviceNames []string) error {
	repoRoot, err := resolveRepoRoot()
	if err != nil {
		return err
	}
	adapter := newComposeRunner()
	depDir := state.DeploymentArtifactsDir(stateRoot, depName)
	var teardownErrors []error
	// Tear down in reverse order.
	for i := len(serviceNames) - 1; i >= 0; i-- {
		svcName := serviceNames[i]
		envFile := filepath.Join(depDir, "runtime", svcName, "compose.env")
		generated := filepath.Join(depDir, "runtime", svcName, "compose.yaml")
		composeFile := generated
		if _, statErr := os.Stat(generated); errors.Is(statErr, os.ErrNotExist) {
			if _, envErr := os.Stat(envFile); envErr == nil {
				if cf := curatedComposeFile(repoRoot, svcName); cf != "" {
					composeFile = cf
				}
			}
			if composeFile == generated {
				teardownErrors = append(teardownErrors, fmt.Errorf("missing compose.yaml for service %q: recover %s from saved deployment artifacts or run down with the previous version", svcName, generated))
				continue
			}
		}
		req := compose.Request{
			ProjectName: depName + "-" + svcName,
			WorkingDir:  repoRoot,
			ComposeFile: composeFile,
			EnvFile:     envFile,
			Timeout:     2 * time.Minute,
		}
		if _, err := adapter.Down(ctx, req); err != nil {
			fmt.Fprintf(os.Stderr, "warn: compose down %s: %v\n", svcName, err)
			teardownErrors = append(teardownErrors, fmt.Errorf("compose down %s: %w", svcName, err))
		}
	}
	return errors.Join(teardownErrors...)
}

// curatedComposeFile finds the checked-in services/<type>/compose.yaml for a
// service whose rendered compose.yaml is gone, from its name: the type the
// name equals or starts with ("<type>-..."), the longest such type winning.
// It returns "" when no curated file matches.
func curatedComposeFile(repoRoot, svcName string) string {
	files, err := filepath.Glob(filepath.Join(repoRoot, "services", "*", "compose.yaml"))
	if err != nil {
		return ""
	}
	best, bestType := "", ""
	for _, file := range files {
		serviceType := filepath.Base(filepath.Dir(file))
		if svcName != serviceType && !strings.HasPrefix(svcName, serviceType+"-") {
			continue
		}
		if len(serviceType) > len(bestType) {
			best, bestType = file, serviceType
		}
	}
	return best
}

// resolveRepoRoot walks parent directories from the working directory looking
// for the repository root, identified by the presence of services/bng/compose.yaml.
// For Homebrew installs it also checks the pkgshare directory relative to the
// binary ($(brew --prefix)/share/vcpe/) where the formula installs services/.
func resolveRepoRoot() (string, error) {
	if root := os.Getenv("VCPE_REPO_ROOT"); root != "" {
		return root, nil
	}

	// Homebrew pkgshare: one level up from the binary directory.
	// os.Executable returns the raw symlink path; symlinks are NOT resolved so
	// that $(brew --prefix)/bin/vcpe → ../share/vcpe/ resolves correctly.
	if exePath, err := os.Executable(); err == nil {
		pkgshare := filepath.Join(filepath.Dir(exePath), "..", "share", "vcpe")
		if _, err := os.Stat(filepath.Join(pkgshare, "services", "bng", "compose.yaml")); err == nil {
			return filepath.Clean(pkgshare), nil
		}
	}

	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve working dir: %w", err)
	}
	for dir := cwd; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, "services", "bng", "compose.yaml")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
	}
	return "", errors.New("unable to locate repo root; set VCPE_REPO_ROOT")
}

// writeStartupContracts persists each service's startup contract to both the
// operation artifacts dir and the deployment artifacts dir (keyed by
// metadata.name), matching the integration-test artifact layout.
func writeStartupContracts(stateRoot, opID, name string, contracts map[string]contract.Document) error {
	opDir := filepath.Join(state.OperationArtifactsDir(stateRoot, opID), "runtime", "startup-contracts")
	depDir := filepath.Join(state.DeploymentArtifactsDir(stateRoot, name), "runtime", "startup-contracts")
	for _, dir := range []string{opDir, depDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create startup-contract dir: %w", err)
		}
	}
	for svcName, doc := range contracts {
		data, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal startup contract %s: %w", svcName, err)
		}
		for _, dir := range []string{opDir, depDir} {
			if err := os.WriteFile(filepath.Join(dir, svcName+".json"), data, 0o644); err != nil {
				return fmt.Errorf("write startup contract %s: %w", svcName, err)
			}
		}
	}
	return nil
}

func sortedKeys(m map[string]contract.Document) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// networkProvisioner provisions Podman networks before compose lifecycle.
type networkProvisioner interface {
	EnsureNetwork(ctx context.Context, spec podman.NetworkSpec) error
	RemoveNetwork(ctx context.Context, name string) error
}

// composeLifecycleRunner runs podman-compose up/down for a service.
type composeLifecycleRunner interface {
	Up(ctx context.Context, req compose.Request) (compose.OperationRecord, error)
	Down(ctx context.Context, req compose.Request) (compose.OperationRecord, error)
}

// newNetworkProvisioner and newComposeRunner are package-level factories so
// tests can substitute stubs without a container runtime.
var newNetworkProvisioner = func() networkProvisioner { return podman.New() }
var newComposeRunner = func() composeLifecycleRunner { return compose.New() }
var newMeshGatewayImageVerifier = func() meshGatewayImageVerifier { return podman.New() }
var newRFBaselineInstaller = func() rfBaselineController { return rfmedium.NewHost() }
var newContainerPIDInspector = func() hwsim.ContainerPIDInspector { return podman.New() }
var newWirelessReadinessInspector = func() wirelessReadinessInspector { return podman.New() }
var newHWSIMClient hwsim.ClientFactory = func(ctx context.Context) (*hwsim.Client, error) {
	transport, err := hwsim.NewCommandTransport(ctx)
	if err != nil {
		return nil, err
	}
	return hwsim.NewClient(transport), nil
}
var newWirelessManager = func(ctx context.Context) (wirelessRadioManager, error) {
	client, err := newHWSIMClient(ctx)
	if err != nil {
		return nil, err
	}
	orphans, err := hwsim.NewOrphanReclaimer()
	if err != nil {
		return nil, err
	}
	return machineWirelessManager{Client: client, orphans: orphans}, nil
}

// machineWirelessManager pairs the hwsim manager with the reclaimer for radios
// the manager has lost track of.
type machineWirelessManager struct {
	*hwsim.Client
	orphans *hwsim.OrphanReclaimer
}

func (m machineWirelessManager) ReclaimOrphans(ctx context.Context, names []string) ([]string, error) {
	return m.orphans.Reclaim(ctx, names)
}

type rfBaselineInstaller interface {
	InstallBaseline(context.Context, string) error
}

type rfBaselineController interface {
	rfBaselineInstaller
	ClearBaseline(context.Context) error
}

func reconcileRFAfterDown(ctx context.Context, plans []plan.Deployment, departingRF bool, controller rfBaselineController, factory hwsim.ClientFactory) error {
	remainingRF := false
	count, mesh := 0, false
	for _, deployment := range plans {
		remainingRF = remainingRF || len(deployment.WirelessScenarios) > 0
		count += radioCount(deployment)
		mesh = mesh || hasMeshRadios(deployment)
	}
	if !remainingRF && !departingRF {
		return nil
	}
	if controller == nil {
		return fmt.Errorf("RF baseline controller is not configured")
	}
	if !remainingRF {
		return controller.ClearBaseline(ctx)
	}
	baseline, err := rfmedium.BuildBaseline(plans)
	if err != nil {
		return err
	}
	if err := controller.InstallBaseline(ctx, baseline); err != nil {
		return fmt.Errorf("reconcile surviving RF baseline: %w", err)
	}
	return hwsim.PreflightRequirements(ctx, count, mesh, true, factory)
}

func preflightWirelessForApply(ctx context.Context, store *persist.Store, doc manifest.Document, deployment plan.Deployment, factory hwsim.ClientFactory, installer rfBaselineInstaller) error {
	count := radioCount(deployment)
	mesh := hasMeshRadios(deployment)
	if err := hwsim.PreflightFeatures(ctx, count, mesh, factory); err != nil {
		return err
	}
	plans, err := rfBaselinePlans(store, deployment)
	if err != nil {
		return err
	}
	requireRF := len(doc.Spec.WirelessScenarios) > 0
	for _, active := range plans {
		requireRF = requireRF || len(active.WirelessScenarios) > 0
		if active.Name != deployment.Name {
			count += radioCount(active)
			mesh = mesh || hasMeshRadios(active)
		}
	}
	if !requireRF {
		return nil
	}
	if installer == nil {
		return fmt.Errorf("RF baseline installer is not configured")
	}
	baseline, err := rfmedium.BuildBaseline(plans)
	if err != nil {
		return err
	}
	if err := installer.InstallBaseline(ctx, baseline); err != nil {
		return fmt.Errorf("install RF baseline: %w", err)
	}
	return hwsim.PreflightRequirements(ctx, count, mesh, true, factory)
}

func radioCount(deployment plan.Deployment) int {
	count := 0
	for _, service := range deployment.Services {
		for _, instance := range service.Instances {
			count += len(instance.Radios)
		}
	}
	return count
}

func hasMeshRadios(deployment plan.Deployment) bool {
	for _, service := range deployment.Services {
		for _, instance := range service.Instances {
			for _, radio := range instance.Radios {
				if radio.Mode == manifest.RadioModeMesh {
					return true
				}
			}
		}
	}
	return false
}

func prepareWirelessOwnership(store *persist.Store, deployment *plan.Deployment) (func() error, []persist.WirelessRadio, error) {
	if store == nil || deployment == nil {
		return nil, nil, fmt.Errorf("wireless ownership requires a store and deployment")
	}
	_, hadGroup, err := store.WirelessGroup(deployment.Name)
	if err != nil {
		return nil, nil, err
	}
	previous, err := store.ListWirelessRadios(deployment.Name)
	if err != nil {
		return nil, nil, err
	}
	if radioCount(*deployment) == 0 {
		if !hadGroup {
			return nil, nil, nil
		}
		if len(previous) == 0 {
			return nil, nil, store.ReleaseWirelessGroup(deployment.Name)
		}
		obsolete := append([]persist.WirelessRadio(nil), previous...)
		sort.Slice(obsolete, func(i, j int) bool { return obsolete[i].ManagerName < obsolete[j].ManagerName })
		if err := store.ReplaceWirelessRadios(deployment.Name, nil); err != nil {
			return nil, nil, err
		}
		return func() error {
			return store.ReplaceWirelessRadios(deployment.Name, previous)
		}, obsolete, nil
	}
	group, err := store.AllocateWirelessGroup(deployment.Name)
	if err != nil {
		return nil, nil, err
	}

	desired := make([]persist.WirelessRadio, 0, radioCount(*deployment))
	for serviceIndex := range deployment.Services {
		service := &deployment.Services[serviceIndex]
		for instanceIndex := range service.Instances {
			instance := &service.Instances[instanceIndex]
			for radioIndex := range instance.Radios {
				radio := &instance.Radios[radioIndex]
				radio.GroupMask = group.Mask()
				containerName := radio.ContainerName
				if containerName == "" {
					containerName = instance.PodmanContainerName(deployment.Name, service.Name)
				}
				desired = append(desired, persist.WirelessRadio{
					Deployment:    deployment.Name,
					Service:       service.Name,
					Replica:       instance.Index,
					LogicalName:   radio.Name,
					ManagerName:   radio.ManagerName,
					MAC:           radio.MAC,
					Network:       radio.Network,
					Device:        radio.Device,
					Mode:          radio.Mode,
					Bridge:        radio.Bridge,
					ContainerName: containerName,
					GroupBit:      group.Bit,
					Status:        "planned",
				})
			}
		}
	}
	desiredByName := make(map[string]persist.WirelessRadio, len(desired))
	for _, radio := range desired {
		desiredByName[radio.ManagerName] = radio
	}
	obsolete := make([]persist.WirelessRadio, 0)
	for _, radio := range previous {
		desiredRadio, exists := desiredByName[radio.ManagerName]
		if !exists || !sameWirelessContract(radio, desiredRadio) {
			obsolete = append(obsolete, radio)
		}
	}
	sort.Slice(obsolete, func(i, j int) bool { return obsolete[i].ManagerName < obsolete[j].ManagerName })
	if err := store.ReplaceWirelessRadios(deployment.Name, desired); err != nil {
		if !hadGroup {
			return nil, nil, errors.Join(err, store.ReleaseWirelessGroup(deployment.Name))
		}
		return nil, nil, err
	}

	if hadGroup {
		return func() error {
			return store.ReplaceWirelessRadios(deployment.Name, previous)
		}, obsolete, nil
	}
	return func() error {
		return errors.Join(
			store.DeleteWirelessRadios(deployment.Name),
			store.ReleaseWirelessGroup(deployment.Name),
		)
	}, obsolete, nil
}

func sameWirelessContract(left, right persist.WirelessRadio) bool {
	return left.Deployment == right.Deployment &&
		left.Service == right.Service &&
		left.Replica == right.Replica &&
		left.LogicalName == right.LogicalName &&
		left.ManagerName == right.ManagerName &&
		left.MAC == right.MAC &&
		left.Network == right.Network &&
		left.Device == right.Device &&
		left.Mode == right.Mode &&
		left.Bridge == right.Bridge &&
		left.ContainerName == right.ContainerName &&
		left.GroupBit == right.GroupBit
}

type wirelessRadioManager interface {
	EnsureForContainer(context.Context, hwsim.ContainerPIDInspector, string, hwsim.EnsureRequest) (hwsim.EnsureResult, error)
	List(context.Context) ([]hwsim.ListEntry, error)
	Release(context.Context, string) (hwsim.ReleaseResult, error)
	GC(context.Context, []string, bool) (hwsim.GCResult, error)
	// ReclaimOrphans deletes the named radios that sit in the machine
	// namespace without a manager record, returning the names it deleted.
	ReclaimOrphans(context.Context, []string) ([]string, error)
}

type wirelessEnsureIntent struct {
	containerName string
	request       hwsim.EnsureRequest
}

func reconcileWireless(ctx context.Context, store *persist.Store, deployment plan.Deployment, obsolete []persist.WirelessRadio, manager wirelessRadioManager, inspector hwsim.ContainerPIDInspector) error {
	if store == nil || manager == nil || inspector == nil {
		return fmt.Errorf("wireless reconciliation requires store, manager, and container inspector")
	}
	obsolete = append([]persist.WirelessRadio(nil), obsolete...)
	sort.Slice(obsolete, func(i, j int) bool { return obsolete[i].ManagerName < obsolete[j].ManagerName })
	for _, radio := range obsolete {
		if _, err := manager.Release(ctx, radio.ManagerName); err != nil && !hwsim.IsErrorCode(err, "not_managed") {
			return fmt.Errorf("release obsolete wireless radio %s: %w", radio.ManagerName, err)
		}
	}
	intents := make([]wirelessEnsureIntent, 0, radioCount(deployment))
	for _, service := range deployment.Services {
		for _, instance := range service.Instances {
			for _, radio := range instance.Radios {
				containerName := radio.ContainerName
				if containerName == "" {
					containerName = instance.PodmanContainerName(deployment.Name, service.Name)
				}
				intents = append(intents, wirelessEnsureIntent{
					containerName: containerName,
					request: hwsim.EnsureRequest{
						Name:          radio.ManagerName,
						MAC:           radio.MAC,
						GroupMask:     radio.GroupMask,
						InterfaceName: radio.Device,
						RadioType:     radio.Mode,
					},
				})
			}
		}
	}
	sort.Slice(intents, func(i, j int) bool {
		return intents[i].request.Name < intents[j].request.Name
	})
	entries, err := manager.List(ctx)
	if err != nil {
		return fmt.Errorf("list wireless radios before ensure: %w", err)
	}
	returned := make(map[string]bool)
	tracked := make(map[string]bool, len(entries))
	for _, entry := range entries {
		tracked[entry.Record.Name] = true
		if entry.Record.Lifecycle == "returned" {
			returned[entry.Record.Name] = true
		}
	}
	// A radio leaked by an earlier teardown keeps the name derived for this
	// one but has no manager record, so ensure could neither reuse nor replace
	// it. Delete such radios before attaching.
	untracked := make([]string, 0, len(intents))
	for _, intent := range intents {
		if !tracked[intent.request.Name] {
			untracked = append(untracked, intent.request.Name)
		}
	}
	if err := reclaimOrphanedRadios(ctx, manager, untracked); err != nil {
		return err
	}
	for _, intent := range intents {
		if returned[intent.request.Name] {
			if _, err := manager.Release(ctx, intent.request.Name); err != nil {
				return fmt.Errorf("release returned wireless radio %s: %w", intent.request.Name, err)
			}
		}
		_, err := manager.EnsureForContainer(ctx, inspector, intent.containerName, intent.request)
		if err != nil {
			statusErr := store.UpdateWirelessRadioStatus(deployment.Name, intent.request.Name, "failed: "+err.Error())
			return errors.Join(fmt.Errorf("ensure wireless radio %s: %w", intent.request.Name, err), statusErr)
		}
		if err := store.UpdateWirelessRadioStatus(deployment.Name, intent.request.Name, "ready"); err != nil {
			return err
		}
	}
	if len(intents) == 0 && len(obsolete) > 0 {
		if err := store.ReleaseWirelessGroup(deployment.Name); err != nil {
			return err
		}
	}
	return nil
}

func reclaimOrphanedRadios(ctx context.Context, manager wirelessRadioManager, names []string) error {
	if len(names) == 0 {
		return nil
	}
	reclaimed, err := manager.ReclaimOrphans(ctx, names)
	if err != nil {
		return fmt.Errorf("reclaim orphaned wireless radios: %w", err)
	}
	for _, name := range reclaimed {
		fmt.Fprintf(os.Stderr, "warn: deleted orphaned wireless radio %s left in the machine namespace by an earlier teardown\n", name)
	}
	return nil
}

func garbageCollectWireless(ctx context.Context, store *persist.Store, manager wirelessRadioManager) error {
	keep, err := globalWirelessKeepSet(store)
	if err != nil {
		return fmt.Errorf("build global wireless keep set: %w", err)
	}
	if _, err := manager.GC(ctx, keep, len(keep) == 0); err != nil {
		return fmt.Errorf("garbage-collect wireless radios: %w", err)
	}
	return nil
}

func rfBaselinePlans(store *persist.Store, incoming plan.Deployment) ([]plan.Deployment, error) {
	plans, err := rfBaselinePlansAfterDown(store, incoming.Name)
	if err != nil {
		return nil, err
	}
	plans = append(plans, incoming)
	sort.Slice(plans, func(left, right int) bool { return plans[left].Name < plans[right].Name })
	return plans, nil
}

func rfBaselinePlansAfterDown(store *persist.Store, excluded string) ([]plan.Deployment, error) {
	active, err := store.ListKnownDeployments()
	if err != nil {
		return nil, fmt.Errorf("list active RF deployments: %w", err)
	}
	plans := []plan.Deployment{}
	for _, name := range active {
		if name == excluded {
			continue
		}
		raw, exists, err := store.LatestDesiredSnapshot(name)
		if err != nil {
			return nil, fmt.Errorf("read active RF deployment %s: %w", name, err)
		}
		if !exists {
			return nil, fmt.Errorf("active RF deployment %s has no desired snapshot", name)
		}
		document, err := manifest.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("decode active RF deployment %s: %w", name, err)
		}
		if document.Metadata.Name != name {
			return nil, fmt.Errorf("active RF deployment %s has mismatched snapshot name %s", name, document.Metadata.Name)
		}
		if err := manifest.Validate(document); err != nil {
			return nil, fmt.Errorf("validate active RF deployment %s: %w", name, err)
		}
		resolved, err := planner.Build(document, nil)
		if err != nil {
			return nil, fmt.Errorf("plan active RF deployment %s: %w", name, err)
		}
		owned, err := store.ListWirelessRadios(name)
		if err != nil {
			return nil, fmt.Errorf("read active RF ownership %s: %w", name, err)
		}
		expected := make([]string, 0, radioCount(resolved))
		for _, service := range resolved.Services {
			for _, instance := range service.Instances {
				for _, radio := range instance.Radios {
					expected = append(expected, radio.ManagerName)
				}
			}
		}
		actual := make([]string, 0, len(owned))
		for _, radio := range owned {
			actual = append(actual, radio.ManagerName)
		}
		sort.Strings(expected)
		sort.Strings(actual)
		if strings.Join(expected, "\x00") != strings.Join(actual, "\x00") {
			return nil, fmt.Errorf("active RF deployment %s wireless ownership does not match its desired snapshot", name)
		}
		plans = append(plans, resolved)
	}
	sort.Slice(plans, func(left, right int) bool { return plans[left].Name < plans[right].Name })
	return plans, nil
}

func globalWirelessKeepSet(store *persist.Store) ([]string, error) {
	if store == nil {
		return nil, fmt.Errorf("wireless keep set requires a store")
	}
	deployments, err := store.ListKnownDeployments()
	if err != nil {
		return nil, err
	}
	keep := make([]string, 0)
	for _, deploymentName := range deployments {
		raw, exists, err := store.LatestDesiredSnapshot(deploymentName)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, fmt.Errorf("active deployment %s has no desired snapshot", deploymentName)
		}
		document, err := manifest.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("decode active deployment %s: %w", deploymentName, err)
		}
		if document.Metadata.Name != deploymentName {
			return nil, fmt.Errorf("active deployment key %s does not match snapshot name %s", deploymentName, document.Metadata.Name)
		}
		if err := manifest.Validate(document); err != nil {
			return nil, fmt.Errorf("validate active deployment %s: %w", deploymentName, err)
		}
		resolved, err := planner.Build(document, nil)
		if err != nil {
			return nil, fmt.Errorf("plan active deployment %s: %w", deploymentName, err)
		}
		expected := make([]string, 0, radioCount(resolved))
		for _, service := range resolved.Services {
			for _, instance := range service.Instances {
				for _, radio := range instance.Radios {
					expected = append(expected, radio.ManagerName)
				}
			}
		}
		sort.Strings(expected)
		owned, err := store.ListWirelessRadios(deploymentName)
		if err != nil {
			return nil, err
		}
		actual := make([]string, 0, len(owned))
		for _, radio := range owned {
			actual = append(actual, radio.ManagerName)
		}
		sort.Strings(actual)
		if strings.Join(actual, "\x00") != strings.Join(expected, "\x00") {
			return nil, fmt.Errorf("active deployment %s wireless ownership does not match its desired snapshot", deploymentName)
		}
		keep = append(keep, actual...)
	}
	sort.Strings(keep)
	return keep, nil
}

// skipRuntime reports whether Podman-dependent phases (images, lifecycle)
// should be treated as no-ops. Set VCPE_SKIP_RUNTIME=1 in tests that exercise
// the command layer without a container runtime.
// VCPE_SKIP_HOSTNET_PREFLIGHT=1 only skips the host-network capability check;
// it does NOT skip the compose lifecycle.
func skipRuntime() bool {
	return os.Getenv("VCPE_SKIP_RUNTIME") == "1"
}
