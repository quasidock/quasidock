package run

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/quasidock/quasidock/internal/acl"
	"github.com/quasidock/quasidock/internal/appcontainer"
	"github.com/quasidock/quasidock/internal/containerlog"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/environment"
	"github.com/quasidock/quasidock/internal/forward"
	"github.com/quasidock/quasidock/internal/grants"
	"github.com/quasidock/quasidock/internal/hkcu"
	"github.com/quasidock/quasidock/internal/lazy"
	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/process"
	"github.com/quasidock/quasidock/internal/rootfs"
	"github.com/quasidock/quasidock/internal/roots"
	"github.com/quasidock/quasidock/internal/services"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/win32"
	"github.com/quasidock/quasidock/internal/written"
)

// Settings holds per-run option overrides passed on the command line.
type Settings struct {
	Sandbox         *oci.Sandbox
	Filesystem      []string
	NoFilesystem    []string
	Network         *bool
	Host            *bool
	HighEntropyASLR *bool
	Env             []string
	Ports           []string
}

// SandboxOf returns the sandbox chosen for a run from settings and image permissions.
func SandboxOf(s Settings, p oci.Permissions) oci.Sandbox {
	if s.Sandbox != nil {
		return *s.Sandbox
	}
	if p.Sandbox != "" {
		return p.Sandbox
	}
	return oci.SandboxLow
}

// HighEntropyASLROf returns whether a run requests high-entropy 64-bit ASLR
// from per-run settings and the image config.
func HighEntropyASLROf(s Settings, cfg oci.AppConfig) bool {
	if s.HighEntropyASLR != nil {
		return *s.HighEntropyASLR
	}
	return cfg.UsesHighEntropyASLR()
}

// FilesystemFor applies per-run filesystem grants and removals over base image permissions.
func (s Settings) FilesystemFor(base []string) []string {
	return without(mergeList(base, s.Filesystem), s.NoFilesystem)
}

func mergeList(base, added []string) []string {
	out := append([]string(nil), base...)
	for _, a := range added {
		ak := grantKey(a)
		replaced := false
		for i, existing := range out {
			if grantKey(existing) == ak {
				out[i] = a
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, a)
		}
	}
	return out
}

func without(base, removed []string) []string {
	if len(removed) == 0 {
		return base
	}
	drop := make(map[string]bool, len(removed))
	for _, r := range removed {
		drop[grantKey(r)] = true
	}
	out := make([]string, 0, len(base))
	for _, b := range base {
		if !drop[grantKey(b)] {
			out = append(out, b)
		}
	}
	return out
}

func grantKey(spec string) string {
	s := strings.TrimSuffix(strings.TrimSuffix(spec, ":ro"), ":rw")
	if filepath.IsAbs(s) {
		return strings.ToLower(filepath.Clean(s))
	}
	return s
}

type Options struct {
	Publish           []services.PublishSpec
	Resources         store.ContainerResources
	RestartPolicy     store.RestartPolicy
	Mounts            []mounts.Spec
	Links             []store.LinkRequest
	ID                string
	Args              []string
	Entrypoint        *string
	LiteralEntrypoint bool
	Pull              string
	Image             *store.Ref
	Name              string
	Workdir           string
	User              string
	Labels            map[string]string
	StopSignal        KillSignal
	StopTimeout       *int
	Detach            bool
	AutoRemove        bool
	Interactive       bool
	TTY               bool
	ContainerID       string
	Settings          Settings
	operation         *store.ContainerOperation
	runLock           *store.Lock
	attachment        *attachRuntime
	controlEvent      win32.HANDLE
	networkHelper     *networkHelper

	Healthcheck *store.HealthConfig
}

// ReadyEventName returns the named manual-reset Win32 event signaled by a
// detached container supervisor once the container process has launched.
func ReadyEventName(id, runID string) string {
	return `Local\quasidock-ctr-ready-` + id + "-" + runID
}

func networkAuthorizedEventName(id, runID string) string {
	return `Local\quasidock-ctr-network-authorized-` + id + "-" + runID
}

type HostGrant struct {
	Path     *string
	ReadOnly bool
}

type Loopback int

const (
	LoopbackOpen Loopback = iota
	LoopbackExempt
	LoopbackIsolated
)

func Run(ctx *context.Context, opts Options) (uint32, error) {
	storeLock, err := ctx.Store.Lock(false)
	if err != nil {
		return 1, err
	}
	defer storeLock.Release()

	selected, err := selectedImage(ctx, opts)
	if err != nil {
		return 1, err
	}

	img, err := ctx.Store.LoadImageRef(*selected)
	if err != nil {
		return 1, err
	}

	runID, err := newRunID()
	if err != nil {
		img.Release()
		return 1, err
	}

	created, err := createContainer(ctx, opts, selected, img.Config, runID)
	if err != nil {
		img.Release()
		storeLock.Release()
		return 1, err
	}
	opts.ID = selected.ID
	opts.ContainerID = created.ID
	hostCwd := created.RunSpec.HostCwd
	op, err := ctx.Store.LockContainer(created.ID)
	if err != nil {
		img.Release()
		return 1, err
	}
	defer op.Release()
	if _, err := ctx.Store.ReadContainer(created.ID); err != nil {
		img.Release()
		return 1, err
	}

	img.Release()
	storeLock.Release()
	if !opts.Detach {
		stream := AttachOptions{Container: created.ID, NoStdin: !opts.Interactive, SigProxy: true}
		code, err := startAttachedRecord(ctx, created, op, stream)
		if err != nil && opts.AutoRemove {
			op.Release()
			autoRemoveContainer(ctx, created)
		}
		return code, err
	}
	if err := launchSupervisor(ctx, created, hostCwd); err != nil {
		if !ctx.Store.IsContainerRunning(created.ID) {
			recordLaunchFailure(ctx.Store, created.ID, created.State.RunID, err)
			if opts.AutoRemove {
				if cleanupErr := removeStoppedContainer(ctx, created, op, true); cleanupErr != nil {
					ctx.Note("warning: removing container %s: %v", created.ShortID(), cleanupErr)
				}
			}
		}
		return 1, err
	}
	fmt.Fprintln(ctx.Stdout, created.ID)
	return 0, nil
}

const supervisorStartupTimeout win32.DWORD = 120000

func launchSupervisor(ctx *context.Context, created *store.ContainerRecord, hostCwd string) error {
	det, readyEvent, err := spawnSupervisor(ctx, created, hostCwd, false)
	if err != nil {
		return err
	}
	defer win32.CloseHandle(readyEvent)
	defer win32.CloseHandle(det.Process)
	// A cold AppContainer start grants every file in large runtime images.
	// This is launch preparation, before the application's own readiness.
	return awaitSupervisor(ctx, created, det.Process, readyEvent, supervisorStartupTimeout)
}

func spawnSupervisor(ctx *context.Context, created *store.ContainerRecord, hostCwd string, attach bool) (process.Detached, win32.HANDLE, error) {
	readyEvent, err := win32.CreateEvent(ReadyEventName(created.ID, created.State.RunID), true, false)
	if err != nil {
		return process.Detached{}, 0, fmt.Errorf("creating container ready event: %w", err)
	}
	var authorized win32.HANDLE
	if len(created.HostConfig.Networks) != 0 {
		authorized, err = win32.CreateEvent(networkAuthorizedEventName(created.ID, created.State.RunID), true, false)
		if err != nil {
			win32.CloseHandle(readyEvent)
			return process.Detached{}, 0, err
		}
		defer win32.CloseHandle(authorized)
	}

	exePath, err := os.Executable()
	if err != nil {
		win32.CloseHandle(readyEvent)
		return process.Detached{}, 0, err
	}
	var supArgs []string
	if ctx.Verbose {
		supArgs = append(supArgs, "--verbose")
	}
	supArgs = append(supArgs, "container-supervisor", ctx.Store.Root, created.ID, created.State.RunID)
	if attach {
		supArgs = append(supArgs, "attach")
	}
	cmdline := process.BuildCommandLine(exePath, supArgs)
	det, err := process.StartDetached(exePath, cmdline, hostCwd)
	if err != nil {
		win32.CloseHandle(readyEvent)
		return process.Detached{}, 0, fmt.Errorf("starting detached supervisor: %w", err)
	}
	if authorized != 0 {
		// Consent is a separate phase from payload and attachment readiness.
		wait := win32.WaitForMultipleObjects([]win32.HANDLE{authorized, readyEvent, det.Process}, false, supervisorStartupTimeout)
		if wait != win32.WAIT_OBJECT_0 && wait != win32.WAIT_OBJECT_0+1 && wait != win32.WAIT_OBJECT_0+2 {
			err := awaitSupervisor(ctx, created, det.Process, readyEvent, 1)
			if err == nil {
				return det, readyEvent, nil
			}
			win32.CloseHandle(readyEvent)
			win32.CloseHandle(det.Process)
			return process.Detached{}, 0, fmt.Errorf("waiting for network authorization: %w", err)
		}
	}
	return det, readyEvent, nil
}

func awaitSupervisor(ctx *context.Context, created *store.ContainerRecord, supervisor, readyEvent win32.HANDLE, timeoutMs win32.DWORD) error {
	waitRes := win32.WaitForMultipleObjects([]win32.HANDLE{readyEvent, supervisor}, false, timeoutMs)
	if waitRes == win32.WAIT_OBJECT_0 || waitRes == win32.WAIT_OBJECT_0+1 {
		rec, readErr := ctx.Store.ReadContainer(created.ID)
		if readErr != nil {
			return readErr
		}
		if (rec.State.RunID == created.State.RunID && rec.State.Launched) ||
			(created.State.SupervisorID != "" && rec.State.SupervisorID == created.State.SupervisorID && rec.RestartCount > 0) {
			return nil
		}
		if rec.State.Error != "" {
			if !waitForContainer(ctx.Store, created.ID, time.Now().Add(5*time.Second)) {
				return fmt.Errorf("container %s failed startup but did not finish cleanup: %s", created.ShortID(), rec.State.Error)
			}
			return errors.New(rec.State.Error)
		}
		if waitRes == win32.WAIT_OBJECT_0+1 {
			if code, err := win32.GetExitCodeProcess(supervisor); err == nil {
				if err := process.MitigationStartupError(uint32(code)); err != nil {
					return fmt.Errorf("hardening container supervisor: %w", err)
				}
			}
		}
		return errors.New("container supervisor exited before container started")
	}
	// This is the handle returned by CreateProcess, not a PID from metadata.
	if !win32.TerminateProcess(supervisor, 1) {
		return errors.New("canceling container startup failed")
	}
	if win32.WaitForSingleObject(supervisor, 5000) != win32.WAIT_OBJECT_0 ||
		!waitForContainer(ctx.Store, created.ID, time.Now().Add(5*time.Second)) {
		return fmt.Errorf("container %s startup cancellation did not complete", created.ShortID())
	}
	_ = hkcu.SettleLeftovers(ctx.Store, created.AppID)
	_ = grants.RepairMounts(ctx.Store)
	if waitRes != win32.WAIT_TIMEOUT {
		return fmt.Errorf("waiting for container %s startup failed: %d", created.ShortID(), waitRes)
	}
	return fmt.Errorf("timed out waiting for container %s to start", created.ShortID())
}

