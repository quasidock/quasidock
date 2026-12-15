package compose

import (
	stdcontext "context"
	"fmt"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/run"
	"github.com/quasidock/quasidock/internal/store"
)

const (
	defaultHealthInterval      = 30 * time.Second
	defaultHealthTimeout       = 30 * time.Second
	defaultHealthStartInterval = 5 * time.Second
	defaultHealthRetries       = 3
)

// HealthSpec describes a Compose-level exec healthcheck schedule.
type HealthSpec struct {
	Enabled       bool
	Args          []string
	Interval      time.Duration
	Timeout       time.Duration
	StartPeriod   time.Duration
	StartInterval time.Duration
	Retries       int
}

// ResolveHealthSpec converts Compose healthcheck configuration into concrete
// exec arguments and timing parameters appropriate for imgCfg's rootfs mode.
func ResolveHealthSpec(svc types.ServiceConfig, imgCfg oci.AppConfig) (HealthSpec, error) {
	hc := svc.HealthCheck
	if hc == nil || hc.Disable || len(hc.Test) == 0 {
		return HealthSpec{}, nil
	}

	var args []string
	switch strings.ToUpper(hc.Test[0]) {
	case "NONE":
		return HealthSpec{}, nil
	case "CMD":
		if len(hc.Test) < 2 {
			return HealthSpec{}, fmt.Errorf("service %s healthcheck CMD requires at least one argument", svc.Name)
		}
		args = append([]string(nil), hc.Test[1:]...)
	case "CMD-SHELL":
		cmdStr := strings.TrimSpace(strings.Join(hc.Test[1:], " "))
		if cmdStr == "" {
			return HealthSpec{}, fmt.Errorf("service %s healthcheck CMD-SHELL requires a command", svc.Name)
		}
		args = shellHealthArgs(imgCfg, cmdStr)
	default:
		cmdStr := strings.TrimSpace(strings.Join(hc.Test, " "))
		if cmdStr == "" {
			return HealthSpec{}, nil
		}
		args = shellHealthArgs(imgCfg, cmdStr)
	}

	spec := HealthSpec{
		Enabled:       true,
		Args:          args,
		Interval:      defaultHealthInterval,
		Timeout:       defaultHealthTimeout,
		StartPeriod:   0,
		StartInterval: defaultHealthStartInterval,
		Retries:       defaultHealthRetries,
	}
	if hc.Interval != nil {
		spec.Interval = time.Duration(*hc.Interval)
	}
	if hc.Timeout != nil {
		spec.Timeout = time.Duration(*hc.Timeout)
	}
	if hc.StartPeriod != nil {
		spec.StartPeriod = time.Duration(*hc.StartPeriod)
	}
	if hc.StartInterval != nil {
		spec.StartInterval = time.Duration(*hc.StartInterval)
	}
	if hc.Retries != nil {
		spec.Retries = int(*hc.Retries)
	}

	if spec.Interval <= 0 {
		return HealthSpec{}, fmt.Errorf("service %s healthcheck interval must be positive", svc.Name)
	}
	if spec.Timeout <= 0 {
		return HealthSpec{}, fmt.Errorf("service %s healthcheck timeout must be positive", svc.Name)
	}
	if spec.StartInterval <= 0 {
		return HealthSpec{}, fmt.Errorf("service %s healthcheck start_interval must be positive", svc.Name)
	}
	if spec.Retries < 1 {
		spec.Retries = 1
	}
	return spec, nil
}

func shellHealthArgs(imgCfg oci.AppConfig, cmdStr string) []string {
	if imgCfg.Rootfs == oci.RootfsMSYS2 {
		return []string{"/usr/bin/sh", "-c", cmdStr}
	}
	return []string{"cmd.exe", "/C", cmdStr}
}

// WaitHealthy polls the container's healthcheck command via run.StartExecStreamContext
// until one check passes (exit 0), consecutive failures reach retries, the
// container exits, or ctx is cancelled.
func WaitHealthy(ctx stdcontext.Context, qdCtx *context.Context, rec store.ContainerRecord, svc types.ServiceConfig, imgCfg oci.AppConfig) error {
	spec, err := ResolveHealthSpec(svc, imgCfg)
	if err != nil {
		return err
	}
	if !spec.Enabled {
		return nil
	}
	if ctx == nil {
		ctx = stdcontext.Background()
	}

	startedAt := time.Now()
	consecutiveFailures := 0
	var lastDetail string

	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("waiting for service %s (%s) to become healthy: %w", svc.Name, rec.BareName(), err)
		}

		current, readErr := qdCtx.Store.ReadContainerContext(ctx, rec.ID)
		if readErr != nil {
			return fmt.Errorf("reading state of service %s (%s): %w", svc.Name, rec.BareName(), readErr)
		}
		if !current.State.Running && !current.State.Restarting && current.State.Status == "exited" {
			return fmt.Errorf("service %s (%s) exited with code %d before becoming healthy", svc.Name, rec.BareName(), current.State.ExitCode)
		}

		if qdCtx.Store.IsContainerRunning(rec.ID) {
			passed, detail := runHealthProbe(ctx, qdCtx, rec.ID, spec)
			if passed {
				return nil
			}
			lastDetail = detail
		} else {
			lastDetail = "container is not yet running"
		}

		inStartPeriod := spec.StartPeriod > 0 && time.Since(startedAt) < spec.StartPeriod
		waitDur := spec.Interval
		if inStartPeriod {
			waitDur = spec.StartInterval
		} else {
			consecutiveFailures++
			if consecutiveFailures >= spec.Retries {
				return fmt.Errorf("service %s (%s) is unhealthy after %d failed checks (%s)", svc.Name, rec.BareName(), consecutiveFailures, lastDetail)
			}
		}

		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("waiting for service %s (%s) to become healthy: %w", svc.Name, rec.BareName(), ctx.Err())
		case <-timer.C:
		}
	}
}

func runHealthProbe(parent stdcontext.Context, qdCtx *context.Context, containerID string, spec HealthSpec) (bool, string) {
	probeCtx, cancel := stdcontext.WithTimeout(parent, spec.Timeout)
	defer cancel()

	stream, err := run.StartExecStreamContext(probeCtx, qdCtx, run.ExecStreamOptions{
		Container: containerID,
		Args:      spec.Args,
		NoEvents:  true,
	})
	if err != nil {
		return false, err.Error()
	}
	defer func() { _ = stream.Close() }()

	code, pumpErr := stream.Pump(probeCtx, nil, nil, nil)
	if pumpErr != nil {
		return false, pumpErr.Error()
	}
	if code != 0 {
		return false, fmt.Sprintf("exit code %d", code)
	}
	return true, ""
}
