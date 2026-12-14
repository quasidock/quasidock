package win32_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quasidock/quasidock/internal/win32"
)

func TestPrivatePipeStreamsAndCancellation(t *testing.T) {
	name := fmt.Sprintf(`\\.\pipe\quasidock-test-%d-%d`, os.Getpid(), time.Now().UnixNano())
	l, err := win32.ListenPipe(name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if other, err := win32.ListenPipe(name); err == nil {
		_ = other.Close()
		t.Fatal("allowed duplicate listener")
	}
	server := make(chan error, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			server <- err
			return
		}
		defer func() { _ = c.Close() }()
		if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			server <- err
			return
		}
		_, err = io.Copy(c, io.LimitReader(c, 1024*1024))
		server <- err
	}()
	c, err := win32.DialPipe(name, time.Now().Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("x"), 1024*1024)
	written := make(chan error, 1)
	go func() { _, err := c.Write(payload); written <- err }()
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatal(err)
	}
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	if err := <-server; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("corrupt pipe stream")
	}
	go func() {
		file, err := l.Accept()
		if file != nil {
			_ = file.Close()
		}
		server <- err
	}()
	_ = l.Close()
	select {
	case err := <-server:
		if err == nil {
			t.Fatal("closed accept succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not cancel Accept")
	}
}

func dialPipePair(t *testing.T) (srv, cli *win32.Pipe) {
	t.Helper()
	name := fmt.Sprintf(`\\.\pipe\quasidock-test-%d-%d`, os.Getpid(), time.Now().UnixNano())
	l, err := win32.ListenPipe(name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()

	accepted := make(chan *win32.Pipe, 1)
	acceptErr := make(chan error, 1)
	go func() {
		p, err := l.Accept()
		if err != nil {
			acceptErr <- err
			return
		}
		accepted <- p
	}()

	cli, err = win32.DialPipe(name, time.Now().Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })

	select {
	case srv = <-accepted:
		t.Cleanup(func() { _ = srv.Close() })
		return srv, cli
	case err := <-acceptErr:
		t.Fatal(err)
		return nil, nil
	case <-time.After(5 * time.Second):
		t.Fatal("Accept timed out")
		return nil, nil
	}
}