// superviseAttempt loads the pinned image and executes one payload launch.
func superviseAttempt(ctx *context.Context, rec *store.ContainerRecord, runLock *store.Lock, event, readyEvent win32.HANDLE, attached bool, operation *store.ContainerOperation, networkHelper *networkHelper) (code uint32, runErr error) {
	var err error
	runID := rec.State.RunID
	var sandboxPtr *oci.Sandbox
	if rec.HostConfig.Sandbox != "" {
		sb := oci.Sandbox(rec.HostConfig.Sandbox)
		sandboxPtr = &sb
	}
	opts := Options{
		Mounts:            append([]mounts.Spec(nil), rec.HostConfig.Mounts...),
		ID:                rec.AppID,
		Args:              append([]string(nil), rec.RunSpec.Args...),
		Entrypoint:        rec.RunSpec.Entrypoint,
		LiteralEntrypoint: rec.RunSpec.LiteralEntrypoint,
		Detach:            true,
		AutoRemove:        rec.HostConfig.AutoRemove,
		Interactive:       rec.Config.OpenStdin,
		TTY:               rec.Config.Tty,
		ContainerID:       rec.ID,
		Name:              rec.BareName(),
		runLock:           runLock,
		controlEvent:      event,
		operation:         operation,
		networkHelper:     networkHelper,
		Resources:         rec.HostConfig.ContainerResources,
		RestartPolicy:     rec.HostConfig.RestartPolicy,
		Settings: Settings{
			Sandbox:         sandboxPtr,
			Filesystem:      append([]string(nil), rec.HostConfig.Filesystem...),
			NoFilesystem:    append([]string(nil), rec.HostConfig.NoFilesystem...),
			Network:         rec.HostConfig.Network,
			Host:            rec.HostConfig.Host,
			HighEntropyASLR: rec.HostConfig.HighEntropyASLR,
			Env:             append([]string(nil), rec.RunSpec.Env...),
			Ports:           append([]string(nil), rec.HostConfig.Ports...),
		},
	}
	opts.attachment, err = newAttachRuntime(rec.ID, runID, rec.Config.OpenStdin, rec.Config.Tty)
	if err != nil {
		recordLaunchFailure(ctx.Store, rec.ID, runID, err)
		return 1, err
	}
	defer func() { opts.attachment.finish(code, runErr) }()
	// Subscribe before launch preparation so warnings and verbose diagnostics
	// reach the initial caller, including failures before process creation.
	if attached {
		select {
		case <-opts.attachment.gate:
		case <-time.After(execStartupTimeout):
			err := errors.New("timed out waiting for startup attachment")
			recordLaunchFailure(ctx.Store, rec.ID, runID, err)
			return 1, err
		}
	}
	runCtx := *ctx
	runCtx.Stderr = attachWriter{opts.attachment, attachStderr}
	ctx = &runCtx

	storeLock, err := ctx.Store.Lock(false)
	if err != nil {
		recordLaunchFailure(ctx.Store, rec.ID, runID, err)
		return 1, err
	}
	selected, err := ctx.Store.ResolveLocalImage("", rec.Image)
	if err != nil {
		storeLock.Release()
		recordLaunchFailure(ctx.Store, rec.ID, runID, err)
		return 1, err
	}
	lazyLayers, err := lazyLayersOf(ctx, selected.Manifest)
	if err != nil {
		storeLock.Release()
		recordLaunchFailure(ctx.Store, rec.ID, runID, err)
		return 1, err
	}
	_ = lazy.EnsureServed(ctx.Store, lazyLayers, ctx.Verbose)
	failuresBefore := make([]int, len(lazyLayers))
	for i, l := range lazyLayers {
		hex := oci.DigestHex(l.Digest)
		fails, _ := lazy.FailedFetches(ctx.Store, hex, 0)
		failuresBefore[i] = len(fails)
	}
	img, err := ctx.Store.LoadImageRef(*selected)
	if err != nil {
		storeLock.Release()
		recordLaunchFailure(ctx.Store, rec.ID, runID, err)
		return 1, err
	}
	storeLock.Release()

	hostCwd := rec.RunSpec.HostCwd
	if hostCwd == "" {
		hostCwd, _ = os.Getwd()
	}
	return executeContainer(ctx, rec, selected, img, lazyLayers, failuresBefore, opts, hostCwd, true, readyEvent)
}

func recordLaunchFailure(st *store.Store, id, runID string, err error) {
	if err == nil {
		return
	}
	_, _ = st.UpdateContainer(id, func(c *store.ContainerRecord) error {
		if c.State.RunID != runID {
			return nil
		}
		c.State = store.ContainerState{
			SupervisorID: c.State.SupervisorID,
			RunID:        runID, Status: "created", ExitCode: 1, Error: err.Error(),
			FinishedAt: time.Now().UTC().Format(time.RFC3339Nano),
		}
		return nil
	})
}

func executeContainer(
	ctx *context.Context,
	created *store.ContainerRecord,
	selected *store.Ref,
	img *store.Image,
	lazyLayers []oci.Descriptor,
	failuresBefore []int,
	opts Options,
	hostCwd string,
	detached bool,
	readyEvent win32.HANDLE,
) (uint32, error) {
	runLock := opts.runLock
	ownsRunLock := runLock == nil
	if runLock == nil {
		var err error
		runLock, err = store.OpenLock(ctx.Store.ContainerRunLockPath(created.ID), true, false)
		if err != nil {
			img.Release()
			return 1, err // A losing launcher must not overwrite the active run.
		}
	}

	var code uint32 = 1
	var launched bool
	var runErr error

	defer func() {
		now := time.Now().UTC().Format(time.RFC3339Nano)
		if launched {
			_, _ = ctx.Store.UpdateContainer(created.ID, func(c *store.ContainerRecord) error {
				if c.State.RunID != created.State.RunID {
					return nil
				}
				c.State.Running = false
				c.State.Paused = false
				c.State.Status = "exited"
				c.State.Pid = 0
				c.State.ExitCode = int(code)
				c.State.FinishedAt = now
				if runErr != nil {
					c.State.Error = runErr.Error()
				}
				return nil
			})
		} else {
			_, _ = ctx.Store.UpdateContainer(created.ID, func(c *store.ContainerRecord) error {
				if c.State.RunID != created.State.RunID {
					return nil
				}
				c.State.Running = false
				c.State.Paused = false
				c.State.Status = "created"
				c.State.Pid = 0
				c.State.ExitCode = 1
				c.State.FinishedAt = now
				if runErr != nil {
					c.State.Error = runErr.Error()
				}
				return nil
			})
		}
		if readyEvent != 0 {
			win32.SetEvent(readyEvent)
		}
		if opts.attachment != nil {
			opts.attachment.finish(code, runErr)
		}
		if ownsRunLock {
			runLock.Release()
		}
		if opts.operation != nil {
			opts.operation.Release()
		}
		if ownsRunLock && created.HostConfig.AutoRemove && (launched || !detached) {
			autoRemoveContainer(ctx, created)
		}
	}()

	code, launched, runErr = launchContainer(ctx, created, selected, img, lazyLayers, failuresBefore, opts, hostCwd, detached, readyEvent)
	return code, runErr
}

