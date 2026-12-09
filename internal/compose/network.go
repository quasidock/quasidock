package compose

import (
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/run"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/win32"
)

// NetworkBackend abstracts Windows HCN operations so unit tests can mock them
// without host elevation.
type NetworkBackend struct {
	List          func() ([]win32.HCNNetwork, error)
	Elevated      func() (bool, error)
	CreatePrivate func(string, func(string) error) (string, error)
	Inspect       func(string) (win32.HCNNetworkDetails, error)
	PrivateSubnet func(string) error
	LockMutation  func() (func(), error)
	HasEndpoints  func(string) (bool, error)
	DeleteNetwork func(string) error
}

// DefaultNetworkBackend binds the real Windows HCN APIs.
func DefaultNetworkBackend() NetworkBackend {
	return NetworkBackend{
		List:          win32.ListHCNNetworks,
		Elevated:      win32.ProcessElevated,
		CreatePrivate: win32.CreatePrivateHCNNetwork,
		Inspect:       win32.InspectHCNNetwork,
		PrivateSubnet: func(id string) error { _, err := win32.PrivateHCNSubnet(id); return err },
		LockMutation:  func() (func(), error) { return win32.LockHCNMutation(30_000) },
		HasEndpoints:  win32.HCNNetworkHasEndpoints,
		DeleteNetwork: win32.DeleteHCNNetwork,
	}
}

var hcnNetworkNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// NetworkPlan describes how each Compose network key maps to Quasidock networking.
type NetworkPlan struct {
	HCNByKey map[string]string // compose key -> HCN network name
	External map[string]bool   // compose key -> external?
}

// ClassifyNetworks validates Compose network definitions and identifies which
// networks are logical loopback networks vs opt-in Windows HCN private networks.
func ClassifyNetworks(project *types.Project) (NetworkPlan, error) {
	plan := NetworkPlan{
		HCNByKey: make(map[string]string),
		External: make(map[string]bool),
	}
	for key, netCfg := range project.Networks {
		driver := strings.ToLower(strings.TrimSpace(netCfg.Driver))
		switch driver {
		case "", "bridge", "default":
			// Logical unelevated loopback network unless external: true resolves to an HCN network at EnsureNetworks time.
		case "private":
			name := DefaultNetworkName(project.Name, key, netCfg.Name)
			if !hcnNetworkNamePattern.MatchString(name) {
				return plan, fmt.Errorf("network %q (%s): invalid Windows HCN network name", key, name)
			}
			plan.HCNByKey[key] = name
			plan.External[key] = bool(netCfg.External)
		default:
			return plan, fmt.Errorf("network %q: unsupported driver %q (use bridge/default for unelevated loopback or private for Windows HCN)", key, netCfg.Driver)
		}
	}
	return plan, nil
}

// EnsureNetworks provisions non-external `driver: private` HCN networks and
// verifies any external HCN networks. Logical bridge/default networks require
// zero HCN calls.
func EnsureNetworks(qdCtx *context.Context, project *types.Project, backend NetworkBackend) (NetworkPlan, error) {
	plan, err := ClassifyNetworks(project)
	if err != nil {
		return plan, err
	}

	// Check if any external bridge/default network actually names a live HCN network.
	var externalBridgeKeys []string
	for key, netCfg := range project.Networks {
		if bool(netCfg.External) && plan.HCNByKey[key] == "" {
			externalBridgeKeys = append(externalBridgeKeys, key)
		}
	}
	if len(plan.HCNByKey) == 0 && len(externalBridgeKeys) == 0 {
		return plan, nil
	}

	if backend.List == nil {
		if len(plan.HCNByKey) > 0 {
			return plan, errors.New("Windows HCN network backend unavailable")
		}
		return plan, nil
	}

	all, listErr := backend.List()
	if listErr != nil {
		if len(plan.HCNByKey) == 0 && (errors.Is(listErr, win32.ErrHCNUnavailable) || errors.Is(listErr, fs.ErrPermission)) {
			// No private HCN networks requested; external default network stays logical loopback.
			return plan, nil
		}
		return plan, wrapNetworkError("list Windows networks", listErr)
	}

	for _, key := range externalBridgeKeys {
		netCfg := project.Networks[key]
		name := DefaultNetworkName(project.Name, key, netCfg.Name)
		if resolved, err := win32.ResolveHCNNetwork(name, all); err == nil {
			plan.HCNByKey[key] = resolved.Name
			plan.External[key] = true
		}
	}

	if len(plan.HCNByKey) == 0 {
		return plan, nil
	}

	keys := make([]string, 0, len(plan.HCNByKey))
	for k := range plan.HCNByKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, key := range keys {
		targetName := plan.HCNByKey[key]
		existing, resolveErr := win32.ResolveHCNNetwork(targetName, all)
		if plan.External[key] {
			if resolveErr != nil {
				return plan, fmt.Errorf("external network %q (%s) not found in Windows HCN", key, targetName)
			}
			plan.HCNByKey[key] = existing.Name
			continue
		}
		if resolveErr == nil {
			plan.HCNByKey[key] = existing.Name
			continue
		}
		if backend.CreatePrivate == nil {
			return plan, fmt.Errorf("creating private network %q: Windows HCN network backend unavailable", targetName)
		}
		var trackErr error
		id, err := backend.CreatePrivate(targetName, func(id string) error {
			trackErr = qdCtx.Store.TrackNetwork(id)
			return trackErr
		})
		if trackErr != nil {
			return plan, fmt.Errorf("record ownership for network %q: %w", targetName, trackErr)
		}
		if err != nil {
			if errors.Is(err, win32.ErrHCNNetworkExists) {
				continue
			}
			return plan, wrapNetworkError(fmt.Sprintf("create private network %q", targetName), err)
		}
		all = append(all, win32.HCNNetwork{ID: id, Name: targetName, Driver: "private"})
	}
	return plan, nil
}

