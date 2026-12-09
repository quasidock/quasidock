package cli

import (
	stdcontext "context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/quasidock/quasidock/internal/appcontainer"
	"github.com/quasidock/quasidock/internal/compose"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/testregistry"
)

func composeHarness(t *testing.T) (quasidockExe string, payload []byte, home string, must func(t *testing.T, dir string, args ...string) string, call func(dir string, args ...string) (string, int)) {
	t.Helper()
	ctx, _ := fixtureCLI(t)
	binary, payload, _ := buildContainerTestBinaries(t)
	home = ctx.Store.Root

	call = func(dir string, args ...string) (string, int) {
		t.Helper()
		deadline, cancel := stdcontext.WithTimeout(stdcontext.Background(), 45*time.Second)
		defer cancel()
		cmd := exec.CommandContext(deadline, binary, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "QUASIDOCK_HOME="+home)
		out, err := cmd.CombinedOutput()
		if err == nil {
			return string(out), 0
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return string(out), exit.ExitCode()
		}
		return string(out) + err.Error(), -1
	}
	must = func(t *testing.T, dir string, args ...string) string {
		t.Helper()
		out, code := call(dir, args...)
		if code != 0 {
			t.Fatalf("%v failed (%d): %s", args, code, out)
		}
		return out
	}
	return binary, payload, home, must, call
}

func TestComposeCLIAllSubcommandsHelp(t *testing.T) {
	ctx, _ := fixtureCLI(t)
	subs := []string{"up", "down", "ps", "logs", "config", "build", "pull", "start", "stop", "restart", "rm", "exec", "run", "ls"}
	if _, err := Dispatch(ctx, []string{"compose", "--help"}); err != nil {
		t.Fatalf("compose --help failed: %v", err)
	}
	for _, sub := range subs {
		if _, err := Dispatch(ctx, []string{"compose", sub, "--help"}); err != nil {
			t.Fatalf("compose %s --help failed: %v", sub, err)
		}
	}
}

