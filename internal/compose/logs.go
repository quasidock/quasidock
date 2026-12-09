package compose

import (
	"bytes"
	stdcontext "context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/quasidock/quasidock/internal/containerlog"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/win32"
)

// LogOptions configures `compose logs` and foreground `compose up` log streaming.
type LogOptions struct {
	Services    []string
	Follow      bool
	Tail        int
	Timestamps  bool
	Since       *time.Time
	Until       *time.Time
	NoColor     bool
	NoLogPrefix bool
}

// LogTarget pairs a container record with the display label shown in log prefixes.
type LogTarget struct {
	Container store.ContainerRecord
	Label     string
}

var logColorPalette = []string{
	"\x1b[36m", // cyan
	"\x1b[33m", // yellow
	"\x1b[32m", // green
	"\x1b[35m", // magenta
	"\x1b[34m", // blue
	"\x1b[96m", // bright cyan
}

const ansiReset = "\x1b[0m"

// StreamProjectLogs concurrently tails and multiplexes logs from targets to out.
func StreamProjectLogs(ctx stdcontext.Context, qdCtx *context.Context, targets []LogTarget, opts LogOptions, out, warnings io.Writer) error {
	if len(targets) == 0 {
		return nil
	}
	if out == nil {
		out = io.Discard
	}
	if warnings == nil {
		warnings = io.Discard
	}
	if ctx == nil {
		ctx = stdcontext.Background()
	}

	maxWidth := 0
	for _, t := range targets {
		if len(t.Label) > maxWidth {
			maxWidth = len(t.Label)
		}
	}

	useColor := !opts.NoColor && !opts.NoLogPrefix && isConsoleWriter(out)
	var outMu sync.Mutex

	streamOpts := containerlog.StreamOptions{
		Tail:       opts.Tail,
		Follow:     opts.Follow,
		Timestamps: opts.Timestamps,
		Since:      opts.Since,
		Until:      opts.Until,
	}

	var wg sync.WaitGroup
	errCh := make(chan error, len(targets))

	for i, target := range targets {
		target := target
		var prefix string
		if !opts.NoLogPrefix {
			label := fmt.Sprintf("%-*s | ", maxWidth, target.Label)
			if useColor {
				color := logColorPalette[i%len(logColorPalette)]
				prefix = color + label + ansiReset
			} else {
				prefix = label
			}
		}

		pw := &linePrefixWriter{
			mu:     &outMu,
			out:    out,
			prefix: prefix,
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { _ = pw.Flush() }()
			running := func() bool {
				return qdCtx.Store.IsContainerRunning(target.Container.ID)
			}
			err := containerlog.StreamLogs(ctx, target.Container.LogPath, running, streamOpts, pw, warnings, 50*time.Millisecond)
			if err != nil && !errors.Is(err, stdcontext.Canceled) && ctx.Err() == nil {
				errCh <- fmt.Errorf("%s: %w", target.Label, err)
			}
		}()
	}

	wg.Wait()
	close(errCh)

	var errs []error
	for err := range errCh {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

type linePrefixWriter struct {
	mu     *sync.Mutex
	out    io.Writer
	prefix string
	buf    bytes.Buffer
}

func (w *linePrefixWriter) Write(p []byte) (int, error) {
	if w.prefix == "" {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.out.Write(p)
	}

	w.buf.Write(p)
	for {
		data := w.buf.Bytes()
		nl := bytes.IndexByte(data, '\n')
		if nl < 0 {
			break
		}
		line := make([]byte, nl+1)
		copy(line, data[:nl+1])
		w.buf.Next(nl + 1)

		if err := w.emitLine(line); err != nil {
			return len(p), err
		}
	}
	return len(p), nil
}

func (w *linePrefixWriter) Flush() error {
	if w.buf.Len() == 0 {
		return nil
	}
	rem := make([]byte, w.buf.Len())
	copy(rem, w.buf.Bytes())
	w.buf.Reset()
	if !bytes.HasSuffix(rem, []byte{'\n'}) {
		rem = append(rem, '\n')
	}
	return w.emitLine(rem)
}

func (w *linePrefixWriter) emitLine(line []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := io.WriteString(w.out, w.prefix); err != nil {
		return err
	}
	_, err := w.out.Write(line)
	return err
}

func isConsoleWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	var mode win32.DWORD
	return win32.GetConsoleMode(f.Fd(), &mode)
}

func isConsoleHandle(stdHandle win32.DWORD) bool {
	h := win32.GetStdHandle(stdHandle)
	if h == 0 || h == win32.INVALID_HANDLE_VALUE {
		return false
	}
	var mode win32.DWORD
	return win32.GetConsoleMode(h, &mode)
}
