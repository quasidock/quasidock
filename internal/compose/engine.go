package compose

import (
	"bytes"
	stdcontext "context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/grants"
	"github.com/quasidock/quasidock/internal/hkcu"
	"github.com/quasidock/quasidock/internal/lazy"
	"github.com/quasidock/quasidock/internal/lifecycle"
	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/run"
	"github.com/quasidock/quasidock/internal/services"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/win32"
)

// Engine executes Compose lifecycle commands against a Quasidock Context.
type Engine struct {
	Ctx     *context.Context
	Network NetworkBackend
}

// NewEngine creates an Engine with the given Context and network backend.
// If backend is zero-valued, DefaultNetworkBackend is used.
func NewEngine(ctx *context.Context, backend NetworkBackend) *Engine {
	if backend.List == nil && backend.Elevated == nil && backend.CreatePrivate == nil && backend.DeleteNetwork == nil {
		backend = DefaultNetworkBackend()
	}
	return &Engine{
		Ctx:     ctx,
		Network: backend,
	}
}

// UpOptions configures `compose up`.
type UpOptions struct {
	Services             []string
	Detach               bool
	Build                bool
	NoBuild              bool
	ForceRecreate        bool
	NoRecreate           bool
	NoDeps               bool
	RemoveOrphans        bool
	PullPolicy           string
	Scale                map[string]int
	Timeout              *int
	Wait                 bool
	WaitTimeout          time.Duration
	AbortOnContainerExit bool
	ExitCodeFrom         string
	NoColor              bool
	NoLogPrefix          bool
}

// DownOptions configures `compose down`.
type DownOptions struct {
	RemoveVolumes bool
	RemoveOrphans bool
	RemoveImages  string // "", "local", "all"
	Timeout       *int
}

// PsOptions configures `compose ps`.
type PsOptions struct {
	Services     []string
	All          bool
	Quiet        bool
	Status       []string
	Format       string // "table" | "json"
	ShowServices bool
}

// PsEntry represents a JSON row emitted by `compose ps --format json`.
type PsEntry struct {
	ID       string `json:"ID"`
	Name     string `json:"Name"`
	Image    string `json:"Image"`
	Command  string `json:"Command"`
	Project  string `json:"Project"`
	Service  string `json:"Service"`
	State    string `json:"State"`
	Status   string `json:"Status"`
	ExitCode int    `json:"ExitCode"`
	Ports    string `json:"Ports,omitempty"`
}

// ConfigOptions configures `compose config`.
type ConfigOptions struct {
	Format   string // "yaml" | "json"
	Quiet    bool
	Services bool
	Volumes  bool
	Profiles bool
	Hash     string
	Output   string
}

// StartOptions configures `compose start`.
type StartOptions struct {
	Services []string
}

// StopOptions configures `compose stop`.
type StopOptions struct {
	Services []string
	Timeout  *int
}

// RestartOptions configures `compose restart`.
type RestartOptions struct {
	Services []string
	Timeout  *int
	NoDeps   bool
}

// RmOptions configures `compose rm`.
type RmOptions struct {
	Services []string
	Force    bool
	Stop     bool
	Volumes  bool
}

// ExecOptions configures `compose exec`.
type ExecOptions struct {
	Service string
	Args    []string
	Detach  bool
	NoTTY   bool
	User    string
	Workdir string
	Env     []string
	Index   int
}

// RunOptions configures `compose run`.
type RunOptions struct {
	Service       string
	Args          []string
	Detach        bool
	Remove        bool
	NoDeps        bool
	ServicePorts  bool
	Publish       []services.PublishSpec
	Volumes       []mounts.Spec
	Env           []string
	Labels        map[string]string
	Name          string
	Workdir       string
	User          string
	Entrypoint    string
	EntrypointSet bool
	NoTTY         bool
	Interactive   bool
	Build         bool
}

// LsOptions configures `compose ls`.
type LsOptions struct {
	All    bool
	Quiet  bool
	Format string // "table" | "json"
}

