package mirrors

import (
	"os"
	"strings"
	"testing"
)

func TestParseInput(t *testing.T) {
	dig := "sha256:" + strings.Repeat("a", 64)
	cases := []struct {
		name      string
		reg       string
		in        string
		wantRef   string
		wantBare  string
		wantHub   bool
		wantError bool
	}{
		{"bare app", "", "node", "ghcr.io/quasidock/quasidock/node", "node", false, false},
		{"bare dotted app", "", "net.frippery.busybox:1", "ghcr.io/quasidock/quasidock/net.frippery.busybox:1", "net.frippery.busybox", false, false},
		{"bare with custom reg", "localhost:5000/custom/", "node:24", "localhost:5000/custom/node:24", "node", false, false},
		{"library short", "", "library/nginx:1.29", "docker.io/library/nginx:1.29", "", true, false},
		{"org repo", "", "ddev/ddev-webserver:v1.25.2", "docker.io/ddev/ddev-webserver:v1.25.2", "", true, false},
		{"docker.io short", "", "docker.io/nginx:1.29", "docker.io/library/nginx:1.29", "", true, false},
		{"docker.io library", "", "docker.io/library/nginx", "docker.io/library/nginx", "", true, false},
		{"index.docker.io", "", "index.docker.io/library/alpine:3.20", "docker.io/library/alpine:3.20", "", true, false},
		{"registry-1.docker.io", "", "registry-1.docker.io/myorg/app@" + dig, "docker.io/myorg/app@" + dig, "", true, false},
		{"ghcr.io explicit", "", "ghcr.io/owner/app:1", "ghcr.io/owner/app:1", "", false, false},
		{"localhost explicit", "", "localhost:5000/app:1", "localhost:5000/app:1", "", false, false},
		{"empty", "", "", "", "", false, true},
		{"bare digest", "", dig, "", "", false, true},
		{"bad ref", "", "invalid ref/app", "", "", false, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseInput(tc.reg, tc.in)
			if tc.wantError {
				if err == nil {
					t.Fatalf("expected error for %q, got %+v", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseInput(%q): %v", tc.in, err)
			}
			if got.Canonical.String() != tc.wantRef || got.BareAppID != tc.wantBare || got.DockerHub != tc.wantHub {
				t.Fatalf("got (%q, bare=%q, hub=%t), want (%q, bare=%q, hub=%t)",
					got.Canonical.String(), got.BareAppID, got.DockerHub, tc.wantRef, tc.wantBare, tc.wantHub)
			}
		})
	}
}

func TestStartsWithHost(t *testing.T) {
	trueCases := []string{
		"docker.io",
		"ghcr.io",
		"localhost",
		"localhost:5000",
		"127.0.0.1:5000",
		"[::1]:5000",
		"[::1]",
		"docker.io/nginx",
		"localhost:5000/app:1",
		"my.org/app",
	}
	for _, s := range trueCases {
		if !StartsWithHost(s) {
			t.Errorf("StartsWithHost(%q) = false, want true", s)
		}
	}
	falseCases := []string{
		"",
		"nginx",
		"nginx:alpine",
		"mariadb:10.11",
		"app:8080",
		"foo.bar:1.0",
		"library/nginx",
		"ddev/ddev-webserver:v1.25.2",
	}
	for _, s := range falseCases {
		if StartsWithHost(s) {
			t.Errorf("StartsWithHost(%q) = true, want false", s)
		}
	}
}

func TestNormalizeRule(t *testing.T) {
	cases := []struct {
		from, to   string
		wantFrom   string
		wantTo     string
		wantErr    bool
	}{
		{"docker.io", "ghcr.io/quasidock/quasidock", "docker.io", "ghcr.io/quasidock/quasidock", false},
		{"index.docker.io/*", "localhost:5000/mirror", "docker.io", "localhost:5000/mirror", false},
		{"ddev/*", "ghcr.io/myorg/ddev", "docker.io/ddev", "ghcr.io/myorg/ddev", false},
		{"docker.io/ddev", "ghcr.io/myorg/ddev", "docker.io/ddev", "ghcr.io/myorg/ddev", false},
		{"docker.io/nginx:alpine", "ghcr.io/myorg/nginx:1", "docker.io/library/nginx:alpine", "ghcr.io/myorg/nginx:1", false},
		{"axllent/mailpit", "mailpit", "docker.io/axllent/mailpit", "mailpit", false},
		{"mysql", "mariadb:10.11", "docker.io/library/mysql", "mariadb:10.11", false},
		{"nginx:1.29", "nginx:1", "docker.io/library/nginx:1.29", "nginx:1", false},
		{"localhost:5000", "ghcr.io/local", "localhost:5000", "ghcr.io/local", false},
		{"ddev/*", "mariadb:10.11", "", "", true},
		{"docker.io", "mariadb:10.11", "", "", true},
		{"ddev/*:v1", "ghcr.io/myorg", "", "", true},
		{"https://docker.io", "ghcr.io/a", "", "", true},
		{"docker.io/app@sha256:" + strings.Repeat("a", 64), "app", "", "", true},
		{"docker.io/app", "bad/target", "", "", true},
	}
	for _, tc := range cases {
		got, err := NormalizeRule(tc.from, tc.to)
		if tc.wantErr {
			if err == nil {
				t.Errorf("NormalizeRule(%q, %q) = %+v, want error", tc.from, tc.to, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("NormalizeRule(%q, %q): %v", tc.from, tc.to, err)
			continue
		}
		if got.From != tc.wantFrom || got.To != tc.wantTo {
			t.Errorf("NormalizeRule(%q, %q) = (%q -> %q), want (%q -> %q)", tc.from, tc.to, got.From, got.To, tc.wantFrom, tc.wantTo)
		}
	}
}

func TestConfigResolve(t *testing.T) {
	dig := "sha256:" + strings.Repeat("b", 64)
	storeRoot := t.TempDir()
	if _, _, err := AddRule(storeRoot, "axllent/mailpit", "mailpit"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AddRule(storeRoot, "ddev/*", "ghcr.io/myorg/ddev"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AddRule(storeRoot, "docker.io/myorg", "docker.io/myorg"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AddRule(storeRoot, "mysql", "mariadb:10.11"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AddRule(storeRoot, "nginx:alpine", "ghcr.io/custom/nginx:stable"); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		RegistryMirrorsVar: "ddev/ddev-dbserver=mariadb:10.11;ghcr.io/upstream/app=localhost:5000/mirror/app",
	}
	cfg, err := Load(storeRoot, env)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		reg        string
		input      string
		wantTarget string
		wantRedir  bool
		wantCustom bool
	}{
		{"bare app unaffected by hub redirect", "", "node:24", "ghcr.io/quasidock/quasidock/node:24", false, false},
		{"bare dotted app", "", "net.frippery.busybox", "ghcr.io/quasidock/quasidock/net.frippery.busybox", false, false},
		{"bare exact remap", "", "mysql", "ghcr.io/quasidock/quasidock/mariadb:10.11", true, true},
		{"bare exact tag remap", "", "nginx:alpine", "ghcr.io/custom/nginx:stable", true, true},
		{"bare non-matching tag uses default reg", "", "nginx:1.29", "ghcr.io/quasidock/quasidock/nginx:1.29", false, false},
		{"docker hub official short", "", "docker.io/nginx:1.29", "ghcr.io/quasidock/quasidock/nginx:1.29", true, false},
		{"docker hub library", "", "library/nginx:1.29", "ghcr.io/quasidock/quasidock/nginx:1.29", true, false},
		{"docker hub index alias", "", "index.docker.io/library/redis:7", "ghcr.io/quasidock/quasidock/redis:7", true, false},
		{"docker hub digest preserved", "", "docker.io/library/node@" + dig, "ghcr.io/quasidock/quasidock/node@" + dig, true, false},
		{"docker hub org repo auto redirect", "", "otherorg/tool:2", "ghcr.io/quasidock/quasidock/otherorg/tool:2", true, false},
		{"custom env reg auto redirect", "localhost:5000/qd", "library/busybox", "localhost:5000/qd/busybox", true, false},
		{"custom repo rule to short", "", "axllent/mailpit:v1.20", "ghcr.io/quasidock/quasidock/mailpit:v1.20", true, true},
		{"custom prefix rule", "", "ddev/ddev-webserver:v1.25.2", "ghcr.io/myorg/ddev/ddev-webserver:v1.25.2", true, true},
		{"exact rule beats prefix rule", "", "ddev/ddev-dbserver:latest", "ghcr.io/quasidock/quasidock/mariadb:10.11", true, true},
		{"identity pass-through suppresses hub redirect", "", "myorg/app:1", "docker.io/myorg/app:1", false, true},
		{"non-hub custom rule", "", "ghcr.io/upstream/app:3", "localhost:5000/mirror/app:3", true, true},
		{"digest skips tagged custom target", "", "mysql@" + dig, "ghcr.io/quasidock/quasidock/mysql@" + dig, false, false},
		{"hub digest skips tagged custom target", "", "docker.io/library/mysql@" + dig, "ghcr.io/quasidock/quasidock/mysql@" + dig, true, false},
		{"non-hub direct", "", "ghcr.io/other/app:1", "ghcr.io/other/app:1", false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := cfg.Resolve(tc.reg, tc.input)
			if err != nil {
				t.Fatalf("Resolve(%q): %v", tc.input, err)
			}
			if res.Target.String() != tc.wantTarget || res.Redirected != tc.wantRedir || res.Custom != tc.wantCustom {
				t.Fatalf("Resolve(%q) = (target=%q, redir=%t, custom=%t), want (target=%q, redir=%t, custom=%t)",
					tc.input, res.Target.String(), res.Redirected, res.Custom, tc.wantTarget, tc.wantRedir, tc.wantCustom)
			}
		})
	}
}

func TestDisableDockerHubRedirectPrecedence(t *testing.T) {
	storeRoot := t.TempDir()
	if err := SetDockerHubRedirect(storeRoot, false); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(storeRoot, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DockerHubRedirect || cfg.DockerHubSource != ConfigFileName {
		t.Fatalf("file toggle: %+v", cfg)
	}
	res, err := cfg.Resolve("", "docker.io/library/nginx:1.29")
	if err != nil {
		t.Fatal(err)
	}
	if res.Redirected || res.Target.String() != "docker.io/library/nginx:1.29" {
		t.Fatalf("expected direct docker.io ref when disabled, got %+v", res)
	}

	// Env var overrides mirrors.json.
	cfg, err = Load(storeRoot, map[string]string{DockerHubRedirectVar: "true"})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.DockerHubRedirect || cfg.DockerHubSource != "env" {
		t.Fatalf("env override: %+v", cfg)
	}
	res, err = cfg.Resolve("", "docker.io/library/nginx:1.29")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Redirected || res.Target.String() != "ghcr.io/quasidock/quasidock/nginx:1.29" {
		t.Fatalf("expected redirected ref when env enabled, got %+v", res)
	}

	// Custom docker.io prefix rule strips library/ when targeting non-docker.io.
	cfg2 := &Config{
		DockerHubRedirect: false,
		Rules:             []Rule{{From: "docker.io", To: "mirror.example/hub"}},
	}
	res, err = cfg2.Resolve("", "nginx:1.29")
	if err != nil {
		t.Fatal(err)
	}
	if res.Redirected {
		t.Fatalf("bare app ID must not match host prefix rule: %+v", res)
	}
	res, err = cfg2.Resolve("", "docker.io/nginx:1.29")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Redirected || res.Target.String() != "mirror.example/hub/nginx:1.29" {
		t.Fatalf("custom docker.io prefix rule: %+v", res)
	}
}

func TestPersistenceAndErrors(t *testing.T) {
	storeRoot := t.TempDir()
	if _, _, err := AddRule(storeRoot, "ddev/*", "ghcr.io/myorg/ddev"); err != nil {
		t.Fatal(err)
	}
	if _, updated, err := AddRule(storeRoot, "docker.io/ddev", "localhost:5000/ddev"); err != nil || !updated {
		t.Fatalf("expected update, got updated=%t err=%v", updated, err)
	}
	if _, err := RemoveRule(storeRoot, "ddev/*"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ConfigPath(storeRoot)); !os.IsNotExist(err) {
		t.Fatalf("expected empty mirrors.json to be removed, stat err=%v", err)
	}
	if _, err := RemoveRule(storeRoot, "ddev/*"); err == nil {
		t.Fatal("expected error removing missing rule")
	}
	if err := os.WriteFile(ConfigPath(storeRoot), []byte(`{"version":99}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(storeRoot, map[string]string{}); err == nil {
		t.Fatal("expected error for unsupported version")
	}
	if _, err := Load("", map[string]string{DockerHubRedirectVar: "maybe"}); err == nil {
		t.Fatal("expected error for invalid bool env")
	}
	if _, err := Load("", map[string]string{RegistryMirrorsVar: "broken"}); err == nil {
		t.Fatal("expected error for invalid env mirror rule")
	}
}
