package compose

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/run"
	"github.com/quasidock/quasidock/internal/services"
	"github.com/quasidock/quasidock/internal/store"
)

// TranslatedService holds the Quasidock runtime options, attached HCN networks,
// canonical configuration drift hash, and non-fatal warnings for one service replica.
type TranslatedService struct {
	Options     run.Options
	HCNNetworks []string
	ConfigHash  string
	Warnings    []string
}

func effectiveImageRef(projectName string, svc types.ServiceConfig) string {
	if strings.TrimSpace(svc.Image) != "" {
		return strings.TrimSpace(svc.Image)
	}
	return DefaultImageName(projectName, svc.Name)
}

func buildSettings(svc types.ServiceConfig, ext QuasidockExtension) run.Settings {
	var s run.Settings
	if ext.Sandbox != nil {
		sb := *ext.Sandbox
		s.Sandbox = &sb
	}
	if ext.HighEntropyASLR != nil {
		b := *ext.HighEntropyASLR
		s.HighEntropyASLR = &b
	}
	if len(ext.Filesystem) > 0 {
		s.Filesystem = append([]string(nil), ext.Filesystem...)
	}
	if len(ext.NoFilesystem) > 0 {
		s.NoFilesystem = append([]string(nil), ext.NoFilesystem...)
	}
	if len(ext.Ports) > 0 {
		s.Ports = append([]string(nil), ext.Ports...)
	}

	applyShare := func(target string, allow bool) {
		switch target {
		case "network":
			b := allow
			s.Network = &b
		case "host":
			b := allow
			s.Host = &b
		}
	}
	for _, target := range ext.Share {
		applyShare(target, true)
	}
	for _, target := range ext.Unshare {
		applyShare(target, false)
	}
	if strings.EqualFold(strings.TrimSpace(svc.NetworkMode), "none") {
		f := false
		s.Network = &f
	}

	if len(svc.Environment) > 0 {
		keys := make([]string, 0, len(svc.Environment))
		for k := range svc.Environment {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		s.Env = make([]string, 0, len(keys))
		for _, k := range keys {
			if v := svc.Environment[k]; v != nil {
				s.Env = append(s.Env, k+"="+*v)
			} else {
				s.Env = append(s.Env, k)
			}
		}
	}
	return s
}

// TranslateService converts a Compose service configuration into Quasidock
// run.Options, attached HCN networks, and a deterministic ConfigHash.
func TranslateService(
	qdCtx *context.Context,
	project *types.Project,
	svc types.ServiceConfig,
	imgRef store.Ref,
	imgCfg oci.AppConfig,
	ext QuasidockExtension,
	plan NetworkPlan,
	number int,
	oneOff bool,
	links []store.LinkRequest,
) (TranslatedService, error) {
	var out TranslatedService
	if project == nil {
		return out, fmt.Errorf("project is required to translate service %s", svc.Name)
	}
	if err := validateUnsupportedServiceFields(svc); err != nil {
		return out, err
	}

	out.Warnings = collectServiceWarnings(svc)

	settings := buildSettings(svc, ext)
	hcnNetworks := ServiceHCNNetworks(svc, plan)
	if strings.EqualFold(strings.TrimSpace(svc.NetworkMode), "none") {
		hcnNetworks = nil
	}
	out.HCNNetworks = hcnNetworks

	publish, err := translatePorts(svc)
	if err != nil {
		return out, err
	}
	mountSpecs, err := translateMounts(project, svc, imgCfg)
	if err != nil {
		return out, err
	}
	resources, err := translateResources(svc)
	if err != nil {
		return out, err
	}
	restartPolicy, err := translateRestartPolicy(svc)
	if err != nil {
		return out, err
	}
	stopSig, stopTimeout, err := translateStopSettings(svc)
	if err != nil {
		return out, err
	}

	ep, literalEP, args := translateEntrypointAndCommand(svc, imgCfg)

	labels := make(map[string]string, len(svc.Labels)+8)
	for k, v := range svc.Labels {
		labels[k] = v
	}
	labels[LabelProject] = project.Name
	labels[LabelService] = svc.Name
	labels[LabelNumber] = strconv.Itoa(number)
	if oneOff {
		labels[LabelOneoff] = "True"
	} else {
		labels[LabelOneoff] = "False"
	}
	labels[LabelWorkingDir] = project.WorkingDir
	if cf := ConfigFilesValue(project); cf != "" {
		labels[LabelConfigFiles] = cf
	}
	if depsVal := formatDependsOnLabel(svc.DependsOn); depsVal != "" {
		labels[LabelDependsOn] = depsVal
	} else {
		delete(labels, LabelDependsOn)
	}
	delete(labels, LabelConfigHash)

	name := ContainerName(project.Name, svc.Name, number, svc.ContainerName)
	if oneOff {
		generated, err := OneOffContainerName(project.Name, svc.Name)
		if err != nil {
			return out, err
		}
		name = generated
	}

	opts := run.Options{
		ID:                effectiveImageRef(project.Name, svc),
		Image:             &imgRef,
		Name:              name,
		Publish:           publish,
		Resources:         resources,
		RestartPolicy:     restartPolicy,
		Mounts:            mountSpecs,
		Links:             append([]store.LinkRequest(nil), links...),
		Args:              args,
		Entrypoint:        ep,
		LiteralEntrypoint: literalEP,
		Workdir:           svc.WorkingDir,
		User:              svc.User,
		Labels:            labels,
		StopSignal:        stopSig,
		StopTimeout:       stopTimeout,
		Interactive:       svc.StdinOpen,
		TTY:               svc.Tty,
		Settings:          settings,
	}

	hash, err := computeConfigHash(imgRef.Manifest, opts, hcnNetworks)
	if err != nil {
		return out, err
	}
	opts.Labels[LabelConfigHash] = hash
	out.Options = opts
	out.ConfigHash = hash
	return out, nil
}

// ComputeServiceConfigHash computes a deterministic hash directly from a Compose
// service spec (without requiring the image to be pulled) for `compose config --hash`.
func ComputeServiceConfigHash(project *types.Project, svc types.ServiceConfig) (string, error) {
	ext, err := ParseQuasidockExtension(svc)
	if err != nil {
		return "", err
	}
	plan, err := ClassifyNetworks(project)
	if err != nil {
		return "", err
	}
	dummyRef := store.Ref{ID: effectiveImageRef(project.Name, svc), Manifest: effectiveImageRef(project.Name, svc)}
	dummyCfg := oci.AppConfig{ID: dummyRef.ID, Rootfs: oci.RootfsMSYS2}
	// If any volume target uses ${data}, treat dummyCfg as native so validation succeeds cleanly.
	for _, v := range svc.Volumes {
		if strings.HasPrefix(strings.ReplaceAll(v.Target, `\`, "/"), "${data}") {
			dummyCfg.Rootfs = ""
			break
		}
	}
	translated, err := TranslateService(nil, project, svc, dummyRef, dummyCfg, ext, plan, 1, false, nil)
	if err != nil {
		return "", err
	}
	return translated.ConfigHash, nil
}

func validateUnsupportedServiceFields(svc types.ServiceConfig) error {
	if svc.Privileged {
		return fmt.Errorf("service %s: privileged is not supported on Quasidock", svc.Name)
	}
	if len(svc.CapAdd) > 0 {
		return fmt.Errorf("service %s: cap_add is not supported on Quasidock", svc.Name)
	}
	if len(svc.Devices) > 0 {
		return fmt.Errorf("service %s: devices is not supported on Quasidock", svc.Name)
	}
	if len(svc.Tmpfs) > 0 {
		return fmt.Errorf("service %s: tmpfs is not supported on Quasidock", svc.Name)
	}
	if svc.Ipc != "" {
		return fmt.Errorf("service %s: ipc (%q) is not supported on Quasidock", svc.Name, svc.Ipc)
	}
	if svc.Pid != "" {
		return fmt.Errorf("service %s: pid (%q) is not supported on Quasidock", svc.Name, svc.Pid)
	}
	if svc.Uts != "" {
		return fmt.Errorf("service %s: uts (%q) is not supported on Quasidock", svc.Name, svc.Uts)
	}
	if svc.ReadOnly {
		return fmt.Errorf("service %s: read_only root filesystem is not supported on Quasidock", svc.Name)
	}
	if len(svc.VolumesFrom) > 0 {
		return fmt.Errorf("service %s: volumes_from is not supported on Quasidock", svc.Name)
	}
	if len(svc.Secrets) > 0 {
		return fmt.Errorf("service %s: secrets is not supported on Quasidock", svc.Name)
	}
	if len(svc.Configs) > 0 {
		return fmt.Errorf("service %s: configs is not supported on Quasidock", svc.Name)
	}

	mode := strings.ToLower(strings.TrimSpace(svc.NetworkMode))
	switch mode {
	case "", "default", "bridge", "host", "none":
	default:
		return fmt.Errorf("service %s: network_mode %q is not supported on Quasidock (supported: default, bridge, host, none)", svc.Name, svc.NetworkMode)
	}
	return nil
}

func collectServiceWarnings(svc types.ServiceConfig) []string {
	var warnings []string
	if len(svc.Expose) > 0 {
		warnings = append(warnings, fmt.Sprintf("warning: service %s: expose is advisory only on Quasidock; use ports to publish services", svc.Name))
	}
	if svc.Logging != nil {
		warnings = append(warnings, fmt.Sprintf("warning: service %s: custom logging configuration is ignored; Quasidock captures container stdio to container logs", svc.Name))
	}
	if svc.Hostname != "" {
		warnings = append(warnings, fmt.Sprintf("warning: service %s: hostname %q is ignored on Windows containers without separate network namespaces", svc.Name, svc.Hostname))
	}
	if svc.DomainName != "" {
		warnings = append(warnings, fmt.Sprintf("warning: service %s: domainname %q is ignored on Quasidock", svc.Name, svc.DomainName))
	}
	if len(svc.ExtraHosts) > 0 {
		warnings = append(warnings, fmt.Sprintf("warning: service %s: extra_hosts is ignored; AppContainer services resolve linked aliases via loopback", svc.Name))
	}
	if len(svc.DNS) > 0 {
		warnings = append(warnings, fmt.Sprintf("warning: service %s: custom dns settings are ignored on Quasidock", svc.Name))
	}
	return warnings
}

func translateEntrypointAndCommand(svc types.ServiceConfig, imgCfg oci.AppConfig) (*string, bool, []string) {
	if len(svc.Entrypoint) > 0 {
		if len(svc.Entrypoint) == 1 && svc.Entrypoint[0] == "" {
			empty := ""
			return &empty, true, append([]string(nil), svc.Command...)
		}
		ep := svc.Entrypoint[0]
		args := make([]string, 0, len(svc.Entrypoint)-1+len(svc.Command))
		args = append(args, svc.Entrypoint[1:]...)
		args = append(args, svc.Command...)
		return &ep, true, args
	}
	if svc.Entrypoint != nil {
		empty := ""
		return &empty, true, append([]string(nil), svc.Command...)
	}
	if len(svc.Command) > 0 {
		args := append([]string(nil), svc.Command...)
		if len(imgCfg.Entrypoint) > 0 {
			ep := imgCfg.ID
			return &ep, false, args
		}
		return nil, false, args
	}
	return nil, false, nil
}

func translatePorts(svc types.ServiceConfig) ([]services.PublishSpec, error) {
	if len(svc.Ports) == 0 {
		return nil, nil
	}
	specs := make([]services.PublishSpec, 0, len(svc.Ports))
	for _, p := range svc.Ports {
		if p.Protocol != "" && !strings.EqualFold(p.Protocol, "tcp") {
			return nil, fmt.Errorf("service %s: port protocol %q is not supported (only tcp is supported)", svc.Name, p.Protocol)
		}
		if strings.Contains(p.Published, "-") {
			return nil, fmt.Errorf("service %s: host port ranges (%q) are not supported on Quasidock", svc.Name, p.Published)
		}
		if p.Mode != "" && p.Mode != "ingress" && p.Mode != "host" {
			return nil, fmt.Errorf("service %s: port mode %q is not supported", svc.Name, p.Mode)
		}
		if p.Target == 0 || p.Target > 65535 {
			return nil, fmt.Errorf("service %s: invalid container port %d", svc.Name, p.Target)
		}

		hostIP := strings.TrimSpace(p.HostIP)
		if hostIP != "" {
			hostIP = strings.TrimPrefix(strings.TrimSuffix(hostIP, "]"), "[")
			ip, err := netip.ParseAddr(hostIP)
			if err != nil || ip.Zone() != "" {
				return nil, fmt.Errorf("service %s: invalid port host_ip %q", svc.Name, p.HostIP)
			}
			hostIP = ip.Unmap().String()
		}

		hostPort := strings.TrimSpace(p.Published)
		if hostPort != "" {
			n, err := strconv.ParseUint(hostPort, 10, 16)
			if err != nil {
				return nil, fmt.Errorf("service %s: invalid published port %q: expected 0-65535", svc.Name, p.Published)
			}
			if n == 0 {
				hostPort = ""
			} else {
				hostPort = strconv.Itoa(int(n))
			}
		}

		specs = append(specs, services.PublishSpec{
			Target: strconv.Itoa(int(p.Target)),
			PortBinding: store.PortBinding{
				HostIP:   hostIP,
				HostPort: hostPort,
			},
		})
	}
	return specs, nil
}

func translateMounts(project *types.Project, svc types.ServiceConfig, imgCfg oci.AppConfig) ([]mounts.Spec, error) {
	if len(svc.Volumes) == 0 {
		return nil, nil
	}
	specs := make([]mounts.Spec, 0, len(svc.Volumes))
	for _, v := range svc.Volumes {
		if v.ReadOnly {
			return nil, fmt.Errorf("service %s: read-only mounts are not supported on Quasidock (%s)", svc.Name, v.Target)
		}

		if v.Type == types.VolumeTypeNamedPipe || mounts.IsPipePath(v.Source) {
			src, err := mounts.NormalizePipePath(v.Source)
			if err != nil {
				return nil, fmt.Errorf("service %s named pipe mount: %w", svc.Name, err)
			}
			dst, err := mounts.NormalizePipePath(v.Target)
			if err != nil {
				return nil, fmt.Errorf("service %s named pipe mount: %w", svc.Name, err)
			}
			if !strings.EqualFold(src, dst) {
				return nil, fmt.Errorf("service %s: named pipe mount source %q and target %q must match on Quasidock", svc.Name, src, dst)
			}
			specs = append(specs, mounts.Spec{Type: "npipe", Source: src, Target: src})
			continue
		}

		switch v.Type {
		case types.VolumeTypeTmpfs, types.VolumeTypeCluster, types.VolumeTypeImage:
			return nil, fmt.Errorf("service %s: mount type %q is not supported on Quasidock", svc.Name, v.Type)
		case types.VolumeTypeBind, types.VolumeTypeVolume, "":
		default:
			return nil, fmt.Errorf("service %s: unsupported mount type %q", svc.Name, v.Type)
		}

		var target, posixTarget string
		if imgCfg.Rootfs == oci.RootfsMSYS2 && strings.HasPrefix(v.Target, "/") && !strings.HasPrefix(v.Target, "//") {
			if strings.ContainsAny(v.Target, "\\\x00") {
				return nil, fmt.Errorf("service %s: invalid POSIX mount target %q", svc.Name, v.Target)
			}
			posixTarget = v.Target
		} else {
			if strings.HasPrefix(v.Target, "/") && imgCfg.Rootfs != oci.RootfsMSYS2 {
				return nil, fmt.Errorf("service %s: native Windows image requires $${data} mount target, got %q (use $${data}/... in compose YAML)", svc.Name, v.Target)
			}
			norm, err := mounts.NormalizeTarget(v.Target)
			if err != nil {
				return nil, fmt.Errorf("service %s: %w", svc.Name, err)
			}
			target = norm
		}

		if v.Type == types.VolumeTypeBind {
			src := strings.TrimSpace(v.Source)
			if src == "" {
				return nil, fmt.Errorf("service %s: bind mount source is required for target %q", svc.Name, v.Target)
			}
			if !filepath.IsAbs(src) && project.WorkingDir != "" {
				src = filepath.Join(project.WorkingDir, src)
			}
			src = filepath.Clean(src)
			specs = append(specs, mounts.Spec{
				Type:        "bind",
				Source:      src,
				Target:      target,
				POSIXTarget: posixTarget,
			})
			continue
		}

		// Volume mount
		if strings.TrimSpace(v.Source) == "" {
			specs = append(specs, mounts.Spec{
				Type:        "volume",
				Target:      target,
				POSIXTarget: posixTarget,
				Anonymous:   true,
			})
			continue
		}
		volCfg, exists := project.Volumes[v.Source]
		if !exists {
			return nil, fmt.Errorf("service %s refers to undefined volume %q", svc.Name, v.Source)
		}
		volName := DefaultVolumeName(project.Name, v.Source, volCfg.Name)
		if err := mounts.ValidateName(volName); err != nil {
			return nil, fmt.Errorf("service %s volume %q (%s): %w", svc.Name, v.Source, volName, err)
		}
		specs = append(specs, mounts.Spec{
			Type:        "volume",
			Source:      volName,
			Target:      target,
			POSIXTarget: posixTarget,
		})
	}
	return specs, nil
}

func translateResources(svc types.ServiceConfig) (store.ContainerResources, error) {
	var res store.ContainerResources
	var cpus float64
	if svc.CPUS > 0 {
		cpus = float64(svc.CPUS)
	} else if svc.Deploy != nil && svc.Deploy.Resources.Limits != nil && svc.Deploy.Resources.Limits.NanoCPUs > 0 {
		cpus = float64(svc.Deploy.Resources.Limits.NanoCPUs)
	}
	if cpus > 0 {
		nano, err := run.ParseCPUs(strconv.FormatFloat(cpus, 'f', -1, 64))
		if err != nil {
			return res, fmt.Errorf("service %s: %w", svc.Name, err)
		}
		res.NanoCPUs = nano
	}

	var mem int64
	if svc.MemLimit > 0 {
		mem = int64(svc.MemLimit)
	} else if svc.Deploy != nil && svc.Deploy.Resources.Limits != nil && svc.Deploy.Resources.Limits.MemoryBytes > 0 {
		mem = int64(svc.Deploy.Resources.Limits.MemoryBytes)
	}
	if mem > 0 {
		res.Memory = mem
	}

	var pids int64
	if svc.PidsLimit != 0 {
		pids = svc.PidsLimit
	} else if svc.Deploy != nil && svc.Deploy.Resources.Limits != nil && svc.Deploy.Resources.Limits.Pids != 0 {
		pids = svc.Deploy.Resources.Limits.Pids
	}
	if pids != 0 {
		parsed, err := run.ParsePidsLimit(strconv.FormatInt(pids, 10))
		if err != nil {
			return res, fmt.Errorf("service %s: %w", svc.Name, err)
		}
		res.PidsLimit = parsed
	}
	return res, nil
}

func translateRestartPolicy(svc types.ServiceConfig) (store.RestartPolicy, error) {
	if strings.TrimSpace(svc.Restart) != "" {
		p, err := run.ParseRestartPolicy(strings.TrimSpace(svc.Restart))
		if err != nil {
			return p, fmt.Errorf("service %s: %w", svc.Name, err)
		}
		return p, nil
	}
	if svc.Deploy != nil && svc.Deploy.RestartPolicy != nil && strings.TrimSpace(svc.Deploy.RestartPolicy.Condition) != "" {
		cond := strings.ToLower(strings.TrimSpace(svc.Deploy.RestartPolicy.Condition))
		switch cond {
		case "none":
			return store.RestartPolicy{Name: "no"}, nil
		case "any":
			return store.RestartPolicy{Name: "always"}, nil
		case "on-failure":
			var retries int
			if svc.Deploy.RestartPolicy.MaxAttempts != nil {
				retries = int(*svc.Deploy.RestartPolicy.MaxAttempts)
			}
			return store.RestartPolicy{Name: "on-failure", MaximumRetryCount: retries}, nil
		default:
			return store.RestartPolicy{}, fmt.Errorf("service %s: unsupported deploy.restart_policy.condition %q", svc.Name, cond)
		}
	}
	return store.RestartPolicy{Name: "no"}, nil
}

func translateStopSettings(svc types.ServiceConfig) (run.KillSignal, *int, error) {
	var sig run.KillSignal
	if strings.TrimSpace(svc.StopSignal) != "" {
		parsed, err := run.ParseKillSignal(strings.TrimSpace(svc.StopSignal))
		if err != nil {
			return "", nil, fmt.Errorf("service %s: %w", svc.Name, err)
		}
		sig = parsed
	}
	var timeout *int
	if svc.StopGracePeriod != nil {
		d := time.Duration(*svc.StopGracePeriod)
		secs := int(d.Round(time.Second) / time.Second)
		if err := run.ValidateStopTimeout(secs); err != nil {
			return "", nil, fmt.Errorf("service %s stop_grace_period: %w", svc.Name, err)
		}
		timeout = &secs
	}
	return sig, timeout, nil
}

func formatDependsOnLabel(deps types.DependsOnConfig) string {
	if len(deps) == 0 {
		return ""
	}
	names := make([]string, 0, len(deps))
	for k := range deps {
		names = append(names, k)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		d := deps[name]
		cond := d.Condition
		if cond == "" {
			cond = types.ServiceConditionStarted
		}
		parts = append(parts, fmt.Sprintf("%s:%s:%t", name, cond, d.Required))
	}
	return strings.Join(parts, ",")
}

func computeConfigHash(imageManifest string, opts run.Options, hcnNetworks []string) (string, error) {
	// Normalize unordered or pointer fields into a canonical JSON structure.
	labels := make([]string, 0, len(opts.Labels))
	for k, v := range opts.Labels {
		if k == LabelConfigHash {
			continue
		}
		labels = append(labels, k+"="+v)
	}
	sort.Strings(labels)

	sortedHCN := append([]string(nil), hcnNetworks...)
	sort.Strings(sortedHCN)

	sortedLinks := make([]string, 0, len(opts.Links))
	for _, l := range opts.Links {
		sortedLinks = append(sortedLinks, l.Target+"->"+l.Alias)
	}
	sort.Strings(sortedLinks)

	payload := struct {
		ImageManifest     string
		ImageRef          string
		Entrypoint        *string
		LiteralEntrypoint bool
		Args              []string
		Workdir           string
		User              string
		StopSignal        string
		StopTimeout       *int
		Interactive       bool
		TTY               bool
		Publish           []services.PublishSpec
		Mounts            []mounts.Spec
		Resources         store.ContainerResources
		RestartPolicy     store.RestartPolicy
		Settings          run.Settings
		HCNNetworks       []string
		Links             []string
		Labels            []string
	}{
		ImageManifest:     imageManifest,
		ImageRef:          opts.ID,
		Entrypoint:        opts.Entrypoint,
		LiteralEntrypoint: opts.LiteralEntrypoint,
		Args:              opts.Args,
		Workdir:           opts.Workdir,
		User:              opts.User,
		StopSignal:        string(opts.StopSignal),
		StopTimeout:       opts.StopTimeout,
		Interactive:       opts.Interactive,
		TTY:               opts.TTY,
		Publish:           opts.Publish,
		Mounts:            opts.Mounts,
		Resources:         opts.Resources,
		RestartPolicy:     opts.RestartPolicy,
		Settings:          opts.Settings,
		HCNNetworks:       sortedHCN,
		Links:             sortedLinks,
		Labels:            labels,
	}

	b, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func resolveServiceScale(svc types.ServiceConfig, cliScale map[string]int) (int, error) {
	scale := 1
	if svc.Scale != nil {
		scale = *svc.Scale
	} else if svc.Deploy != nil && svc.Deploy.Replicas != nil {
		scale = *svc.Deploy.Replicas
	}
	if n, ok := cliScale[svc.Name]; ok {
		scale = n
	}
	if scale < 0 {
		return 0, fmt.Errorf("service %s: scale must be non-negative (got %d)", svc.Name, scale)
	}
	if scale > 1 && svc.ContainerName != "" {
		return 0, fmt.Errorf("service %s: cannot scale to %d when container_name %q is set", svc.Name, scale, svc.ContainerName)
	}
	return scale, nil
}

func isServiceBuildable(svc types.ServiceConfig, ext QuasidockExtension) bool {
	return ext.Recipe != "" || svc.Build != nil
}

// suppress unused warning if needed when slices is used elsewhere
var _ = slices.Equal[[]string]
