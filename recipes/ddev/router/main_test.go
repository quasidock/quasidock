package main

import (
	"errors"
	"path/filepath"
	"testing"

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
