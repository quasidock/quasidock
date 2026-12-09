package run

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/quasidock/quasidock/internal/grants"
	"github.com/quasidock/quasidock/internal/oci"
)

func TestMSYS2ExtensionlessCommand(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "composer")
	if err := os.WriteFile(script, []byte("#!/usr/bin/env php\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if got, ok := findCommand("", "composer", []string{dir}, "", true); !ok || got != script {
		t.Fatalf("MSYS2 command resolved to %q, %v", got, ok)
	}
	if _, ok := findCommand("", "composer", []string{dir}, "", false); ok {
		t.Fatal("native command search accepted an extensionless script")
	}
}

func TestFilesystemFor(t *testing.T) {
	base := []string{"cwd:ro", `C:\Shared`, `C:\Docs:ro`}
	s := Settings{
		Filesystem:   []string{"cwd", `C:\Extra:ro`},
		NoFilesystem: []string{`c:\shared\`},
	}
	got := s.FilesystemFor(base)
	want := []string{"cwd", `C:\Docs:ro`, `C:\Extra:ro`}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FilesystemFor = %v, want %v", got, want)
	}
}

func TestSandboxOf(t *testing.T) {
	if got := SandboxOf(Settings{}, oci.Permissions{}); got != oci.SandboxLow {
		t.Fatalf("default SandboxOf = %v, want low", got)
	}
	if got := SandboxOf(Settings{}, oci.Permissions{Sandbox: oci.SandboxSoft}); got != oci.SandboxSoft {
		t.Fatalf("image SandboxOf = %v, want soft", got)
	}
	ac := oci.SandboxAppContainer
	if got := SandboxOf(Settings{Sandbox: &ac}, oci.Permissions{Sandbox: oci.SandboxSoft}); got != oci.SandboxAppContainer {
		t.Fatalf("override SandboxOf = %v, want appcontainer", got)
	}
}

func TestHighEntropyASLROf(t *testing.T) {
	on, off := true, false
	native := oci.AppConfig{}
	nativeOff := oci.AppConfig{Permissions: oci.Permissions{HighEntropyASLR: &off}}
	msys := oci.AppConfig{Rootfs: oci.RootfsMSYS2}
	msysOn := oci.AppConfig{Rootfs: oci.RootfsMSYS2, Permissions: oci.Permissions{HighEntropyASLR: &on}}

	cases := []struct {
		name     string
		settings Settings
		cfg      oci.AppConfig
		want     bool
	}{
		{"native default", Settings{}, native, true},
		{"native cli off", Settings{HighEntropyASLR: &off}, native, false},
		{"native config off", Settings{}, nativeOff, false},
		{"native config off cli on", Settings{HighEntropyASLR: &on}, nativeOff, true},
		{"msys2 default", Settings{}, msys, false},
		{"msys2 cli on", Settings{HighEntropyASLR: &on}, msys, true},
		{"msys2 config on", Settings{}, msysOn, true},
		{"msys2 config on cli off", Settings{HighEntropyASLR: &off}, msysOn, false},
	}
	for _, tc := range cases {
		if got := HighEntropyASLROf(tc.settings, tc.cfg); got != tc.want {
			t.Errorf("%s: HighEntropyASLROf = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestWarnUnsupported(t *testing.T) {
	why := "the test says it can't"
	cfg := oci.AppConfig{
		ID: "test.warn.app",
		Permissions: oci.Permissions{
			Sandbox:     oci.SandboxSoft,
			Unsupported: &oci.Unsupported{AppContainer: &why},
		},
	}
	var notes []string
	WarnUnsupported(cfg, oci.SandboxAppContainer, func(format string, args ...any) {
		notes = append(notes, fmt.Sprintf(format, args...))
	})
	if len(notes) != 1 || !strings.Contains(notes[0], "warning: test.warn.app can't run under the appcontainer sandbox: the test says it can't") {
		t.Fatalf("unexpected warnings: %v", notes)
	}

	notes = nil
	WarnUnsupported(cfg, oci.SandboxSoft, func(format string, args ...any) {
		notes = append(notes, fmt.Sprintf(format, args...))
	})
	if len(notes) != 0 {
		t.Fatalf("expected no warning for supported sandbox, got %v", notes)
	}
}

func TestLabelRefusal(t *testing.T) {
	home := `C:\Users\Ann`
	own := grants.Own{
		Store:   `C:\Users\Ann\AppData\Local\quasidock`,
		SelfDir: `C:\Users\Ann\AppData\Local\quasidock\bin`,
	}

	for _, root := range []string{`C:\`, `C:`, `D:\`, `d:/`, `\\server\share\`} {
		got := LabelRefusal(root, home, own)
		if got != "it's the root of a drive" {
			t.Fatalf("expected 'it's the root of a drive' for %q, got %q", root, got)
		}
	}

	if got := LabelRefusal(`c:\users\ann\`, home, own); got != "it's your user profile" {
		t.Fatalf("expected 'it's your user profile', got %q", got)
	}
	if got := LabelRefusal(`C:/Users/Ann`, home+`\`, own); got != "it's your user profile" {
		t.Fatalf("expected 'it's your user profile', got %q", got)
	}
	if got := LabelRefusal(`C:\Users`, home, own); got != "your user profile is in it" {
		t.Fatalf("expected 'your user profile is in it', got %q", got)
	}
	if got := LabelRefusal(`C:\Users\Ann\AppData`, home, own); got != "quasidock's store is in it" {
		t.Fatalf("expected 'quasidock's store is in it', got %q", got)
	}

	for _, ok := range []string{`C:\Users\Ann\src`, `C:\Users\Anna`, `C:\Users\An`, `D:\src`, `\\server\share\dir`} {
		if got := LabelRefusal(ok, home, own); got != "" {
			t.Fatalf("expected empty for %q, got %q", ok, got)
		}
	}

	if got := LabelRefusal(`C:\Users`, "", own); got != "quasidock's store is in it" {
		t.Fatalf("expected 'quasidock's store is in it', got %q", got)
	}
}

func TestLiteralEntrypointResolution(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	phpExe := filepath.Join(bin, "php.exe")
	epExe := filepath.Join(bin, "docker-php-entrypoint.exe")
	if err := os.WriteFile(phpExe, []byte("php"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(epExe, []byte("ep"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := oci.AppConfig{
		ID:            "php",
		Version:       "8.5",
		FormatVersion: 5,
		Entrypoint:    []string{"bin/docker-php-entrypoint.exe"},
		Cmd:           []string{"php-fpm"},
		Path:          []string{"bin"},
	}
	p := oci.Placeholders{App: dir, Data: dir}

	// Default behavior: --entrypoint=php preserves the image entrypoint.
	ep := "php"
	kept, err := commandForRunWithRootfs(p, nil, cfg, Options{Entrypoint: &ep, Args: []string{"-v"}}, []string{bin}, "", "")
	if err != nil {
		t.Fatalf("keep-entrypoint resolution failed: %v", err)
	}
	if !strings.EqualFold(kept.Exe, epExe) || !reflect.DeepEqual(kept.Args, []string{"-v"}) {
		t.Fatalf("expected kept entrypoint %q [-v], got %+v", epExe, kept)
	}

	// LiteralEntrypoint: runs bin/php.exe directly instead of keeping image entrypoint.
	lit, err := commandForRunWithRootfs(p, nil, cfg, Options{Entrypoint: &ep, LiteralEntrypoint: true, Args: []string{"-v"}}, []string{bin}, "", "")
	if err != nil {
		t.Fatalf("literal entrypoint resolution failed: %v", err)
	}
	if !strings.EqualFold(lit.Exe, phpExe) || !reflect.DeepEqual(lit.Args, []string{"-v"}) {
		t.Fatalf("expected literal entrypoint %q [-v], got %+v", phpExe, lit)
	}

	// FormatVersion >= 4 with empty Entrypoint and Cmd: LiteralEntrypoint must not substitute Cmd[0].
	cfgNoEP := oci.AppConfig{
		ID:            "php",
		Version:       "8.5",
		FormatVersion: 5,
		Cmd:           []string{"bin/docker-php-entrypoint.exe"},
		Path:          []string{"bin"},
	}
	litNoEP, err := commandForRunWithRootfs(p, nil, cfgNoEP, Options{Entrypoint: &ep, LiteralEntrypoint: true, Args: []string{"-v"}}, []string{bin}, "", "")
	if err != nil {
		t.Fatalf("literal entrypoint without image entrypoint failed: %v", err)
	}
	if !strings.EqualFold(litNoEP.Exe, phpExe) || !reflect.DeepEqual(litNoEP.Args, []string{"-v"}) {
		t.Fatalf("expected literal entrypoint %q [-v], got %+v", phpExe, litNoEP)
	}
}
