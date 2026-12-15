package dockerapi

import (
	stdcontext "context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/store"
)

func TestValidateHealthcheck(t *testing.T) {
	for _, tc := range []struct {
		name  string
		probe store.HealthConfig
		valid bool
	}{
		{"disable", store.HealthConfig{Test: []string{"NONE"}}, true},
		{"exec", store.HealthConfig{Test: []string{"CMD", "app.exe", "probe"}}, true},
		{"shell", store.HealthConfig{Test: []string{"CMD-SHELL", "echo ok"}}, true},
		{"missing command", store.HealthConfig{Test: []string{"CMD"}}, false},
		{"unknown instruction", store.HealthConfig{Test: []string{"SHELL", "echo ok"}}, false},
		{"negative timeout", store.HealthConfig{Timeout: -time.Second}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateHealthcheck(&tc.probe); (err == nil) != tc.valid {
				t.Fatalf("validateHealthcheck returned %v, valid = %t", err, tc.valid)
			}
		})
	}
}

func TestHealthFailuresAndRecovery(t *testing.T) {
	deadline := time.Unix(10, 0)
	health := healthStatus{Status: "starting"}
	health.record(healthResult{Start: deadline.Add(-time.Second), ExitCode: 1}, deadline, 2)
	if health.FailingStreak != 0 || health.Status != "starting" {
		t.Fatalf("failure in start period changed health: %+v", health)
	}
	for range 8 {
		health.record(healthResult{Start: deadline, ExitCode: 1}, deadline, 2)
	}
	if health.FailingStreak != 8 || health.Status != "unhealthy" || len(health.Log) != 5 {
		t.Fatalf("failed probes produced incorrect state: %+v", health)
	}
	health.record(healthResult{Start: deadline}, deadline, 2)
	if health.FailingStreak != 0 || health.Status != "healthy" {
		t.Fatalf("successful probe did not restore health: %+v", health)
	}
}

func TestEventMatchesHealthStatusFilter(t *testing.T) {
	ev := store.Event{
		Type:     "container",
		Action:   "health_status: healthy",
		TimeNano: 10,
	}
	if !eventMatchesFilters(ev, nil, nil, map[string][]string{"event": {"health_status"}}) {
		t.Fatal("expected event=health_status filter to match health_status: healthy")
	}
	if !eventMatchesFilters(ev, nil, nil, map[string][]string{"event": {"health_status: healthy"}}) {
		t.Fatal("expected exact event=health_status: healthy filter to match")
	}
	if eventMatchesFilters(ev, nil, nil, map[string][]string{"event": {"health_status: unhealthy"}}) {
		t.Fatal("unexpected match for health_status: unhealthy")
	}
}

func TestMonitorHealthTransitionEvents(t *testing.T) {
	st, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := st.CreateContainer("hc-test", store.ContainerRecord{
		Config: store.ContainerConfig{
			Healthcheck: &store.HealthConfig{
				Test:     []string{"CMD", "probe"},
				Interval: 5 * time.Millisecond,
				Timeout:  time.Second,
				Retries:  1,
			},
		},
		State: store.ContainerState{
			Status:    "running",
			Running:   true,
			Launched:  true,
			RunID:     "run-hc",
			StartedAt: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	runLock, err := store.OpenLock(st.ContainerRunLockPath(rec.ID), true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer runLock.Release()
	snap0, err := st.ReadEventSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.New()
	ctx.Store = st
	var step atomic.Int32
	probeDone := make(chan struct{})
	srv := NewServer(ctx, nil)
	defer func() { _ = srv.Close() }()
	srv.healthProbeFn = func(_ stdcontext.Context, _ string, _ []string, _ time.Duration) healthResult {
		n := step.Add(1)
		code := 0
		if n == 3 {
			code = 1 // transition healthy -> unhealthy
		}
		if n >= 4 {
			select {
			case <-probeDone:
			default:
				close(probeDone)
			}
		}
		return healthResult{Start: time.Now().UTC(), End: time.Now().UTC(), ExitCode: code}
	}

	srv.containerHealth(rec)
	select {
	case <-probeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for health probes")
	}
	srv.cancelHealth(rec.ID, rec.State.RunID)

	// Wait briefly for any in-flight transition record after step 4 completes.
	deadline := time.Now().Add(2 * time.Second)
	for {
		snap, err := st.ReadEventSnapshot(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var actions []string
		for _, entry := range snap.Events {
			if entry.Sequence > snap0.LastSequence {
				actions = append(actions, entry.Event.Action)
			}
		}
		if len(actions) >= 3 {
			if actions[0] != "health_status: healthy" || actions[1] != "health_status: unhealthy" || actions[2] != "health_status: healthy" {
				t.Fatalf("unexpected health transition events: %v", actions)
			}
			for _, a := range actions {
				if a == "exec_create" || a == "exec_start" || a == "exec_die" {
					t.Fatalf("unexpected exec event in health monitor: %v", actions)
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected 3 transition events, got %v", actions)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
