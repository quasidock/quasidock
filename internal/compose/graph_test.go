package compose

import (
	"slices"
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
)

func TestStartupAndShutdownOrder(t *testing.T) {
	proj := &types.Project{
		Services: types.Services{
			"web": {
				Name: "web",
				WorkloadSpec: types.WorkloadSpec{
					DependsOn: types.DependsOnConfig{
						"api": {Condition: types.ServiceConditionStarted, Required: true},
					},
				},
			},
			"api": {
				Name:  "api",
				Links: []string{"cache"},
				WorkloadSpec: types.WorkloadSpec{
					DependsOn: types.DependsOnConfig{
						"db": {Condition: types.ServiceConditionHealthy, Required: true},
					},
				},
			},
			"db": {
				Name: "db",
				WorkloadSpec: types.WorkloadSpec{
					HealthCheck: &types.HealthCheckConfig{
						Test: types.HealthCheckTest{"CMD", "true"},
					},
				},
			},
			"cache": {Name: "cache"},
		},
	}

	order, err := StartupOrder(proj, []string{"api"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(order, []string{"cache", "db", "api"}) {
		t.Fatalf("StartupOrder([api], true) = %v, want [cache db api]", order)
	}

	noDeps, err := StartupOrder(proj, []string{"api"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(noDeps, []string{"api"}) {
		t.Fatalf("StartupOrder([api], false) = %v, want [api]", noDeps)
	}

	down, err := ShutdownOrder(proj, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Dependents (web, api) must appear before dependencies (db, cache).
	idx := func(name string) int { return slices.Index(down, name) }
	if !(idx("web") < idx("api") && idx("api") < idx("db") && idx("api") < idx("cache")) {
		t.Fatalf("invalid ShutdownOrder: %v", down)
	}
}

func TestDependencyGraphErrors(t *testing.T) {
	t.Run("cycle", func(t *testing.T) {
		proj := &types.Project{
			Services: types.Services{
				"a": {Name: "a", WorkloadSpec: types.WorkloadSpec{DependsOn: types.DependsOnConfig{"b": {Required: true}}}},
				"b": {Name: "b", WorkloadSpec: types.WorkloadSpec{DependsOn: types.DependsOnConfig{"a": {Required: true}}}},
			},
		}
		_, err := StartupOrder(proj, nil, true)
		if err == nil || !strings.Contains(err.Error(), "cycle") {
			t.Fatalf("expected cycle error, got %v", err)
		}
	})

	t.Run("service_healthy without healthcheck", func(t *testing.T) {
		proj := &types.Project{
			Services: types.Services{
				"api": {
					Name: "api",
					WorkloadSpec: types.WorkloadSpec{
						DependsOn: types.DependsOnConfig{
							"db": {Condition: types.ServiceConditionHealthy, Required: true},
						},
					},
				},
				"db": {Name: "db"},
			},
		}
		_, err := StartupOrder(proj, nil, true)
		if err == nil || !strings.Contains(err.Error(), "no enabled healthcheck") {
			t.Fatalf("expected healthcheck error, got %v", err)
		}
	})

	t.Run("disabled profile dependency", func(t *testing.T) {
		proj := &types.Project{
			Services: types.Services{
				"api": {
					Name: "api",
					WorkloadSpec: types.WorkloadSpec{
						DependsOn: types.DependsOnConfig{
							"db": {Condition: types.ServiceConditionStarted, Required: true},
						},
					},
				},
			},
			DisabledServices: types.Services{
				"db": {Name: "db", Profiles: []string{"full"}},
			},
		}
		_, err := StartupOrder(proj, nil, true)
		if err == nil || !strings.Contains(err.Error(), "disabled by profiles") {
			t.Fatalf("expected disabled profile error, got %v", err)
		}
	})
}