func launchContainer(
	ctx *context.Context,
	created *store.ContainerRecord,
	selected *store.Ref,
	img *store.Image,
	lazyLayers []oci.Descriptor,
	failuresBefore []int,
	opts Options,
	hostCwd string,
	detached bool,
	readyEvent win32.HANDLE,
) (code uint32, launched bool, runErr error) {
	defer img.Release()
	cfg := img.Config
	appLease, imageLease, err := ctx.Store.BeginImageRun(*selected)
	if err != nil {
		return 1, false, err
	}
	defer imageLease.Release()
	runs := &grants.Session{ID: cfg.ID, LockPath: ctx.Store.RunsLockPath(cfg.ID), Lock: appLease}
	defer func() { _ = runs.End(ctx.Store) }()

	settings := opts.Settings
	sandbox := SandboxOf(settings, cfg.Permissions)
	if cfg.Rootfs == oci.RootfsMSYS2 && sandbox == oci.SandboxAppContainer {
		return 1, false, errors.New("AppContainer sandbox is not supported for MSYS2 rootfs images (Cygwin/MSYS2 runtime fails to initialize inside AppContainer); use --sandbox=low or --sandbox=soft")
	}
	WarnUnsupported(cfg, sandbox, ctx.Note)
	mitigations, err := process.ContainerMitigations(process.ContainerMitigationOptions{
		AppContainer:    sandbox == oci.SandboxAppContainer,
		ForceRelocate:   cfg.ForcesRelocation(),
		HighEntropyASLR: HighEntropyASLROf(settings, cfg),
	})
	if err != nil {
		return 1, false, err
	}

	network := effectiveNetworkGrant(settings, cfg.Permissions)
	managed := len(created.HostConfig.Networks) != 0
	if len(created.HostConfig.Links) != 0 && (managed || !supportsLinks(sandbox) || !network) {
		return 1, false, errors.New("saved links require a network-enabled low or AppContainer source on the default network")
	}
	if managed {
		if opts.networkHelper == nil {
			return 1, false, errors.New("network-managed launch requires an authorized Windows network helper")
		}
		if err := validateContainerNetworkGrant(sandbox, network); err != nil {
			return 1, false, err
		}
	}

	var hostGrants []HostGrant
	cwdGranted := false

	fsSpecs := settings.FilesystemFor(cfg.Permissions.Filesystem)
	for _, spec := range fsSpecs {
		g := oci.ParseFsGrant(spec)
		if g == nil {
			return 1, false, fmt.Errorf("invalid filesystem permission %q", spec)
		}
		switch g.Where.Type {
		case oci.FsGrantCwd:
			cwdGranted = true
			hostGrants = append(hostGrants, HostGrant{Path: nil, ReadOnly: g.ReadOnly})
		case oci.FsGrantPath:
			p := g.Where.Path
			hostGrants = append(hostGrants, HostGrant{Path: &p, ReadOnly: g.ReadOnly})
		default:
			ctx.Note("warning: %s asks for the filesystem permission %q, which this quasidock doesn't know, and leaves out; a newer quasidock may", cfg.ID, spec)
		}
	}

	dataDir := created.DataDir
	containerDir := ctx.Store.ContainerDir(created.ID)
	cleanFileMounts, err := stageFileMounts(containerDir, created.Mounts)
	defer cleanFileMounts()
	if err != nil {
		return 1, false, err
	}
	var rootfsTable *rootfs.MountTable
	if cfg.Rootfs == oci.RootfsMSYS2 {
		removeExecUserRoots(containerDir)
		rootfsTable, err = buildRootfsMountTable(containerDir, img.DeployDir, dataDir, created.Mounts)
		if err != nil {
			return 1, false, err
		}
		if err := rootfs.EnsureRoot(rootfs.PrepareOptions{
			DeployDir:    img.DeployDir,
			ContainerDir: containerDir,
			DataDir:      dataDir,
			Table:        rootfsTable,
		}); err != nil {
			return 1, false, err
		}
	}
	hasFSMounts := mounts.HasFilesystem(created.Mounts)
	if sandbox == oci.SandboxSoft && !hasFSMounts {
		_ = unlabelData(ctx, cfg.ID, dataDir)
	}
	mountSession, err := prepareContainerMounts(ctx, created, sandbox, hostGrants, hostCwd)
	if mountSession != nil {
		defer func() {
			if e := mountSession.Close(); e != nil {
				ctx.Note("warning: mount permissions need repair: %v", e)
			}
		}()
	}
	if err != nil {
		return 1, false, err
	}
	var activeUser rootfs.ResolvedUser
	var hostIdentity rootfs.HostIdentity
	var identityBackend rootfs.IdentityBackend
	var accountWatcher *rootfs.AccountWatcher
	if rootfsTable != nil {
		effectiveUserSpec := created.RunSpec.User
		if effectiveUserSpec == "" {
			effectiveUserSpec = cfg.User
		}
		identityBackend = rootfs.DefaultIdentityBackend()
		hostIdentity, err = rootfs.CurrentHostIdentity(0)
		if err != nil {
			return 1, false, fmt.Errorf("reading Windows token identity: %w", err)
		}
		activeUser, err = rootfs.ResolveUserFromEtc(rootfsTable.EtcSource(), effectiveUserSpec)
		if err != nil {
			return 1, false, err
		}
		if err := rootfs.FinalizeStart(rootfs.PrepareOptions{
			DeployDir:    img.DeployDir,
			ContainerDir: containerDir,
			DataDir:      dataDir,
			Table:        rootfsTable,
			User:         &activeUser,
			Host:         hostIdentity,
			Backend:      identityBackend,
		}); err != nil {
			return 1, false, err
		}
		if aw, awErr := rootfs.StartAccountWatcher(rootfsTable.EtcSource()); awErr == nil {
			aw.Register(filepath.Join(containerDir, "root", "etc"), effectiveUserSpec, activeUser, hostIdentity, identityBackend)
			accountWatcher = aw
			defer accountWatcher.Close()
		}
	}
	profile := environment.NewProfile(dataDir)
	if rootfsTable != nil {
		profile.Temp = filepath.Join(dataDir, "posix", "tmp")
	}

	quickAccess := filepath.Join(profile.Roaming, "Microsoft", "Windows", "Recent", "AutomaticDestinations")
	_ = os.MkdirAll(quickAccess, 0o755)
	_ = os.MkdirAll(profile.Temp, 0o755)

	cacheDir := filepath.Join(dataDir, "cache")
	placeholders := oci.Placeholders{App: img.DeployDir, Data: dataDir, Cache: cacheDir}
	cwd := defaultWorkdirWithRootfs(placeholders, rootfsTable, cfg.Workdir, hostCwd, cwdGranted)
	if created.RunSpec.Workdir == "" && cfg.Workdir != "" {
		if err := checkWorkdir(cwd); err != nil {
			return 1, false, fmt.Errorf("image workdir: %w", err)
		}
	}

	if usesCache(cfg) {
		_ = os.MkdirAll(cacheDir, 0o755)
	}

	var rootsFile *string
	if usesRoots(cfg) {
		rf, err := roots.File(ctx.Store)
		if err == nil {
			rootsFile = &rf
		}
	}

	systemRoot := ctx.Env["SystemRoot"]
	if systemRoot == "" {
		systemRoot = `C:\Windows`
	}

	cfg = services.WithDynamicListeners(cfg, created.HostConfig.PortBindings)
	used := services.UsedBy(cfg)
	targets := services.Targets(used, settings.Ports)
	publicationSandbox := sandbox
	if managed {
		publicationSandbox = oci.SandboxAppContainer // Both isolated runtimes need a host relay.
	}
	servicePorts, err := services.ResolvePublishing(ctx.Store, created.ID, cfg, used, settings.Ports, publicationSandbox, created.HostConfig.PortBindings)
	if err != nil {
		return 1, false, err
	}

	reach := LoopbackOpen
	if managed {
		reach = LoopbackIsolated
	} else if sandbox == oci.SandboxAppContainer {
		reach, err = exemptLoopback(ctx, cfg.ID, network, len(targets) > 0)
		if err != nil {
			return 1, false, err
		}
	}

	forwarding := reach == LoopbackIsolated && len(targets) > 0
	if forwarding {
		var rawPorts []uint16
		for key := range created.HostConfig.PortBindings {
			var port uint16
			_, _ = fmt.Sscanf(key, "%d/tcp", &port)
			rawPorts = append(rawPorts, port)
		}
		_ = services.ForwardThrough(ctx.Store, targets, servicePorts, rawPorts...)
	}
	command := ""
	if opts.Entrypoint != nil {
		command = *opts.Entrypoint
	} else if len(opts.Args) > 0 {
		command = opts.Args[0]
	}
	var portNotes []string
	publicationNote := func(format string, args ...any) {
		portNotes = append(portNotes, fmt.Sprintf(format, args...))
	}
	var reserved []uint16
	for _, target := range targets {
		reserved = append(reserved, target.Port, target.Connect)
	}
	published, err := services.PreparePublish(cfg, servicePorts, created.HostConfig.PortBindings, command, publicationSandbox, publicationNote, reserved...)
	if err != nil {
		return 1, false, err
	}
	defer published.Close()
	uses := services.UsePlaceholders(targets)
	rt := runtimeDirs(cfg, img.RuntimeDirs, dataDir, cacheDir, rootsFile, uses)
	if rootsFile != nil {
		placeholders.Roots = *rootsFile
		if rootfsTable != nil {
			placeholders.Roots = rootfs.CygdrivePath(*rootsFile)
		}
	}
	placeholders.Runtimes = rt.dirs
	placeholders.Services = services.Placeholders(servicePorts)
	placeholders.Uses = uses

	var overrideCwd string
	if created.RunSpec.Workdir != "" {
		overrideCwd, err = resolveWorkdirWithRootfs(placeholders, rootfsTable, cwd, created.RunSpec.Workdir)
		if err != nil {
			return 1, false, fmt.Errorf("--workdir: %w", err)
		}
		if err := checkWorkdir(overrideCwd); err != nil {
			return 1, false, fmt.Errorf("--workdir: %w", err)
		}
		cwd = overrideCwd
	}

	var appPath []string
	appDirs, _ := environment.PathDirs(placeholders, cfg.Path)
	appPath = append(appPath, appDirs...)
	for i, r := range rt.own {
		alias := rt.aliases[i]
		rCfg := cfg.From[alias]
		pDirs, _ := environment.PathDirs(r, rCfg.Path)
		appPath = append(appPath, pDirs...)
	}
	if rootfsTable != nil {
		appPath = msys2AppPath(rootfsTable, appPath)
	}

	cmd, err := commandForRunWithRootfs(placeholders, rootfsTable, cfg, opts, appPath, systemRoot, overrideCwd)
	if err != nil {
		return 1, false, err
	}
	var allArgs []string
	allArgs = append(allArgs, cmd.Args...)

	exe := cmd.Exe
	if cmd.Batch {
		exe = filepath.Join(systemRoot, "System32", "cmd.exe")
	} else if interp, newArgs, ok := resolveShebang(rootfsTable, cmd.Exe, allArgs); ok {
		exe = interp
		allArgs = newArgs
	}

	var commandLine string
	if cmd.Batch {
		commandLine, err = process.BuildBatchCommandLine(exe, cmd.Exe, allArgs)
		if err != nil {
			if errors.Is(err, process.ErrInvalidBatchArgument) {
				return 1, false, fmt.Errorf("%s is a batch file, and cmd.exe can't pass it an argument with a line break or a NUL character", cmd.Exe)
			}
			return 1, false, fmt.Errorf("%s can't be run as a batch file: %v", cmd.Exe, err)
		}
	} else {
		commandLine = process.BuildCommandLine(exe, allArgs)
	}

	var appEnv []environment.Var
	if rootfsTable != nil {
		environment.Set(&appEnv, "MSYS2_PATH_TYPE", "inherit")
		environment.Set(&appEnv, "CHERE_INVOKING", "1")
		applyIdentityEnv(&appEnv, activeUser, rootfsTable, identityBackend, false)
	}
	for i, r := range rt.own {
		alias := rt.aliases[i]
		rCfg := cfg.From[alias]
		_ = environment.Expand(&appEnv, r, rCfg.Env)
	}
	_ = environment.Expand(&appEnv, placeholders, cfg.Env)

	sharedPathDirs := sharedPath(ctx, cfg, settings, sandbox)
	envVars, err := environment.Build(containerHostEnv(ctx.Env, created.RunSpec), environment.Spec{
		Unset:      cfg.UnsetEnv,
		ID:         cfg.ID,
		Profile:    profile,
		Path:       appPath,
		PathAfter:  sharedPathDirs,
		SystemRoot: systemRoot,
		Vars:       appEnv,
		Extra:      settings.Env,
		Proxies:    network,
	})
	if err != nil {
		return 1, false, err
	}
	if cfg.Labels[services.DynamicListenerLabel] == "true" {
		listeners := make([]string, 0, len(servicePorts))
		for _, port := range servicePorts {
			listeners = append(listeners, fmt.Sprintf("%d=%d", port.Service.Port, port.Listen))
		}
		environment.Set(&envVars, "QUASIDOCK_TCP_LISTEN_PORTS", strings.Join(listeners, ","))
	}

	if ctx.Verbose {
		ctx.Note("app      %s %s (%s)", cfg.ID, cfg.Version, img.Ref.Manifest)
		for alias, r := range cfg.From {
			ctx.Note("from     %s: %s %s", alias, r.ID, r.Version)
		}
		netStr := "off"
		if network {
			netStr = "on"
		}
		ctx.Note("sandbox  %v, network %s", sandbox, netStr)
		switch reach {
		case LoopbackOpen:
		case LoopbackExempt:
			ctx.Note("loopback exempt while the app's runs go: it reaches other programs on this machine")
		case LoopbackIsolated:
			if forwarding {
				ctx.Note("loopback isolated: it reaches other programs on this machine only on the ports it uses, which quasidock forwards")
			} else {
				ctx.Note("loopback isolated: it reaches no other program on this machine")
			}
		}
		for _, s := range servicePorts {
			if s.Listen == s.Port {
				ctx.Note("service  %s: localhost:%d", s.Service.Name, s.Port)
			} else {
				ctx.Note("service  %s: localhost:%d, which the app listens for on %d in its container", s.Service.Name, s.Port, s.Listen)
			}
		}
		for _, t := range targets {
			if t.Connect == t.Port {
				ctx.Note("uses     %s: localhost:%d", t.Use.Name, t.Port)
			} else {
				ctx.Note("uses     %s: localhost:%d, which quasidock forwards from %d in its container", t.Use.Name, t.Port, t.Connect)
			}
		}
		ctx.Note("exe      %s", exe)
		if cmd.Batch {
			ctx.Note("script   %s", cmd.Exe)
		}
		ctx.Note("cmdline  %s", commandLine)
		ctx.Note("cwd      %s", cwd)
		for _, kv := range envVars {
			ctx.Note("env      %s=%s", kv.Name, kv.Value)
		}
	}

	var forwards *forward.Forwards
	if forwarding {
		forwards, _ = forwardsOf(targets)
	}
	defer func() {
		if forwards != nil {
			forwards.Close()
		}
	}()

	relayExe := ""
	if len(published.Sockets) > 0 || forwards != nil {
		relayExe, err = services.RelayExe(ctx.Store)
		if err != nil {
			if len(created.HostConfig.PortBindings) > 0 {
				return 1, false, fmt.Errorf("preparing port relay: %w", err)
			}
			publicationNote("note: port relay unavailable this run: %v", err)
			published.Close()
			published.Ports = published.Direct
		}
	}
	linkExe := ""
	if !managed && (len(created.HostConfig.Links) != 0 || len(servicePorts) != 0 && created.HostConfig.PidsLimit != 1) {
		linkExe = relayExe
		if linkExe == "" {
			linkExe, err = services.RelayExe(ctx.Store)
			if err != nil && len(created.HostConfig.Links) != 0 {
				return 1, false, fmt.Errorf("preparing link relay: %w", err)
			}
		}
	}

	if sandbox == oci.SandboxSoft {
		if rid, err := acl.EffectiveLabel(exe); err == nil && rid != nil && *rid <= win32.SECURITY_MANDATORY_LOW_RID {
			ctx.Note("warning: %s is labelled low integrity, so Windows starts it, and this run, at low integrity; `quasidock repair` takes back a label quasidock gave a folder it's in", exe)
		}
	}

	own := grants.NewOwn(ctx.Store.Root)
	var security *win32.SECURITY_CAPABILITIES
	var token win32.HANDLE

	switch sandbox {
	case oci.SandboxSoft:
		if ctx.Verbose {
			for _, g := range hostGrants {
				if g.Path != nil {
					ctx.Note("note: soft sandbox doesn't enforce filesystem permissions; %s is as reachable as any other path", *g.Path)
				}
			}
		}
	case oci.SandboxLow:
		t, err := setUpLow(ctx, cfg.ID, lowSetup{
			dataPrepared: hasFSMounts,
			dataDir:      dataDir,
			hostCwd:      hostCwd,
			grants:       hostGrants,
			network:      network,
			own:          own,
		})
		if err != nil {
			return 1, false, err
		}
		token = t
		defer win32.CloseHandle(token)
	case oci.SandboxAppContainer:
		relayDir := ""
		if relayExe != "" {
			relayDir = filepath.Dir(relayExe)
		} else if linkExe != "" {
			relayDir = filepath.Dir(linkExe)
		}
		rootsPath := ""
		if rootsFile != nil {
			rootsPath = *rootsFile
		}
		sec, err := setUpAppContainer(ctx, cfg.ID, appContainerSetup{
			dataPrepared:   hasFSMounts,
			deployDir:      img.DeployDir,
			runtimeDirs:    img.RuntimeDirs,
			relayDir:       relayDir,
			rootsFile:      rootsPath,
			dataDir:        dataDir,
			localAppData:   profile.Local,
			hostCwd:        hostCwd,
			grants:         hostGrants,
			pipes:          mounts.PipeSources(created.HostConfig.Mounts),
			network:        network,
			privateNetwork: managed,
			own:            own,
		})
		if err != nil {
			return 1, false, err
		}
		security = sec
	}
	if err := verifyContainerUser(token, created.RunSpec.UserSID); err != nil {
		return 1, false, err
	}

	if sandbox != oci.SandboxSoft {
		_ = written.Relabel(ctx.Store, cfg.ID)
	}

	var hkcuAccess hkcu.Access
	switch sandbox {
	case oci.SandboxSoft:
		hkcuAccess = hkcu.Access{Type: hkcu.AccessNone}
	case oci.SandboxLow:
		hkcuAccess = hkcu.Access{Type: hkcu.AccessLow}
	case oci.SandboxAppContainer:
		capSid, _ := appcontainer.AppCapability(cfg.ID)
		hkcuAccess = hkcu.Access{Type: hkcu.AccessCapability, SID: capSid}
	}
	// An AutoRemove container may be explicitly restarted. Keep its hive until
	// record removal, which deletes private data while preserving mounted data.
	keysSession, err := hkcu.Enter(ctx.Store, cfg.ID, cfg.Registry, dataDir, hkcuAccess, true)
	if err != nil {
		return 1, false, fmt.Errorf("entering container registry: %w", err)
	}
	defer func() {
		if keysSession != nil {
			hkcu.Leave(ctx.Store, keysSession)
		}
	}()

	if ctx.Verbose && len(cfg.Registry) > 0 {
		ctx.Note("registry %s (kept in %s\\registry)", strings.Join(cfg.Registry, ", "), dataDir)
	}

	envBlock, err := environment.EncodeBlock(envVars)
	if err != nil {
		return 1, false, err
	}

	controlEvent := opts.controlEvent
	if controlEvent == 0 {
		controlEvent, err = win32.CreateEvent(controlEventName(created.ID, controlKey(created)), false, false)
		if err != nil {
			return 1, false, fmt.Errorf("creating container control event: %w", err)
		}
		defer win32.CloseHandle(controlEvent)
	}

	logW, err := containerlog.Open(created.LogPath, func(err error) {
		ctx.Note("warning: container log timestamps unavailable: %v", err)
	})
	if err != nil {
		return 1, false, fmt.Errorf("opening container log: %w", err)
	}
	defer func() { _ = logW.Close() }()

	job, err := process.NewJob()
	if err != nil {
		return 1, false, err
	}
	child := process.Child{Job: job}
	defer child.Close()
	if _, _, err := setJobResources(job, created.HostConfig.ContainerResources); err != nil {
		return 1, false, fmt.Errorf("setting container resource limits: %w", err)
	}
	var networkEndpoints map[string]store.NetworkAttachment
	var runNetwork *networkHelper
	if managed {
		runNetwork = opts.networkHelper
		defer func() {
			if _, err := runNetwork.call(networkRequest{Action: "end"}); err != nil {
				runErr = errors.Join(runErr, fmt.Errorf("releasing container network resources: %w", err))
				if code == 0 {
					code = 1
				}
			}
		}()
		networkEndpoints, err = runNetwork.prepare(job, created.HostConfig.Networks)
		if err != nil {
			return 1, false, err
		}
	}
	baseEnv := envVars
	var links *linkRuntime
	linksRequired := len(created.HostConfig.Links) != 0
	if linkExe != "" {
		var note func(string, ...any)
		if ctx.Verbose {
			note = func(format string, args ...any) { _, _ = fmt.Fprintf(logW, format+"\n", args...) }
		}
		links, err = prepareContainerLinks(ctx.Store, created, job, note)
		if err != nil {
			if linksRequired {
				return 1, false, fmt.Errorf("preparing link broker: %w", err)
			}
			publicationNote("note: link broker unavailable this run: %v", err)
		}
	}
	var relay win32.HANDLE
	startRelayExe := relayExe
	if startRelayExe == "" && links != nil {
		startRelayExe = linkExe
	}
	if startRelayExe != "" {
		relay, err = startRelay(job, startRelayExe, published, forwards, links, security, token, envBlock)
		// The relay now owns any successfully inherited listeners.
		published.Close()
		if err != nil {
			if links != nil {
				links.close()
				links = nil
			}
			published.Ports = published.Direct
			if len(created.HostConfig.PortBindings) > 0 {
				return 1, false, fmt.Errorf("starting port relay: %w", err)
			}
			if linksRequired {
				return 1, false, fmt.Errorf("starting link relay: %w", err)
			}
			if relayExe != "" {
				publicationNote("note: port relay did not start this run: %v", err)
			} else {
				publicationNote("note: link broker unavailable this run: %v", err)
			}
		} else {
			defer win32.CloseHandle(relay)
		}
	}
	if links != nil {
		if err := links.start(relay, created, servicePorts); err != nil {
			links.close()
			links = nil
			if relayExe == "" {
				_ = win32.TerminateProcess(relay, 1)
			}
			if linksRequired {
				return 1, false, fmt.Errorf("starting link broker: %w", err)
			}
			publicationNote("note: link broker unavailable this run: %v", err)
		} else {
			defer links.close()
			envVars = linkEnvironment(baseEnv, settings.Env, created.Name, links.routes)
			envBlock, err = environment.EncodeBlock(envVars)
			if err != nil {
				return 1, false, err
			}
		}
	}

	spec := process.SpawnSpec{
		Exe: exe, CommandLine: commandLine, EnvBlock: envBlock, Cwd: cwd,
		Security: security, Token: token, Mitigations: mitigations,
	}
	var terminal *terminalSession
	var outRead, outWrite, errRead, errWrite, nulIn win32.HANDLE
	var pipeIn *os.File
	closeChildIO := func() {
		for _, h := range []*win32.HANDLE{&outWrite, &errWrite, &nulIn} {
			if *h != 0 {
				win32.CloseHandle(*h)
				*h = 0
			}
		}
		if pipeIn != nil {
			_ = pipeIn.Close()
			pipeIn = nil
		}
	}
	defer closeChildIO()
	defer func() {
		for _, h := range []win32.HANDLE{outRead, errRead} {
			if h != 0 {
				win32.CloseHandle(h)
			}
		}
	}()
	if opts.TTY {
		var size win32.COORD
		if opts.attachment != nil {
			size = opts.attachment.terminalSize()
		}
		var terminalToken win32.HANDLE
		if security == nil {
			terminalToken = token
		}
		terminal, err = newTerminal(size, terminalToken)
		if err != nil {
			return 1, false, err
		}
		defer terminal.close(false)
		if opts.attachment != nil {
			opts.attachment.setTerminal(terminal, size)
		}
	} else {
		const pipeSize = 64 * 1024
		outRead, outWrite, err = win32.CreatePipe(nil, pipeSize)
		if err != nil {
			return 1, false, err
		}
		errRead, errWrite, err = win32.CreatePipe(nil, pipeSize)
		if err != nil {
			return 1, false, err
		}
		var stdinHandle win32.HANDLE
		if opts.attachment != nil && opts.Interactive {
			var writer *os.File
			pipeIn, writer, err = os.Pipe()
			if err != nil {
				return 1, false, err
			}
			opts.attachment.setInput(writer)
			stdinHandle = win32.HANDLE(pipeIn.Fd())
		} else if !detached && opts.Interactive {
			stdinHandle = win32.GetStdHandle(win32.STD_INPUT_HANDLE)
		} else {
			nulIn = openNulRead()
			stdinHandle = nulIn
		}
		spec.Stdio = &[3]win32.HANDLE{stdinHandle, outWrite, errWrite}
		if detached {
			spec.CreationFlags = win32.CREATE_NEW_PROCESS_GROUP
		}
	}

	watcherDirs := watchedDirs(sandbox, hostGrants, hostCwd, dataDir, ctx.Env["USERPROFILE"], own)
	if sandbox == oci.SandboxLow {
		for _, m := range created.Mounts {
			if m.Type == "npipe" {
				continue
			}
			watcherDirs = append(watcherDirs, m.Source)
		}
	}
	watcher := written.Start(watcherDirs)

	var hProcess win32.HANDLE
	if terminal != nil {
		hProcess, err = terminal.startIn(job, spec)
	} else {
		hProcess, err = process.StartIn(job, spec)
	}
	closeChildIO()
	if err != nil {
		if watcher != nil {
			_, _ = watcher.Stop()
		}
		if terminal != nil {
			err = fmt.Errorf("starting container in ConPTY (%s sandbox): %w", sandbox, err)
		}
		return 1, false, err
	}

	var outDst io.Writer = logW
	var errDst io.Writer = logW
	if opts.attachment != nil {
		outDst = io.MultiWriter(logW, attachWriter{opts.attachment, attachStdout})
		errDst = io.MultiWriter(logW, attachWriter{opts.attachment, attachStderr})
	}
	if terminal != nil {
		errDst = ctx.Stderr
		if errDst == nil {
			errDst = io.Discard
		}
	}
	if !detached {
		stdout := ctx.Stdout
		if stdout == nil {
			stdout = os.Stdout
		}
		stderr := ctx.Stderr
		if stderr == nil {
			stderr = os.Stderr
		}
		outDst = io.MultiWriter(stdout, logW)
		errDst = io.MultiWriter(stderr, logW)
	}

	var pipeWG sync.WaitGroup
	var pumpsOnce sync.Once
	startPumps := func() {
		pumpsOnce.Do(func() {
			for _, note := range portNotes {
				_, _ = fmt.Fprintln(errDst, note)
			}
			if terminal != nil {
				pipeWG.Go(func() {
					terminal.pumpOutput(func(p []byte) { _, _ = outDst.Write(p) })
				})
				return
			}
			stdout, stderr := outRead, errRead
			outRead, errRead = 0, 0
			pipeWG.Add(2)
			go func() {
				defer pipeWG.Done()
				pumpPipe(stdout, outDst)
			}()
			go func() {
				defer pipeWG.Done()
				pumpPipe(stderr, errDst)
			}()
		})
	}
	finishPumps := func() {
		startPumps()
		if terminal != nil {
			terminal.close(true)
		}
		pipeWG.Wait()
	}
	if opts.attachment == nil {
		startPumps()
	}

	child.Process = hProcess
	live := &execRuntime{
		primary: hProcess, job: job, token: token, security: security, mitigations: mitigations,
		env: envVars, cwd: cwd, systemRoot: systemRoot, placeholders: placeholders,
		rootfsTable:  rootfsTable,
		containerDir: containerDir, deployDir: img.DeployDir, dataDir: dataDir,
		containerMounts: append([]mounts.Mount(nil), created.Mounts...),
		activeUser:      activeUser, hostIdentity: hostIdentity, identityBackend: identityBackend,
		accountWatcher: accountWatcher,
		links:          links, baseEnv: baseEnv, explicitEnv: settings.Env, sourceName: created.Name,
		terminal: terminal,
	}
	live.network = runNetwork
	live.commitContext, live.commitRecord = ctx, created
	if err := live.start(created.ID, created.State.RunID); err != nil {
		process.EndJob(job)
		finishPumps()
		if watcher != nil {
			written.Finish(ctx.Store, cfg.ID, watcher)
		}
		return 1, false, fmt.Errorf("starting exec listener: %w", err)
	}
	defer live.Close()

	pid := uint32(win32.GetProcessId(hProcess))
	startedAt := time.Now().UTC().Format(time.RFC3339Nano)
	_, stateErr := ctx.Store.UpdateContainer(created.ID, func(c *store.ContainerRecord) error {
		if c.State.RunID != created.State.RunID {
			return errors.New("container launch attempt was superseded")
		}
		c.Path = cmd.Exe
		c.Args = append([]string(nil), allArgs...)
		c.Config.WorkingDir = cwd
		c.NetworkSettings = &store.ContainerNetworkSettings{Ports: published.Ports, Networks: networkEndpoints}
		c.State = store.ContainerState{
			SupervisorID:     created.State.SupervisorID,
			TopProtocol:      topProtocol,
			StatsProtocol:    statsProtocol,
			CommitProtocol:   commitProtocol,
			ControlProtocol:  controlProtocol,
			ExecProtocol:     execProtocol,
			TerminalProtocol: terminalProtocol,
			NetworkManaged:   managed,
			RunID:            created.State.RunID,
			Status:           "running",
			Running:          true,
			Pid:              pid,
			ExitCode:         0,
			StartedAt:        startedAt,
			Launched:         true,
		}
		if opts.attachment != nil {
			c.State.AttachProtocol = attachProtocol
			c.State.WaitProtocol = waitProtocol
		}
		if links != nil {
			c.State.LinkSupervisorPID = uint32(os.Getpid())
		}
		return nil
	})
	if stateErr != nil {
		live.Close()
		process.EndJob(job)
		finishPumps()
		if watcher != nil {
			written.Finish(ctx.Store, cfg.ID, watcher)
		}
		return 1, false, stateErr
	}
	if links != nil {
		close(links.ready)
	}
	if relay != 0 && relayExe != "" {
		defer monitorPortRelay(ctx, created, relay, hProcess, published.Direct, func(format string, args ...any) {
			_, _ = fmt.Fprintf(errDst, format+"\n", args...)
		})()
	}
	if created.RestartCount > 0 {
		ctx.Store.RecordLiveContainerEvent(created, "restart", map[string]string{"automatic": "true"})
	}
	if opts.attachment != nil {
		opts.attachment.mu.Lock()
		opts.attachment.admit = live.attachAllowed
		opts.attachment.mu.Unlock()
		opts.attachment.markStarted(func() error {
			return live.control(ctx, created, controlRequest{Signal: SignalTERM}, detached)
		})
	}
	startPumps()
	if readyEvent != 0 {
		win32.SetEvent(readyEvent)
	}
	if opts.operation != nil {
		opts.operation.Release()
	}

	code, err = waitControlled(ctx, created, &child, detached, controlEvent, live, opts.attachment)
	finishPumps()

	if code != 0 {
		for i, l := range lazyLayers {
			hex := oci.DigestHex(l.Digest)
			fails, _ := lazy.FailedFetches(ctx.Store, hex, failuresBefore[i])
			for _, line := range fails {
				ctx.Note("quasidock: %s of a layer still being fetched couldn't be: %s", cfg.ID, line)
			}
		}
	}

	if watcher != nil {
		written.Finish(ctx.Store, cfg.ID, watcher)
	}

	return code, true, err
}

