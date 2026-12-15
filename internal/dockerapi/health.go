package dockerapi

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/run"
	"github.com/quasidock/quasidock/internal/store"
)

type healthResult struct {
	Start    time.Time
	End      time.Time
	ExitCode int
	Output   string
}

type healthStatus struct {
	Status        string
	FailingStreak int
	Log           []healthResult
}

func (s *healthStatus) record(result healthResult, startDeadline time.Time, retries int) {
	if len(s.Log) == 5 {
		s.Log = s.Log[1:]
	}
	s.Log = append(s.Log, result)
	if result.ExitCode == 0 {
		s.Status = "healthy"
		s.FailingStreak = 0
	} else if s.Status != "starting" || !result.Start.Before(startDeadline) {
		s.FailingStreak++
		if s.FailingStreak >= retries {
			s.Status = "unhealthy"
		}
	}
}

type healthMonitor struct {
	runID  string
	cancel context.CancelFunc
	state  healthStatus
}

func validateHealthcheck(hc *store.HealthConfig) error {
	if hc == nil {
		return nil
	}
	if hc.Interval < 0 || hc.Timeout < 0 || hc.StartPeriod < 0 || hc.StartInterval < 0 || hc.Retries < 0 {
		return fmt.Errorf("healthcheck timings and retries cannot be negative")
	}
	if len(hc.Test) == 0 || (len(hc.Test) == 1 && hc.Test[0] == "NONE") {
		return nil
	}
	if len(hc.Test) < 2 || (hc.Test[0] != "CMD" && hc.Test[0] != "CMD-SHELL") ||
		strings.TrimSpace(hc.Test[1]) == "" || (hc.Test[0] == "CMD-SHELL" && len(hc.Test) != 2) {
		return fmt.Errorf("healthcheck test must be NONE, CMD followed by arguments, or CMD-SHELL followed by a command")
	}
	return nil
}

func (s *Server) containerHealth(rec *store.ContainerRecord) *healthStatus {
	if rec == nil || !rec.State.Running || rec.Config.Healthcheck == nil {
		return nil
	}
	hc := *rec.Config.Healthcheck
	if len(hc.Test) < 2 {
		return nil
	}
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	monitor := s.health[rec.ID]
	if monitor == nil || monitor.runID != rec.State.RunID {
		if monitor != nil {
			monitor.cancel()
		}
		ctx, cancel := context.WithCancel(s.healthContext)
		monitor = &healthMonitor{runID: rec.State.RunID, cancel: cancel, state: healthStatus{
			Status: "starting", Log: []healthResult{},
		}}
		s.health[rec.ID] = monitor
		go s.monitorHealth(ctx, *rec, monitor, hc)
	}
	state := monitor.state
	state.Log = append([]healthResult{}, state.Log...)
	return &state
}

func (s *Server) cancelHealth(id string, runID string) {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	if monitor := s.health[id]; monitor != nil && monitor.runID == runID {
		delete(s.health, id)
		monitor.cancel()
	}
}

func (s *Server) monitorHealth(ctx context.Context, rec store.ContainerRecord, monitor *healthMonitor, hc store.HealthConfig) {
	defer func() {
		monitor.cancel()
		s.healthMu.Lock()
		defer s.healthMu.Unlock()
		if s.health[rec.ID] == monitor {
			delete(s.health, rec.ID)
		}
	}()
	if hc.Interval == 0 {
		hc.Interval = 30 * time.Second
	}
	if hc.Timeout == 0 {
		hc.Timeout = 30 * time.Second
	}
	if hc.StartInterval == 0 {
		hc.StartInterval = 5 * time.Second
	}
	if hc.Retries == 0 {
		hc.Retries = 3
	}
	args := hc.Test[1:]
	qdCtx := s.requestContext()
	if hc.Test[0] == "CMD-SHELL" {
		image, err := qdCtx.Store.ReadImage(rec.AppID, rec.Image)
		if err != nil {
			return
		}
		if image.Config.Rootfs == oci.RootfsMSYS2 {
			args = []string{"/usr/bin/sh", "-c", args[0]}
		} else {
			args = []string{"cmd.exe", "/S", "/C", args[0]}
		}
	}
	started, err := parseTS(rec.State.StartedAt)
	if err != nil {
		started = time.Now()
	}
	startDeadline := started.Add(hc.StartPeriod)
	starting := true
	for ctx.Err() == nil {
		interval := hc.Interval
		if starting && time.Now().Before(startDeadline) {
			interval = hc.StartInterval
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		current, err := qdCtx.Store.ReadContainerContext(ctx, rec.ID)
		if err != nil || !current.State.Running || current.State.RunID != monitor.runID {
			return
		}
		if current.State.Paused {
			continue
		}
		probeFn := s.healthProbeFn
		if probeFn == nil {
			probeFn = s.healthProbe
		}
		result := probeFn(ctx, rec.ID, args, hc.Timeout)
		if ctx.Err() != nil {
			return
		}

		s.healthMu.Lock()
		prevStatus := monitor.state.Status
		monitor.state.record(result, startDeadline, hc.Retries)
		newStatus := monitor.state.Status
		starting = newStatus == "starting"
		s.healthMu.Unlock()
		if newStatus != prevStatus && (newStatus == "healthy" || newStatus == "unhealthy") {
			qdCtx.Store.RecordLiveContainerEvent(current, "health_status: "+newStatus, map[string]string{"health_status": newStatus})
		}
	}
}

func (s *Server) healthProbe(parent context.Context, id string, args []string, timeout time.Duration) (result healthResult) {
	result.Start = time.Now().UTC()
	defer func() { result.End = time.Now().UTC() }()
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	stream, err := run.StartExecStreamContext(ctx, s.requestContext(), run.ExecStreamOptions{Container: id, Args: args, NoEvents: true})
	if err != nil {
		result.ExitCode, result.Output = -1, err.Error()
		return result
	}
	defer func() { _ = stream.Close() }()
	var output strings.Builder
	appendOutput := func(chunk []byte) error {
		const limit = 4096
		remaining := limit - output.Len()
		_, _ = output.Write(chunk[:min(remaining, len(chunk))])
		return nil
	}
	code, err := stream.Pump(ctx, nil, appendOutput, appendOutput)
	result.ExitCode, result.Output = int(code), output.String()
	if err != nil {
		_ = appendOutput([]byte(err.Error()))
		result.ExitCode, result.Output = -1, output.String()
	}
	return result
}