// Up converges, starts, waits on dependencies, and optionally attaches logs
// for the Compose project.
func (e *Engine) Up(ctx stdcontext.Context, project *types.Project, opts UpOptions) (uint32, error) {
	if project == nil {
		return 1, errors.New("compose project is required")
	}
	if opts.ForceRecreate && opts.NoRecreate {
		return 1, errors.New("--force-recreate and --no-recreate cannot be combined")
	}
	if opts.Build && opts.NoBuild {
		return 1, errors.New("--build and --no-build cannot be combined")
	}
	if opts.Wait {
		opts.Detach = true
	}
	if opts.ExitCodeFrom != "" {
		if _, ok := project.Services[opts.ExitCodeFrom]; !ok {
			return 1, fmt.Errorf("--exit-code-from: unknown service %q", opts.ExitCodeFrom)
		}
		opts.AbortOnContainerExit = true
	}
	for name, val := range opts.Scale {
		if _, ok := project.Services[name]; !ok {
			return 1, fmt.Errorf("--scale: unknown service %q", name)
		}
		if val < 0 {
			return 1, fmt.Errorf("--scale %s=%d: scale must be non-negative", name, val)
		}
	}

	order, err := StartupOrder(project, opts.Services, !opts.NoDeps)
	if err != nil {
		return 1, err
	}
	if opts.ExitCodeFrom != "" && !slices.Contains(order, opts.ExitCodeFrom) {
		return 1, fmt.Errorf("--exit-code-from: service %q is not part of the selected services", opts.ExitCodeFrom)
	}

	if err := e.ensureProjectVolumes(project); err != nil {
		return 1, err
	}

	plan, err := EnsureNetworks(e.Ctx, project, e.Network)
	if err != nil {
		return 1, err
	}

	existingContainers, err := ListProjectContainers(e.Ctx.Store, project.Name, false)
	if err != nil {
		return 1, err
	}

	if opts.RemoveOrphans {
		for _, c := range existingContainers {
			svcName := c.Config.Labels[LabelService]
			if _, ok := project.Services[svcName]; ok {
				continue
			}
			e.Ctx.Note("Removing orphan container %s", c.BareName())
			if err := e.stopAndRemoveContainer(ctx, c, opts.Timeout, false); err != nil {
				return 1, err
			}
		}
		existingContainers, err = ListProjectContainers(e.Ctx.Store, project.Name, false)
		if err != nil {
			return 1, err
		}
	}

	byServiceNum := make(map[string]map[int]store.ContainerRecord)
	for _, c := range existingContainers {
		svcName := c.Config.Labels[LabelService]
		if byServiceNum[svcName] == nil {
			byServiceNum[svcName] = make(map[int]store.ContainerRecord)
		}
		byServiceNum[svcName][ContainerNumber(c)] = c
	}

	primaryContainers := make(map[string]string)
	serviceConfigs := make(map[string]oci.AppConfig)
	serviceSpecMap := make(map[string]types.ServiceConfig)
	startedByService := make(map[string][]store.ContainerRecord)
	var logTargets []LogTarget
	var startedOrder []string

	for _, svcName := range order {
		svc := project.Services[svcName]
		serviceSpecMap[svcName] = svc

		ext, err := ParseQuasidockExtension(svc)
		if err != nil {
			return 1, err
		}
		scale, err := resolveServiceScale(svc, opts.Scale)
		if err != nil {
			return 1, err
		}

		// Wait on upstream dependency conditions before creating/starting svc.
		if !opts.NoDeps {
			if err := e.waitForDependencies(ctx, svc, startedByService, serviceSpecMap, serviceConfigs, opts.WaitTimeout); err != nil {
				return 1, err
			}
		}

		if scale == 0 {
			for num, existing := range byServiceNum[svcName] {
				if err := e.stopAndRemoveContainer(ctx, existing, opts.Timeout, false); err != nil {
					return 1, err
				}
				delete(byServiceNum[svcName], num)
			}
			continue
		}

		imgRef, imgCfg, err := EnsureServiceImage(e.Ctx, project, svc, ext, opts.PullPolicy, opts.Build, opts.NoBuild)
		if err != nil {
			return 1, err
		}
		serviceConfigs[svcName] = imgCfg

		links, err := ResolveServiceLinks(e.Ctx, project, svc, imgCfg, ext, primaryContainers, serviceConfigs, plan)
		if err != nil {
			return 1, err
		}

		// Remove excess scaled replicas.
		for num, existing := range byServiceNum[svcName] {
			if num > scale {
				if err := e.stopAndRemoveContainer(ctx, existing, opts.Timeout, false); err != nil {
					return 1, err
				}
				delete(byServiceNum[svcName], num)
			}
		}

		warned := false
		for num := 1; num <= scale; num++ {
			translated, err := TranslateService(e.Ctx, project, svc, imgRef, imgCfg, ext, plan, num, false, links)
			if err != nil {
				return 1, err
			}
			if !warned {
				warned = true
				for _, w := range translated.Warnings {
					e.Ctx.Note("%s", w)
				}
			}

			existing, hasExisting := findExistingReplica(byServiceNum[svcName], num, svc.ContainerName)
			var rec *store.ContainerRecord

			if !hasExisting {
				rec, err = e.createAndStartContainer(translated.Options, translated.HCNNetworks)
				if err != nil {
					return 1, fmt.Errorf("starting service %s (%d): %w", svcName, num, err)
				}
			} else if opts.ForceRecreate || (!opts.NoRecreate && existing.Config.Labels[LabelConfigHash] != translated.ConfigHash) {
				e.Ctx.Note("Recreating %s", existing.BareName())
				if err := e.stopAndRemoveContainer(ctx, existing, opts.Timeout, false); err != nil {
					return 1, fmt.Errorf("recreating %s: %w", existing.BareName(), err)
				}
				rec, err = e.createAndStartContainer(translated.Options, translated.HCNNetworks)
				if err != nil {
					return 1, fmt.Errorf("recreating %s: %w", existing.BareName(), err)
				}
			} else {
				if !e.Ctx.Store.IsContainerRunning(existing.ID) {
					rec, err = run.StartContainer(e.Ctx, existing.ID)
					if err != nil {
						return 1, fmt.Errorf("starting %s: %w", existing.BareName(), err)
					}
				} else {
					rec = &existing
				}
			}

			if num == 1 {
				primaryContainers[svcName] = rec.ID
			}
			startedByService[svcName] = append(startedByService[svcName], *rec)
			if !slices.Contains(startedOrder, svcName) {
				startedOrder = append(startedOrder, svcName)
			}
			logTargets = append(logTargets, LogTarget{
				Container: *rec,
				Label:     logLabel(project.Name, svcName, num, rec.BareName()),
			})
		}
	}

	if opts.Wait {
		waitCtx := ctx
		var stopWait stdcontext.CancelFunc = func() {}
		if opts.WaitTimeout > 0 {
			waitCtx, stopWait = stdcontext.WithTimeout(ctx, opts.WaitTimeout)
		}
		defer stopWait()
		for _, svcName := range startedOrder {
			svc := serviceSpecMap[svcName]
			imgCfg := serviceConfigs[svcName]
			hcSpec, err := ResolveHealthSpec(svc, imgCfg)
			if err != nil {
				return 1, err
			}
			for _, rec := range startedByService[svcName] {
				if hcSpec.Enabled {
					if err := WaitHealthy(waitCtx, e.Ctx, rec, svc, imgCfg); err != nil {
						return 1, err
					}
				} else if !e.Ctx.Store.IsContainerRunning(rec.ID) {
					return 1, fmt.Errorf("service %s (%s) is not running", svcName, rec.BareName())
				}
			}
		}
	}

	if opts.Detach || len(logTargets) == 0 {
		return 0, nil
	}

	return e.attachForeground(ctx, startedOrder, startedByService, logTargets, opts)
}