func pumpPipe(pipeRead win32.HANDLE, dst io.Writer) {
	defer win32.CloseHandle(pipeRead)
	buf := make([]byte, 32*1024)
	for {
		n, err := win32.ReadFile(pipeRead, buf)
		if n > 0 && dst != nil {
			_, _ = dst.Write(buf[:n])
		}
		if err != nil || n == 0 {
			return
		}
	}
}

func openNulRead() win32.HANDLE {
	h, err := win32.CreateFile(
		`\\.\NUL`,
		win32.GENERIC_READ,
		win32.FILE_SHARE_READ|win32.FILE_SHARE_WRITE,
		nil,
		win32.OPEN_EXISTING,
		0,
		0,
	)
	if err != nil {
		return 0
	}
	return h
}

func lazyLayersOf(ctx *context.Context, digest string) ([]oci.Descriptor, error) {
	manifest, err := ctx.Store.ReadManifest(digest)
	if err != nil {
		return nil, err
	}
	var found []oci.Descriptor
	for _, l := range manifest.Layers {
		hex := oci.DigestHex(l.Digest)
		if hex != "" && lazy.IsLazy(ctx.Store, hex) {
			found = append(found, l)
		}
	}
	return found, nil
}

func WarnUnsupported(cfg oci.AppConfig, sandbox oci.Sandbox, note func(string, ...any)) {
	if cfg.Permissions.Unsupported == nil {
		return
	}
	why := cfg.Permissions.Unsupported.Of(sandbox)
	if why == nil {
		return
	}
	pref := cfg.Permissions.Sandbox
	if pref == "" {
		pref = oci.SandboxLow
	}
	note("warning: %s can't run under the %v sandbox: %s; its image asks for --sandbox=%v", cfg.ID, sandbox, *why, pref)
}

