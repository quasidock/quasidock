package dockerapi

import (
	"bufio"
	"errors"
	"testing"
)

type failingWriter struct {
	err error
}

func (w failingWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestStdcopyWriterPropagatesFlushError(t *testing.T) {
	wantErr := errors.New("broken pipe")
	bw := bufio.NewWriterSize(failingWriter{err: wantErr}, 4096)
	sw := &stdcopyWriter{
		w:       bw,
		tty:     true,
		flusher: bw.Flush,
	}
	if err := sw.writeStream(dockerStreamStdout, []byte("hello")); !errors.Is(err, wantErr) {
		t.Fatalf("writeStream error = %v, want %v", err, wantErr)
	}
}