func (e *Engine) attachForeground(
	ctx stdcontext.Context,
	startedOrder []string,
	startedByService map[string][]store.ContainerRecord,
	logTargets []LogTarget,
	opts UpOptions,
) (uint32, error) {
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)

	type waitResult struct {
		service string
		id      string
		code    uint32
		err     error
	}

	var exitCode uint32
	var recordedExitFrom bool

	exitCh := make(chan waitResult, len(logTargets))
	waitCtx, cancelWait := stdcontext.WithCancel(stdcontext.Background())
	defer cancelWait()

	remaining := 0
	for svcName, recs := range startedByService {
		svcName := svcName
		for _, rec := range recs {
			rec := rec
			if !e.Ctx.Store.IsContainerRunning(rec.ID) {
				// Ignore dependencies that already completed before attach began (such as
				// service_completed_successfully init containers), while still capturing
				// --exit-code-from if the target service finished instantaneously.
				if cur, readErr := e.Ctx.Store.ReadContainer(rec.ID); readErr == nil && cur != nil {
					if svcName == opts.ExitCodeFrom && !recordedExitFrom {
						exitCode = uint32(cur.State.ExitCode)
						recordedExitFrom = true
					}
				}
				continue
			}
			remaining++
			go func() {
				code, err := run.WaitContainer(waitCtx, e.Ctx, rec.ID)
				exitCh <- waitResult{service: svcName, id: rec.ID, code: code, err: err}
			}()
		}
	}

	logCtx, cancelLogs := stdcontext.WithCancel(stdcontext.Background())
	defer cancelLogs()
	logsDone := make(chan error, 1)
	go func() {
		logsDone <- StreamProjectLogs(logCtx, e.Ctx, logTargets, LogOptions{
			Follow:      true,
			Tail:        -1,
			NoColor:     opts.NoColor,
			NoLogPrefix: opts.NoLogPrefix,
		}, e.Ctx.Stdout, e.Ctx.Stderr)
	}()

	stopReverse := func(forceKill bool) {
		for i := len(startedOrder) - 1; i >= 0; i-- {
			svcName := startedOrder[i]
			for _, rec := range startedByService[svcName] {
				if !e.Ctx.Store.IsContainerRunning(rec.ID) {
					continue
				}
				if forceKill {
					_, _ = run.KillContainer(e.Ctx, rec.ID, run.SignalKILL)
				} else {
					stopCtx, cancel := stdcontext.WithCancel(stdcontext.Background())
					done := make(chan struct{})
					go func() {
						_, _ = run.StopContainer(stopCtx, e.Ctx, rec.ID, opts.Timeout)
						close(done)
					}()
					select {
					case <-done:
						cancel()
					case <-sigCh:
						e.Ctx.Note("Force killing remaining containers...")
						cancel()
						<-done
						_, _ = run.KillContainer(e.Ctx, rec.ID, run.SignalKILL)
						forceKill = true
					}
				}
			}
		}
	}

	drainLogs := func() error {
		timer := time.NewTimer(500 * time.Millisecond)
		defer timer.Stop()
		select {
		case err := <-logsDone:
			return err
		case <-timer.C:
			cancelLogs()
			return <-logsDone
		}
	}

	if opts.AbortOnContainerExit && recordedExitFrom {
		e.Ctx.Note("%s exited with code %d", opts.ExitCodeFrom, exitCode)
		cancelWait()
		stopReverse(false)
		logErr := drainLogs()
		return exitCode, logErr
	}

	for remaining > 0 {
		select {
		case <-ctx.Done():
			cancelWait()
			e.Ctx.Note("Gracefully stopping... (press Ctrl+C again to force)")
			stopReverse(false)
			_ = drainLogs()
			return 0, nil
		case <-sigCh:
			cancelWait()
			e.Ctx.Note("Gracefully stopping... (press Ctrl+C again to force)")
			stopReverse(false)
			_ = drainLogs()
			return 0, nil
		case res := <-exitCh:
			remaining--
			if res.service == opts.ExitCodeFrom && !recordedExitFrom {
				exitCode = res.code
				recordedExitFrom = true
			}
			if opts.AbortOnContainerExit {
				if opts.ExitCodeFrom == "" {
					exitCode = res.code
				}
				e.Ctx.Note("%s exited with code %d", res.service, res.code)
				cancelWait()
				stopReverse(false)
				logErr := drainLogs()
				return exitCode, logErr
			}
		}
	}

	logErr := drainLogs()
	return exitCode, logErr
}

func (e *Engine) waitForDependencies(
	ctx stdcontext.Context,
	svc types.ServiceConfig,
	startedByService map[string][]store.ContainerRecord,
	serviceSpecMap map[string]types.ServiceConfig,
	serviceConfigs map[string]oci.AppConfig,
	waitTimeout time.Duration,
) error {
	if len(svc.DependsOn) == 0 {
		return nil
	}
	depNames := make([]string, 0, len(svc.DependsOn))
	for k := range svc.DependsOn {
		depNames = append(depNames, k)
	}
	sort.Strings(depNames)

	for _, depName := range depNames {
		depCfg := svc.DependsOn[depName]
		cond := depCfg.Condition
		if cond == "" || cond == types.ServiceConditionStarted {
			continue
		}
		recs := startedByService[depName]
		if len(recs) == 0 {
			if !depCfg.Required {
				continue
			}
			return fmt.Errorf("service %s depends on %s (%s), which has no running replicas", svc.Name, depName, cond)
		}
		switch cond {
		case types.ServiceConditionCompletedSuccessfully:
			for _, rec := range recs {
				code, err := run.WaitContainer(ctx, e.Ctx, rec.ID)
				if err != nil {
					return fmt.Errorf("waiting for dependency %s: %w", depName, err)
				}
				if code != 0 {
					return fmt.Errorf("dependency service %s (%s) exited with code %d", depName, rec.BareName(), code)
				}
			}
		case types.ServiceConditionHealthy:
			waitCtx := ctx
			var stop stdcontext.CancelFunc = func() {}
			if waitTimeout > 0 {
				waitCtx, stop = stdcontext.WithTimeout(ctx, waitTimeout)
			}
			depSvc := serviceSpecMap[depName]
			depImgCfg := serviceConfigs[depName]
			for _, rec := range recs {
				if err := WaitHealthy(waitCtx, e.Ctx, rec, depSvc, depImgCfg); err != nil {
					stop()
					return err
				}
			}
			stop()
		}
	}
	return nil
}