func sharedPath(ctx *context.Context, cfg oci.AppConfig, settings Settings, sandbox oci.Sandbox) []string {
	var dirs []string
	host := false
	if settings.Host != nil {
		host = *settings.Host
	} else if cfg.Permissions.Host != nil {
		host = *cfg.Permissions.Host
	}
	if host {
		if sandbox != oci.SandboxAppContainer {
			hd, err := hostDir(ctx)
			if err == nil {
				dirs = append(dirs, hd)
			}
		} else {
			ctx.Note("note: %s doesn't get quasidock-host in an AppContainer: your programs couldn't read their own files from there", cfg.ID)
		}
	}
	return dirs
}

func hostDir(ctx *context.Context) (string, error) {
	self, err := win32.GetModuleFileName()
	if err != nil {
		return "", err
	}
	src := filepath.Join(filepath.Dir(self), "quasidock-host.exe")
	bytes, err := os.ReadFile(src)
	if err != nil {
		return "", fmt.Errorf("reading %s, which should be installed next to quasidock.exe: %v", src, err)
	}
	dir := ctx.Store.Path("host")
	_ = os.MkdirAll(dir, 0o755)
	dest := filepath.Join(dir, "quasidock-host.exe")
	had, _ := os.ReadFile(dest)
	if had != nil && string(had) == string(bytes) {
		return dir, nil
	}
	tmp := ctx.Store.TmpPath("host")
	_ = os.WriteFile(tmp, bytes, 0o755)
	err = os.Rename(tmp, dest)
	if err != nil {
		_ = os.Remove(tmp)
		if had == nil {
			return "", err
		}
	}
	return dir, nil
}

