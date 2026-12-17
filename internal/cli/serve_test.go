package cli

import (
	"archive/tar"
	"bufio"
	"bytes"
	stdcontext "context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quasidock/quasidock/internal/appcontainer"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/regkey"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/testregistry"
	"github.com/quasidock/quasidock/internal/win32"
)

func TestResolveServeEndpoint(t *testing.T) {
	p, u, err := resolveServeEndpoint(serveOptions{})
	if err != nil || p != `\\.\pipe\docker_engine` || u != `npipe:////./pipe/docker_engine` {
		t.Fatalf("default = (%q, %q, %v)", p, u, err)
	}
	p, u, err = resolveServeEndpoint(serveOptions{host: "npipe:////./pipe/custom"})
	if err != nil || p != `\\.\pipe\custom` || u != `npipe:////./pipe/custom` {
		t.Fatalf("-H = (%q, %q, %v)", p, u, err)
	}
	if _, _, err := resolveServeEndpoint(serveOptions{pipe: `\\.\pipe\a`, host: `\\.\pipe\b`}); err == nil {
		t.Fatal("accepted conflicting --pipe and --host")
	}
	if _, _, err := resolveServeEndpoint(serveOptions{pipe: "http://127.0.0.1:2375"}); err == nil {
		t.Fatal("accepted non-pipe endpoint")
	}
}

func TestServeConflictErrorWhenPipeInUse(t *testing.T) {
	ctx, _ := fixtureCLI(t)
	pipeName := fmt.Sprintf(`\\.\pipe\quasidock-busy-%d-%d`, os.Getpid(), time.Now().UnixNano())
	existing, err := win32.ListenPipe(pipeName)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = existing.Close() }()

	err = serveDockerPipe(stdcontext.Background(), ctx, pipeName, "npipe:////./pipe/busy", true, nil)
	if err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("expected conflict error, got %v", err)
	}
}

func TestServeOutputModes(t *testing.T) {
	reg := testregistry.New()
	t.Cleanup(reg.Close)
	_, layer := fixtureImage(t, reg, "1", make([]byte, 1<<20))

	for _, tc := range []struct {
		name   string
		file   bool
		append bool
	}{
		{name: "default"},
		{name: "log-file", file: true},
		{name: "log-file append", file: true, append: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var interrupted atomic.Bool
			registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/blobs/"+layer.Digest) && !interrupted.Swap(true) {
					// Force the registry client to log a retry after a partial download.
					w.Header().Set("Content-Length", fmt.Sprint(layer.Size))
					_, _ = w.Write(make([]byte, 1024))
					return
				}
				reg.Server.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(registry.Close)
			pullQuery := url.Values{"fromImage": {registry.Listener.Addr().String() + "/app"}, "tag": {"1"}}

			ctx, stdout := fixtureCLI(t)
			var stderr bytes.Buffer
			ctx.Stderr = &stderr
			pipeName := fmt.Sprintf(`\\.\pipe\quasidock-output-%d-%d`, os.Getpid(), time.Now().UnixNano())
			_, endpoint, err := win32.NormalizePipeEndpoint(pipeName)
			if err != nil {
				t.Fatal(err)
			}
			args := []string{"--verbose", "serve", "--pipe", pipeName}
			logDir := t.TempDir()
			logPath := filepath.Join(logDir, "serve log.txt")
			if tc.file {
				flagPath := logPath
				if !tc.append {
					t.Chdir(logDir)
					flagPath = filepath.Base(logPath)
				}
				args = append(args, "--log-file", flagPath)
			}
			const previous = "previous log entry\n"
			if tc.append {
				if err := os.WriteFile(logPath, []byte(previous), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			root := newRootCmd(ctx)
			root.SetArgs(args)
			serveCtx, cancel := stdcontext.WithCancel(stdcontext.Background())
			done := make(chan struct{})
			var serveErr error
			go func() {
				defer close(done)
				serveErr = root.ExecuteContext(serveCtx)
			}()
			stop := func() {
				cancel()
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("timed out stopping serve")
				}
			}
			t.Cleanup(stop)

			transport := &http.Transport{
				DialContext: func(_ stdcontext.Context, _, _ string) (net.Conn, error) {
					return win32.DialPipeMessage(pipeName, time.Now().Add(5*time.Second))
				},
			}
			t.Cleanup(transport.CloseIdleConnections)
			client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
			request := func(method, path string) string {
				t.Helper()
				req, err := http.NewRequest(method, "http://docker"+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("%s %s: HTTP %d, %q, %v", method, path, resp.StatusCode, body, err)
				}
				return string(body)
			}
			if got := request(http.MethodGet, "/_ping"); got != "OK" {
				t.Fatalf("ping = %q", got)
			}
			if got := request(http.MethodPost, "/images/create?"+pullQuery.Encode()); !strings.Contains(got, "Downloaded newer image") {
				t.Fatalf("pull = %s", got)
			}
			transport.CloseIdleConnections()
			stop()
			if serveErr != nil {
				t.Fatal(serveErr)
			}

			if tc.file {
				if stdout.Len() != 0 || stderr.Len() != 0 {
					t.Fatalf("console output: stdout %q, stderr %q", stdout, &stderr)
				}
			} else if stdout.String() != endpoint+"\n" || !strings.Contains(stderr.String(), "installed test.cli.fixture 1") {
				t.Fatalf("default output: stdout %q, stderr %q", stdout, &stderr)
			}
			if tc.file {
				renamed := logPath + ".closed"
				if err := os.Rename(logPath, renamed); err != nil {
					t.Fatalf("rename log after shutdown: %v", err)
				}
				data, err := os.ReadFile(renamed)
				if err != nil {
					t.Fatal(err)
				}
				prefix := endpoint + "\n"
				if tc.append {
					prefix = previous + prefix
				}
				log := string(data)
				if !strings.HasPrefix(log, prefix) || !strings.Contains(log, "downloading "+layer.Digest) ||
					!strings.Contains(log, "resuming "+oci.ShortDigest(layer.Digest)) || !strings.Contains(log, "installed test.cli.fixture 1") {
					t.Fatalf("log = %q", log)
				}
			}
		})
	}
}

