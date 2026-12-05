package cli

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/win32"
)

func assertContainerMitigations(t *testing.T, sandbox, output string) {
	t.Helper()
	var primary, child map[win32.ProcessMitigationPolicy]uint32
	dec := json.NewDecoder(strings.NewReader(output))
	if err := dec.Decode(&primary); err != nil {
		t.Fatalf("reading entrypoint policy: %v (%q)", err, output)
	}
	if err := dec.Decode(&child); err != nil {
		t.Fatalf("reading child policy: %v (%q)", err, output)
	}
	supported, err := win32.SupportedProcessMitigations()
	if err != nil {
		t.Fatal(err)
	}
	if supported[0]&win32.MitigationNoRemoteImages != 0 &&
		(primary[win32.ProcessImageLoadPolicy]&1 == 0 || child[win32.ProcessImageLoadPolicy]&1 == 0) {
		t.Fatalf("remote image blocking missing in process tree: %s", output)
	}
	if supported[0]&win32.MitigationDisableExtensionPoints != 0 && primary[win32.ProcessExtensionPointDisablePolicy]&1 == 0 {
		t.Fatalf("extension points still enabled: %s", output)
	}
	if supported[0]&win32.MitigationCFGExportSuppression == win32.MitigationCFGExportSuppression && primary[win32.ProcessControlFlowGuardPolicy]&3 != 3 {
		t.Fatalf("CFG export suppression missing: %s", output)
	}
	if sandbox == "appcontainer" {
		// The child keeps the AppContainer token and gets Windows' native ASLR
		// settings because it was started without a mitigation attribute.
		if primary[win32.ProcessASLRPolicy]&0xa != child[win32.ProcessASLRPolicy]&0xa {
			t.Fatalf("AppContainer relocation policy changed: %s", output)
		}
	} else if supported[0]&win32.MitigationForceRelocate != 0 && primary[win32.ProcessASLRPolicy]&2 == 0 {
		t.Fatalf("forced relocation missing: %s", output)
	}
}

func assertBinaryMitigations(t *testing.T, handle win32.HANDLE, relay bool) {
	t.Helper()
	wants := map[win32.ProcessMitigationPolicy]uint32{
		win32.ProcessASLRPolicy:                  2,
		win32.ProcessDynamicCodePolicy:           1,
		win32.ProcessExtensionPointDisablePolicy: 1,
		win32.ProcessSignaturePolicy:             1,
		win32.ProcessFontDisablePolicy:           1,
	}
	if relay {
		supported, err := win32.SupportedProcessMitigations()
		if err != nil {
			t.Fatal(err)
		}
		wants[win32.ProcessChildProcessPolicy] = 1
		wants[win32.ProcessImageLoadPolicy] = 7
		wants[win32.ProcessSystemCallDisablePolicy] = 1
		if supported[1]&win32.MitigationPolicy2DisableFSCTL != 0 {
			wants[win32.ProcessSystemCallDisablePolicy] |= 4
		}
	}
	for policy, want := range wants {
		flags, err := win32.ProcessMitigationFlags(handle, policy)
		if err != nil || flags&want != want {
			t.Errorf("policy %s = %#x, want %#x (%v)", policy, flags, want, err)
		}
	}
}

