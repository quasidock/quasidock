package main

import (
	"bytes"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"
)

func TestGeneratedConfigTranslation(t *testing.T) {
	const input = `
http:
  routers:
    first: {service: first, rule: 'Host(` + "`first.ddev.site`" + `)'}
    stopped: {service: stopped}
  services:
    first:
      loadbalancer:
        servers: [{url: 'http://ddev-first-web:80/'}]
    stopped:
      loadbalancer:
        servers: [{url: 'http://ddev-stopped-web:80'}]
tls:
  certificates:
    - certFile: /mnt/ddev-global-cache/traefik/certs/first.crt
      keyFile: /mnt/ddev-global-cache/traefik/certs/first.key
`
	var config map[string]any
	if err := yaml.Unmarshal([]byte(input), &config); err != nil {
		t.Fatal(err)
	}
	cache := t.TempDir()
	translateRoutes(config, map[string]string{"ddev-first-web:80": "127.0.0.1:45000"}, "127.0.0.1:45001")
	translateCertPaths(config, cache)
	http := object(config["http"])
	if object(http["routers"])["stopped"] != nil || object(http["services"])["stopped"] != nil {
		t.Fatal("active configuration contains a stopped backend")
	}
	servers := object(object(object(http["services"])["first"])["loadbalancer"])["servers"].([]any)
	if got := object(servers[0])["url"]; got != "http://127.0.0.1:45000/" {
		t.Fatalf("unexpected backend: %v", got)
	}
	cert := object(object(config["tls"])["certificates"].([]any)[0])
	if got := cert["certFile"]; got != filepath.ToSlash(filepath.Join(cache, "certs", "first.crt")) {
		t.Fatalf("unexpected certificate path: %v", got)
	}
}

func TestEngineFailureKeepsBackends(t *testing.T) {
	running := map[string]string{"ddev-first-web:80": "127.0.0.1:45000"}
	var discovered map[string]string
	var discoverErr error
	var applied map[string]string
	refresh := retainBackends(func() (map[string]string, error) { return discovered, discoverErr }, func(backends map[string]string) error {
		applied = backends
		return nil
	})
	discovered = running
	if err := refresh(); err != nil || applied["ddev-first-web:80"] == "" {
		t.Fatalf("initial refresh = %v, %v", err, applied)
	}
	discovered, discoverErr = nil, errors.New("engine timeout")
	if err := refresh(); err == nil || applied["ddev-first-web:80"] != "127.0.0.1:45000" {
		t.Fatalf("refresh during engine failure = %v, %v", err, applied)
	}
	discovered, discoverErr = map[string]string{}, nil
	if err := refresh(); err != nil || len(applied) != 0 {
		t.Fatalf("refresh after project stop = %v, %v", err, applied)
	}
}

func TestConfigureListeners(t *testing.T) {
	const input = "entryPoints: {traefik: {address: ':10999'}, http-80: {address: ':80'}}\nproviders: {file: {directory: /ignored}}"
	var config map[string]any
	if err := yaml.Unmarshal([]byte(input), &config); err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	if err := configureListeners(config, directory, "10999=40123,80=40234"); err != nil {
		t.Fatal(err)
	}
	if got := object(object(config["entryPoints"])["http-80"])["address"]; got != "127.0.0.1:40234" {
		t.Fatalf("unexpected HTTP address: %v", got)
	}
}

func TestIsRouteEvent(t *testing.T) {
	for _, action := range []string{"start", "die", "stop", "kill", "destroy", "rename", "restart", "connect", "disconnect"} {
		if !isRouteEvent(action) {
			t.Fatalf("expected isRouteEvent(%q) = true", action)
		}
	}
	for _, action := range []string{"exec_create", "exec_start", "exec_die", "health_status: healthy", "health_status: unhealthy", "create"} {
		if isRouteEvent(action) {
			t.Fatalf("expected isRouteEvent(%q) = false", action)
		}
	}
}

func TestWatchLoopDebounceFallbackAndErrorDedup(t *testing.T) {
	stop := make(chan struct{})
	triggers := make(chan struct{}, 1)
	var calls atomic.Int32
	var fail atomic.Bool
	refreshed := make(chan struct{}, 10)

	var logs bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(origOut)

	done := make(chan struct{})
	go func() {
		defer close(done)
		watchLoop(stop, triggers, 80*time.Millisecond, 30*time.Millisecond, func() error {
			calls.Add(1)
			select {
			case refreshed <- struct{}{}:
			default:
			}
			if fail.Load() {
				return errors.New("engine busy")
			}
			return nil
		})
	}()

	// Coalesce rapid triggers into one refresh.
	fail.Store(true)
	for range 5 {
		select {
		case triggers <- struct{}{}:
		default:
		}
		time.Sleep(2 * time.Millisecond)
	}
	select {
	case <-refreshed:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for debounced refresh")
	}
	// Wait for at least one fallback tick while still failing to check error deduplication.
	select {
	case <-refreshed:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for fallback refresh")
	}
	if got := bytes.Count(logs.Bytes(), []byte("engine busy")); got != 1 {
		t.Fatalf("expected duplicate error logged once, got %d (%q)", got, logs.String())
	}

	// Recovery clears last error so a later failure logs again.
	fail.Store(false)
	select {
	case triggers <- struct{}{}:
	default:
	}
	select {
	case <-refreshed:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for recovery refresh")
	}

	close(stop)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("watchLoop did not exit on stop")
	}
	if calls.Load() < 3 {
		t.Fatalf("expected >= 3 refreshes, got %d", calls.Load())
	}
}

func TestWatchConfigDirDetectsYAMLChanges(t *testing.T) {
	dir := t.TempDir()
	w, err := newDirWatcher(dir)
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	triggered := make(chan struct{}, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runDirWatcher(stop, w, func() {
			select {
			case triggered <- struct{}{}:
			default:
			}
		})
	}()

	drain := func() {
		for {
			select {
			case <-triggered:
			default:
				return
			}
		}
	}
	await := func(stage string) {
		t.Helper()
		select {
		case <-triggered:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for config watcher on %s", stage)
		}
		drain()
	}

	cfg := filepath.Join(dir, "drupal.yaml")
	if err := os.WriteFile(cfg, []byte("http: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	await("create")

	if err := os.WriteFile(cfg, []byte("http: {routers: {}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	await("modify")

	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	await("remove")

	close(stop)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("watchConfigDir did not exit on stop")
	}
}