func startRelay(job win32.HANDLE, exe string, published *services.Published, forwards *forward.Forwards, links *linkRuntime, appCaps *win32.SECURITY_CAPABILITIES, token win32.HANDLE, envBlock []uint16) (win32.HANDLE, error) {
	started := false
	if forwards != nil {
		defer func() {
			if !started {
				forwards.Close()
			}
		}()
	}
	ready, err := win32.CreateEvent("", true, false)
	if err != nil {
		return 0, fmt.Errorf("creating relay startup event: %w", err)
	}
	defer win32.CloseHandle(ready)
	handles := []win32.HANDLE{ready}
	args := []string{fmt.Sprintf("--ready-event=%d", ready)}
	if published != nil {
		for _, s := range published.Sockets {
			handles = append(handles, win32.HANDLE(s))
		}
		args = append(args, published.Args...)
	}
	if forwards != nil {
		handles = append(handles, forwards.RelayIn, forwards.RelayOut)
		args = append(args, forwards.Args()...)
	}
	if links != nil {
		linkHandles, linkArgs := links.relayOptions()
		handles = append(handles, linkHandles...)
		args = append(args, linkArgs...)
	}
	cmdLine := process.BuildCommandLine(exe, args)
	var ownCaps win32.SECURITY_CAPABILITIES
	var relayCaps *win32.SECURITY_CAPABILITIES
	if appCaps != nil {
		ownCaps = *appCaps
		ownCaps.CapabilityCount = 1
		relayCaps = &ownCaps
	}

	relay, err := process.StartIn(job, process.SpawnSpec{
		Exe:           exe,
		CommandLine:   cmdLine,
		EnvBlock:      envBlock,
		Cwd:           filepath.Dir(exe),
		Security:      relayCaps,
		Token:         token,
		CreationFlags: win32.DETACHED_PROCESS,
		Inherit:       handles,
	})
	if err != nil {
		return 0, err
	}
	defer func() {
		if !started {
			if win32.TerminateProcess(relay, 1) {
				win32.WaitForSingleObject(relay, 5000)
			}
			win32.CloseHandle(relay)
		}
	}()
	if err := awaitRelayStartup(relay, ready, 5000); err != nil {
		return 0, err
	}
	if forwards != nil {
		if !forwards.Serve(relay) {
			return 0, errors.New("relay could not initialize dependency forwarding")
		}
	}
	if win32.WaitForSingleObject(relay, 0) != win32.WAIT_TIMEOUT {
		return 0, errors.New("relay exited during startup")
	}
	started = true
	return relay, nil
}

func awaitRelayStartup(relay, ready win32.HANDLE, timeout win32.DWORD) error {
	switch result := win32.WaitForMultipleObjects([]win32.HANDLE{ready, relay}, false, timeout); result {
	case win32.WAIT_OBJECT_0:
		return nil
	case win32.WAIT_OBJECT_0 + 1:
		code, err := win32.GetExitCodeProcess(relay)
		if err != nil {
			return fmt.Errorf("reading relay startup exit code: %w", err)
		}
		if err := process.MitigationStartupError(uint32(code)); err != nil {
			return err
		}
		return fmt.Errorf("relay exited before signaling startup (exit code %#x)", code)
	case win32.WAIT_TIMEOUT:
		return errors.New("timed out waiting for relay startup")
	default:
		return fmt.Errorf("waiting for relay startup failed (wait result %#x)", result)
	}
}

func forwardsOf(targets []services.Target) (*forward.Forwards, error) {
	ports := make([]uint16, len(targets))
	connect := make([]uint16, len(targets))
	for i, t := range targets {
		ports[i] = t.Port
		connect[i] = t.Connect
	}
	return forward.Open(ports, connect)
}

type appContainerSetup struct {
	dataPrepared   bool
	deployDir      string
	runtimeDirs    []string
	relayDir       string
	rootsFile      string
	dataDir        string
	localAppData   string
	hostCwd        string
	grants         []HostGrant
	pipes          []string
	network        bool
	privateNetwork bool
	own            grants.Own
}

func setUpAppContainer(ctx *context.Context, id string, setup appContainerSetup) (*win32.SECURITY_CAPABILITIES, error) {
	profile, err := appcontainer.Ensure(id)
	if err != nil {
		return nil, err
	}
	tempDir := filepath.Join(setup.localAppData, "Packages", profile.Name, "AC", "Temp")
	_ = os.MkdirAll(tempDir, 0o755)

	type wantedGrant struct {
		path   string
		access acl.Access
		host   bool
		cwd    bool
	}
	var wanted []wantedGrant
	wanted = append(wanted, wantedGrant{path: setup.deployDir, access: acl.AccessReadExecute, host: false})
	for _, dir := range setup.runtimeDirs {
		wanted = append(wanted, wantedGrant{path: dir, access: acl.AccessReadExecute, host: false})
	}
	if setup.relayDir != "" {
		wanted = append(wanted, wantedGrant{path: setup.relayDir, access: acl.AccessReadExecute, host: false})
	}
	if setup.rootsFile != "" {
		wanted = append(wanted, wantedGrant{path: setup.rootsFile, access: acl.AccessReadExecute, host: false})
	}
	if !setup.dataPrepared {
		wanted = append(wanted, wantedGrant{path: setup.dataDir, access: acl.AccessFull, host: false})
	}

	for _, g := range setup.grants {
		p := setup.hostCwd
		isCwd := true
		if g.Path != nil {
			p = *g.Path
			isCwd = false
		}
		access := acl.AccessFull
		if g.ReadOnly {
			access = acl.AccessReadExecute
		}
		if access == acl.AccessFull && !grants.IsWithin(p, setup.dataDir) {
			if why, refused := setup.own.Refusal(p); refused {
				elsewhere := "inside it"
				if setup.own.Contains(p) {
					elsewhere = "elsewhere"
				}
				if g.Path != nil {
					return nil, fmt.Errorf("--sandbox=appcontainer won't let %s write %s: %s, and the app could then change every app's files; grant a directory %s, or read-only access (:ro)", id, p, why, elsewhere)
				}
				ctx.Note("warning: %s is read-only for this run, as %s: run the app from a folder %s to let it write there, or with --sandbox=soft", p, why, elsewhere)
				access = acl.AccessReadExecute
			}
		}
		wanted = append(wanted, wantedGrant{path: p, access: access, host: true, cwd: isCwd})
	}

	var changes *store.Lock
	defer func() {
		if changes != nil {
			changes.Release()
		}
	}()

	for _, w := range wanted {
		if w.host && grants.IsWithin(w.path, setup.dataDir) {
			continue
		}
		if w.host {
			if changes == nil {
				changes, err = ctx.Store.LockGrantChanges()
				if err != nil {
					return nil, err
				}
			}
			_ = ctx.Store.RecordGrant(id, store.Grant{Kind: store.GrantAppContainer, Path: w.path})
			if w.cwd {
				_ = ctx.Store.RecordCwdGrant(id, w.path)
			}
		}
		old := acl.Revoke{Kind: acl.RevokePackageSids}
		if w.host {
			old = acl.Revoke{Kind: acl.RevokeSids, Sids: []win32.PSID{profile.Sid}}
		}
		start := time.Now()
		changed, err := acl.Grant(w.path, profile.Capability, w.access, old)
		if err == nil && changed && (w.host || ctx.Verbose) {
			ctx.Note("granted %s %v access to %s (%d ms)", profile.Name, w.access, w.path, time.Since(start).Milliseconds())
		}
	}

	caps := []win32.SID_AND_ATTRIBUTES{
		{Sid: profile.Capability, Attributes: win32.SE_GROUP_ENABLED},
	}
	if setup.network {
		internet := appcontainer.CapabilityInternetClient
		if setup.privateNetwork {
			// Windows can classify an unidentified private vNIC as public.
			// Its compartment reaches only the explicitly attached switches.
			internet = appcontainer.CapabilityInternetClientServer
		}
		sids := []string{
			internet,
			appcontainer.CapabilityPrivateNetworkClientServer,
		}
		for _, s := range sids {
			sid, err := win32.ConvertStringSidToSid(s)
			if err == nil {
				caps = append(caps, win32.SID_AND_ATTRIBUTES{Sid: sid, Attributes: win32.SE_GROUP_ENABLED})
			}
		}
	}

	for _, pipe := range setup.pipes {
		sid, err := appcontainer.PipeCapability(pipe)
		if err != nil {
			return nil, fmt.Errorf("deriving named pipe capability for %s: %w", pipe, err)
		}
		caps = append(caps, win32.SID_AND_ATTRIBUTES{Sid: sid, Attributes: win32.SE_GROUP_ENABLED})
	}

	sec := &win32.SECURITY_CAPABILITIES{
		AppContainerSid: profile.Sid,
		Capabilities:    &caps[0],
		CapabilityCount: win32.DWORD(len(caps)),
	}
	return sec, nil
}

