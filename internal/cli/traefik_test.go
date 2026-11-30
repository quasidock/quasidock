package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/quasidock/quasidock/internal/store"
)

func traefikTestContainer(id string, labels map[string]string) store.ContainerRecord {
	return store.ContainerRecord{
		ID:     id,
		Name:   "/" + id,
		State:  store.ContainerState{Running: true},
		Config: store.ContainerConfig{Labels: labels},
		NetworkSettings: &store.ContainerNetworkSettings{Ports: map[string][]store.PortBinding{
			"80/tcp": {{HostIP: "0.0.0.0", HostPort: "9000"}, {HostIP: "127.0.0.1", HostPort: "9002"}, {HostIP: "127.0.0.1", HostPort: "9001"}},
			"81/tcp": {{HostIP: "0.0.0.0", HostPort: "9100"}},
			"82/tcp": {{HostIP: "::1", HostPort: "9200"}, {HostIP: "192.0.2.10", HostPort: "9200"}},
			"83/tcp": {{HostIP: "127.0.0.1", HostPort: "0"}},
			"84/udp": {{HostIP: "127.0.0.1", HostPort: "9400"}},
		}},
	}
}

func TestTraefikRoutes(t *testing.T) {
	container := traefikTestContainer("first", map[string]string{
		"traefik.enable":                                   "true",
		traefikRouterPrefix + "web.rule":                   "Host(`first.test`)",
		traefikRouterPrefix + "tls.rule":                   "Host(`first.test`)",
		traefikRouterPrefix + "tls.tls":                    "true",
		traefikRouterPrefix + "tls.service":                "other",
		traefikServicePrefix + "web" + traefikPortSuffix:   "80",
		traefikServicePrefix + "other" + traefikPortSuffix: "81",
	})
	config := traefikRoutes([]store.ContainerRecord{container}, t.Errorf)
	if config.HTTP == nil || len(config.HTTP.Routers) != 2 || len(config.HTTP.Services) != 2 {
		t.Fatalf("routes = %+v", config.HTTP)
	}
	for _, test := range []struct {
		name, entryPoint, url string
		tls                   bool
	}{
		{"web", "web", "http://127.0.0.1:9001", false},
		{"tls", "websecure", "http://127.0.0.1:9100", true},
	} {
		id := "qd-first-" + test.name
		router := config.HTTP.Routers[id]
		if router.Rule != "Host(`first.test`)" || router.Service != id || len(router.EntryPoints) != 1 || router.EntryPoints[0] != test.entryPoint || (router.TLS != nil) != test.tls {
			t.Errorf("%s router = %+v", id, router)
		}
		servers := config.HTTP.Services[id].LoadBalancer.Servers
		if len(servers) != 1 || servers[0].URL != test.url {
			t.Errorf("%s servers = %+v, want %s", id, servers, test.url)
		}
	}
}