func TestForceRelocateOptOut(t *testing.T) {
	own, err := win32.ProcessMitigationFlags(win32.GetCurrentProcess(), win32.ProcessASLRPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if own&2 != 0 {
		t.Skip("Windows forces relocation for every process on this machine")
	}
	st, call, reg, payload := mountCLI(t)
	fixtureImage(t, reg, "1", payload, func(c *oci.AppConfig) {
		c.ID = fmt.Sprintf("relocate-%d", time.Now().UnixNano())
		forced := false
		c.Permissions.ForceRelocate = &forced
	})
	app := reg.Host() + "/app:1"
	if out, code := call(st.Root, "image", "info", app); code != 0 || !strings.Contains(out, "forced relocation of DLLs") {
		t.Fatalf("image info: %d %q", code, out)
	}
	if out, code := call(st.Root, "pull", app); code != 0 {
		t.Fatalf("pull: %d %q", code, out)
	}
	for _, sandbox := range []string{"soft", "low"} {
		out, code := call(st.Root, "run", "--rm", "--sandbox="+sandbox, app, "fixture.exe", "mitigations")
		var flags map[win32.ProcessMitigationPolicy]uint32
		if code != 0 || json.Unmarshal([]byte(out), &flags) != nil {
			t.Fatalf("%s: %d %q", sandbox, code, out)
		}
		if aslr := flags[win32.ProcessASLRPolicy]; aslr&2 != 0 || aslr&1 == 0 {
			t.Fatalf("%s: ASLR policy %#x, want bottom-up without forced relocation", sandbox, aslr)
		}
	}
}

// clearPEHighEntropyVA clears IMAGE_DLLCHARACTERISTICS_HIGH_ENTROPY_VA (0x0020)
// on a copy of a PE32+ image so Windows only enables high-entropy ASLR when
// Quasidock explicitly requests MitigationHighEntropyASLR.
func clearPEHighEntropyVA(t *testing.T, src []byte) []byte {
	t.Helper()
	out := append([]byte(nil), src...)
	if len(out) < 0x40 {
		t.Fatal("PE image too short")
	}
	peOff := int(binary.LittleEndian.Uint32(out[0x3c:0x40]))
	optOff := peOff + 4 + 20
	if len(out) < optOff+72 || binary.LittleEndian.Uint16(out[optOff:optOff+2]) != 0x20b {
		t.Fatal("expected PE32+ executable")
	}
	dllChar := binary.LittleEndian.Uint16(out[optOff+70 : optOff+72])
	binary.LittleEndian.PutUint16(out[optOff+70:optOff+72], dllChar&^0x0020)
	return out
}

func TestHighEntropyASLROptOut(t *testing.T) {
	supported, err := win32.SupportedProcessMitigations()
	if err != nil {
		t.Fatal(err)
	}
	if supported[0]&win32.MitigationHighEntropyASLR == 0 {
		t.Skip("Windows does not support MitigationHighEntropyASLR on this machine")
	}
	st, call, reg, payload := mountCLI(t)
	noHEVA := clearPEHighEntropyVA(t, payload)

	readASLR := func(label string, args ...string) uint32 {
		t.Helper()
		out, code := call(st.Root, args...)
		var flags map[win32.ProcessMitigationPolicy]uint32
		if code != 0 || json.Unmarshal([]byte(out), &flags) != nil {
			t.Fatalf("%s: %d %q", label, code, out)
		}
		return flags[win32.ProcessASLRPolicy]
	}

	// 1. Default image requests high-entropy ASLR; CLI --high-entropy-aslr=false disables it (and persists via create).
	fixtureImage(t, reg, "default", noHEVA, func(c *oci.AppConfig) {
		c.ID = fmt.Sprintf("heaslr-def-%d", time.Now().UnixNano())
	})
	defApp := reg.Host() + "/app:default"
	if out, code := call(st.Root, "pull", defApp); code != 0 {
		t.Fatalf("pull default: %d %q", code, out)
	}
	if aslr := readASLR("default low", "run", "--rm", "--sandbox=low", defApp, "fixture.exe", "mitigations"); aslr&4 == 0 {
		t.Fatalf("default low: ASLR policy %#x, want high-entropy enabled", aslr)
	}
	for _, sandbox := range []string{"soft", "low"} {
		if aslr := readASLR("cli off "+sandbox, "run", "--rm", "--sandbox="+sandbox, "--high-entropy-aslr=false", defApp, "fixture.exe", "mitigations"); aslr&4 != 0 || aslr&1 == 0 {
			t.Fatalf("cli off %s: ASLR policy %#x, want bottom-up without high-entropy", sandbox, aslr)
		}
	}
	// Verify persistence through create -> start -> exec.
	cidOut, code := call(st.Root, "create", "--sandbox=low", "--high-entropy-aslr=false", defApp, "fixture.exe", "mitigations")
	if code != 0 {
		t.Fatalf("create: %d %q", code, cidOut)
	}
	cid := strings.TrimSpace(cidOut)
	if aslr := readASLR("create+start off", "start", "-a", cid); aslr&4 != 0 || aslr&1 == 0 {
		t.Fatalf("create+start off: ASLR policy %#x, want bottom-up without high-entropy", aslr)
	}

	// 2. Image with permissions.high_entropy_aslr=false disables it by default; CLI --high-entropy-aslr=true re-enables it.
	fixtureImage(t, reg, "off", noHEVA, func(c *oci.AppConfig) {
		c.ID = fmt.Sprintf("heaslr-off-%d", time.Now().UnixNano())
		disabled := false
		c.Permissions.HighEntropyASLR = &disabled
	})
	offApp := reg.Host() + "/app:off"
	if out, code := call(st.Root, "image", "info", offApp); code != 0 || !strings.Contains(out, "high-entropy ASLR") {
		t.Fatalf("image info: %d %q", code, out)
	}
	if out, code := call(st.Root, "pull", offApp); code != 0 {
		t.Fatalf("pull off: %d %q", code, out)
	}
	for _, sandbox := range []string{"soft", "low"} {
		if aslr := readASLR("config off "+sandbox, "run", "--rm", "--sandbox="+sandbox, offApp, "fixture.exe", "mitigations"); aslr&4 != 0 || aslr&1 == 0 {
			t.Fatalf("config off %s: ASLR policy %#x, want bottom-up without high-entropy", sandbox, aslr)
		}
		if aslr := readASLR("config off cli on "+sandbox, "run", "--rm", "--sandbox="+sandbox, "--high-entropy-aslr=true", offApp, "fixture.exe", "mitigations"); aslr&4 == 0 {
			t.Fatalf("config off cli on %s: ASLR policy %#x, want high-entropy re-enabled", sandbox, aslr)
		}
	}
	// AppContainer keeps Windows' native ASLR policies regardless of high_entropy_aslr.
	if aslr := readASLR("config off appcontainer", "run", "--rm", "--sandbox=appcontainer", offApp, "fixture.exe", "mitigations"); aslr&4 == 0 {
		t.Fatalf("config off appcontainer: ASLR policy %#x, want AppContainer native high-entropy ASLR", aslr)
	}

	// Verify exec inherits the container's disabled high-entropy ASLR setting.
	ready := filepath.Join(t.TempDir(), "ready")
	holdOut, code := call(st.Root, "run", "-d", "--sandbox=low", "--filesystem="+filepath.Dir(ready), "--high-entropy-aslr=false", defApp, "fixture.exe", "hold", ready)
	if code != 0 {
		t.Fatalf("run -d: %d %q", code, holdOut)
	}
	holdID := strings.TrimSpace(holdOut)
	defer func() {
		call(st.Root, "stop", "-t", "1", holdID)
		call(st.Root, "rm", holdID)
	}()
	if aslr := readASLR("exec off", "exec", holdID, "fixture.exe", "mitigations"); aslr&4 != 0 || aslr&1 == 0 {
		t.Fatalf("exec off: ASLR policy %#x, want bottom-up without high-entropy", aslr)
	}
}

func TestHostWrapperMitigations(t *testing.T) {
	dir := t.TempDir()
	host, fixture := filepath.Join(dir, "quasidock-host.exe"), filepath.Join(dir, "fixture.exe")
	for exe, pkg := range map[string]string{host: "../../cmd/quasidock-host", fixture: "../../tests/cmd/clifixture"} {
		if out, err := exec.Command("go", "build", "-o", exe, pkg).CombinedOutput(); err != nil {
			t.Fatalf("building %s: %s %v", pkg, out, err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, host, fixture, "mitigations", "hold")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}()
	var flags map[win32.ProcessMitigationPolicy]uint32
	if err := json.NewDecoder(stdout).Decode(&flags); err != nil {
		t.Fatalf("host tool did not report its mitigations: %v", err)
	}
	if flags[win32.ProcessDynamicCodePolicy]&1 != 0 || flags[win32.ProcessSignaturePolicy]&1 != 0 {
		t.Fatalf("host tool inherited Quasidock's dynamic-code or signature restrictions: %v", flags)
	}
	handle, err := win32.OpenProcess(win32.PROCESS_QUERY_INFORMATION, false, uint32(cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer win32.CloseHandle(handle)
	assertBinaryMitigations(t, handle, false)
}
