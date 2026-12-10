package dockerapi

import (
	"testing"
	"time"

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