// ServiceHCNNetworks returns the ordered list of HCN network names attached to svc.
func ServiceHCNNetworks(svc types.ServiceConfig, plan NetworkPlan) []string {
	if len(plan.HCNByKey) == 0 {
		return nil
	}
	var nets []string
	for _, key := range svc.NetworksByPriority() {
		if hcnName, ok := plan.HCNByKey[key]; ok {
			if !slices.Contains(nets, hcnName) {
				nets = append(nets, hcnName)
			}
		}
	}
	if len(svc.Networks) == 0 {
		if hcnName, ok := plan.HCNByKey["default"]; ok {
			nets = append(nets, hcnName)
		}
	}
	return nets
}

// RemoveNetworks deletes non-external tracked HCN private networks created for
// project after containers have been removed.
func RemoveNetworks(qdCtx *context.Context, project *types.Project, backend NetworkBackend) ([]string, error) {
	if project == nil {
		return nil, nil
	}
	plan, err := ClassifyNetworks(project)
	if err != nil {
		return nil, err
	}
	var candidates []string
	for key, name := range plan.HCNByKey {
		if !plan.External[key] {
			candidates = append(candidates, name)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	if backend.LockMutation == nil || backend.List == nil || backend.DeleteNetwork == nil {
		return nil, errors.New("Windows HCN network backend unavailable")
	}

	release, err := backend.LockMutation()
	if err != nil {
		return nil, wrapNetworkError("lock Windows network mutation", err)
	}
	defer release()

	all, err := backend.List()
	if err != nil {
		return nil, wrapNetworkError("list Windows networks", err)
	}
	tracked, err := qdCtx.Store.TrackedNetworkIDs()
	if err != nil {
		return nil, err
	}
	trackedSet := make(map[string]bool, len(tracked))
	for _, id := range tracked {
		trackedSet[id] = true
	}

	var toRemove []win32.HCNNetwork
	for _, name := range candidates {
		n, err := win32.ResolveHCNNetwork(name, all)
		if err != nil {
			continue
		}
		if n.Driver != "private" || !trackedSet[n.ID] {
			continue
		}
		toRemove = append(toRemove, n)
	}
	if len(toRemove) == 0 {
		return nil, nil
	}

	var removed []string
	var errs []error
	err = qdCtx.Store.WithContainerNetworkUsers(nil, func(users map[string]*store.ContainerRecord) {
		for _, n := range toRemove {
			if user := users[n.ID]; user != nil {
				errs = append(errs, fmt.Errorf("network %q (%s) is still referenced by container %s (%s)", n.Name, n.ID, user.ShortID(), user.BareName()))
				continue
			}
			if backend.HasEndpoints != nil {
				if inUse, checkErr := backend.HasEndpoints(n.ID); checkErr != nil {
					errs = append(errs, wrapNetworkError(fmt.Sprintf("check endpoints for network %q", n.Name), checkErr))
					continue
				} else if inUse {
					errs = append(errs, fmt.Errorf("network %q (%s) still has Windows endpoints", n.Name, n.ID))
					continue
				}
			}
			if delErr := backend.DeleteNetwork(n.ID); delErr != nil {
				errs = append(errs, wrapNetworkError(fmt.Sprintf("delete network %q", n.Name), delErr))
				continue
			}
			_ = qdCtx.Store.ForgetNetwork(n.ID)
			removed = append(removed, n.ID)
		}
	})
	if err != nil {
		errs = append(errs, err)
	}
	return removed, errors.Join(errs...)
}

// ResolveServiceLinks computes Quasidock --link requests for svc.
// Under AppContainer on the default network, explicit `links:` and eligible
// `depends_on` targets (those on the default network whose image declares
// permissions.services) are wired automatically. Under soft/low sandboxes,
// containers share host loopback directly, so relay links are omitted with a note.
func ResolveServiceLinks(
	qdCtx *context.Context,
	project *types.Project,
	svc types.ServiceConfig,
	imgCfg oci.AppConfig,
	ext QuasidockExtension,
	targetContainers map[string]string,
	targetConfigs map[string]oci.AppConfig,
	plan NetworkPlan,
) ([]store.LinkRequest, error) {
	if len(svc.Links) == 0 && len(svc.DependsOn) == 0 {
		return nil, nil
	}

	sourceHCN := ServiceHCNNetworks(svc, plan)
	settings := buildSettings(svc, ext)
	sandbox := run.SandboxOf(settings, imgCfg.Permissions)
	networkEnabled := imgCfg.Permissions.Network
	if settings.Network != nil {
		networkEnabled = *settings.Network
	}

	// Explicit links
	var reqs []store.LinkRequest
	seenAliases := make(map[string]bool)

	for _, raw := range svc.Links {
		targetSvcName, alias, hasAlias := strings.Cut(raw, ":")
		targetSvcName = strings.TrimPrefix(targetSvcName, "/")
		if !hasAlias || alias == "" {
			alias = targetSvcName
		}
		targetContainer, ok := targetContainers[targetSvcName]
		if !ok {
			return nil, fmt.Errorf("service %s links to %q, which has no created container", svc.Name, targetSvcName)
		}
		if len(sourceHCN) > 0 {
			return nil, fmt.Errorf("service %s uses a private HCN network and cannot also use --link %q", svc.Name, raw)
		}
		targetSvc, exists := project.Services[targetSvcName]
		if exists && len(ServiceHCNNetworks(targetSvc, plan)) > 0 {
			return nil, fmt.Errorf("service %s cannot link to %q because %q uses a private HCN network", svc.Name, targetSvcName, targetSvcName)
		}
		if sandbox != oci.SandboxAppContainer {
			if qdCtx != nil {
				qdCtx.Note("note: service %s runs under %s sandbox and shares host loopback directly; skipping AppContainer --link %s", svc.Name, sandbox, raw)
			}
			continue
		}
		if !networkEnabled {
			return nil, fmt.Errorf("service %s requires network permission (x-quasidock.share: [network]) to use link %q under AppContainer", svc.Name, raw)
		}
		key := strings.ToLower(alias)
		if !seenAliases[key] {
			seenAliases[key] = true
			reqs = append(reqs, store.LinkRequest{Target: targetContainer, Alias: alias})
		}
	}

	// Automatic links for AppContainer depends_on targets on default network with declared services.
	if sandbox != oci.SandboxAppContainer || !networkEnabled || len(sourceHCN) > 0 {
		return reqs, nil
	}

	depNames := make([]string, 0, len(svc.DependsOn))
	for dep := range svc.DependsOn {
		depNames = append(depNames, dep)
	}
	sort.Strings(depNames)

	for _, depName := range depNames {
		targetSvc, ok := project.Services[depName]
		if !ok || len(ServiceHCNNetworks(targetSvc, plan)) > 0 {
			continue
		}
		targetContainer, ok := targetContainers[depName]
		if !ok {
			continue
		}
		tCfg, ok := targetConfigs[depName]
		if !ok || len(tCfg.Permissions.Services) == 0 {
			continue
		}
		key := strings.ToLower(depName)
		if seenAliases[key] {
			continue
		}
		seenAliases[key] = true
		reqs = append(reqs, store.LinkRequest{Target: targetContainer, Alias: depName})
	}
	return reqs, nil
}

func wrapNetworkError(op string, err error) error {
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("%s: run this command from an elevated PowerShell session: %w", op, err)
	}
	if errors.Is(err, win32.ErrHCNUnavailable) {
		return fmt.Errorf("%s: requires the Windows Host Network Service (HNS/HCN): %w", op, err)
	}
	return fmt.Errorf("%s: %w", op, err)
}