func exemptLoopback(ctx *context.Context, id string, network, uses bool) (Loopback, error) {
	if !network {
		return LoopbackIsolated, nil
	}
	if v, ok := ctx.Env["QUASIDOCK_LOOPBACK_EXEMPTION"]; ok && v == "0" {
		return LoopbackIsolated, nil
	}
	sid, err := appcontainer.PackageSid(id)
	if err != nil {
		return LoopbackIsolated, err
	}
	changes, err := ctx.Store.LockGrantChanges()
	if err != nil {
		return LoopbackIsolated, err
	}
	defer changes.Release()

	existingGrants, _ := ctx.Store.ReadGrants(id)
	recorded := false
	for _, g := range existingGrants {
		if g.Kind == store.GrantLoopback {
			recorded = true
			break
		}
	}
	if !recorded {
		if isEx := appcontainer.IsExempt(sid); isEx != nil && *isEx {
			return LoopbackExempt, nil
		}
		_ = ctx.Store.RecordGrant(id, store.Grant{Kind: store.GrantLoopback})
	}

	start := time.Now()
	res, err := appcontainer.Exempt(sid)
	if err != nil {
		return LoopbackIsolated, err
	}
	switch res.Status {
	case appcontainer.ExemptAdded:
		if ctx.Verbose {
			ctx.Note("exempted %s from loopback isolation (%d ms)", appcontainer.ProfileName(id), time.Since(start).Milliseconds())
		}
	case appcontainer.ExemptAlready:
	case appcontainer.ExemptRefused:
		if !recorded {
			_ = ctx.Store.ForgetGrant(id, store.Grant{Kind: store.GrantLoopback})
		}
		what := "no other program"
		if uses {
			what = "other programs only on the ports it uses, through quasidock,"
		}
		ctx.Note("note: Windows didn't let quasidock exempt %s from loopback isolation (error %d), so this run reaches %s on this machine", appcontainer.ProfileName(id), res.Refused, what)
		return LoopbackIsolated, nil
	}
	return LoopbackExempt, nil
}

type lowSetup struct {
	dataPrepared bool
	dataDir      string
	hostCwd      string
	grants       []HostGrant
	network      bool
	own          grants.Own
}

func unlabelData(ctx *context.Context, id, dataDir string) error {
	if _, err := os.Stat(dataDir); err != nil {
		return nil
	}
	rid, err := acl.OwnLabel(dataDir)
	if err != nil || rid == nil || *rid > win32.SECURITY_MANDATORY_LOW_RID {
		return nil
	}
	below, _ := acl.BelowMedium()
	if below {
		ctx.Note("warning: %s's data folder stays labelled low integrity, as quasidock runs at low integrity here: programs this run writes there start at low integrity", id)
		return nil
	}
	start := time.Now()
	_ = acl.Unlabel(dataDir)
	ms := time.Since(start).Milliseconds()
	if ms >= 1000 || ctx.Verbose {
		ctx.Note("took the low integrity label off %s (%d ms)", dataDir, ms)
	}
	return nil
}

func setUpLow(ctx *context.Context, id string, setup lowSetup) (win32.HANDLE, error) {
	packageSid, err := appcontainer.PackageSid(id)
	if err == nil && !setup.dataPrepared {
		_, _ = acl.RevokeAccess(setup.dataDir, acl.Revoke{Kind: acl.RevokePackageSids})
	}
	dataStart := time.Now()
	if !setup.dataPrepared {
		if changed, _ := acl.LabelLow(setup.dataDir); changed {
			ms := time.Since(dataStart).Milliseconds()
			if ms >= 1000 || ctx.Verbose {
				ctx.Note("labelled %s low integrity (%d ms)", setup.dataDir, ms)
			}
		}
	}

	var changes *store.Lock
	if len(setup.grants) > 0 {
		changes, err = ctx.Store.LockGrantChanges()
		if err != nil {
			return 0, err
		}
		defer changes.Release()
	}

	for _, g := range setup.grants {
		p := setup.hostCwd
		isCwd := true
		if g.Path != nil {
			p = *g.Path
			isCwd = false
		}
		if grants.IsWithin(p, setup.dataDir) {
			continue
		}
		if packageSid != 0 {
			_, _ = acl.RevokeAccess(p, acl.Revoke{Kind: acl.RevokeSids, Sids: []win32.PSID{packageSid}})
		}
		if g.ReadOnly {
			continue
		}
		if why := LabelRefusal(p, ctx.Env["USERPROFILE"], setup.own); why != "" {
			elsewhere := "inside it"
			if setup.own.Contains(p) {
				elsewhere = "elsewhere"
			}
			if g.Path == nil {
				ctx.Note("warning: %s is read-only for this run, as %s: run the app from a folder %s to let it write there, or with --sandbox=soft", p, why, elsewhere)
				continue
			}
			return 0, fmt.Errorf("--sandbox=low won't label %s low integrity: %s, and every low-integrity process could then write anywhere in it; grant a directory %s, or read-only access (:ro)", p, why, elsewhere)
		}

		label := store.Grant{Kind: store.GrantLow, Path: p}
		if rid, err := acl.OwnLabel(p); err == nil && rid != nil && *rid <= win32.SECURITY_MANDATORY_LOW_RID {
			if granted, _ := ctx.Store.GrantedToOthers(id, label); granted {
				_ = recordLabel(ctx, id, label, isCwd)
			}
			continue
		}
		_ = recordLabel(ctx, id, label, isCwd)
		start := time.Now()
		if changed, _ := acl.LabelLow(p); changed {
			ctx.Note("labelled %s low integrity (%d ms)", p, time.Since(start).Milliseconds())
		}
	}

	if ctx.Verbose {
		ctx.Note("note: low sandbox doesn't keep the app from reading what you can")
		if !setup.network {
			ctx.Note("note: low sandbox doesn't enforce network permissions")
		}
	}
	_ = acl.LetChildrenQueryUs()
	return process.LowIntegrityToken()
}

func recordLabel(ctx *context.Context, id string, label store.Grant, cwd bool) error {
	_ = ctx.Store.RecordGrant(id, label)
	if cwd {
		_ = ctx.Store.RecordCwdGrant(id, label.Path)
	}
	return nil
}

