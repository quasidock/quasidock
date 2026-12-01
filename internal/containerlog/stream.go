package containerlog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

const TimestampLayout = "2006-01-02T15:04:05.000000000Z"

// StreamOptions configures log tailing, time filtering, and live following.
// Tail < 0 means all lines.
type StreamOptions struct {
	Tail       int
	Follow     bool
	Timestamps bool
	Since      *time.Time
	Until      *time.Time
}

// Stream retains incremental log cursor state across polls.
type Stream struct {
	ctx                  context.Context
	opts                 StreamOptions
	out, warnings        io.Writer
	index                *IndexReader
	offset, emitStart    int64
	initialized, warned  bool
	inLine, known, allow bool
	prefixed             bool
	lineTime             time.Time
	buffer               [32 * 1024]byte
}

// NewStream creates an incremental log reader for path.
func NewStream(ctx context.Context, path string, opts StreamOptions, out, warnings io.Writer) *Stream {
	if warnings == nil {
		warnings = io.Discard
	}
	return &Stream{ctx: ctx, opts: opts, out: out, warnings: warnings, index: NewIndexReader(path)}
}

// StreamLogs streams raw or timestamp-filtered container logs from path to out.
// If out implements http.Flusher (or Flush()), callers can wrap out in a
// flushing writer; StreamLogs writes each chunk directly to out.
func StreamLogs(ctx context.Context, path string, running func() bool, opts StreamOptions, out, warnings io.Writer, interval time.Duration) error {
	if opts.Since != nil && opts.Until != nil && opts.Since.Equal(*opts.Until) {
		return nil
	}
	s := NewStream(ctx, path, opts, out, warnings)
	finished := func() bool {
		return !opts.Follow || !running() || opts.Until != nil && !time.Now().Before(*opts.Until)
	}
	final := finished()
	if err := s.Consume(path, final); err != nil {
		return err
	}
	if final {
		return nil
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var until <-chan time.Time
	if opts.Until != nil {
		timer := time.NewTimer(max(time.Duration(0), time.Until(*opts.Until)))
		defer timer.Stop()
		until = timer.C
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		case <-until:
		}
		final = finished()
		if err := s.Consume(path, final); err != nil {
			return err
		}
		if final {
			return nil
		}
	}
}

func (s *Stream) timed() bool {
	return s.opts.Timestamps || s.opts.Since != nil || s.opts.Until != nil
}

func (s *Stream) warnUntimed() {
	if !s.warned {
		_, _ = fmt.Fprintln(s.warnings, "warning: skipping container log history without recorded timestamps; restart older supervisors with the current binary to capture timestamps")
		s.warned = true
	}
}

func (s *Stream) Consume(path string, final bool) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		s.initialized = true
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	var size int64
	var batch *Batch
	if s.timed() {
		batch, err = s.index.Read(f)
		if err != nil {
			return err
		}
		defer func() { _ = batch.Close() }()
		size = batch.Size
	} else {
		info, err := f.Stat()
		if err != nil {
			return err
		}
		size = info.Size()
	}
	if !s.initialized {
		s.emitStart, err = logTailStart(f, size, s.opts.Tail)
		if err != nil {
			return err
		}
		s.offset = s.emitStart
		// Recover the first-byte timestamp when --tail=0 starts mid-entry.
		if s.timed() && s.opts.Tail == 0 {
			s.offset, err = logTailStart(f, size, 1)
			if err != nil {
				return err
			}
		}
		s.initialized = true
	}
	if size < s.offset {
		return errors.New("container log was truncated while following")
	}
	if !s.timed() {
		return s.copyRange(f, size, nil)
	}
	for {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		span, err := batch.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if span.Offset > s.offset {
			if err := s.copyRange(f, span.Offset, nil); err != nil {
				return err
			}
		}
		if end := span.Offset + span.Length; end > s.offset {
			if err := s.copyRange(f, end, &span.Time); err != nil {
				return err
			}
		}
	}
	// While live, an unindexed suffix may still be in the writer's raw/index
	// publication window. Leave its cursor untouched until metadata arrives.
	if final {
		return s.copyRange(f, size, nil)
	}
	if !batch.Present && size > max(s.offset, s.emitStart) {
		s.warnUntimed()
	}
	return nil
}

func (s *Stream) copyRange(f *os.File, end int64, ts *time.Time) error {
	for s.offset < end {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		n, err := f.ReadAt(s.buffer[:min(int64(len(s.buffer)), end-s.offset)], s.offset)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
		data := s.buffer[:n]
		if !s.timed() {
			if err := writeLogBytes(s.out, data); err != nil {
				return err
			}
			s.offset += int64(n)
			continue
		}
		for len(data) > 0 {
			if !s.inLine {
				s.inLine, s.known, s.prefixed = true, ts != nil, false
				if ts != nil {
					s.lineTime = *ts
				}
				s.allow = ts != nil && (s.opts.Since == nil || !ts.Before(*s.opts.Since)) && (s.opts.Until == nil || ts.Before(*s.opts.Until))
			}
			length := len(data)
			if newline := bytes.IndexByte(data, '\n'); newline >= 0 {
				length = newline + 1
			}
			visible := data[:length]
			if skip := s.emitStart - s.offset; skip > 0 {
				visible = visible[min(int64(length), skip):]
			}
			if len(visible) > 0 {
				if !s.known {
					s.warnUntimed()
				} else if s.allow {
					if s.opts.Timestamps && !s.prefixed {
						if err := writeLogBytes(s.out, []byte(s.lineTime.UTC().Format(TimestampLayout)+" ")); err != nil {
							return err
						}
						s.prefixed = true
					}
					if err := writeLogBytes(s.out, visible); err != nil {
						return err
					}
				}
			}
			s.offset += int64(length)
			s.inLine = data[length-1] != '\n'
			data = data[length:]
		}
	}
	return nil
}

func writeLogBytes(out io.Writer, data []byte) error {
	n, err := out.Write(data)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}

// logTailStart finds a byte boundary without buffering the whole log or line.
func logTailStart(f *os.File, size int64, lines int) (int64, error) {
	if lines < 0 || size == 0 {
		return 0, nil
	}
	if lines == 0 {
		return size, nil
	}
	var buffer [32 * 1024]byte
	for end := size; end > 0; {
		start := max(int64(0), end-int64(len(buffer)))
		n, err := f.ReadAt(buffer[:end-start], start)
		if err != nil {
			return 0, err
		}
		for i := n - 1; i >= 0; i-- {
			if buffer[i] == '\n' && start+int64(i) != size-1 {
				lines--
				if lines == 0 {
					return start + int64(i) + 1, nil
				}
			}
		}
		end = start
	}
	return 0, nil
}