// Down stops and removes containers, non-external project networks, and
// optionally volumes and images for the project. project may be nil when
// projectName is supplied for store-only cleanup.
func (e *Engine) Down(ctx stdcontext.Context, project *types.Project, projectName string, opts DownOptions) error {
	if project != nil {
		projectName = project.Name
	}
	if projectName == "" {
		return errors.New("project name is required")
	}
	switch opts.RemoveImages {
	case "", "local", "all":
	default:
		return fmt.Errorf("unsupported --rmi value %q (use local or all)", opts.RemoveImages)
	}
	if ctx == nil {
		ctx = stdcontext.Background()
	}

	containers, err := ListProjectContainers(e.Ctx.Store, projectName, true)
	if err != nil {
		return err
	}

	var ordered []store.ContainerRecord
	if project != nil {
		order, err := ShutdownOrder(project, nil)
		if err != nil {
			return err
		}
		used := make(map[string]bool, len(containers))
		for _, svcName := range order {
			for _, c := range containers {
				if c.Config.Labels[LabelService] == svcName && !used[c.ID] {
					ordered = append(ordered, c)
					used[c.ID] = true
				}
			}
		}
		for _, c := range containers {
			if used[c.ID] {
				continue
			}
			if IsOneOff(c) || opts.RemoveOrphans {
				ordered = append(ordered, c)
				used[c.ID] = true
			}
		}
	} else {
		ordered = containers
	}

	var errs []error
	removedNetworkIDs := make(map[string]bool)
	for _, c := range ordered {
		for id := range c.HostConfig.Networks {
			removedNetworkIDs[id] = true
		}
		if err := e.stopAndRemoveContainer(ctx, c, opts.Timeout, opts.RemoveVolumes); err != nil {
			errs = append(errs, err)
		}
	}

	if opts.RemoveVolumes {
		if err := e.removeProjectVolumes(project, projectName); err != nil {
			errs = append(errs, err)
		}
	}

	if project != nil {
		if _, err := RemoveNetworks(e.Ctx, project, e.Network); err != nil {
			errs = append(errs, err)
		}
	} else if len(removedNetworkIDs) > 0 {
		if err := e.removeStoreOnlyProjectNetworks(projectName, removedNetworkIDs); err != nil {
			errs = append(errs, err)
		}
	}

	if opts.RemoveImages != "" && project != nil {
		if err := e.removeProjectImages(project, opts.RemoveImages); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Ps prints Compose project containers or service names.
func (e *Engine) Ps(project *types.Project, projectName string, opts PsOptions) error {
	if project != nil {
		projectName = project.Name
	}
	if opts.ShowServices {
		if project == nil {
			return errors.New("--services requires a Compose file")
		}
		names := make([]string, 0, len(project.Services))
		for name := range project.Services {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			fmt.Fprintln(e.Ctx.Stdout, name)
		}
		return nil
	}

	containers, err := ListProjectContainers(e.Ctx.Store, projectName, false)
	if err != nil {
		return err
	}

	svcFilter := make(map[string]bool, len(opts.Services))
	for _, s := range opts.Services {
		if project != nil {
			if _, ok := project.Services[s]; !ok {
				return fmt.Errorf("no such service: %q", s)
			}
		}
		svcFilter[s] = true
	}
	statusFilter := make(map[string]bool, len(opts.Status))
	for _, st := range opts.Status {
		st = strings.ToLower(strings.TrimSpace(st))
		switch st {
		case "paused", "restarting", "removing", "running", "dead", "created", "exited":
			statusFilter[st] = true
		default:
			return fmt.Errorf("unsupported --status value %q", st)
		}
	}

	showAll := opts.All || len(statusFilter) > 0
	var filtered []store.ContainerRecord
	for _, c := range containers {
		if len(svcFilter) > 0 && !svcFilter[c.Config.Labels[LabelService]] {
			continue
		}
		st := containerStatusString(c)
		if !showAll && st != "running" && st != "restarting" {
			continue
		}
		if len(statusFilter) > 0 && !statusFilter[st] {
			continue
		}
		filtered = append(filtered, c)
	}

	if opts.Quiet {
		for _, c := range filtered {
			fmt.Fprintln(e.Ctx.Stdout, c.ShortID())
		}
		return nil
	}

	format := strings.ToLower(strings.TrimSpace(opts.Format))
	if format == "" {
		format = "table"
	}
	entries := make([]PsEntry, 0, len(filtered))
	now := time.Now()
	for _, c := range filtered {
		entries = append(entries, PsEntry{
			ID:       c.ID,
			Name:     c.BareName(),
			Image:    displayImage(c),
			Command:  displayCommand(c),
			Project:  c.Config.Labels[LabelProject],
			Service:  c.Config.Labels[LabelService],
			State:    containerStatusString(c),
			Status:   displayStatus(c, now),
			ExitCode: c.State.ExitCode,
			Ports:    formatPorts(c),
		})
	}

	switch format {
	case "json":
		enc := json.NewEncoder(e.Ctx.Stdout)
		enc.SetEscapeHTML(false)
		return enc.Encode(entries)
	case "table":
		tw := tabwriter.NewWriter(e.Ctx.Stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(tw, "NAME\tIMAGE\tCOMMAND\tSERVICE\tCREATED\tSTATUS\tPORTS")
		for i, c := range filtered {
			ent := entries[i]
			created := formatRelative(c.Created, now)
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", ent.Name, ent.Image, ent.Command, ent.Service, created, ent.Status, ent.Ports)
		}
		return tw.Flush()
	default:
		return fmt.Errorf("unsupported --format %q (use table or json)", opts.Format)
	}
}

// Logs streams multiplexed container logs for the project.
func (e *Engine) Logs(ctx stdcontext.Context, project *types.Project, projectName string, opts LogOptions) error {
	if project != nil {
		projectName = project.Name
	}
	if projectName == "" {
		return errors.New("project name is required")
	}
	containers, err := ListProjectContainers(e.Ctx.Store, projectName, false)
	if err != nil {
		return err
	}
	svcFilter := make(map[string]bool, len(opts.Services))
	for _, s := range opts.Services {
		if project != nil {
			if _, ok := project.Services[s]; !ok {
				return fmt.Errorf("no such service: %q", s)
			}
		}
		svcFilter[s] = true
	}

	var targets []LogTarget
	for _, c := range containers {
		svc := c.Config.Labels[LabelService]
		if len(svcFilter) > 0 && !svcFilter[svc] {
			continue
		}
		targets = append(targets, LogTarget{
			Container: c,
			Label:     logLabel(projectName, svc, ContainerNumber(c), c.BareName()),
		})
	}
	if len(targets) == 0 {
		return nil
	}
	return StreamProjectLogs(ctx, e.Ctx, targets, opts, e.Ctx.Stdout, e.Ctx.Stderr)
}

// Config renders, validates, or extracts lists/hashes from the loaded project.
func (e *Engine) Config(project *types.Project, opts ConfigOptions) error {
	if project == nil {
		return errors.New("compose project is required")
	}
	if opts.Quiet {
		return nil
	}
	outWriter := e.Ctx.Stdout
	var outFile *os.File
	if opts.Output != "" {
		f, err := os.Create(opts.Output)
		if err != nil {
			return err
		}
		outFile = f
		outWriter = f
		defer func() { _ = outFile.Close() }()
	}

	if opts.Services {
		names := make([]string, 0, len(project.Services))
		for name := range project.Services {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, n := range names {
			fmt.Fprintln(outWriter, n)
		}
		return nil
	}
	if opts.Volumes {
		names := make([]string, 0, len(project.Volumes))
		for name := range project.Volumes {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, n := range names {
			fmt.Fprintln(outWriter, n)
		}
		return nil
	}
	if opts.Profiles {
		seen := make(map[string]bool)
		for _, svc := range project.Services {
			for _, p := range svc.Profiles {
				seen[p] = true
			}
		}
		for _, svc := range project.DisabledServices {
			for _, p := range svc.Profiles {
				seen[p] = true
			}
		}
		names := make([]string, 0, len(seen))
		for p := range seen {
			names = append(names, p)
		}
		sort.Strings(names)
		for _, n := range names {
			fmt.Fprintln(outWriter, n)
		}
		return nil
	}
	if opts.Hash != "" {
		var targets []string
		if opts.Hash == "*" {
			for name := range project.Services {
				targets = append(targets, name)
			}
			sort.Strings(targets)
		} else {
			if _, ok := project.Services[opts.Hash]; !ok {
				return fmt.Errorf("no such service: %q", opts.Hash)
			}
			targets = []string{opts.Hash}
		}
		for _, name := range targets {
			h, err := ComputeServiceConfigHash(project, project.Services[name])
			if err != nil {
				return err
			}
			fmt.Fprintf(outWriter, "%s %s\n", name, h)
		}
		return nil
	}

	format := strings.ToLower(strings.TrimSpace(opts.Format))
	if format == "" {
		format = "yaml"
	}
	switch format {
	case "yaml":
		b, err := project.MarshalYAML()
		if err != nil {
			return err
		}
		_, err = outWriter.Write(b)
		return err
	case "json":
		b, err := project.MarshalJSON()
		if err != nil {
			return err
		}
		if !bytes.HasSuffix(b, []byte{'\n'}) {
			b = append(b, '\n')
		}
		_, err = outWriter.Write(b)
		return err
	default:
		return fmt.Errorf("unsupported --format %q (use yaml or json)", opts.Format)
	}
}

// Build sequentially builds service images.
func (e *Engine) Build(project *types.Project, opts BuildOptions) error {
	return BuildServices(e.Ctx, project, opts)
}

// Pull fetches service images.
func (e *Engine) Pull(project *types.Project, opts PullOptions) error {
	return PullServices(e.Ctx, project, opts)
}

// Start starts existing containers for selected services in dependency order.
func (e *Engine) Start(project *types.Project, opts StartOptions) error {
	order, err := StartupOrder(project, opts.Services, false)
	if err != nil {
		return err
	}
	containers, err := ListProjectContainers(e.Ctx.Store, project.Name, false)
	if err != nil {
		return err
	}
	for _, svcName := range order {
		for _, c := range containers {
			if c.Config.Labels[LabelService] != svcName {
				continue
			}
			if _, err := run.StartContainer(e.Ctx, c.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// Stop stops running containers for selected services in reverse dependency order.
func (e *Engine) Stop(ctx stdcontext.Context, project *types.Project, opts StopOptions) error {
	if ctx == nil {
		ctx = stdcontext.Background()
	}
	order, err := ShutdownOrder(project, opts.Services)
	if err != nil {
		return err
	}
	containers, err := ListProjectContainers(e.Ctx.Store, project.Name, false)
	if err != nil {
		return err
	}
	for _, svcName := range order {
		for _, c := range containers {
			if c.Config.Labels[LabelService] != svcName {
				continue
			}
			if !e.Ctx.Store.IsContainerRunning(c.ID) {
				continue
			}
			if _, err := run.StopContainer(ctx, e.Ctx, c.ID, opts.Timeout); err != nil {
				return err
			}
		}
	}
	return nil
}

// Restart restarts existing containers for selected services.
func (e *Engine) Restart(ctx stdcontext.Context, project *types.Project, opts RestartOptions) error {
	if ctx == nil {
		ctx = stdcontext.Background()
	}
	order, err := StartupOrder(project, opts.Services, !opts.NoDeps)
	if err != nil {
		return err
	}
	containers, err := ListProjectContainers(e.Ctx.Store, project.Name, false)
	if err != nil {
		return err
	}
	for _, svcName := range order {
		for _, c := range containers {
			if c.Config.Labels[LabelService] != svcName {
				continue
			}
			if _, err := run.RestartContainer(ctx, e.Ctx, c.ID, opts.Timeout); err != nil {
				return err
			}
		}
	}
	return nil
}

// Rm removes stopped containers (or stops them first when Stop is true).
func (e *Engine) Rm(ctx stdcontext.Context, project *types.Project, projectName string, opts RmOptions) error {
	if ctx == nil {
		ctx = stdcontext.Background()
	}
	if project != nil {
		projectName = project.Name
	}
	if projectName == "" {
		return errors.New("project name is required")
	}
	svcFilter := make(map[string]bool, len(opts.Services))
	for _, s := range opts.Services {
		if project != nil {
			if _, ok := project.Services[s]; !ok {
				return fmt.Errorf("no such service: %q", s)
			}
		}
		svcFilter[s] = true
	}

	containers, err := ListProjectContainers(e.Ctx.Store, projectName, true)
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range containers {
		svc := c.Config.Labels[LabelService]
		if len(svcFilter) > 0 && !svcFilter[svc] {
			continue
		}
		if e.Ctx.Store.IsContainerRunning(c.ID) {
			if !opts.Stop {
				e.Ctx.Note("Skipping running container %s (use -s to stop first)", c.BareName())
				continue
			}
			if _, err := run.StopContainer(ctx, e.Ctx, c.ID, nil); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if _, err := run.RemoveContainer(e.Ctx, c.ID, false, opts.Volumes); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Exec executes a command inside a running service container.
func (e *Engine) Exec(project *types.Project, opts ExecOptions) (uint32, error) {
	if project == nil {
		return 1, errors.New("compose project is required")
	}
	if _, ok := project.Services[opts.Service]; !ok {
		return 1, fmt.Errorf("no such service: %q", opts.Service)
	}
	if len(opts.Args) == 0 || opts.Args[0] == "" {
		return 1, errors.New("exec requires a command")
	}
	idx := opts.Index
	if idx <= 0 {
		idx = 1
	}

	containers, err := ListProjectContainers(e.Ctx.Store, project.Name, false)
	if err != nil {
		return 1, err
	}
	var target *store.ContainerRecord
	for i := range containers {
		c := &containers[i]
		if c.Config.Labels[LabelService] == opts.Service && ContainerNumber(*c) == idx {
			target = c
			break
		}
	}
	if target == nil {
		return 1, fmt.Errorf("service %q (index %d) is not created", opts.Service, idx)
	}
	if !e.Ctx.Store.IsContainerRunning(target.ID) {
		return 1, fmt.Errorf("service %q (%s) is not running", opts.Service, target.BareName())
	}

	tty := !opts.NoTTY && !opts.Detach && isConsoleHandle(win32.STD_INPUT_HANDLE) && isConsoleHandle(win32.STD_OUTPUT_HANDLE)
	return run.Exec(e.Ctx, run.ExecOptions{
		Container:   target.ID,
		Args:        opts.Args,
		Env:         opts.Env,
		User:        opts.User,
		Workdir:     opts.Workdir,
		Detach:      opts.Detach,
		Interactive: !opts.Detach,
		TTY:         tty,
	})
}

// Run starts dependencies if needed and runs a one-off command for opts.Service.
func (e *Engine) Run(ctx stdcontext.Context, project *types.Project, opts RunOptions) (uint32, error) {
	if project == nil {
		return 1, errors.New("compose project is required")
	}
	if ctx == nil {
		ctx = stdcontext.Background()
	}

	svc, ok := project.Services[opts.Service]
	if !ok {
		svc, ok = project.DisabledServices[opts.Service]
		if !ok {
			return 1, fmt.Errorf("no such service: %q", opts.Service)
		}
	}

	if err := e.ensureProjectVolumes(project); err != nil {
		return 1, err
	}
	plan, err := EnsureNetworks(e.Ctx, project, e.Network)
	if err != nil {
		return 1, err
	}

	// Start dependencies in detached mode unless --no-deps.
	if !opts.NoDeps && len(svc.DependsOn) > 0 {
		deps := make([]string, 0, len(svc.DependsOn))
		for dep := range svc.DependsOn {
			deps = append(deps, dep)
		}
		sort.Strings(deps)
		if code, err := e.Up(ctx, project, UpOptions{
			Services: deps,
			Detach:   true,
			Build:    opts.Build,
		}); err != nil {
			return code, err
		}
	}

	ext, err := ParseQuasidockExtension(svc)
	if err != nil {
		return 1, err
	}
	imgRef, imgCfg, err := EnsureServiceImage(e.Ctx, project, svc, ext, "", opts.Build, false)
	if err != nil {
		return 1, err
	}

	// Resolve primary running containers for link wiring.
	primaryContainers := make(map[string]string)
	serviceConfigs := make(map[string]oci.AppConfig)
	existing, err := ListProjectContainers(e.Ctx.Store, project.Name, false)
	if err != nil {
		return 1, err
	}
	for _, c := range existing {
		s := c.Config.Labels[LabelService]
		if _, exists := primaryContainers[s]; !exists && ContainerNumber(c) == 1 {
			primaryContainers[s] = c.ID
		}
	}
	for dep := range svc.DependsOn {
		if depSvc, exists := project.Services[dep]; exists {
			depExt, _ := ParseQuasidockExtension(depSvc)
			if _, depCfg, cfgErr := EnsureServiceImage(e.Ctx, project, depSvc, depExt, "never", false, true); cfgErr == nil {
				serviceConfigs[dep] = depCfg
			}
		}
	}
	for _, rawLink := range svc.Links {
		t, _, _ := strings.Cut(rawLink, ":")
		t = strings.TrimPrefix(t, "/")
		if depSvc, exists := project.Services[t]; exists {
			depExt, _ := ParseQuasidockExtension(depSvc)
			if _, depCfg, cfgErr := EnsureServiceImage(e.Ctx, project, depSvc, depExt, "never", false, true); cfgErr == nil {
				serviceConfigs[t] = depCfg
			}
		}
	}

	links, err := ResolveServiceLinks(e.Ctx, project, svc, imgCfg, ext, primaryContainers, serviceConfigs, plan)
	if err != nil {
		return 1, err
	}

	translated, err := TranslateService(e.Ctx, project, svc, imgRef, imgCfg, ext, plan, 1, true, links)
	if err != nil {
		return 1, err
	}
	for _, w := range translated.Warnings {
		e.Ctx.Note("%s", w)
	}

	runOpts := translated.Options
	if opts.Name != "" {
		runOpts.Name = opts.Name
	}
	runOpts.AutoRemove = opts.Remove
	runOpts.Detach = opts.Detach
	if !opts.ServicePorts {
		runOpts.Publish = nil
	}
	if len(opts.Publish) > 0 {
		runOpts.Publish = append(runOpts.Publish, opts.Publish...)
	}
	if len(opts.Volumes) > 0 {
		runOpts.Mounts = append(runOpts.Mounts, opts.Volumes...)
	}
	if len(opts.Env) > 0 {
		runOpts.Settings.Env = append(runOpts.Settings.Env, opts.Env...)
	}
	for k, v := range opts.Labels {
		runOpts.Labels[k] = v
	}
	if opts.Workdir != "" {
		runOpts.Workdir = opts.Workdir
	}
	if opts.User != "" {
		runOpts.User = opts.User
	}
	if opts.EntrypointSet {
		ep := opts.Entrypoint
		runOpts.Entrypoint = &ep
		runOpts.LiteralEntrypoint = true
		if len(opts.Args) == 0 {
			runOpts.Args = nil
		}
	}
	if len(opts.Args) > 0 {
		if opts.EntrypointSet {
			runOpts.Args = append([]string(nil), opts.Args...)
		} else if len(imgCfg.Entrypoint) > 0 && len(svc.Entrypoint) == 0 {
			ep := imgCfg.ID
			runOpts.Entrypoint = &ep
			runOpts.LiteralEntrypoint = false
			runOpts.Args = append([]string(nil), opts.Args...)
		} else if len(svc.Entrypoint) > 0 {
			ep := svc.Entrypoint[0]
			runOpts.Entrypoint = &ep
			runOpts.LiteralEntrypoint = true
			runOpts.Args = append(append([]string(nil), svc.Entrypoint[1:]...), opts.Args...)
		} else {
			runOpts.Args = append([]string(nil), opts.Args...)
		}
	}

	if opts.Detach {
		runOpts.Interactive = false
		runOpts.TTY = false
	} else {
		runOpts.Interactive = opts.Interactive
		runOpts.TTY = !opts.NoTTY && isConsoleHandle(win32.STD_INPUT_HANDLE) && isConsoleHandle(win32.STD_OUTPUT_HANDLE)
	}

	if len(translated.HCNNetworks) == 0 {
		return run.Run(e.Ctx, runOpts)
	}

	// HCN-attached one-off run uses Create -> ChangeContainerNetwork -> StartContainer -> WaitContainer.
	rec, err := e.createAndStartContainer(runOpts, translated.HCNNetworks)
	if err != nil {
		return 1, err
	}
	if opts.Detach {
		fmt.Fprintln(e.Ctx.Stdout, rec.ID)
		return 0, nil
	}
	code, waitErr := run.WaitContainer(ctx, e.Ctx, rec.ID)
	_ = StreamProjectLogs(stdcontext.Background(), e.Ctx, []LogTarget{{Container: *rec, Label: rec.BareName()}}, LogOptions{
		Follow:      false,
		Tail:        -1,
		NoLogPrefix: true,
	}, e.Ctx.Stdout, e.Ctx.Stderr)
	if opts.Remove {
		_, _ = run.RemoveContainer(e.Ctx, rec.ID, true, true)
	}
	return code, waitErr
}

// Ls lists Compose projects discovered in the Quasidock store.
func (e *Engine) Ls(opts LsOptions) error {
	projects, err := ListProjects(e.Ctx.Store, opts.All)
	if err != nil {
		return err
	}
	if opts.Quiet {
		for _, p := range projects {
			fmt.Fprintln(e.Ctx.Stdout, p.Name)
		}
		return nil
	}
	format := strings.ToLower(strings.TrimSpace(opts.Format))
	if format == "" {
		format = "table"
	}
	switch format {
	case "json":
		enc := json.NewEncoder(e.Ctx.Stdout)
		enc.SetEscapeHTML(false)
		return enc.Encode(projects)
	case "table":
		tw := tabwriter.NewWriter(e.Ctx.Stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(tw, "NAME\tSTATUS\tCONFIG FILES")
		for _, p := range projects {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", p.Name, p.Status, p.ConfigFiles)
		}
		return tw.Flush()
	default:
		return fmt.Errorf("unsupported --format %q (use table or json)", opts.Format)
	}
}

func (e *Engine) ensureProjectVolumes(project *types.Project) error {
	keys := make([]string, 0, len(project.Volumes))
	for k := range project.Volumes {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, key := range keys {
		volCfg := project.Volumes[key]
		name := DefaultVolumeName(project.Name, key, volCfg.Name)
		if bool(volCfg.External) {
			if _, err := e.Ctx.Store.ReadVolume(name); err != nil {
				return fmt.Errorf("external volume %q (%s) not found: please create it first with `quasidock volume create %s`: %w", key, name, name, err)
			}
			continue
		}
		labels := make(map[string]string, len(volCfg.Labels)+2)
		for k, v := range volCfg.Labels {
			labels[k] = v
		}
		labels[LabelProject] = project.Name
		labels[LabelVolume] = key
		if _, err := e.Ctx.Store.CreateVolumeWithLabels(name, labels); err != nil {
			return fmt.Errorf("creating volume %q (%s): %w", key, name, err)
		}
	}
	return nil
}

func (e *Engine) createAndStartContainer(opts run.Options, hcnNetworks []string) (*store.ContainerRecord, error) {
	// run.Create rejects Detach=true; always clear Detach before Create.
	createOpts := opts
	createOpts.Detach = false
	rec, err := run.Create(e.Ctx, createOpts)
	if err != nil {
		return nil, err
	}
	for _, netName := range hcnNetworks {
		if err := run.ChangeContainerNetwork(e.Ctx, rec.ID, netName, true, e.Network.List, e.Network.PrivateSubnet); err != nil {
			_, _ = run.RemoveContainer(e.Ctx, rec.ID, true, true)
			return nil, wrapNetworkError(fmt.Sprintf("connect %s to network %q", rec.BareName(), netName), err)
		}
	}
	started, err := run.StartContainer(e.Ctx, rec.ID)
	if err != nil {
		return started, err
	}
	return started, nil
}

func (e *Engine) stopAndRemoveContainer(ctx stdcontext.Context, rec store.ContainerRecord, timeout *int, removeAnonVolumes bool) error {
	if e.Ctx.Store.IsContainerRunning(rec.ID) {
		if _, err := run.StopContainer(ctx, e.Ctx, rec.ID, timeout); err != nil {
			return err
		}
	}
	_, err := run.RemoveContainer(e.Ctx, rec.ID, true, removeAnonVolumes)
	return err
}

func (e *Engine) removeProjectVolumes(project *types.Project, projectName string) error {
	vols, err := ListProjectVolumes(e.Ctx.Store, projectName)
	if err != nil {
		return err
	}
	var toRemove []store.Volume
	for _, v := range vols {
		if project != nil {
			if volKey := v.Labels[LabelVolume]; volKey != "" {
				if cfg, exists := project.Volumes[volKey]; exists && bool(cfg.External) {
					continue
				}
			}
		}
		toRemove = append(toRemove, v)
	}
	if len(toRemove) == 0 {
		return nil
	}

	if err := hkcu.SettleLeftovers(e.Ctx.Store, ""); err != nil {
		return err
	}
	if err := grants.RepairMounts(e.Ctx.Store); err != nil {
		return err
	}
	guard, err := grants.LockMountSources(e.Ctx.Store)
	if err != nil {
		return err
	}
	defer guard.Close()

	var errs []error
	for _, v := range toRemove {
		if err := e.Ctx.Store.RemoveVolume(v.Name, guard.Protected); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) removeStoreOnlyProjectNetworks(projectName string, candidateIDs map[string]bool) error {
	if e.Network.LockMutation == nil || e.Network.List == nil || e.Network.DeleteNetwork == nil {
		return nil
	}
	tracked, err := e.Ctx.Store.TrackedNetworkIDs()
	if err != nil {
		return err
	}
	trackedSet := make(map[string]bool, len(tracked))
	for _, id := range tracked {
		trackedSet[id] = true
	}

	release, err := e.Network.LockMutation()
	if err != nil {
		return wrapNetworkError("lock Windows network mutation", err)
	}
	defer release()

	all, err := e.Network.List()
	if err != nil {
		return wrapNetworkError("list Windows networks", err)
	}
	prefix := strings.ToLower(projectName + "_")
	var toRemove []win32.HCNNetwork
	for _, n := range all {
		if !candidateIDs[n.ID] || !trackedSet[n.ID] || n.Driver != "private" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(n.Name), prefix) {
			toRemove = append(toRemove, n)
		}
	}
	if len(toRemove) == 0 {
		return nil
	}

	var errs []error
	err = e.Ctx.Store.WithContainerNetworkUsers(nil, func(users map[string]*store.ContainerRecord) {
		for _, n := range toRemove {
			if user := users[n.ID]; user != nil {
				errs = append(errs, fmt.Errorf("network %q (%s) is still referenced by container %s", n.Name, n.ID, user.ShortID()))
				continue
			}
			if e.Network.HasEndpoints != nil {
				if inUse, checkErr := e.Network.HasEndpoints(n.ID); checkErr != nil {
					errs = append(errs, wrapNetworkError("check network endpoints", checkErr))
					continue
				} else if inUse {
					errs = append(errs, fmt.Errorf("network %q (%s) still has Windows endpoints", n.Name, n.ID))
					continue
				}
			}
			if delErr := e.Network.DeleteNetwork(n.ID); delErr != nil {
				errs = append(errs, wrapNetworkError(fmt.Sprintf("delete network %q", n.Name), delErr))
				continue
			}
			_ = e.Ctx.Store.ForgetNetwork(n.ID)
		}
	})
	if err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (e *Engine) removeProjectImages(project *types.Project, mode string) error {
	var refs []string
	seen := make(map[string]bool)
	for _, svc := range project.Services {
		ext, err := ParseQuasidockExtension(svc)
		if err != nil {
			return err
		}
		if mode == "local" && svc.Image != "" && !isServiceBuildable(svc, ext) {
			continue
		}
		target := effectiveImageRef(project.Name, svc)
		if !seen[target] {
			seen[target] = true
			refs = append(refs, target)
		}
	}
	if len(refs) == 0 {
		return nil
	}
	sort.Strings(refs)

	lock, err := e.Ctx.Store.Lock(true)
	if err != nil {
		return err
	}
	defer lock.Release()

	var errs []error
	for _, target := range refs {
		ref, last, err := e.Ctx.Store.RemoveImage(e.Ctx.Env["QUASIDOCK_REGISTRY"], target)
		if errors.Is(err, store.ErrImageNotFound) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if last {
			if err := lifecycle.CleanRemovedApp(e.Ctx, ref.ID); err != nil {
				errs = append(errs, err)
			}
		}
		if _, err := lazy.Prune(e.Ctx.Store, ""); err != nil {
			errs = append(errs, err)
		}
		if _, err := e.Ctx.Store.DeleteUnusedDeployments(ref.Manifest); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func findExistingReplica(byNum map[int]store.ContainerRecord, num int, explicitName string) (store.ContainerRecord, bool) {
	if byNum == nil {
		return store.ContainerRecord{}, false
	}
	if rec, ok := byNum[num]; ok {
		return rec, true
	}
	if explicitName != "" {
		for _, rec := range byNum {
			if strings.EqualFold(rec.BareName(), explicitName) {
				return rec, true
			}
		}
	}
	return store.ContainerRecord{}, false
}

func logLabel(projectName, svcName string, num int, bareName string) string {
	if svcName != "" {
		return fmt.Sprintf("%s-%d", svcName, num)
	}
	if bareName != "" {
		return strings.TrimPrefix(bareName, projectName+"-")
	}
	return "service"
}

func containerStatusString(c store.ContainerRecord) string {
	if c.State.Restarting {
		return "restarting"
	}
	if c.State.Paused {
		return "paused"
	}
	if c.State.Running {
		return "running"
	}
	if c.State.Status == "created" {
		return "created"
	}
	return "exited"
}

func displayImage(c store.ContainerRecord) string {
	if c.ImageRef != "" {
		return c.ImageRef
	}
	return c.AppID
}

func displayCommand(c store.ContainerRecord) string {
	cmd := strings.Join(c.Args, " ")
	if cmd == "" {
		cmd = filepath.Base(c.Path)
	}
	if len(cmd) > 25 {
		cmd = cmd[:22] + "..."
	}
	return `"` + cmd + `"`
}

func displayStatus(c store.ContainerRecord, now time.Time) string {
	switch {
	case c.State.Restarting:
		return "Restarting"
	case c.State.Paused:
		if ts, err := time.Parse(time.RFC3339Nano, c.State.StartedAt); err == nil {
			return "Up " + formatAge(now.Sub(ts)) + " (Paused)"
		}
		return "Paused"
	case c.State.Running:
		if ts, err := time.Parse(time.RFC3339Nano, c.State.StartedAt); err == nil {
			return "Up " + formatAge(now.Sub(ts))
		}
		return "Up"
	case c.State.Status == "created":
		return "Created"
	default:
		if ts, err := time.Parse(time.RFC3339Nano, c.State.FinishedAt); err == nil {
			return fmt.Sprintf("Exited (%d) %s ago", c.State.ExitCode, formatAge(now.Sub(ts)))
		}
		return fmt.Sprintf("Exited (%d)", c.State.ExitCode)
	}
}

func formatPorts(c store.ContainerRecord) string {
	var bindings map[string][]store.PortBinding
	if c.NetworkSettings != nil && len(c.NetworkSettings.Ports) > 0 {
		bindings = c.NetworkSettings.Ports
	} else {
		bindings = c.HostConfig.PortBindings
	}
	if len(bindings) == 0 {
		return ""
	}
	keys := make([]string, 0, len(bindings))
	for k := range bindings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		for _, b := range bindings[k] {
			ip := b.HostIP
			if ip == "" {
				ip = "127.0.0.1"
			}
			if b.HostPort != "" {
				parts = append(parts, fmt.Sprintf("%s:%s->%s", ip, b.HostPort, k))
			} else {
				parts = append(parts, k)
			}
		}
	}
	return strings.Join(parts, ", ")
}

func formatRelative(raw string, now time.Time) string {
	ts, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return raw
	}
	return formatAge(now.Sub(ts)) + " ago"
}

func formatAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Second:
		return "Less than a second"
	case d < time.Minute:
		s := int(d / time.Second)
		if s == 1 {
			return "1 second"
		}
		return fmt.Sprintf("%d seconds", s)
	case d < time.Hour:
		m := int(d / time.Minute)
		if m == 1 {
			return "About a minute"
		}
		return fmt.Sprintf("%d minutes", m)
	case d < 24*time.Hour:
		h := int(d / time.Hour)
		if h == 1 {
			return "About an hour"
		}
		return fmt.Sprintf("%d hours", h)
	default:
		days := int(d / (24 * time.Hour))
		if days == 1 {
			return "1 day"
		}
		return fmt.Sprintf("%d days", days)
	}
}