func watchedDirs(sandbox oci.Sandbox, hostGrants []HostGrant, hostCwd, dataDir, userProfile string, own grants.Own) []string {
	var dirs []string
next:
	for _, g := range hostGrants {
		if g.ReadOnly {
			continue
		}
		p := hostCwd
		if g.Path != nil {
			p = *g.Path
		}
		if grants.IsWithin(p, dataDir) {
			continue
		}
		readOnly := false
		switch sandbox {
		case oci.SandboxLow:
			readOnly = LabelRefusal(p, userProfile, own) != ""
		case oci.SandboxAppContainer:
			_, refused := own.Refusal(p)
			readOnly = refused
		case oci.SandboxSoft:
			_, refused := own.Refusal(p)
			if refused {
				readOnly = true
			} else if rid, err := acl.EffectiveLabel(p); err != nil || rid == nil || *rid > win32.SECURITY_MANDATORY_LOW_RID {
				continue
			}
		}
		if readOnly {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil || !fi.IsDir() {
			continue
		}
		for _, d := range dirs {
			if grants.IsWithin(p, d) {
				continue next
			}
		}
		dirs = append(dirs, p)
	}
	return dirs
}

func LabelRefusal(path, userProfile string, own grants.Own) string {
	trimmed := strings.TrimRight(path, `\/`)
	vol := filepath.VolumeName(trimmed)
	if vol != "" && strings.EqualFold(trimmed, vol) {
		return "it's the root of a drive"
	}
	if filepath.Dir(trimmed) == trimmed {
		return "it's the root of a drive"
	}
	if userProfile != "" && grants.IsWithin(userProfile, path) {
		if grants.IsWithin(path, userProfile) {
			return "it's your user profile"
		}
		return "your user profile is in it"
	}
	if reason, refused := own.Refusal(path); refused {
		return reason
	}
	return ""
}

type runtimesInfo struct {
	dirs    []oci.DirPlaceholder
	own     []oci.Placeholders
	aliases []string
}

func runtimeDirs(cfg oci.AppConfig, dirs []string, dataDir, cacheDir string, rootsFile *string, uses []oci.UsedPort) runtimesInfo {
	named := make([]oci.DirPlaceholder, 0, len(dirs))
	own := make([]oci.Placeholders, 0, len(dirs))
	aliasesList := make([]string, 0, len(dirs))
	for _, runtime := range oci.RuntimeDirectories(cfg.From, dirs) {
		alias, dir := runtime.Alias, runtime.Path
		named = append(named, oci.DirPlaceholder{Alias: alias, Path: dir})
		rootsStr := ""
		if rootsFile != nil {
			rootsStr = *rootsFile
		}
		own = append(own, oci.Placeholders{
			App:   dir,
			Data:  dataDir,
			Cache: cacheDir,
			Roots: rootsStr,
			Uses:  uses,
		})
		aliasesList = append(aliasesList, alias)
	}
	return runtimesInfo{dirs: named, own: own, aliases: aliasesList}
}

func usesCache(cfg oci.AppConfig) bool {
	if oci.UsesCache(cfg.Path, cfg.Env) {
		return true
	}
	for _, r := range cfg.From {
		if oci.UsesCache(r.Path, r.Env) {
			return true
		}
	}
	return false
}

func usesRoots(cfg oci.AppConfig) bool {
	if oci.UsesRoots(cfg.Env, cfg.Entrypoint) || oci.UsesRoots(nil, cfg.Cmd) {
		return true
	}
	for _, r := range cfg.From {
		if oci.UsesRoots(r.Env, nil) {
			return true
		}
	}
	return false
}

type Command struct {
	Exe   string
	Args  []string
	Batch bool
}

func newCommand(exe string, args []string) Command {
	ext := filepath.Ext(exe)
	return Command{
		Exe:   exe,
		Args:  args,
		Batch: strings.EqualFold(ext, ".bat") || strings.EqualFold(ext, ".cmd"),
	}
}

func commandForRun(p oci.Placeholders, cfg oci.AppConfig, opts Options, path []string, systemRoot, overrideCwd string) (Command, error) {
	return commandForRunWithRootfs(p, nil, cfg, opts, path, systemRoot, overrideCwd)
}

func commandForRunWithRootfs(p oci.Placeholders, table *rootfs.MountTable, cfg oci.AppConfig, opts Options, path []string, systemRoot, overrideCwd string) (Command, error) {
	var requested *string
	args := opts.Args
	explicitEntrypoint := opts.Entrypoint != nil
	if opts.Entrypoint != nil && *opts.Entrypoint != "" {
		requested = opts.Entrypoint
	} else if len(args) > 0 {
		requested = &args[0]
		args = args[1:]
	} else if opts.Entrypoint != nil {
		return Command{}, errors.New("empty --entrypoint needs a command after IMAGE")
	}
	cmd, err := resolveCommandWithRootfs(p, table, cfg, requested, explicitEntrypoint, opts.LiteralEntrypoint, path, systemRoot, overrideCwd)
	if err != nil {
		return Command{}, err
	}
	cmd.Args = append(cmd.Args, args...)
	return cmd, nil
}

func resolveCommand(placeholders oci.Placeholders, config oci.AppConfig, requested *string, explicitEntrypoint bool, appPath []string, systemRoot, overrideCwd string) (Command, error) {
	return resolveCommandWithRootfs(placeholders, nil, config, requested, explicitEntrypoint, false, appPath, systemRoot, overrideCwd)
}

func resolveCommandWithRootfs(placeholders oci.Placeholders, table *rootfs.MountTable, config oci.AppConfig, requested *string, explicitEntrypoint, literalEntrypoint bool, appPath []string, systemRoot, overrideCwd string) (Command, error) {
	if requested == nil {
		if config.FormatVersion >= 4 {
			command := config.Entrypoint
			args := config.Cmd
			if len(command) == 0 {
				command, args = config.Cmd, nil
			}
			if len(command) == 0 {
				return Command{}, errors.New("image has no command")
			}
			name := placeholders.Expand(command[0])
			var exe string
			var ok bool
			if table != nil && strings.HasPrefix(name, "/") {
				exe, ok = findPOSIXCommand(table, name)
			} else {
				cwd := imageWorkdirWithRootfs(placeholders, table, config.Workdir)
				search := append([]string{placeholders.App}, appPath...)
				exe, ok = findCommand(cwd, name, search, systemRoot, table != nil)
				if ok && table != nil {
					exe = table.RewriteUsrBin(exe)
				}
			}
			if !ok {
				return Command{}, fmt.Errorf("image command %q is not an executable in the app, data, PATH or System32", command[0])
			}
			arguments := append(expandAll(placeholders, command[1:]), expandAll(placeholders, args)...)
			return newCommand(exe, arguments), nil
		}
		if len(config.Entrypoint) == 0 {
			return Command{}, errors.New("image has no entrypoint")
		}
		cmdPath := placeholders.CommandPath(config.Entrypoint[0])
		if table != nil {
			cmdPath = table.RewriteUsrBin(cmdPath)
		}
		args := expandAll(placeholders, config.Entrypoint[1:])
		args = append(args, expandAll(placeholders, config.Cmd)...)
		return newCommand(cmdPath, args), nil
	}
	name := *requested
	// A rootfs can install a real command with the same name as its image.
	// For "run php php script.php", pass the script to that executable.
	if table != nil && !explicitEntrypoint && strings.EqualFold(name, config.ID) {
		for _, dir := range config.Path {
			if exe, ok := findPOSIXCommand(table, "/"+strings.Trim(dir, "/")+"/"+name); ok {
				return newCommand(exe, nil), nil
			}
		}
	}
	if !literalEntrypoint && config.FormatVersion >= 4 && strings.EqualFold(name, config.ID) && len(config.Entrypoint) == 0 && len(config.Cmd) > 0 {
		config.Entrypoint = []string{config.Cmd[0]}
		config.Cmd = nil
		return resolveCommandWithRootfs(placeholders, table, config, nil, false, false, appPath, systemRoot, "")
	}
	if !literalEntrypoint && len(config.Entrypoint) > 0 && (strings.EqualFold(name, config.ID) || (!explicitEntrypoint && len(config.Entrypoint) > 1 && strings.EqualFold(name, oci.CommandStem(config.Entrypoint[0])))) {
		if config.FormatVersion >= 4 {
			config.Cmd = nil
			return resolveCommandWithRootfs(placeholders, table, config, nil, false, false, appPath, systemRoot, "")
		}
		cmdPath := placeholders.CommandPath(config.Entrypoint[0])
		if table != nil {
			cmdPath = table.RewriteUsrBin(cmdPath)
		}
		args := expandAll(placeholders, config.Entrypoint[1:])
		return newCommand(cmdPath, args), nil
	}
	if oci.IsPlaceholderPath(name) {
		name = placeholders.Expand(name)
	}
	if table != nil && strings.HasPrefix(name, "/") {
		if exe, ok := findPOSIXCommand(table, name); ok {
			return newCommand(exe, nil), nil
		}
		return Command{}, fmt.Errorf("command %q was not found in the container rootfs", name)
	}
	if overrideCwd != "" && !filepath.IsAbs(name) {
		if exe, ok := findExecCommand(overrideCwd, name, nil, table != nil); ok {
			if table != nil {
				exe = table.RewriteUsrBin(exe)
			}
			return newCommand(exe, nil), nil
		}
		if strings.ContainsAny(name, `/\`) {
			return Command{}, fmt.Errorf("command %q is not a file in workdir %q", name, overrideCwd)
		}
	}
	var resolved string
	var ok bool
	if config.Workdir != "" {
		searchPath := append([]string{placeholders.App}, appPath...)
		resolved, ok = findCommand(imageWorkdirWithRootfs(placeholders, table, config.Workdir), name, searchPath, systemRoot, table != nil)
	}
	if !ok {
		resolved, ok = findCommand(placeholders.App, name, appPath, systemRoot, table != nil)
	}
	if !ok {
		if strings.ContainsAny(name, `/\`) && !filepath.IsAbs(name) {
			return Command{}, fmt.Errorf("command %q is not a file in the app; for a program of yours, give its absolute path (e.g. --entrypoint=%%CD%%\\%s)", name, filepath.Base(name))
		}
		return Command{}, fmt.Errorf("command %q is not an executable or batch file in the app or in System32", name)
	}
	if table != nil {
		resolved = table.RewriteUsrBin(resolved)
	}
	return newCommand(resolved, nil), nil
}

func imageWorkdir(p oci.Placeholders, workdir string) string {
	return imageWorkdirWithRootfs(p, nil, workdir)
}

func imageWorkdirWithRootfs(p oci.Placeholders, table *rootfs.MountTable, workdir string) string {
	if table != nil && strings.HasPrefix(workdir, "/") {
		if translated, ok := table.TranslatePOSIX(workdir); ok {
			return translated
		}
	}
	if oci.IsPlaceholderPath(workdir) {
		return p.Expand(workdir)
	}
	return filepath.Join(p.App, filepath.FromSlash(workdir))
}

func expandAll(p oci.Placeholders, templates []string) []string {
	out := make([]string, len(templates))
	for i, t := range templates {
		out[i] = p.Expand(t)
	}
	return out
}

// MSYS2 also supports extensionless scripts with a shebang.
func commandExtensions(name string, posix bool) []string {
	if filepath.Ext(name) != "" {
		return []string{""}
	}
	if posix {
		return []string{".exe", ".com", ".cmd", ".bat", ""}
	}
	return []string{".exe", ".com", ".cmd", ".bat"}
}

func findCommand(deployDir, name string, appPath []string, systemRoot string, posix bool) (string, bool) {
	if filepath.IsAbs(name) {
		if _, err := os.Stat(name); err == nil {
			return name, true
		}
		return "", false
	}
	if strings.ContainsAny(name, `/\`) {
		p := filepath.Join(deployDir, name)
		if _, err := os.Stat(p); err == nil {
			return p, true
		}
		return "", false
	}
	dirs := []string{deployDir}
	dirs = append(dirs, appPath...)
	dirs = append(dirs, filepath.Join(systemRoot, "System32"))
	exts := commandExtensions(name, posix)
	for _, dir := range dirs {
		for _, ext := range exts {
			p := filepath.Join(dir, name+ext)
			if stat, err := os.Stat(p); err == nil && !stat.IsDir() {
				return p, true
			}
		}
	}
	return "", false
}