func TestComposeCLILifecycleConvergenceExecAndRun(t *testing.T) {
	_, payload, _, must, call := composeHarness(t)
	reg := testregistry.New()
	t.Cleanup(reg.Close)

	fixtureImage(t, reg, "1", payload, func(c *oci.AppConfig) {
		c.Env["BASE_VAR"] = "v1"
	})
	appImg := reg.Host() + "/app:1"

	projDir := t.TempDir()
	extVol := "ext_shared_" + filepath.Base(projDir)
	must(t, projDir, "volume", "create", extVol)
	t.Cleanup(func() {
		_, _ = call(projDir, "compose", "-p", "clitest", "down", "-v", "--remove-orphans")
		_, _ = call(projDir, "volume", "rm", extVol)
	})

	readyWeb := filepath.Join(projDir, "web.ready")
	composeYAML := `
services:
  web:
    image: ` + appImg + `
    command: ["hold", "` + filepath.ToSlash(readyWeb) + `"]
    environment:
      APP_MODE: ${APP_MODE:-initial}
    volumes:
      - webdata:$${data}/web
      - shared:$${data}/shared
  worker:
    image: ` + appImg + `
    command: ["hold", "` + filepath.ToSlash(filepath.Join(projDir, "worker.ready")) + `"]
    profiles: ["workers"]
volumes:
  webdata: {}
  shared:
    external: true
    name: ` + extVol + `
`
	composePath := filepath.Join(projDir, "compose.yaml")
	if err := os.WriteFile(composePath, []byte(composeYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. compose config subcommand checks
	svcsOut := must(t, projDir, "compose", "-p", "clitest", "config", "--services")
	if strings.TrimSpace(svcsOut) != "web" {
		t.Fatalf("config --services = %q, want web", svcsOut)
	}
	profsOut := must(t, projDir, "compose", "-p", "clitest", "config", "--profiles")
	if strings.TrimSpace(profsOut) != "workers" {
		t.Fatalf("config --profiles = %q, want workers", profsOut)
	}
	cfgJSON := must(t, projDir, "compose", "-p", "clitest", "config", "--format", "json")
	if !strings.Contains(cfgJSON, `"web"`) {
		t.Fatalf("config --format json missing web:\n%s", cfgJSON)
	}
	must(t, projDir, "compose", "-p", "clitest", "config", "-q")

	// 2. compose up -d + idempotency
	must(t, projDir, "compose", "-p", "clitest", "up", "-d")
	ids1 := strings.Fields(must(t, projDir, "compose", "-p", "clitest", "ps", "-q"))
	if len(ids1) != 1 {
		t.Fatalf("expected 1 container, got %v", ids1)
	}
	must(t, projDir, "compose", "-p", "clitest", "up", "-d")
	ids2 := strings.Fields(must(t, projDir, "compose", "-p", "clitest", "ps", "-q"))
	if len(ids2) != 1 || ids1[0] != ids2[0] {
		t.Fatalf("expected idempotent container ID %v, got %v", ids1, ids2)
	}

	// 3. compose exec + compose ps --format json + compose ls + compose -f ... logs
	must(t, projDir, "compose", "-p", "clitest", "exec", "-T", "web", "fixture.exe", "write-path", "${HOME}/../web/persisted.txt", "keep-me")
	execEnv := must(t, projDir, "compose", "-p", "clitest", "exec", "-T", "web", "fixture.exe", "env", "APP_MODE")
	if !strings.Contains(execEnv, "APP_MODE=initial:true") {
		t.Fatalf("exec env = %q", execEnv)
	}
	_ = must(t, projDir, "compose", "-f", composePath, "-p", "clitest", "logs", "--no-color", "web")

	psJSON := must(t, projDir, "compose", "-p", "clitest", "ps", "--format", "json")
	var psRows []compose.PsEntry
	if err := json.Unmarshal([]byte(psJSON), &psRows); err != nil {
		t.Fatal(err)
	}
	if len(psRows) != 1 || psRows[0].Service != "web" || psRows[0].State != "running" {
		t.Fatalf("unexpected ps json: %+v", psRows)
	}

	lsJSON := must(t, projDir, "compose", "ls", "--format", "json")
	if !strings.Contains(lsJSON, `"clitest"`) {
		t.Fatalf("compose ls missing clitest: %s", lsJSON)
	}

	// 4. Config drift with --no-recreate keeps old ID; without --no-recreate recreates and preserves named volume
	if err := os.WriteFile(filepath.Join(projDir, ".env"), []byte("APP_MODE=updated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	must(t, projDir, "compose", "-p", "clitest", "up", "-d", "--no-recreate")
	idsNoRec := strings.Fields(must(t, projDir, "compose", "-p", "clitest", "ps", "-q"))
	if idsNoRec[0] != ids1[0] {
		t.Fatalf("--no-recreate unexpectedly recreated container")
	}

	must(t, projDir, "compose", "-p", "clitest", "up", "-d")
	idsDrift := strings.Fields(must(t, projDir, "compose", "-p", "clitest", "ps", "-q"))
	if len(idsDrift) != 1 || idsDrift[0] == ids1[0] {
		t.Fatalf("expected drift recreate new ID != %s, got %v", ids1[0], idsDrift)
	}
	persisted := must(t, projDir, "compose", "-p", "clitest", "exec", "-T", "web", "fixture.exe", "read-path", "${HOME}/../web/persisted.txt")
	if persisted != "keep-me" {
		t.Fatalf("named volume data not preserved after recreate: %q", persisted)
	}

	// 5. Scale up to 2 then back to 1
	must(t, projDir, "compose", "-p", "clitest", "up", "-d", "--scale", "web=2")
	idsScale2 := strings.Fields(must(t, projDir, "compose", "-p", "clitest", "ps", "-q"))
	if len(idsScale2) != 2 {
		t.Fatalf("expected 2 replicas after scale=2, got %v", idsScale2)
	}
	must(t, projDir, "compose", "-p", "clitest", "up", "-d", "--scale", "web=1")
	idsScale1 := strings.Fields(must(t, projDir, "compose", "-p", "clitest", "ps", "-q"))
	if len(idsScale1) != 1 {
		t.Fatalf("expected 1 replica after scale=1, got %v", idsScale1)
	}

	// 6. stop / start / restart
	must(t, projDir, "compose", "-p", "clitest", "stop", "web")
	stoppedOut := must(t, projDir, "compose", "-p", "clitest", "ps", "--status", "exited", "-q")
	if strings.TrimSpace(stoppedOut) == "" {
		t.Fatal("expected exited container after compose stop")
	}
	must(t, projDir, "compose", "-p", "clitest", "start", "web")
	must(t, projDir, "compose", "-p", "clitest", "restart", "-t", "1", "web")

	// 7. compose run --rm (with -p before `run` AND non-interspersed args to container)
	runOut := must(t, projDir, "compose", "-p", "clitest", "--profile", "workers", "run", "--rm", "--no-deps", "-e", "RUN_ARG=ok", "worker", "env", "RUN_ARG")
	if !strings.Contains(runOut, "RUN_ARG=ok:true") {
		t.Fatalf("compose run output = %q", runOut)
	}
	runFlagsOut := must(t, projDir, "compose", "-p", "clitest", "run", "--rm", "--no-deps", "web", "lines", "--unknown-flag-to-container")
	if !strings.Contains(runFlagsOut, "--unknown-flag-to-container") {
		t.Fatalf("non-interspersed arg failed: %q", runFlagsOut)
	}
	// Verify compose -f ... rm -f -s -v parses without shorthand collision.
	must(t, projDir, "compose", "-f", composePath, "-p", "clitest", "rm", "-f", "-s", "-v", "web")
	must(t, projDir, "compose", "-p", "clitest", "up", "-d")

	// 8. --remove-orphans cleans up removed service containers
	reducedYAML := strings.Replace(composeYAML, "web:", "web_renamed:", 1)
	if err := os.WriteFile(composePath, []byte(reducedYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	must(t, projDir, "compose", "-p", "clitest", "up", "-d", "--remove-orphans")
	psRenamed := must(t, projDir, "compose", "-p", "clitest", "ps", "--format", "json")
	if strings.Contains(psRenamed, `"Service":"web"`) || !strings.Contains(psRenamed, `"Service":"web_renamed"`) {
		t.Fatalf("expected orphan web removed and web_renamed running: %s", psRenamed)
	}

	// 9. Store-only down from an empty dir removes containers and project volumes while preserving external volume.
	emptyDir := t.TempDir()
	must(t, emptyDir, "compose", "-p", "clitest", "down", "-v", "--remove-orphans")
	volList := must(t, emptyDir, "volume", "ls", "-q")
	if strings.Contains(volList, "clitest_webdata") {
		t.Fatalf("expected project volume clitest_webdata removed, got:\n%s", volList)
	}
	if !strings.Contains(volList, extVol) {
		t.Fatalf("expected external volume %s preserved, got:\n%s", extVol, volList)
	}
}

func TestComposeCLIDependenciesHealthAndBuild(t *testing.T) {
	_, payload, _, must, call := composeHarness(t)
	reg := testregistry.New()
	t.Cleanup(reg.Close)

	fixtureImage(t, reg, "1", payload)
	appImg := reg.Host() + "/app:1"

	projDir := t.TempDir()
	t.Cleanup(func() {
		_, _ = call(projDir, "compose", "-p", "deptest", "down", "-v", "--remove-orphans")
	})

	// Two local recipes to verify sequential `compose build`.
	if err := os.WriteFile(filepath.Join(projDir, "b1.exe"), payload, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "b2.exe"), payload, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "b1.json"), []byte(`{"id":"btool1","version":"1.0","entrypoint":"b1.exe","permissions":{"sandbox":"soft"},"stages":[{"name":"s","sources":[{"path":"b1.exe"}]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "b2.json"), []byte(`{"id":"btool2","version":"1.0","entrypoint":"b2.exe","permissions":{"sandbox":"soft"},"stages":[{"name":"s","sources":[{"path":"b2.exe"}]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	readyFile := filepath.Join(projDir, "db.ready")
	composeYAML := `
services:
  tool1:
    image: local-b1:latest
    x-quasidock:
      recipe: b1.json
  tool2:
    image: local-b2:latest
    x-quasidock:
      recipe: b2.json
  init_ok:
    image: ` + appImg + `
    command: ["exit", "0"]
  db:
    image: ` + appImg + `
    command: ["hold", "` + filepath.ToSlash(filepath.Join(projDir, "db.started")) + `"]
    healthcheck:
      test: ["CMD", "fixture.exe", "read-path", "` + filepath.ToSlash(readyFile) + `"]
      interval: 150ms
      timeout: 3s
      retries: 20
  app:
    image: ` + appImg + `
    depends_on:
      init_ok:
        condition: service_completed_successfully
      db:
        condition: service_healthy
    command: ["log-exit", "app-deps-ready", "", "7"]
`
	if err := os.WriteFile(filepath.Join(projDir, "compose.yaml"), []byte(composeYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// Sequential build of two services.
	must(t, projDir, "compose", "-p", "deptest", "build", "tool1", "tool2")
	runBuilt := must(t, projDir, "compose", "-p", "deptest", "run", "--rm", "--no-deps", "tool1", "lines", "built-ok")
	if !strings.Contains(runBuilt, "built-ok") {
		t.Fatalf("unexpected built service run output: %q", runBuilt)
	}

	// Delay creation of readyFile so healthcheck fails first then passes on retry.
	go func() {
		time.Sleep(500 * time.Millisecond)
		_ = os.WriteFile(readyFile, []byte("ok"), 0o644)
	}()

	out, code := call(projDir, "compose", "-p", "deptest", "up", "--no-color", "--abort-on-container-exit", "--exit-code-from", "app", "app")
	if code != 7 {
		t.Fatalf("expected --exit-code-from app exit 7, got %d:\n%s", code, out)
	}
	if !strings.Contains(out, "app-deps-ready") {
		t.Fatalf("expected foreground logs to include app-deps-ready:\n%s", out)
	}

	// Negative test: service_completed_successfully exit 3 aborts startup.
	failDir := t.TempDir()
	t.Cleanup(func() {
		_, _ = call(failDir, "compose", "-p", "depfail", "down", "-v")
	})
	failYAML := `
services:
  init_fail:
    image: ` + appImg + `
    command: ["exit", "3"]
  bad_hc:
    image: ` + appImg + `
    command: ["hold", "` + filepath.ToSlash(filepath.Join(failDir, "hc.started")) + `"]
    healthcheck:
      test: ["CMD", "fixture.exe", "exit", "1"]
      interval: 100ms
      timeout: 3s
      retries: 2
  after_init:
    image: ` + appImg + `
    depends_on:
      init_fail:
        condition: service_completed_successfully
    command: ["lines", "nope"]
  after_hc:
    image: ` + appImg + `
    depends_on:
      bad_hc:
        condition: service_healthy
    command: ["lines", "nope"]
`
	if err := os.WriteFile(filepath.Join(failDir, "compose.yaml"), []byte(failYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	outInit, codeInit := call(failDir, "compose", "-p", "depfail", "up", "-d", "after_init")
	if codeInit == 0 || !strings.Contains(outInit, "exited with code 3") {
		t.Fatalf("expected service_completed_successfully failure, got %d: %s", codeInit, outInit)
	}
	outHC, codeHC := call(failDir, "compose", "-p", "depfail", "up", "-d", "after_hc")
	if codeHC == 0 || !strings.Contains(outHC, "unhealthy") {
		t.Fatalf("expected service_healthy failure, got %d: %s", codeHC, outHC)
	}
}

func TestComposeCLIAppContainerAutoLink(t *testing.T) {
	_, payload, _, _, call := composeHarness(t)
	reg := testregistry.New()
	t.Cleanup(reg.Close)

	base := "ac-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	srvID, cliID := base+"-srv", base+"-cli"

	fixtureImage(t, reg, "srv", payload, func(c *oci.AppConfig) {
		c.ID = srvID
		c.Cmd = []string{"tcp-serve", "127.0.0.1:$TEST_LISTEN", "$HOME/srv.ready"}
		c.Env["TEST_LISTEN"] = "${listen:echo}"
		c.Permissions = oci.Permissions{
			Sandbox:  oci.SandboxAppContainer,
			Network:  true,
			Services: []oci.Service{{Name: "echo", Port: 19450}},
		}
	})
	fixtureImage(t, reg, "cli", payload, func(c *oci.AppConfig) {
		c.ID = cliID
		c.Permissions = oci.Permissions{
			Sandbox: oci.SandboxAppContainer,
			Network: true,
		}
	})
	t.Cleanup(func() {
		_, _ = call(t.TempDir(), "compose", "-p", "aclink", "down", "-v")
		_ = appcontainer.DeleteProfile(srvID)
		_ = appcontainer.DeleteProfile(cliID)
	})

	projDir := t.TempDir()
	composeYAML := `
services:
  srv:
    image: ` + reg.Host() + `/app:srv
    healthcheck:
      test: ["CMD", "fixture.exe", "read-path", "$$HOME/srv.ready"]
      interval: 100ms
      timeout: 3s
      retries: 25
  client:
    image: ` + reg.Host() + `/app:cli
    depends_on:
      srv:
        condition: service_healthy
    command: ["tcp-ping", "127.0.0.1:$$SRV_PORT_19450_TCP_PORT"]
    x-quasidock:
      share: ["network"]
`
	if err := os.WriteFile(filepath.Join(projDir, "compose.yaml"), []byte(composeYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	out, code := call(projDir, "compose", "-p", "aclink", "up", "--no-color", "--abort-on-container-exit", "--exit-code-from", "client")
	if code != 0 || !strings.Contains(out, "echo") {
		t.Fatalf("AppContainer auto-link failed (%d):\n%s", code, out)
	}
}
