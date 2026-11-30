package run

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/quasidock/quasidock/internal/process"
	"github.com/quasidock/quasidock/internal/win32"
)

func TestAwaitRelayStartup(t *testing.T) {
	ready, err := win32.CreateEvent("", true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer win32.CloseHandle(ready)

	exe := filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	child, err := process.Start(process.SpawnSpec{
		Exe: exe, CommandLine: process.BuildCommandLine(exe, nil), CreationFlags: win32.CREATE_SUSPENDED,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	if err := awaitRelayStartup(child.Process, ready, 1); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected a timeout, got %v", err)
	}
	code := process.MitigationStartupExitCode(&win32.MitigationError{
		Policy: win32.ProcessSignaturePolicy,
		Err:    syscall.ERROR_ACCESS_DENIED,
	})
	if !win32.TerminateProcess(child.Process, code) {
		t.Fatal("terminating test relay")
	}
	err = awaitRelayStartup(child.Process, ready, 5000)
	var mitigation *win32.MitigationError
	if !errors.As(err, &mitigation) || mitigation.Policy != win32.ProcessSignaturePolicy || !errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
		t.Fatalf("expected the relay's mitigation error, got %v", err)
	}
}
