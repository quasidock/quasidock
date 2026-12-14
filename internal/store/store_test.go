package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/quasidock/quasidock/internal/format"
	"github.com/quasidock/quasidock/internal/oci"
)

func TestStoreLocks(t *testing.T) {
	tmpDir := t.TempDir()
	p := filepath.Join(tmpDir, "x.lock")

	if IsLocked(p) {
		t.Fatal("expected not locked initially")
	}

	runA, err := OpenLock(p, false, false)
	if err != nil {
		t.Fatalf("OpenLock runA failed: %v", err)
	}
	defer runA.Release()

	runB, err := OpenLock(p, false, false)
	if err != nil {
		t.Fatalf("OpenLock runB failed: %v", err)
	}
	defer runB.Release()

	if !IsLocked(p) {
		t.Fatal("expected locked by shared locks")
	}

	exclusive, err := TryLock(p, true)
	if err != nil {
		t.Fatalf("TryLock exclusive returned err: %v", err)
	}
	if exclusive != nil {
		exclusive.Release()
		t.Fatal("expected exclusive lock to fail while shared locks exist")
	}

	runA.Release()
	runB.Release()

	exLock, err := TryLock(p, true)
	if err != nil {
		t.Fatalf("TryLock exclusive failed: %v", err)
	}
	if exLock == nil {
		t.Fatal("expected exclusive lock to succeed after shared locks released")
	}
	defer exLock.Release()

	shared, err := TryLock(p, false)
	if err != nil {
		t.Fatalf("TryLock shared returned err: %v", err)
	}
	if shared != nil {
		shared.Release()
		t.Fatal("expected shared lock to fail while exclusive lock held")
	}

	exLock.Release()
	if IsLocked(p) {
		t.Fatal("expected not locked after all locks released")
	}
}

func TestStoreBlobsAndRefs(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := Open(tmpDir, false, "")
	if err != nil {
		t.Fatalf("Open store failed: %v", err)
	}

	// 1. Put and Read Blob
	data := []byte("example-blob-data")
	desc, err := st.PutBlob(data, oci.MediaTypeLayerTar)
	if err != nil {
		t.Fatalf("PutBlob failed: %v", err)
	}
	if desc.Size != int64(len(data)) {
		t.Fatalf("size mismatch: got %d, want %d", desc.Size, len(data))
	}

	readBack, err := st.ReadBlob(desc.Digest)
	if err != nil {
		t.Fatalf("ReadBlob failed: %v", err)
	}
	if string(readBack) != string(data) {
		t.Fatalf("blob content mismatch: %s", string(readBack))
	}

	// 2. Refs
	ref := Ref{
		ID:       "com.example.app",
		Version:  "1.0.0",
		Manifest: desc.Digest,
		Source:   "localhost:5000/app:latest",
	}
	if err := st.WriteRef(ref); err != nil {
		t.Fatalf("WriteRef failed: %v", err)
	}

	gotRef, err := st.ReadRef(ref.ID)
	if err != nil {
		t.Fatalf("ReadRef failed: %v", err)
	}
	if gotRef == nil || gotRef.Version != "1.0.0" {
		t.Fatalf("unexpected ref read: %+v", gotRef)
	}

	refs, err := st.ListRefs()
	if err != nil {
		t.Fatalf("ListRefs failed: %v", err)
	}
	if len(refs) != 1 || refs[0].ID != ref.ID {
		t.Fatalf("unexpected ListRefs: %+v", refs)
	}

	if err := st.DeleteRef(ref.ID); err != nil {
		t.Fatalf("DeleteRef failed: %v", err)
	}
	gotRef, err = st.ReadRef(ref.ID)
	if err != nil || gotRef != nil {
		t.Fatalf("expected nil after delete, got %+v (err %v)", gotRef, err)
	}
}