func TestServeStop(t *testing.T) {
	ctx, _ := fixtureCLI(t)
	pipeName := fmt.Sprintf(`\\.\pipe\quasidock-stop-%d-%d`, os.Getpid(), time.Now().UnixNano())

	if code, err := Dispatch(ctx, []string{"serve", "stop", "--pipe", pipeName}); code != 1 || err == nil || !strings.Contains(err.Error(), "no quasidock serve is running") {
		t.Fatalf("stop without server: code %d, error %v", code, err)
	}

	serveCtx, _ := fixtureCLI(t)
	root := newRootCmd(serveCtx)
	root.SetArgs([]string{"serve", "--pipe", pipeName})
	parent, cancel := stdcontext.WithCancel(stdcontext.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(parent) }()

	for deadline := time.Now().Add(10 * time.Second); !serveRunning(pipeName); {
		select {
		case err := <-done:
			t.Fatalf("serve exited before listening: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("serve did not start listening")
		}
	}

	code, err := Dispatch(ctx, []string{"serve", "stop", "--pipe", pipeName})
	if code != 0 || err != nil {
		t.Fatalf("stop: code %d, error %v", code, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve after stop: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not exit after stop")
	}
	if serveRunning(pipeName) {
		t.Fatal("stop event outlived the server")
	}
	if _, err := win32.DialPipe(pipeName, time.Now().Add(100*time.Millisecond)); err == nil {
		t.Fatal("pipe still accepts connections after stop")
	}
}

func TestServeBackground(t *testing.T) {
	binary, _, _ := buildContainerTestBinaries(t)
	home := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "serve.log")
	pipeName := fmt.Sprintf(`\\.\pipe\quasidock-background-%d-%d`, os.Getpid(), time.Now().UnixNano())
	_, endpoint, err := win32.NormalizePipeEndpoint(pipeName)
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		c := exec.Command(binary, args...)
		c.Env = append(os.Environ(), "QUASIDOCK_HOME="+home)
		var out bytes.Buffer
		c.Stdout, c.Stderr = &out, &out
		err := c.Run()
		return out.String(), err
	}
	t.Cleanup(func() { _, _ = run("serve", "stop", "--pipe", pipeName) })

	out, err := run("serve", "--background", "--pipe", pipeName, "--log-file", logPath)
	if err != nil || out != endpoint+"\n" {
		t.Fatalf("background start: %v %q", err, out)
	}
	conn, err := win32.DialPipeMessage(pipeName, time.Now().Add(5*time.Second))
	if err != nil {
		t.Fatalf("background server not reachable: %v", err)
	}
	_ = conn.Close()

	if out, err := run("serve", "--background", "--pipe", pipeName); err == nil || !strings.Contains(out, "already running") {
		t.Fatalf("second background start: %v %q", err, out)
	}

	if out, err := run("serve", "stop", "--pipe", pipeName); err != nil || out != "stopped "+endpoint+"\n" {
		t.Fatalf("stop: %v %q", err, out)
	}
	if _, err := win32.DialPipe(pipeName, time.Now().Add(100*time.Millisecond)); err == nil {
		t.Fatal("pipe still accepts connections after stop")
	}
	if data, err := os.ReadFile(logPath); err != nil || !strings.HasPrefix(string(data), endpoint+"\n") {
		t.Fatalf("log = %q, %v", data, err)
	}
}