func TestPipeDeadlinesFdAndEOF(t *testing.T) {
	srv, cli := dialPipePair(t)

	pid := win32.GetCurrentProcessId()
	if got, err := win32.PipeClientProcessID(srv.Fd()); err != nil || got != pid {
		t.Fatalf("PipeClientProcessID = (%d, %v), want (%d, nil)", got, err, pid)
	}
	if got, err := win32.PipeServerProcessID(cli.Fd()); err != nil || got != pid {
		t.Fatalf("PipeServerProcessID = (%d, %v), want (%d, nil)", got, err, pid)
	}

	if err := cli.SetReadDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var buf [64]byte
	if _, err := cli.Read(buf[:]); !errors.Is(err, os.ErrDeadlineExceeded) || !os.IsTimeout(err) {
		t.Fatalf("read timeout = %v, want os.ErrDeadlineExceeded", err)
	}
	if _, err := cli.Write([]byte("alive")); err != nil {
		t.Fatalf("write after read timeout failed: %v", err)
	}
	if _, err := io.ReadFull(srv, buf[:5]); err != nil || string(buf[:5]) != "alive" {
		t.Fatalf("server read = %q, %v", buf[:5], err)
	}

	if err := cli.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Read(buf[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("past read deadline = %v, want os.ErrDeadlineExceeded", err)
	}
	if err := cli.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Write([]byte("resumed")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(cli, buf[:7]); err != nil || string(buf[:7]) != "resumed" {
		t.Fatalf("resumed read = %q, %v", buf[:7], err)
	}

	if _, err := srv.Write([]byte("tail")); err != nil {
		t.Fatal(err)
	}
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(cli, buf[:4]); err != nil || string(buf[:4]) != "tail" {
		t.Fatalf("tail read = %q, %v", buf[:4], err)
	}
	if n, err := cli.Read(buf[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("EOF read = (%d, %v), want (0, io.EOF)", n, err)
	}
}

func TestPipeWriteDeadlineAndCloseCancellation(t *testing.T) {
	srv, cli := dialPipePair(t)

	if err := cli.SetWriteDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	writeErr := make(chan error, 1)
	go func() {
		_, err := cli.Write(bytes.Repeat([]byte("w"), 256*1024))
		writeErr <- err
	}()

	// A blocked write must not block concurrent reads on the opposite direction.
	if _, err := srv.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	var ping [4]byte
	if _, err := io.ReadFull(cli, ping[:]); err != nil || string(ping[:]) != "ping" {
		t.Fatalf("concurrent read during blocked write = %q, %v", ping[:], err)
	}
	select {
	case err := <-writeErr:
		if !errors.Is(err, os.ErrDeadlineExceeded) || !os.IsTimeout(err) {
			t.Fatalf("write timeout = %v, want os.ErrDeadlineExceeded", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("write deadline did not cancel blocked Write")
	}

	// Reset and verify Close cancels concurrent blocked Read and Write.
	srv2, cli2 := dialPipePair(t)
	defer func() { _ = srv2.Close() }()
	readErr := make(chan error, 1)
	writeErr2 := make(chan error, 1)
	go func() {
		var b [16]byte
		_, err := cli2.Read(b[:])
		readErr <- err
	}()
	go func() {
		_, err := cli2.Write(bytes.Repeat([]byte("z"), 256*1024))
		writeErr2 <- err
	}()

	time.Sleep(30 * time.Millisecond)
	if err := cli2.Close(); err != nil {
		t.Fatal(err)
	}
	for name, ch := range map[string]chan error{"Read": readErr, "Write": writeErr2} {
		select {
		case err := <-ch:
			if !errors.Is(err, os.ErrClosed) {
				t.Fatalf("%s after Close = %v, want os.ErrClosed", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("Close did not cancel blocked %s", name)
		}
	}
	if cli2.Fd() != uintptr(win32.INVALID_HANDLE_VALUE) {
		t.Fatalf("closed Fd = %v, want INVALID_HANDLE_VALUE", cli2.Fd())
	}
	if err := cli2.SetDeadline(time.Now()); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("SetDeadline on closed pipe = %v, want os.ErrClosed", err)
	}
	if err := cli2.Close(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("second Close = %v, want os.ErrClosed", err)
	}
}

func TestNormalizePipeEndpoint(t *testing.T) {
	cases := []struct {
		raw      string
		wantPath string
		wantURL  string
	}{
		{`\\.\pipe\docker_engine`, `\\.\pipe\docker_engine`, `npipe:////./pipe/docker_engine`},
		{`//./pipe/docker_engine`, `\\.\pipe\docker_engine`, `npipe:////./pipe/docker_engine`},
		{`npipe:////./pipe/docker_engine`, `\\.\pipe\docker_engine`, `npipe:////./pipe/docker_engine`},
		{`npipe://\\.\pipe\quasidock_custom`, `\\.\pipe\quasidock_custom`, `npipe:////./pipe/quasidock_custom`},
		{`//./pipe/sub/name`, `\\.\pipe\sub\name`, `npipe:////./pipe/sub/name`},
	}
	for _, tc := range cases {
		p, u, err := win32.NormalizePipeEndpoint(tc.raw)
		if err != nil || p != tc.wantPath || u != tc.wantURL {
			t.Fatalf("NormalizePipeEndpoint(%q) = (%q, %q, %v), want (%q, %q, nil)", tc.raw, p, u, err, tc.wantPath, tc.wantURL)
		}
	}
	for _, bad := range []string{
		"",
		`\\otherhost\pipe\docker_engine`,
		`\\.\pipe\`,
		`\\.\pipe\..\escape`,
		`\\.\pipe\bad*name`,
		`http://127.0.0.1:2375`,
		"\\\\.\\pipe\\bad\x00name",
	} {
		if p, u, err := win32.NormalizePipeEndpoint(bad); err == nil {
			t.Fatalf("NormalizePipeEndpoint(%q) unexpectedly succeeded: (%q, %q)", bad, p, u)
		}
	}
}

func TestPipeMessageModeCloseWriteAndHTTP(t *testing.T) {
	name := fmt.Sprintf(`\\.\pipe\quasidock-msg-%d-%d`, os.Getpid(), time.Now().UnixNano())
	l, err := win32.ListenPipeWithConfig(name, win32.PipeConfig{
		AllowLowIntegrity: true,
		MessageMode:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()

	// Verify large message partial reads (ERROR_MORE_DATA) and CloseWrite EOF half-close.
	srvDone := make(chan error, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			srvDone <- err
			return
		}
		defer func() { _ = conn.Close() }()
		var received bytes.Buffer
		small := make([]byte, 137)
		for {
			n, err := conn.Read(small)
			if n > 0 {
				received.Write(small[:n])
			}
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				srvDone <- err
				return
			}
		}
		if _, err := conn.Write(received.Bytes()); err != nil {
			srvDone <- err
			return
		}
		srvDone <- conn.CloseWrite()
	}()

	cli, err := win32.DialPipeMessage(name, time.Now().Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("abc123"), 4096)
	if _, err := cli.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := cli.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	echoed, err := io.ReadAll(cli)
	_ = cli.Close()
	if err != nil {
		t.Fatalf("ReadAll after CloseWrite: %v", err)
	}
	if err := <-srvDone; err != nil {
		t.Fatalf("server: %v", err)
	}
	if !bytes.Equal(echoed, payload) {
		t.Fatalf("echo length = %d, want %d", len(echoed), len(payload))
	}

	// Verify net/http.Server + http.Hijacker over PipeListener.NetListener().
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_ping", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	})
	mux.HandleFunc("POST /hijack", func(w http.ResponseWriter, _ *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = rw.WriteString("HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		_ = rw.Flush()
		data, _ := io.ReadAll(rw)
		_, _ = rw.WriteString("echo:" + string(data))
		_ = rw.Flush()
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(l.NetListener()) }()
	defer func() { _ = srv.Close() }()

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				return win32.DialPipeMessage(name, time.Now().Add(5*time.Second))
			},
		},
	}
	resp, err := client.Get("http://docker/_ping")
	if err != nil {
		t.Fatalf("HTTP GET over pipe: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "OK" {
		t.Fatalf("GET /_ping = %d %q", resp.StatusCode, body)
	}

	// Raw hijack test with CloseWrite() half-close.
	hjConn, err := win32.DialPipeMessage(name, time.Now().Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hjConn.Close() }()
	_, err = io.WriteString(hjConn, "POST /hijack HTTP/1.1\r\nHost: docker\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\nhello-stdin")
	if err != nil {
		t.Fatal(err)
	}
	if err := hjConn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(hjConn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101 UPGRADED") {
		t.Fatalf("hijack status = %q, %v", statusLine, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("hijack headers: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}
	got, err := io.ReadAll(br)
	if err != nil || string(got) != "echo:hello-stdin" {
		t.Fatalf("hijack body = %q, %v", got, err)
	}
}

func TestPipeReadSurvivesLockedThreadExit(t *testing.T) {
	srv, cli := dialPipePair(t)

	type readResult struct {
		data string
		err  error
	}
	readDone := make(chan readResult, 1)
	go func() {
		buf := make([]byte, 32)
		n, err := cli.Read(buf)
		readDone <- readResult{data: string(buf[:n]), err: err}
	}()

	time.Sleep(30 * time.Millisecond)
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Exit without UnlockOSThread so the Go runtime terminates the OS thread.
			runtime.LockOSThread()
		}()
	}
	wg.Wait()
	time.Sleep(30 * time.Millisecond)

	if _, err := srv.Write([]byte("survives")); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-readDone:
		if res.err != nil || res.data != "survives" {
			t.Fatalf("Read after locked thread exits = (%q, %v), want (%q, nil)", res.data, res.err, "survives")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Read timed out waiting for peer write")
	}
}