func TestStoreGrants(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := Open(tmpDir, false, "")
	if err != nil {
		t.Fatal(err)
	}

	if err := st.RecordGrant("a.app", Grant{Kind: GrantLow, Path: "D:\\proj"}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordGrant("a.app", Grant{Kind: GrantAppContainer, Path: "D:\\proj"}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordGrant("a.app", Grant{Kind: GrantLow, Path: "d:\\PROJ"}); err != nil { // Case insensitive duplicate
		t.Fatal(err)
	}
	if err := st.RecordGrant("a.app", Grant{Kind: GrantAppContainer, Path: "D:\\other"}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordGrant("b.app", Grant{Kind: GrantLow, Path: "d:\\Proj"}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordGrant("b.app", Grant{Kind: GrantLoopback}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordGrant("b.app", Grant{Kind: GrantLoopback}); err != nil {
		t.Fatal(err)
	}

	a, err := st.ReadGrants("a.app")
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != 3 {
		t.Fatalf("expected 3 grants for a.app, got %d", len(a))
	}

	others, err := st.GrantedToOthers("a.app", Grant{Kind: GrantLow, Path: "D:\\PROJ"})
	if err != nil || !others {
		t.Fatalf("expected true for grantedToOthers on D:\\PROJ")
	}

	if err := st.RecordCwdGrant("a.app", "D:\\proj"); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordCwdGrant("a.app", "d:\\PROJ"); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordCwdGrant("a.app", "D:\\cwd"); err != nil {
		t.Fatal(err)
	}
	cwds, _ := st.ReadCwdGrants("a.app")
	if len(cwds) != 2 {
		t.Fatalf("expected 2 cwd grants, got %d: %v", len(cwds), cwds)
	}

	if err := st.DeleteGrants("a.app"); err != nil {
		t.Fatal(err)
	}
	a, _ = st.ReadGrants("a.app")
	if len(a) != 0 {
		t.Fatalf("expected 0 grants after delete, got %d", len(a))
	}
}

func TestStoreConcurrentDeploy(t *testing.T) {
	st, err := Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}

	makeLayer := func(name string, payload []byte) oci.Descriptor {
		t.Helper()
		var gzBuf bytes.Buffer
		gw, err := format.GzipWriter(&gzBuf)
		if err != nil {
			t.Fatal(err)
		}
		lw := format.NewLayerWriter(gw)
		if err := lw.AddDir("bin"); err != nil {
			t.Fatal(err)
		}
		if err := lw.AddFile(name, int64(len(payload)), bytes.NewReader(payload)); err != nil {
			t.Fatal(err)
		}
		if err := lw.Finish(); err != nil {
			t.Fatal(err)
		}
		if err := gw.Close(); err != nil {
			t.Fatal(err)
		}
		d, err := st.PutBlob(gzBuf.Bytes(), oci.MediaTypeLayerTarGzip)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	payload := []byte("concurrent-deploy-payload")
	desc := makeLayer("bin/app.exe", payload)
	payloadB := []byte("concurrent-deploy-payload-b")
	descB := makeLayer("bin/other.exe", payloadB)

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers+2)
	dests := make(chan string, workers)
	wg.Add(workers + 2)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			d, err := st.Deploy(desc)
			if err != nil {
				errs <- err
				return
			}
			dests <- d
		}()
	}
	for _, item := range []struct {
		desc oci.Descriptor
		rel  string
		want []byte
	}{
		{descB, filepath.Join("bin", "other.exe"), payloadB},
		{descB, filepath.Join("bin", "other.exe"), payloadB},
	} {
		go func() {
			defer wg.Done()
			d, err := st.Deploy(item.desc)
			if err != nil {
				errs <- err
				return
			}
			got, err := os.ReadFile(filepath.Join(d, item.rel))
			if err != nil || !bytes.Equal(got, item.want) {
				errs <- os.ErrInvalid
			}
		}()
	}
	wg.Wait()
	close(errs)
	close(dests)

	for err := range errs {
		t.Fatalf("concurrent Deploy failed: %v", err)
	}
	var firstDest string
	for d := range dests {
		if firstDest == "" {
			firstDest = d
		} else if d != firstDest {
			t.Fatalf("deployed dirs differ: %s vs %s", d, firstDest)
		}
		got, err := os.ReadFile(filepath.Join(d, "bin", "app.exe"))
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("deployed file mismatch: %q (err=%v)", got, err)
		}
	}
	_, _ = st.DeleteDeployment(desc.Digest)
	_, _ = st.DeleteDeployment(descB.Digest)
}

func TestRenameOrExistsRetrying(t *testing.T) {
	t.Run("renames cleanly", func(t *testing.T) {
		dir := t.TempDir()
		from := filepath.Join(dir, "from")
		to := filepath.Join(dir, "to")
		if err := os.MkdirAll(from, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(from, "hello.txt"), []byte("hi"), 0o644); err != nil {
			t.Fatal(err)
		}
		existed, err := RenameOrExistsRetrying(from, to, 5000)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if existed {
			t.Fatal("expected existed=false")
		}
		if got, err := os.ReadFile(filepath.Join(to, "hello.txt")); err != nil || string(got) != "hi" {
			t.Fatalf("moved file mismatch: %q (err=%v)", got, err)
		}
	})

	t.Run("target already exists returns immediately", func(t *testing.T) {
		dir := t.TempDir()
		from := filepath.Join(dir, "from")
		to := filepath.Join(dir, "to")
		if err := os.MkdirAll(from, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(to, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(from, "x"), []byte("1"), 0o644); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		existed, err := RenameOrExistsRetrying(from, to, 5000)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !existed {
			t.Fatal("expected existed=true")
		}
		if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
			t.Fatalf("took too long (%v), expected fast return", elapsed)
		}
	})

	t.Run("missing source returns immediately", func(t *testing.T) {
		dir := t.TempDir()
		from := filepath.Join(dir, "missing")
		to := filepath.Join(dir, "to")
		start := time.Now()
		existed, err := RenameOrExistsRetrying(from, to, 5000)
		if existed {
			t.Fatal("expected existed=false")
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected os.ErrNotExist, got %v", err)
		}
		if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
			t.Fatalf("took too long (%v), expected fast return", elapsed)
		}
	})

	t.Run("retries while file inside source is open", func(t *testing.T) {
		dir := t.TempDir()
		from := filepath.Join(dir, "from")
		to := filepath.Join(dir, "to")
		if err := os.MkdirAll(from, 0o755); err != nil {
			t.Fatal(err)
		}
		child := filepath.Join(from, "held.bin")
		if err := os.WriteFile(child, []byte("locked"), 0o644); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(child)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(150 * time.Millisecond)
			_ = f.Close()
		}()
		existed, err := RenameOrExistsRetrying(from, to, 5000)
		if err != nil {
			t.Fatalf("expected retry to succeed after closing handle, got %v", err)
		}
		if existed {
			t.Fatal("expected existed=false")
		}
		if got, err := os.ReadFile(filepath.Join(to, "held.bin")); err != nil || string(got) != "locked" {
			t.Fatalf("moved file mismatch: %q (err=%v)", got, err)
		}
	})
}