func TestTraefikRouteSelection(t *testing.T) {
	for _, test := range []struct {
		name     string
		labels   map[string]string
		mutate   func(*store.ContainerRecord)
		wantURL  string
		wantNote string
	}{
		{name: "opt-in", labels: map[string]string{"traefik.enable": "false"}},
		{name: "paused", mutate: func(c *store.ContainerRecord) { c.State.Paused = true }},
		{name: "stopped", mutate: func(c *store.ContainerRecord) { c.State.Running = false }},
		{name: "restarting", mutate: func(c *store.ContainerRecord) { c.State.Restarting = true }},
		{name: "ambiguous", wantNote: "ambiguous target port"},
		{name: "sole service", labels: map[string]string{traefikServicePrefix + "app" + traefikPortSuffix: "81"}, wantURL: "http://127.0.0.1:9100"},
		{name: "sole binding", mutate: func(c *store.ContainerRecord) { delete(c.NetworkSettings.Ports, "81/tcp") }, wantURL: "http://127.0.0.1:9001"},
		{name: "invalid port", labels: map[string]string{traefikServicePrefix + "app" + traefikPortSuffix: "65536"}, wantNote: "invalid target port"},
		{name: "IPv6 or LAN only", labels: map[string]string{traefikServicePrefix + "app" + traefikPortSuffix: "82"}, wantNote: "no eligible host binding"},
		{name: "missing service", labels: map[string]string{traefikRouterPrefix + "demo.service": "unknown"}, wantNote: "needs a loadbalancer.server.port label"},
		{name: "missing rule", labels: map[string]string{traefikRouterPrefix + "demo.rule": " "}, wantNote: "missing rule"},
		{name: "invalid TLS", labels: map[string]string{traefikRouterPrefix + "demo.tls": "maybe"}, wantNote: "tls must be true or false"},
		{name: "missing live metadata", mutate: func(c *store.ContainerRecord) { c.NetworkSettings = nil }, wantNote: "no eligible published port"},
	} {
		t.Run(test.name, func(t *testing.T) {
			labels := map[string]string{"traefik.enable": "true", traefikRouterPrefix + "demo.rule": "Host(`demo.test`)"}
			for key, value := range test.labels {
				labels[key] = value
			}
			container := traefikTestContainer("first", labels)
			if test.mutate != nil {
				test.mutate(&container)
			}
			var notes strings.Builder
			config := traefikRoutes([]store.ContainerRecord{container}, func(format string, args ...any) { fmt.Fprintf(&notes, format, args...) })
			if test.wantURL != "" {
				if config.HTTP == nil {
					t.Fatalf("no routes, want %s", test.wantURL)
				}
				servers := config.HTTP.Services["qd-first-demo"].LoadBalancer.Servers
				if len(config.HTTP.Routers) != 1 || len(servers) != 1 || servers[0].URL != test.wantURL {
					t.Fatalf("routes = %+v, want %s", config.HTTP, test.wantURL)
				}
			} else if config.HTTP != nil {
				t.Fatalf("expected no routes, got %+v", config.HTTP)
			}
			if (test.wantNote == "" && notes.Len() != 0) || !strings.Contains(notes.String(), test.wantNote) {
				t.Fatalf("diagnostics = %q, want %q", notes.String(), test.wantNote)
			}
		})
	}
}

func TestTraefikDuplicateRule(t *testing.T) {
	labels := map[string]string{
		"traefik.enable": "true", traefikRouterPrefix + "demo.rule": "Host(`demo.test`)",
		traefikServicePrefix + "demo" + traefikPortSuffix: "80",
	}
	containers := []store.ContainerRecord{traefikTestContainer("first", labels), traefikTestContainer("second", labels), traefikTestContainer("third", labels)}
	var notes []string
	config := traefikRoutes(containers, func(format string, args ...any) { notes = append(notes, fmt.Sprintf(format, args...)) })
	if config.HTTP != nil || len(notes) != 2 || !strings.Contains(notes[0], "duplicate rule") {
		t.Fatalf("routes = %+v, diagnostics = %v", config.HTTP, notes)
	}
}

func TestTraefikHandlerSnapshots(t *testing.T) {
	container := traefikTestContainer("first", map[string]string{
		"traefik.enable": "true", traefikRouterPrefix + "demo.rule": "Host(`demo.test`)",
		traefikServicePrefix + "demo" + traefikPortSuffix: "80",
	})
	var listErr error
	handler := traefikHandler(func() ([]store.ContainerRecord, error) { return []store.ContainerRecord{container}, listErr }, func(string, ...any) {})
	request := func(method, path string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(method, path, nil))
		return response
	}
	for _, hostPort := range []string{"54000", "55000"} {
		container.NetworkSettings.Ports["80/tcp"] = []store.PortBinding{{HostIP: "127.0.0.1", HostPort: hostPort}}
		response := request(http.MethodGet, "/dynamic")
		var config traefikConfiguration
		if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/json" || json.Unmarshal(response.Body.Bytes(), &config) != nil || config.HTTP == nil {
			t.Fatalf("unexpected response: %d %s", response.Code, response.Body)
		}
		servers := config.HTTP.Services["qd-first-demo"].LoadBalancer.Servers
		if len(servers) != 1 || servers[0].URL != "http://127.0.0.1:"+hostPort {
			t.Fatalf("servers = %+v", servers)
		}
	}
	container.State.Running = false
	if response := request(http.MethodGet, "/dynamic"); response.Body.String() != "{}\n" {
		t.Fatalf("expected an empty snapshot, got %s", response.Body)
	}
	listErr = errors.New("store unavailable")
	if response := request(http.MethodGet, "/dynamic"); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", response.Code)
	}
	if response := request(http.MethodPost, "/dynamic"); response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", response.Code)
	}
	if response := request(http.MethodGet, "/containers"); response.Code != http.StatusNotFound {
		t.Fatalf("status = %d", response.Code)
	}
}
