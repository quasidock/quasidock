package compose

import (
	"bytes"
	stdcontext "context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quasidock/quasidock/internal/store"
)

func TestStreamProjectLogsPrefixAndFlush(t *testing.T) {
	qdCtx, _ := testStoreContext(t)
	dir := t.TempDir()
	log1 := filepath.Join(dir, "web.log")
	log2 := filepath.Join(dir, "api.log")
	if err := os.WriteFile(log1, []byte("hello\nworld"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log2, []byte("ready\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	targets := []LogTarget{
		{Container: store.ContainerRecord{ID: strings.Repeat("1", 64), LogPath: log1}, Label: "web-1"},
		{Container: store.ContainerRecord{ID: strings.Repeat("2", 64), LogPath: log2}, Label: "api-1"},
	}

	err := StreamProjectLogs(stdcontext.Background(), qdCtx, targets, LogOptions{
		Tail:    -1,
		NoColor: true,
	}, &out, nil)
	if err != nil {
		t.Fatal(err)
	}

	got := out.String()
	for _, want := range []string{"web-1 | hello\n", "web-1 | world\n", "api-1 | ready\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in output:\n%s", want, got)
		}
	}

	// NoLogPrefix omits labels cleanly.
	out.Reset()
	err = StreamProjectLogs(stdcontext.Background(), qdCtx, targets, LogOptions{
		Tail:        -1,
		NoColor:     true,
		NoLogPrefix: true,
	}, &out, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "web-1 |") {
		t.Fatalf("expected no prefix when NoLogPrefix=true, got:\n%s", out.String())
	}
}
