package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/quasidock/quasidock/internal/context"
)

func TestHelp(t *testing.T) {
	ctx := context.New()
	code, err := Dispatch(ctx, []string{"help"})
	if err != nil || code != 0 {
		t.Fatalf("expected code 0, got %d, err %v", code, err)
	}
}

func TestVersion(t *testing.T) {
	ctx := context.New()
	code, err := Dispatch(ctx, []string{"version"})
	if err != nil || code != 0 {
		t.Fatalf("expected code 0, got %d, err %v", code, err)
	}
}

func TestParseRunOptions(t *testing.T) {
	ctx := context.New()
	opts, err := parseRunOptions(ctx, []string{
		"--entrypoint=test.exe",
		"--filesystem=cwd",
		"--filesystem=C:\\Work:ro",
		"--share=network",
		"--sandbox=soft",
		"--high-entropy-aslr=false",
		"org.example.app",
		"arg1",
		"arg2",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opts.ID != "org.example.app" {
		t.Fatalf("expected ID org.example.app, got %q", opts.ID)
	}
	if opts.Entrypoint == nil || *opts.Entrypoint != "test.exe" {
		t.Fatalf("expected entrypoint test.exe, got %v", opts.Entrypoint)
	}
	if len(opts.Settings.Filesystem) != 2 || opts.Settings.Filesystem[0] != "cwd" || opts.Settings.Filesystem[1] != "C:\\Work:ro" {
		t.Fatalf("unexpected filesystem grants: %v", opts.Settings.Filesystem)
	}
	if len(opts.Args) != 2 || opts.Args[0] != "arg1" || opts.Args[1] != "arg2" {
		t.Fatalf("expected args [arg1 arg2], got %v", opts.Args)
	}
	if opts.Settings.Network == nil || !*opts.Settings.Network {
		t.Fatalf("expected network share to be true")
	}
	if opts.Settings.HighEntropyASLR == nil || *opts.Settings.HighEntropyASLR {
		t.Fatalf("expected high-entropy-aslr to be false, got %v", opts.Settings.HighEntropyASLR)
	}

	opts2, err := parseRunOptions(context.New(), []string{
		"--name", "web1",
		"--rm",
		"-dit",
		"org.example.app",
		"serve",
	})
	if err != nil {
		t.Fatalf("unexpected error with container flags: %v", err)
	}
	if opts2.Name != "web1" || !opts2.AutoRemove || !opts2.Detach || !opts2.Interactive || !opts2.TTY {
		t.Fatalf("unexpected container run flags: %+v", opts2)
	}
	if opts2.ID != "org.example.app" || len(opts2.Args) != 1 || opts2.Args[0] != "serve" {
		t.Fatalf("unexpected image/args: %+v", opts2)
	}
}

func TestParseRunOptionsRejectsRemovedFlags(t *testing.T) {
	cases := [][]string{
		{"--file=C:\\foo.txt", "org.example.app"},
		{"--filesystem=documents", "org.example.app"},
		{"--nofilesystem=downloads", "org.example.app"},
		{"--extension=org.example.ext", "org.example.app"},
		{"--noextension=org.example.ext", "org.example.app"},
		{"--ephemeral", "org.example.app"},
	}
	for _, tc := range cases {
		ctx := context.New()
		_, err := parseRunOptions(ctx, tc)
		if err == nil {
			t.Fatalf("expected error for %v, got nil", tc)
		}
		if tc[0] == "--ephemeral" && !strings.Contains(err.Error(), "--rm") {
			t.Fatalf("--ephemeral error should mention --rm, got %v", err)
		}
	}
}

func TestUsageError(t *testing.T) {
	for _, cmd := range []string{"nonexistent-cmd", "override"} {
		ctx := context.New()
		var out, errOut bytes.Buffer
		ctx.Stdout, ctx.Stderr = &out, &errOut
		code, err := Dispatch(ctx, []string{cmd})
		if err == nil || !strings.Contains(err.Error(), "unknown command") {
			t.Fatalf("expected unknown command error for %q, got code=%d err=%v", cmd, code, err)
		}
		if code != 1 {
			t.Fatalf("expected code 1 for %q, got %d", cmd, code)
		}
	}
}

func TestCobraHelpAndCompletion(t *testing.T) {
	ctx := context.New()
	var out, errOut bytes.Buffer
	ctx.Stdout, ctx.Stderr = &out, &errOut
	if code, err := Dispatch(ctx, []string{"--help"}); code != 0 || err != nil {
		t.Fatalf("root help: %d %v", code, err)
	}
	help := out.String()
	for _, want := range []string{"Container Commands:", "Image Commands:", "Management Commands:", "Quasidock Commands:", "--verbose", "--version", "completion"} {
		if !strings.Contains(help, want) {
			t.Fatalf("root help missing %q:\n%s", want, help)
		}
	}

	out.Reset()
	if code, err := Dispatch(ctx, []string{"run", "--help"}); code != 0 || err != nil || !strings.Contains(out.String(), "--filesystem") {
		t.Fatalf("run help: %d %v %s", code, err, out.String())
	}

	out.Reset()
	if code, err := Dispatch(ctx, []string{"-V"}); code != 0 || err != nil || !strings.Contains(out.String(), "quasidock ") {
		t.Fatalf("-V: %d %v %q", code, err, out.String())
	}

	out.Reset()
	if code, err := Dispatch(ctx, []string{"-v"}); code != 1 || err == nil || !strings.Contains(err.Error(), "--verbose") {
		t.Fatalf("-v hint: %d %v", code, err)
	}

	for _, shell := range []string{"powershell", "bash", "zsh", "fish"} {
		out.Reset()
		if code, err := Dispatch(ctx, []string{"completion", shell}); code != 0 || err != nil || out.Len() == 0 {
			t.Fatalf("completion %s: %d %v %d", shell, code, err, out.Len())
		}
	}
}

func TestParsePullOptions(t *testing.T) {
	opts, err := parsePullOptions([]string{"--yes", "--lazy", "net.frippery.busybox"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opts.Image != "net.frippery.busybox" || !opts.Lazy {
		t.Fatalf("unexpected options: %+v", opts)
	}

	optsNoYes, err := parsePullOptions([]string{"net.frippery.busybox"})
	if err != nil {
		t.Fatalf("unexpected error without --yes: %v", err)
	}
	if optsNoYes.Image != "net.frippery.busybox" || optsNoYes.Lazy {
		t.Fatalf("unexpected options without --yes: %+v", optsNoYes)
	}

	for _, bad := range [][]string{
		{},
		{"--unknown", "net.frippery.busybox"},
		{"app1", "app2"},
	} {
		if _, err := parsePullOptions(bad); err == nil {
			t.Fatalf("expected error for %v, got nil", bad)
		}
	}
}
