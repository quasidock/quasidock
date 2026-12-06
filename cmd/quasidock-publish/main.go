// quasidock-publish is a repository maintenance tool, not a release binary.
package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/publishing"
	"github.com/quasidock/quasidock/internal/registry"
	"github.com/quasidock/quasidock/internal/remote"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/trust"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
func writeJSON(path string, v any) error {
	b, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return e
	}
	return os.WriteFile(path, append(b, '\n'), 0644)
}
func command(args ...string) ([]byte, error) {
	exe := os.Getenv("QUASIDOCK")
	if exe == "" {
		exe = "out/bin/quasidock.exe"
	}
	c := exec.Command(exe, args...) //nolint:gosec // G204: executes local build/publish tool
	c.Stderr = os.Stderr
	return c.Output()
}
func run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: quasidock-publish render|generate|plan|dependencies|seed-busybox|prepare|record|collect|catalog|verify|promote|verify-release")
	}
	if args[0] == "render" {
		checkOnly := false
		var repos []string
		for _, arg := range args[1:] {
			if arg == "--check" {
				checkOnly = true
				continue
			}
			if strings.HasPrefix(arg, "-") {
				return fmt.Errorf("usage: quasidock-publish render [--check] [REPO...]")
			}
			repos = append(repos, arg)
		}
		rendered, err := publishing.RenderAll(".", repos, checkOnly)
		if err != nil {
			return err
		}
		if !checkOnly {
			for _, rf := range rendered {
				if rf.Changed {
					fmt.Printf("rendered recipes/%s\n", rf.RelFile)
				}
			}
		}
		return nil
	}
	recipes, err := publishing.Load(".")
	if err != nil {
		return err
	}
	if args[0] == "generate" {
		path := ".github/workflows/publish.yml"
		want := []byte(publishing.Workflow(recipes))
		if len(args) > 1 && args[1] == "--check" {
			have, e := os.ReadFile(path)
			if e != nil {
				return e
			}
			if strings.ReplaceAll(string(have), "\r\n", "\n") != string(want) {
				return fmt.Errorf("publishing workflow is stale: run go run ./cmd/quasidock-publish generate")
			}
			return nil
		}
		return os.WriteFile(path, want, 0644)
	}
	if args[0] == "seed-busybox" {
		if len(args) > 2 {
			return fmt.Errorf("seed-busybox [LOCAL-EXE]")
		}
		local := ""
		if len(args) == 2 {
			local = args[1]
		}
		for _, r := range recipes {
			if r.ID == "busybox" {
				ctx := context.New()
				ctx.Store, err = store.Open("", false, "")
				if err != nil {
					return err
				}
				path, err := seedBusybox(ctx, r, local)
				if err == nil {
					fmt.Println(path)
				}
				return err
			}
		}
		return fmt.Errorf("busybox is not in the publish allowlist")
	}
	commit, tag := os.Getenv("GITHUB_SHA"), "ci-"+os.Getenv("GITHUB_RUN_ID")
	if !validCommit(commit) || tag == "ci-" || !registry.IsValidTag(tag) {
		return fmt.Errorf("GITHUB_SHA and GITHUB_RUN_ID must identify the publishing run")
	}
	find := func(file string) (publishing.Recipe, error) {
		norm := strings.ReplaceAll(file, `\`, "/")
		for _, r := range recipes {
			if r.File == norm {
				return r, nil
			}
		}
		return publishing.Recipe{}, fmt.Errorf("recipe %q is not allowlisted", file)
	}
	loadPlan := func(path string) (publishing.Plan, error) {
		var p publishing.Plan
		data, err := os.ReadFile(path)
		if err != nil {
			return p, err
		}
		if err := json.Unmarshal(data, &p); err != nil {
			return p, err
		}
		return p, p.Check(recipes, commit, tag)
	}
	switch args[0] {
	case "plan":
		if len(args) != 3 || (args[1] != "auto" && args[1] != "full") {
			return fmt.Errorf("plan auto|full OUTDIR")
		}
		return planRun(recipes, commit, tag, args[2], args[1] == "full")
	case "dependencies":
		if len(args) != 3 {
			return fmt.Errorf("dependencies PLAN RECIPE")
		}
		p, e := loadPlan(args[1])
		if e != nil {
			return e
		}
		r, e := find(args[2])
		if e != nil {
			return e
		}
		if _, selected := p.Selected[r.Key()]; !selected {
			return fmt.Errorf("%s is not selected", r.File)
		}
		for _, slug := range p.DependencySlugs(r, recipes) {
			fmt.Println(slug)
		}
		return nil
	case "verify-image":
		if len(args) != 2 {
			return fmt.Errorf("verify-image REPORT")
		}
		data, e := os.ReadFile(args[1])
		if e != nil {
			return e
		}
		var rp publishing.Report
		if e = json.Unmarshal(data, &rp); e != nil {
			return e
		}
		r, e := find(rp.Recipe)
		if e != nil {
			return e
		}
		if rp.EffectiveKey() != r.Key() || rp.ID != r.ID || rp.Stream != r.Stream || rp.Version != r.Version || rp.Commit != commit || rp.Tag != tag || rp.EffectiveStageTag() != r.StageTag(tag) || rp.Registry != publishing.Registry {
			return fmt.Errorf("candidate report belongs to another publishing run")
		}
		st, e := publishingStore()
		if e != nil {
			return e
		}
		if strings.TrimSpace(trust.QuasidockPublicKey) == "" {
			return fmt.Errorf("configure the Quasidock public key")
		}
		return verify(st, rp)
	case "prepare":
		if len(args) != 6 {
			return fmt.Errorf("prepare PLAN RECIPE REPORTS WORKDIR OUTPUT")
		}
		p, e := loadPlan(args[1])
		if e != nil {
			return e
		}
		r, e := find(args[2])
		if e != nil {
			return e
		}
		reports, e := publishing.ReadReports(args[3])
		if e != nil {
			return e
		}
		data, e := p.Prepare(r, recipes, reports)
		if e != nil {
			return e
		}
		if e = copyTree("recipes", filepath.Join(args[4], "recipes")); e != nil {
			return e
		}
		path, e := filepath.Abs(filepath.Join(args[4], "recipes", filepath.FromSlash(r.File)))
		if e != nil {
			return e
		}
		if e = os.MkdirAll(filepath.Dir(path), 0755); e != nil {
			return e
		}
		if e = os.WriteFile(path, data, 0644); e != nil {
			return e
		}
		out := fmt.Sprintf("recipe=%s\nid=%s\nversion=%s\nkey=%s\nslug=%s\nstage_tag=%s\n", path, r.ID, r.Version, r.Key(), r.Slug(), r.StageTag(tag))
		return os.WriteFile(args[5], []byte(out), 0644)
	case "record":
		if len(args) != 4 {
			return fmt.Errorf("record RECIPE PREPARED REPORTDIR")
		}
		r, e := find(args[1])
		if e != nil {
			return e
		}
		data, e := os.ReadFile(args[2])
		if e != nil {
			return e
		}
		prepared, e := publishing.Parse(r.File, data)
		if e != nil {
			return e
		}
		inspect, e := command("image", "inspect", r.CanonicalRef())
		if e != nil {
			return e
		}
		var images []struct {
			Id        string
			Quasidock oci.AppConfig
		}
		if e = json.Unmarshal(inspect, &images); e != nil {
			return e
		}
		if len(images) != 1 {
			return fmt.Errorf("expected one built image")
		}
		report := publishing.Report{
			Key:        r.Key(),
			Slug:       r.Slug(),
			Recipe:     r.File,
			ID:         r.ID,
			Stream:     r.Stream,
			Version:    r.Version,
			Tags:       r.AllTags(),
			Digest:     images[0].Id,
			Commit:     commit,
			Tag:        tag,
			StageTag:   r.StageTag(tag),
			Registry:   publishing.Registry,
			Pins:       prepared.Pins,
			RecipeJSON: data,
			Sources:    []string{},
		}
		if cfg := images[0].Quasidock.Build; cfg != nil {
			seen := map[string]bool{}
			for _, h := range cfg.Sources {
				seen[h] = true
			}
			for _, h := range cfg.Vendor {
				seen[h] = true
			}
			for h := range seen {
				if _, e := os.Stat(filepath.Join(os.Getenv("QUASIDOCK_HOME"), "cache", "downloads", h)); e == nil {
					report.Sources = append(report.Sources, h)
				}
			}
			sort.Strings(report.Sources)
		}
		if e = os.MkdirAll(args[3], 0755); e != nil {
			return e
		}
		if e = writeJSON(filepath.Join(args[3], r.Slug()+".report.json"), report); e != nil {
			return e
		}
		fmt.Printf("digest=%s\n", report.Digest)
		return nil
	case "collect", "catalog", "verify", "promote", "verify-release":
		if len(args) != 4 {
			return fmt.Errorf("%s PLAN REPORTS OUTDIR", args[0])
		}
		p, e := loadPlan(args[1])
		if e != nil {
			return e
		}
		if !p.Changed() {
			return fmt.Errorf("nothing to publish")
		}
		reports, e := publishing.ReadReports(args[2])
		if e != nil {
			return e
		}
		if e = p.ValidateReports(recipes, reports); e != nil {
			return e
		}
		ordered, e := publishing.Order(recipes)
		if e != nil {
			return e
		}
		if args[0] == "collect" {
			return collect(p, ordered, reports, args[3])
		}
		st, e := publishingStore()
		if e != nil {
			return e
		}
		return release(args[0], st, p, ordered, reports, args[3])
	default:
		return fmt.Errorf("unknown operation %q", args[0])
	}
}

func verifySignedImage(st *store.Store, id, expectedVersion, digest string) (*registry.Registry, error) {
	if strings.TrimSpace(trust.QuasidockPublicKey) == "" {
		return nil, fmt.Errorf("configure the Quasidock public key")
	}
	reg, err := imageRegistry(publishing.Registry, id, digest, "pull")
	if err != nil {
		return nil, err
	}
	ref := reg.Ref
	info, err := remote.FetchInfo(st, publishing.Registry, ref.String(), false)
	if err != nil {
		return nil, err
	}
	if info.Index != nil || info.ManifestDigest != digest || info.Manifest.SchemaVersion != 2 || info.Manifest.MediaType != oci.MediaTypeManifest {
		return nil, fmt.Errorf("invalid application manifest for %s", ref)
	}
	if info.Config.ID != id || (expectedVersion != "" && info.Config.Version != expectedVersion) {
		return nil, fmt.Errorf("%s has the wrong config", ref)
	}
	sig, err := remote.CheckSignature(st, reg, ref, nil, digest)
	if err != nil {
		return nil, err
	}
	if sig.Kind != remote.SigSigned {
		return nil, fmt.Errorf("%s has no valid Quasidock signature", ref)
	}
	return reg, nil
}

func verify(st *store.Store, r publishing.Report) error {
	reg, err := verifySignedImage(st, r.ID, r.Version, r.Digest)
	if err != nil {
		return err
	}
	tag, _ := oci.SourcesTag(r.Digest)
	source, err := reg.FetchManifestRef(tag)
	if err != nil {
		return err
	}
	var m oci.Manifest
	if err = json.Unmarshal(source.Bytes, &m); err != nil {
		return err
	}
	if m.SchemaVersion != 2 || m.MediaType != oci.MediaTypeManifest || m.Config.MediaType != oci.MediaTypeSourcesConfig {
		return fmt.Errorf("invalid source artifact for %s", r.EffectiveKey())
	}
	tmp := st.TmpPath("source-config")
	defer func() { _ = os.Remove(tmp) }()
	if _, err = reg.DownloadBlob(m.Config, tmp); err != nil {
		return err
	}
	data, err := os.ReadFile(tmp)
	if err != nil {
		return err
	}
	var sourceConfig oci.SourcesConfig
	if err = json.Unmarshal(data, &sourceConfig); err != nil {
		return err
	}
	if sourceConfig.ID != r.ID || sourceConfig.Version != r.Version || sourceConfig.Image != r.Digest {
		return fmt.Errorf("source artifact belongs to another image: %s", r.EffectiveKey())
	}
	for _, hash := range r.Sources {
		found := false
		for _, layer := range m.Layers {
			if layer.Digest == "sha256:"+hash {
				has, e := reg.HasBlob(layer.Digest)
				if e != nil {
					return e
				}
				found = has
			}
		}
		if !found {
			return fmt.Errorf("missing source %s for %s", hash, r.EffectiveKey())
		}
	}
	fmt.Println("verified", r.Ref())
	return nil
}
func copyTree(src, dest string) error {
	root, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		out := filepath.Join(dest, p)
		if d.IsDir() {
			return os.MkdirAll(out, 0755)
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("recipe tree contains symlink %s", filepath.Join(src, p))
		}
		b, err := root.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(out, b, 0644)
	})
}
func fullPatch(p string, old, new []byte) string {
	oldStr, newStr := string(old), string(new)
	oldNoNL := len(oldStr) > 0 && !strings.HasSuffix(oldStr, "\n")
	newNoNL := len(newStr) > 0 && !strings.HasSuffix(newStr, "\n")
	before := strings.Split(strings.TrimSuffix(oldStr, "\n"), "\n")
	after := strings.Split(strings.TrimSuffix(newStr, "\n"), "\n")
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1,%d +1,%d @@\n", p, p, p, p, len(before), len(after))
	for _, line := range before {
		fmt.Fprintf(&b, "-%s\n", line)
	}
	if oldNoNL {
		b.WriteString("\\ No newline at end of file\n")
	}
	for _, line := range after {
		fmt.Fprintf(&b, "+%s\n", line)
	}
	if newNoNL {
		b.WriteString("\\ No newline at end of file\n")
	}
	return b.String()
}
