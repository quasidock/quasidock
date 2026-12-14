package mounts

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestParseAndTargets(t *testing.T) {
	for _, tc := range []struct {
		value                string
		short                bool
		kind, source, target string
	}{
		{`work:${data}`, true, "volume", "work", "${data}"},
		{`C:\my work:${data}\workspace:rw`, true, "bind", `C:\my work`, "${data}/workspace"},
		{`..\work:${data}/src`, true, "bind", `..\work`, "${data}/src"},
		{`type=bind,"source=C:\work, files",target=${data}/src`, false, "bind", `C:\work, files`, "${data}/src"},
	} {
		s, err := Parse(tc.value, tc.short)
		if err != nil {
			t.Fatal(err)
		}
		if s.Type != tc.kind || s.Source != tc.source || s.Target != tc.target {
			t.Fatalf("%s: %+v", tc.value, s)
		}
	}
	for _, tc := range []struct {
		value string
		short bool
	}{
		{`work:${data}:ro`, true}, {`:${data}`, true}, {`work:C:\data`, true},
		{`type=bind,source=C:\work,target=${data}/../outside`, false},
		{`type=bind,source=C:\work,target=${data}/NUL.txt`, false},
		{`type=volume,source=CON,target=${data}`, false},
		{`type=volume,source=work,target=${data}/x:ads`, false},
		{`type=bind,source=x,source=y,target=${data}`, false},
		{`type=bind,source=x,target=${data},readonly`, false},
		{`type=tmpfs,source=x,target=${data}`, false},
	} {
		if _, err := Parse(tc.value, tc.short); err == nil {
			t.Errorf("accepted %s", tc.value)
		}
	}
	for _, pair := range [][2]string{{"${data}", "${data}/x"}, {"${data}/X", "${data}/x"}, {"${data}/x", "${data}/x/y"}} {
		if err := ValidateTargets([]Spec{{Target: pair[0]}, {Target: pair[1]}}); err == nil {
			t.Errorf("accepted overlap %v", pair)
		}
	}
	if err := ValidateTargets([]Spec{{Target: "${data}/x"}, {Target: "${data}/xy"}}); err != nil {
		t.Fatal(err)
	}
}

func TestParseAndValidatePipeMounts(t *testing.T) {
	for _, tc := range []struct {
		value string
		short bool
		want  string
	}{
		{`\\.\pipe\docker_engine:\\.\pipe\docker_engine`, true, `\\.\pipe\docker_engine`},
		{`//./pipe/docker_engine://./pipe/docker_engine`, true, `\\.\pipe\docker_engine`},
		{`//./pipe/docker_engine://./pipe/docker_engine:rw`, true, `\\.\pipe\docker_engine`},
		{`type=npipe,source=\\.\pipe\docker_engine,target=\\.\pipe\docker_engine`, false, `\\.\pipe\docker_engine`},
		{`type=npipe,source=//./pipe/custom_pipe,target=\\.\pipe\custom_pipe`, false, `\\.\pipe\custom_pipe`},
	} {
		s, err := Parse(tc.value, tc.short)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.value, err)
		}
		if s.Type != "npipe" || s.Source != tc.want || s.Target != tc.want {
			t.Fatalf("%s: got %+v, want npipe %s", tc.value, s, tc.want)
		}
	}
	for _, tc := range []struct {
		value string
		short bool
	}{
		{`\\.\pipe\a:\\.\pipe\b`, true},
		{`\\.\pipe\docker_engine:\\.\pipe\docker_engine:ro`, true},
		{`\\.\pipe\docker_engine`, true},
		{`\\other\pipe\docker_engine:\\other\pipe\docker_engine`, true},
		{`type=npipe,source=\\.\pipe\a,target=\\.\pipe\b`, false},
		{`type=npipe,source=C:\temp,target=\\.\pipe\a`, false},
		{`type=npipe,source=\\.\pipe\a,target=${data}/pipe`, false},
	} {
		if _, err := Parse(tc.value, tc.short); err == nil {
			t.Errorf("accepted invalid pipe mount %q", tc.value)
		}
	}
	if err := ValidateTargets([]Spec{
		{Type: "npipe", Source: `\\.\pipe\docker_engine`, Target: `\\.\pipe\docker_engine`},
		{Type: "npipe", Source: `//./pipe/DOCKER_ENGINE`, Target: `//./pipe/DOCKER_ENGINE`},
	}); err == nil {
		t.Fatal("accepted duplicate named pipe mount")
	}
	mixed := []Spec{
		{Type: "volume", Source: "work", Target: "${data}/work"},
		{Type: "npipe", Source: `\\.\pipe\docker_engine`, Target: `\\.\pipe\docker_engine`},
	}
	if err := ValidateTargets(mixed); err != nil {
		t.Fatalf("mixed mounts rejected: %v", err)
	}
	if pipes := PipeSources(mixed); len(pipes) != 1 || pipes[0] != `\\.\pipe\docker_engine` {
		t.Fatalf("PipeSources = %v", pipes)
	}
	if HasFilesystem([]Mount{{Type: "npipe", Source: `\\.\pipe\docker_engine`, Destination: `\\.\pipe\docker_engine`}}) {
		t.Fatal("HasFilesystem returned true for npipe-only mounts")
	}
	if !HasFilesystem([]Mount{{Type: "npipe"}, {Type: "bind"}}) {
		t.Fatal("HasFilesystem returned false when bind mount present")
	}
}