func TestServeLogFileErrors(t *testing.T) {
	ctx, stdout := fixtureCLI(t)
	logDir := t.TempDir()
	pipeName := fmt.Sprintf(`\\.\pipe\quasidock-log-errors-%d-%d`, os.Getpid(), time.Now().UnixNano())
	for _, logPath := range []string{"", logDir, filepath.Join(logDir, "missing", "serve.log")} {
		code, err := Dispatch(ctx, []string{"serve", "--pipe", pipeName, "--log-file", logPath})
		if code != 1 || err == nil || !(strings.Contains(err.Error(), "--log-file") || strings.Contains(err.Error(), "opening serve log")) {
			t.Fatalf("log file %q: code %d, error %v", logPath, code, err)
		}
	}

	logPath := filepath.Join(logDir, "serve.log")
	if code, err := Dispatch(ctx, []string{"serve", "--pipe", "invalid", "--log-file", logPath}); code != 1 || err == nil {
		t.Fatalf("invalid endpoint: code %d, error %v", code, err)
	}
	if _, err := os.Stat(logPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("log file stat after endpoint error: %v", err)
	}

	listener, err := win32.ListenPipe(pipeName)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	code, err := Dispatch(ctx, []string{"serve", "--pipe", pipeName, "--log-file", logPath})
	if code != 1 || err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("busy pipe: code %d, error %v", code, err)
	}
	data, readErr := os.ReadFile(logPath)
	if readErr != nil || string(data) != fmt.Sprintf("error: %v\n", err) || stdout.Len() != 0 {
		t.Fatalf("busy pipe output: stdout %q, log %q, error %v", stdout, data, readErr)
	}
}

func startQuasidockServeProcess(t *testing.T, binary, home, ledger, pipeName string, allowLow bool) (*exec.Cmd, *http.Client, func()) {
	t.Helper()
	args := []string{"serve", "--pipe", pipeName}
	if !allowLow {
		args = append(args, "--low-integrity=false")
	}
	cmd := exec.Command(binary, args...)
	cmd.Env = append(os.Environ(), "QUASIDOCK_HOME="+home, "QUASIDOCK_GRANTS_KEY="+ledger)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	readyLine := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		readyLine <- strings.TrimSpace(line)
	}()

	select {
	case line := <-readyLine:
		if !strings.HasPrefix(line, "npipe:////./pipe/") {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("serve did not print npipe URL: %q (stderr: %s)", line, stderr.String())
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("serve timed out waiting for readiness (stderr: %s)", stderr.String())
	}

	transport := &http.Transport{
		DialContext: func(_ stdcontext.Context, _, _ string) (net.Conn, error) {
			return win32.DialPipeMessage(pipeName, time.Now().Add(5*time.Second))
		},
	}
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	stop := func() {
		transport.CloseIdleConnections()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}
	t.Cleanup(stop)
	return cmd, client, stop
}

