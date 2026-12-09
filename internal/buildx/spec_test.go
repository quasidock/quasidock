package buildx

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/quasidock/quasidock/internal/dockerfile"
)

func TestParseOutput(t *testing.T) {
	cases := []struct {
		raw      string
		wantType string
		wantDest string
		wantPush bool
		wantErr  bool
	}{
		{raw: "-", wantType: "tar", wantDest: "-"},
		{raw: "dist", wantType: "local", wantDest: "dist"},
		{raw: "type=local,dest=./out", wantType: "local", wantDest: "./out"},
		{raw: "type=tar,dest=out.tar", wantType: "tar", wantDest: "out.tar"},
		{raw: "type=oci,dest=img.tar,name=app:v1", wantType: "oci", wantDest: "img.tar"},
		{raw: "type=docker", wantType: "docker", wantDest: ""},
		{raw: "type=registry,name=ghcr.io/x/y:1", wantType: "image", wantPush: true},
		{raw: "type=image,push=true,name=app:1,annotation.foo=bar", wantType: "image", wantPush: true},
		{raw: "type=cacheonly", wantType: "cacheonly"},
		{raw: "", wantErr: true},
		{raw: "type=local", wantErr: true},
		{raw: "type=tar", wantErr: true},
		{raw: "type=oci", wantErr: true},
		{raw: "type=unknown", wantErr: true},
	}
	for _, tc := range cases {
		spec, err := ParseOutput(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("ParseOutput(%q) expected error", tc.raw)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseOutput(%q) error: %v", tc.raw, err)
		}
		if spec.Type != tc.wantType || spec.Dest != tc.wantDest || spec.Push != tc.wantPush {
			t.Fatalf("ParseOutput(%q) = %+v, want type=%q dest=%q push=%v", tc.raw, spec, tc.wantType, tc.wantDest, tc.wantPush)
		}
	}
}

func TestParseAndResolveSecrets(t *testing.T) {
	dir := t.TempDir()
	secPath := filepath.Join(dir, "token.txt")
	if err := os.WriteFile(secPath, []byte("s3cr3t"), 0o600); err != nil {
		t.Fatal(err)
	}

	s1, err := ParseSecret("id=tok,src=token.txt")
	if err != nil {
		t.Fatal(err)
	}
	s2, err := ParseSecret("id=envsec,env=MY_TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	s3, err := ParseSecret("id=IMPLICIT_ENV")
	if err != nil {
		t.Fatal(err)
	}

	resolved, err := ResolveSecrets([]SecretSpec{s1, s2, s3}, map[string]string{
		"MY_TOKEN":     "from-env",
		"IMPLICIT_ENV": "implicit",
	}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if string(resolved["tok"]) != "s3cr3t" || string(resolved["envsec"]) != "from-env" || string(resolved["IMPLICIT_ENV"]) != "implicit" {
		t.Fatalf("unexpected resolved secrets: %+v", resolved)
	}

	if _, err := ParseSecret("id=bad/id,src=token.txt"); err == nil {
		t.Fatal("expected error for slash in secret id")
	}
	if _, err := ParseSecret("id=both,src=token.txt,env=FOO"); err == nil {
		t.Fatal("expected error for both src and env")
	}
	omitted, err := ResolveSecrets([]SecretSpec{s2}, map[string]string{}, dir)
	if err != nil {
		t.Fatalf("expected optional unset env secret to succeed, got %v", err)
	}
	if len(omitted) != 0 {
		t.Fatalf("expected unset env secret to be omitted, got %+v", omitted)
	}
	if _, err := ResolveSecrets([]SecretSpec{{ID: "missing", Src: "does-not-exist.txt", Type: "file"}}, map[string]string{}, dir); err == nil {
		t.Fatal("expected error for missing secret file")
	}
}

func TestParseBuildContext(t *testing.T) {
	base := t.TempDir()
	sub := filepath.Join(base, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	name, nc, dep, err := ParseBuildContext("assets=sub", base, false)
	if err != nil || name != "assets" || nc.Kind != dockerfile.ContextKindDir || nc.Value != sub || dep != "" {
		t.Fatalf("dir context = (%q, %+v, %q, %v)", name, nc, dep, err)
	}

	name, nc, dep, err = ParseBuildContext("tool=docker-image://node:24", base, false)
	if err != nil || name != "tool" || nc.Kind != dockerfile.ContextKindImage || nc.Value != "node:24" || dep != "" {
		t.Fatalf("image context = (%q, %+v, %q, %v)", name, nc, dep, err)
	}

	if _, _, _, err := ParseBuildContext("other=target:dep", base, false); err == nil {
		t.Fatal("expected target: context to fail when allowTarget=false")
	}
	name, _, dep, err = ParseBuildContext("other=target:dep", base, true)
	if err != nil || name != "other" || dep != "dep" {
		t.Fatalf("target context = (%q, %q, %v)", name, dep, err)
	}
}

func TestParseCacheSpecAndMetadataFlags(t *testing.T) {
	if _, err := ParseCacheSpec("type=local,src=./c,mode=max", false); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseCacheSpec("type=local,dest=./c", true); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseCacheSpec("type=registry,ref=ghcr.io/a/b:cache", true); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseCacheSpec("type=local,src=./c", true); err == nil {
		t.Fatal("expected cache-to local without dest to fail")
	}

	ann, err := ParseAnnotation("manifest-descriptor:org.opencontainers.image.title=Demo")
	if err != nil || ann.Scope != "manifest-descriptor" || ann.Key != "org.opencontainers.image.title" || ann.Value != "Demo" {
		t.Fatalf("ParseAnnotation = %+v, %v", ann, err)
	}
	k, v, err := ParseLabel("org.example.role=worker")
	if err != nil || k != "org.example.role" || v != "worker" {
		t.Fatalf("ParseLabel = (%q, %q, %v)", k, v, err)
	}
	if _, _, err := ParseLabel("bad key=1"); err == nil {
		t.Fatal("expected whitespace label key to fail")
	}
	if _, err := ParsePlatforms([]string{"local", "windows/x86_64"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ParsePlatforms([]string{"linux/amd64"}); err == nil {
		t.Fatal("expected non-windows platform error")
	}
	if _, err := ParseProgress("rawjson"); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseProgress("bogus"); err == nil {
		t.Fatal("expected bogus progress error")
	}
}