func TestJunctionCleanupPreservesBackingData(t *testing.T) {
	for _, target := range []string{"${data}", "${data}/workspace"} {
		t.Run(target, func(t *testing.T) {
			base := t.TempDir()
			source := filepath.Join(base, "source")
			container := filepath.Join(base, "container")
			data := filepath.Join(container, "data")
			if err := os.MkdirAll(source, 0o755); err != nil {
				t.Fatal(err)
			}
			// Temp directories may use Windows short names; compare resolved paths.
			canonicalSource, err := CanonicalDir(source)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(data, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(source, "sentinel"), []byte("keep me"), 0o644); err != nil {
				t.Fatal(err)
			}
			m := Mount{Source: source, Destination: Destination(data, target), RW: true}
			if err := Attach(data, m); err != nil {
				t.Fatal(err)
			}
			if _, err := CanonicalDir(m.Destination); err != nil {
				t.Fatalf("canonical junction path: %v", err)
			}
			if err := os.MkdirAll(filepath.Join(m.Destination, "registry"), 0o755); err != nil {
				t.Fatal(err)
			}
			if resolved, err := CanonicalDir(filepath.Join(m.Destination, "registry")); err != nil || resolved != filepath.Join(canonicalSource, "registry") {
				t.Fatalf("canonical directory beneath junction: %s %v", resolved, err)
			}
			if b, err := os.ReadFile(filepath.Join(m.Destination, "sentinel")); err != nil || string(b) != "keep me" {
				t.Fatalf("junction read: %s %v", b, err)
			}
			if size := TreeSize(container); size != 0 {
				t.Fatalf("counted mounted bytes: %d", size)
			}
			// Starting a retained container must expose the private tree for ACL
			// setup, then reattach the same backing data without copying/deletion.
			if err := Detach(data, m); err != nil {
				t.Fatal(err)
			}
			if err := Detach(data, m); err != nil {
				t.Fatalf("detaching missing link: %v", err)
			}
			if err := Attach(data, m); err != nil {
				t.Fatalf("reattaching retained mount: %v", err)
			}
			if err := RemoveTree(container); err != nil {
				t.Fatal(err)
			}
			if b, err := os.ReadFile(filepath.Join(source, "sentinel")); err != nil || string(b) != "keep me" {
				t.Fatalf("source lost: %s %v", b, err)
			}
		})
	}
}

func TestAttachRejectsExistingContentAndReparseAncestors(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	data := filepath.Join(base, "container", "data")
	_ = os.MkdirAll(source, 0o755)
	_ = os.MkdirAll(data, 0o755)
	_ = os.WriteFile(filepath.Join(data, "sentinel"), []byte("keep"), 0o644)
	if err := Attach(data, Mount{Source: source, Destination: data}); err == nil {
		t.Fatal("overwrote nonempty destination")
	}
	_ = os.Remove(filepath.Join(data, "sentinel"))
	if err := Attach(data, Mount{Source: source, Destination: filepath.Join(data, "link")}); err != nil {
		t.Fatal(err)
	}
	if err := Attach(data, Mount{Source: source, Destination: filepath.Join(data, "link", "nested")}); err == nil {
		t.Fatal("followed destination junction")
	}
	if err := Detach(data, Mount{Source: source, Destination: filepath.Join(data, "link", "nested")}); err == nil {
		t.Fatal("detached through destination junction")
	}
	if _, err := os.Stat(filepath.Join(source, "nested")); !os.IsNotExist(err) {
		t.Fatal("wrote through destination junction")
	}
	if err := RemoveTree(filepath.Dir(data)); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveTreeParallelFilesAndJunctionSafety(t *testing.T) {
	base := t.TempDir()
	backing := filepath.Join(base, "backing")
	root := filepath.Join(base, "root")
	nested := filepath.Join(root, "usr", "bin")
	if err := os.MkdirAll(backing, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backing, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Exceed parallel unlink threshold (32).
	for i := 0; i < 48; i++ {
		if err := os.WriteFile(filepath.Join(nested, fmt.Sprintf("f-%02d.txt", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := Attach(root, Mount{Source: backing, Destination: filepath.Join(root, "mnt"), RW: true}); err != nil {
		t.Fatal(err)
	}
	if err := RemoveTree(root); err != nil {
		t.Fatalf("RemoveTree failed: %v", err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("expected root to be deleted, stat err=%v", err)
	}
	if got, err := os.ReadFile(filepath.Join(backing, "keep.txt")); err != nil || string(got) != "keep" {
		t.Fatalf("backing data damaged: %q (err=%v)", got, err)
	}
}