func readDockerMultiplexed(r io.Reader) (stdout, stderr []byte, err error) {
	var hdr [8]byte
	for {
		_, err := io.ReadFull(r, hdr[:])
		if errors.Is(err, io.EOF) {
			return stdout, stderr, nil
		}
		if err != nil {
			return stdout, stderr, err
		}
		size := binary.BigEndian.Uint32(hdr[4:8])
		payload := make([]byte, size)
		if _, err := io.ReadFull(r, payload); err != nil {
			return stdout, stderr, err
		}
		switch hdr[0] {
		case 1:
			stdout = append(stdout, payload...)
		case 2:
			stderr = append(stderr, payload...)
		}
	}
}

// TestDockerNamedPipeEndToEnd exercises real live container lifecycle, logs,
// pre-start attach with CloseWrite, exec (detached + hijacked stdout/stderr),
// wait, top, stats, archive cp, and sandboxed container access (low & appcontainer)
// against a real `quasidock serve` named pipe process.
func TestDockerNamedPipeEndToEnd(t *testing.T) {
	binary, payload, _ := buildContainerTestBinaries(t)
	home := t.TempDir()
	ledger := `Software\Quasidock\Tests\DockerPipe` + fmt.Sprint(time.Now().UnixNano())
	t.Cleanup(func() {
		k := regkey.Key{Handle: win32.HKEY_CURRENT_USER}
		_ = k.DeleteTree(ledger)
	})

	reg := testregistry.New()
	t.Cleanup(reg.Close)
	appID := "pipe-fixture-" + fmt.Sprint(time.Now().UnixNano())
	fixtureImage(t, reg, "1", payload, func(c *oci.AppConfig) {
		c.ID = appID
		c.Permissions.Sandbox = oci.SandboxLow
	})
	t.Cleanup(func() { _ = appcontainer.DeleteProfile(appID) })
	imgRef := reg.Host() + "/app:1"

	callCLI := func(args ...string) (string, int) {
		t.Helper()
		cctx, cancel := stdcontext.WithTimeout(stdcontext.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(cctx, binary, args...)
		cmd.Env = append(os.Environ(), "QUASIDOCK_HOME="+home, "QUASIDOCK_GRANTS_KEY="+ledger)
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err := cmd.Run()
		if err == nil {
			return out.String(), 0
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return out.String() + errOut.String(), ee.ExitCode()
		}
		t.Fatalf("CLI %v: %v (%s)", args, err, errOut.String())
		return "", 1
	}
	t.Cleanup(func() {
		st, err := store.Open(home, false, ledger)
		if err == nil {
			all, _ := st.ListContainers(true)
			for _, c := range all {
				_, _ = callCLI("rm", "-f", c.ID)
			}
			entries, _ := os.ReadDir(st.Path("deploy"))
			for _, entry := range entries {
				if entry.IsDir() {
					_, _ = st.DeleteDeployment("sha256:" + entry.Name())
				}
			}
		}
		_, _ = callCLI("repair")
	})

	if out, code := callCLI("pull", imgRef); code != 0 {
		t.Fatalf("pull: %d %s", code, out)
	}

	pipeName := fmt.Sprintf(`\\.\pipe\quasidock-e2e-%d-%d`, os.Getpid(), time.Now().UnixNano())
	_, client, stopServer := startQuasidockServeProcess(t, binary, home, ledger, pipeName, true)

	type apiResponse struct {
		StatusCode int
		Header     http.Header
	}
	apiReq := func(method, path string, body any) (apiResponse, []byte) {
		t.Helper()
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, "http://docker"+path, r)
		if err != nil {
			t.Fatal(err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		data, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return apiResponse{StatusCode: resp.StatusCode, Header: resp.Header}, data
	}

	// 1. Live container lifecycle: create -> start -> top -> stats -> pause -> unpause -> exec -> archive -> stop -> rm
	resp, data := apiReq(http.MethodPost, "/v1.47/containers/create?name=live-ctr", map[string]any{
		"Image": imgRef,
		"Cmd":   []string{"hold-path", `$HOME\ready`},
		"Labels": map[string]string{
			"traefik.enable": "true",
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create live-ctr: %d %s", resp.StatusCode, data)
	}
	var created struct{ Id string }
	_ = json.Unmarshal(data, &created)

	resp, data = apiReq(http.MethodPost, "/v1.47/containers/"+created.Id+"/start", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("start: %d %s", resp.StatusCode, data)
	}
	// Starting again returns 304 Not Modified.
	resp, _ = apiReq(http.MethodPost, "/v1.47/containers/"+created.Id+"/start", nil)
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("second start = %d, want 304", resp.StatusCode)
	}

	// Top & one-shot stats
	resp, data = apiReq(http.MethodGet, "/v1.47/containers/"+created.Id+"/top", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), "fixture.exe") {
		t.Fatalf("top = %d %s", resp.StatusCode, data)
	}
	resp, data = apiReq(http.MethodGet, "/v1.47/containers/"+created.Id+"/stats?stream=0", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"pids_stats"`) {
		t.Fatalf("stats = %d %s", resp.StatusCode, data)
	}

	// Exec: hijacked stdout + stderr multiplexed frames + non-zero exit code inspection.
	resp, data = apiReq(http.MethodPost, "/v1.47/containers/"+created.Id+"/exec", map[string]any{
		"AttachStdout": true,
		"AttachStderr": true,
		"Cmd":          []string{"fixture.exe", "stdio-split", "out-hello", "err-world", "7"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("exec create = %d %s", resp.StatusCode, data)
	}
	var execCreated struct{ Id string }
	_ = json.Unmarshal(data, &execCreated)

	hjConn, err := win32.DialPipeMessage(pipeName, time.Now().Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	execBody := `{"Detach":false,"Tty":false}`
	_, err = fmt.Fprintf(hjConn,
		"POST /v1.47/exec/%s/start HTTP/1.1\r\nHost: docker\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n%s",
		execCreated.Id, len(execBody), execBody)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(hjConn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101 UPGRADED") {
		t.Fatalf("exec start status = %q, %v", statusLine, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
	}
	exOut, exErr, err := readDockerMultiplexed(br)
	_ = hjConn.Close()
	if err != nil {
		t.Fatalf("read exec multiplexed: %v", err)
	}
	if string(exOut) != "out-hello" || string(exErr) != "err-world" {
		t.Fatalf("exec output = (out:%q, err:%q)", exOut, exErr)
	}
	resp, data = apiReq(http.MethodGet, "/v1.47/exec/"+execCreated.Id+"/json", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("exec inspect = %d %s", resp.StatusCode, data)
	}
	var exInspect struct {
		Running  bool `json:"Running"`
		ExitCode *int `json:"ExitCode"`
	}
	_ = json.Unmarshal(data, &exInspect)
	if exInspect.Running || exInspect.ExitCode == nil || *exInspect.ExitCode != 7 {
		t.Fatalf("exec inspect = %+v, want Running=false ExitCode=7", exInspect)
	}

	// Interactive exec with stdin + CloseWrite() half-close
	resp, data = apiReq(http.MethodPost, "/v1.47/containers/"+created.Id+"/exec", map[string]any{
		"AttachStdin":  true,
		"AttachStdout": true,
		"AttachStderr": true,
		"Cmd":          []string{"fixture.exe", "stdin"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("exec stdin create = %d %s", resp.StatusCode, data)
	}
	var execStdin struct{ Id string }
	_ = json.Unmarshal(data, &execStdin)
	exConn, err := win32.DialPipeMessage(pipeName, time.Now().Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(exConn,
		"POST /v1.47/exec/%s/start HTTP/1.1\r\nHost: docker\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n%s",
		execStdin.Id, len(execBody), execBody)
	if err != nil {
		t.Fatal(err)
	}
	exBR := bufio.NewReader(exConn)
	exStatus, err := exBR.ReadString('\n')
	if err != nil || !strings.Contains(exStatus, "101 UPGRADED") {
		t.Fatalf("exec stdin status = %q, %v", exStatus, err)
	}
	for {
		line, err := exBR.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
	}
	if _, err := io.WriteString(exConn, "exec-stdin-ok"); err != nil {
		t.Fatal(err)
	}
	if err := exConn.CloseWrite(); err != nil {
		t.Fatalf("exec CloseWrite: %v", err)
	}
	exInOut, _, err := readDockerMultiplexed(exBR)
	_ = exConn.Close()
	if err != nil || string(exInOut) != "exec-stdin-ok" {
		t.Fatalf("exec stdin echo = %q, %v", exInOut, err)
	}

	// Archive PUT + GET (docker cp over API) + /changes diff
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	fileBytes := []byte("hello-archive")
	_ = tw.WriteHeader(&tar.Header{Name: "copied.txt", Mode: 0o644, Size: int64(len(fileBytes)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(fileBytes)
	_ = tw.Close()
	putReq, _ := http.NewRequest(http.MethodPut, "http://docker/v1.47/containers/"+created.Id+"/archive?path=/", bytes.NewReader(tarBuf.Bytes()))
	putResp, err := client.Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	putData, _ := io.ReadAll(putResp.Body)
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("archive PUT = %d %s", putResp.StatusCode, putData)
	}
	getResp, err := client.Get("http://docker/v1.47/containers/" + created.Id + "/archive?path=/copied.txt")
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(getResp.Body)
	hdr, err := tr.Next()
	if err != nil {
		t.Fatalf("archive GET tar: %v", err)
	}
	gotArchive, _ := io.ReadAll(tr)
	_ = getResp.Body.Close()
	if hdr.Name != "copied.txt" || string(gotArchive) != "hello-archive" {
		t.Fatalf("archive GET = (%q, %q)", hdr.Name, gotArchive)
	}
	resp, data = apiReq(http.MethodGet, "/v1.47/containers/"+created.Id+"/changes", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), "copied.txt") {
		t.Fatalf("changes = %d %s", resp.StatusCode, data)
	}

	// Pause, unpause, stop, delete
	resp, data = apiReq(http.MethodPost, "/v1.47/containers/"+created.Id+"/pause", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("pause = %d %s", resp.StatusCode, data)
	}
	resp, data = apiReq(http.MethodPost, "/v1.47/containers/"+created.Id+"/unpause", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("unpause = %d %s", resp.StatusCode, data)
	}
	resp, data = apiReq(http.MethodPost, "/v1.47/containers/"+created.Id+"/stop?t=1", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("stop = %d %s", resp.StatusCode, data)
	}
	resp, _ = apiReq(http.MethodPost, "/v1.47/containers/"+created.Id+"/stop?t=1", nil)
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("second stop = %d, want 304", resp.StatusCode)
	}
	resp, data = apiReq(http.MethodDelete, "/v1.47/containers/"+created.Id, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete = %d %s", resp.StatusCode, data)
	}

	// 2. Pre-start attach + stdin CloseWrite + wait + logs (docker run -i flow).
	resp, data = apiReq(http.MethodPost, "/v1.47/containers/create?name=stdin-ctr", map[string]any{
		"Image":       imgRef,
		"Cmd":         []string{"stdin"},
		"OpenStdin":   true,
		"AttachStdin": true,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create stdin-ctr: %d %s", resp.StatusCode, data)
	}
	var stdinCtr struct{ Id string }
	_ = json.Unmarshal(data, &stdinCtr)

	attConn, err := win32.DialPipeMessage(pipeName, time.Now().Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(attConn,
		"POST /v1.47/containers/%s/attach?stream=1&stdin=1&stdout=1&stderr=1 HTTP/1.1\r\nHost: docker\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n",
		stdinCtr.Id)
	if err != nil {
		t.Fatal(err)
	}
	attBR := bufio.NewReader(attConn)
	attStatus, err := attBR.ReadString('\n')
	if err != nil || !strings.Contains(attStatus, "101 UPGRADED") {
		t.Fatalf("attach status = %q, %v", attStatus, err)
	}
	for {
		line, err := attBR.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
	}
	// Start after attach is registered, then send stdin + CloseWrite() half-close!
	resp, data = apiReq(http.MethodPost, "/v1.47/containers/"+stdinCtr.Id+"/start", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("start stdin-ctr = %d %s", resp.StatusCode, data)
	}
	if _, err := io.WriteString(attConn, "from-docker-pipe"); err != nil {
		t.Fatal(err)
	}
	if err := attConn.CloseWrite(); err != nil {
		t.Fatalf("attach CloseWrite: %v", err)
	}
	attOut, _, err := readDockerMultiplexed(attBR)
	_ = attConn.Close()
	if err != nil {
		t.Fatalf("read attach multiplexed: %v", err)
	}
	if !strings.Contains(string(attOut), "from-docker-pipe") {
		_, inspData := apiReq(http.MethodGet, "/v1.47/containers/"+stdinCtr.Id+"/json", nil)
		t.Fatalf("attach stdout = %q, want to contain from-docker-pipe; inspect=%s", attOut, inspData)
	}

	// Wait returns exit code 0, and GET /logs returns multiplexed frame with output.
	resp, data = apiReq(http.MethodPost, "/v1.47/containers/"+stdinCtr.Id+"/wait?condition=not-running", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"StatusCode":0`) {
		t.Fatalf("wait = %d %s", resp.StatusCode, data)
	}
	logsResp, err := client.Get("http://docker/v1.47/containers/" + stdinCtr.Id + "/logs?stdout=1&timestamps=1")
	if err != nil {
		t.Fatal(err)
	}
	logOut, _, err := readDockerMultiplexed(logsResp.Body)
	_ = logsResp.Body.Close()
	if err != nil || !strings.Contains(string(logOut), "from-docker-pipe") {
		t.Fatalf("logs = %q %v", logOut, err)
	}
	_, _ = apiReq(http.MethodDelete, "/v1.47/containers/"+stdinCtr.Id, nil)

	// 3. Sandboxed container named-pipe access tests!
	// 3a. --sandbox=low succeeds by default (--low-integrity=true).
	if out, code := callCLI("run", "--rm", "--sandbox=low", imgRef, "fixture.exe", "pipe-ping", pipeName); code != 0 || !strings.Contains(out, "200 OK") {
		t.Fatalf("low sandbox pipe-ping failed: code=%d out=%q", code, out)
	}
	// 3b. --sandbox=appcontainer WITHOUT npipe mount is DENIED access.
	if out, code := callCLI("run", "--rm", "--sandbox=appcontainer", imgRef, "fixture.exe", "pipe-ping", pipeName); code == 0 {
		t.Fatalf("appcontainer WITHOUT npipe mount unexpectedly succeeded: %q", out)
	}
	// 3c. --sandbox=appcontainer WITH -v npipe mount SUCCEEDS!
	if out, code := callCLI("run", "--rm", "--sandbox=appcontainer", "-v", pipeName+":"+pipeName, imgRef, "fixture.exe", "pipe-ping", pipeName); code != 0 || !strings.Contains(out, "200 OK") {
		t.Fatalf("appcontainer WITH -v npipe mount failed: code=%d out=%q", code, out)
	}
	// 3d. --sandbox=appcontainer WITH --mount type=npipe ALSO writes private data cleanly
	//     and supports diff/cp/rm without treating npipe as a filesystem mount.
	if out, code := callCLI("run", "--name", "npipe-private", "--sandbox=appcontainer", "--mount", "type=npipe,source="+pipeName+",target="+pipeName, imgRef, "fixture.exe", "write", "ac-private"); code != 0 {
		t.Fatalf("appcontainer npipe-only write private data failed: code=%d out=%q", code, out)
	}
	if out, code := callCLI("diff", "npipe-private"); code != 0 || !strings.Contains(out, "saved.txt") {
		t.Fatalf("diff on npipe-only container failed: code=%d out=%q", code, out)
	}
	if out, code := callCLI("rm", "npipe-private"); code != 0 {
		t.Fatalf("rm on npipe-only container failed: code=%d out=%q", code, out)
	}

	// 4. Restart server with --low-integrity=false:
	//    --sandbox=low must be REJECTED, while --sandbox=appcontainer with npipe mount STILL SUCCEEDS!
	stopServer()
	pipeRestricted := fmt.Sprintf(`\\.\pipe\quasidock-restricted-%d-%d`, os.Getpid(), time.Now().UnixNano())
	startQuasidockServeProcess(t, binary, home, ledger, pipeRestricted, false)

	if out, code := callCLI("run", "--rm", "--sandbox=low", imgRef, "fixture.exe", "pipe-ping", pipeRestricted); code == 0 && strings.Contains(out, "200 OK") {
		t.Fatalf("low sandbox unexpectedly succeeded with --low-integrity=false: %q", out)
	}
	if out, code := callCLI("run", "--rm", "--sandbox=appcontainer", "-v", pipeRestricted+":"+pipeRestricted, imgRef, "fixture.exe", "pipe-ping", pipeRestricted); code != 0 || !strings.Contains(out, "200 OK") {
		t.Fatalf("appcontainer with npipe mount failed under --low-integrity=false: code=%d out=%q", code, out)
	}
}
