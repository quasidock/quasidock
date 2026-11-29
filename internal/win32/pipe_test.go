package win32_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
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
