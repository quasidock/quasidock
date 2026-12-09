package compose_test

import (
	"bytes"
	stdcontext "context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quasidock/quasidock/internal/compose"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/run"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/win32"
)

func testEngineCtx(t *testing.T) (*context.Context, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	st, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUASIDOCK_HOME", st.Root)
	t.Cleanup(func() {
		entries, err := os.ReadDir(st.Path("deploy"))
		if err != nil {
			return
		}
		for _, entry := range entries {
			if !entry.IsDir() || !oci.IsSha256Hex(entry.Name()) {
				continue
			}
			_, _ = st.DeleteDeployment("sha256:" + entry.Name())
		}
	})
	var outBuf, errBuf bytes.Buffer
	return &context.Context{
		Store:  st,
		Env:    map[string]string{"QUASIDOCK_HOME": st.Root},
		Stdout: &outBuf,
		Stderr: &errBuf,
	}, &outBuf, &errBuf
}

func TestEngineBuildConfigPsLsAndStoreOnlyDown(t *testing.T) {
	qdCtx, outBuf, _ := testEngineCtx(t)
	projDir := t.TempDir()

	// Create two minimal local recipes for sequential Engine.Build verification.
	if err := os.WriteFile(filepath.Join(projDir, "svc1.exe"), []byte("bin1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "svc2.exe"), []byte("bin2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "r1.json"), []byte(`{"id":"compbuild1","version":"1.0","entrypoint":"svc1.exe","permissions":{"sandbox":"soft"},"stages":[{"name":"s","sources":[{"path":"svc1.exe"}]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "r2.json"), []byte(`{"id":"compbuild2","version":"1.0","entrypoint":"svc2.exe","permissions":{"sandbox":"soft"},"stages":[{"name":"s","sources":[{"path":"svc2.exe"}]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	composeYAML := `
name: engtest
services:
  tool1:
    image: local-tool1:latest
    x-quasidock:
      recipe: r1.json
    volumes:
      - workdata:$${data}/work
  tool2:
    image: local-tool2:latest
    x-quasidock:
      recipe: r2.json
    profiles: ["extra"]
volumes:
  workdata: {}
`
	if err := os.WriteFile(filepath.Join(projDir, "compose.yaml"), []byte(composeYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	proj, err := compose.Load(stdcontext.Background(), qdCtx, compose.LoadOptions{
		ProjectDirectory: projDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Mock HCN network backend to verify tracked private network cleanup during store-only Down.
	netID := "33333333-3333-3333-3333-333333333333"
	if err := qdCtx.Store.TrackNetwork(netID); err != nil {
		t.Fatal(err)
	}
	var deletedNets []string
	netBackend := compose.NetworkBackend{
		List: func() ([]win32.HCNNetwork, error) {
			return []win32.HCNNetwork{{ID: netID, Name: "engtest_priv", Driver: "private"}}, nil
		},
		LockMutation:  func() (func(), error) { return func() {}, nil },
		HasEndpoints:  func(string) (bool, error) { return false, nil },
		DeleteNetwork: func(id string) error { deletedNets = append(deletedNets, id); return nil },
	}
	eng := compose.NewEngine(qdCtx, netBackend)

	// 1. Config checks
	outBuf.Reset()
	if err := eng.Config(proj, compose.ConfigOptions{Services: true}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(outBuf.String()) != "tool1" {
		t.Fatalf("Config --services = %q, want tool1", outBuf.String())
	}
	outBuf.Reset()
	if err := eng.Config(proj, compose.ConfigOptions{Volumes: true}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(outBuf.String()) != "workdata" {
		t.Fatalf("Config --volumes = %q, want workdata", outBuf.String())
	}
	outBuf.Reset()
	if err := eng.Config(proj, compose.ConfigOptions{Profiles: true}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(outBuf.String()) != "extra" {
		t.Fatalf("Config --profiles = %q, want extra", outBuf.String())
	}
	outBuf.Reset()
	if err := eng.Config(proj, compose.ConfigOptions{Hash: "tool1"}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(outBuf.String(), "tool1 ") {
		t.Fatalf("Config --hash = %q", outBuf.String())
	}

	// 2. Sequential Engine.Build across enabled + profile-loaded project
	projFull, err := compose.Load(stdcontext.Background(), qdCtx, compose.LoadOptions{
		ProjectDirectory: projDir,
		Profiles:         []string{"extra"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Build(projFull, compose.BuildOptions{}); err != nil {
		t.Fatalf("Engine.Build failed: %v", err)
	}
	ref1, err := qdCtx.Store.ResolveLocalImage("", "local-tool1:latest")
	if err != nil {
		t.Fatalf("resolve built tool1: %v", err)
	}
	if _, err := qdCtx.Store.ResolveLocalImage("", "local-tool2:latest"); err != nil {
		t.Fatalf("resolve built tool2: %v", err)
	}

	// 3. Create stopped container + project volume + external volume directly in store (no supervisor process spawned).
	if _, err := qdCtx.Store.CreateVolumeWithLabels("engtest_workdata", map[string]string{
		compose.LabelProject: "engtest",
		compose.LabelVolume:  "workdata",
	}); err != nil {
		t.Fatal(err)
	}
	img, err := qdCtx.Store.ReadImage(ref1.ID, ref1.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := compose.TranslateService(qdCtx, proj, proj.Services["tool1"], *ref1, img.Config, compose.QuasidockExtension{}, compose.NetworkPlan{}, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := run.Create(qdCtx, tr.Options)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := qdCtx.Store.UpdateContainerNetwork(rec.ID, true, func(c *store.ContainerRecord) error {
		c.HostConfig.Networks = map[string]string{netID: "engtest_priv"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Ps & Ls against store state
	outBuf.Reset()
	if err := eng.Ps(proj, "", compose.PsOptions{All: true, Format: "json"}); err != nil {
		t.Fatal(err)
	}
	var psEntries []compose.PsEntry
	if err := json.Unmarshal(outBuf.Bytes(), &psEntries); err != nil {
		t.Fatal(err)
	}
	if len(psEntries) != 1 || psEntries[0].Service != "tool1" || psEntries[0].State != "created" {
		t.Fatalf("unexpected Ps JSON: %+v", psEntries)
	}

	outBuf.Reset()
	if err := eng.Ls(compose.LsOptions{All: true, Format: "json"}); err != nil {
		t.Fatal(err)
	}
	var lsEntries []compose.ProjectSummary
	if err := json.Unmarshal(outBuf.Bytes(), &lsEntries); err != nil {
		t.Fatal(err)
	}
	if len(lsEntries) != 1 || lsEntries[0].Name != "engtest" || lsEntries[0].Status != "created(1)" {
		t.Fatalf("unexpected Ls JSON: %+v", lsEntries)
	}

	// 5. Store-only Down (project == nil) cleans container, volume, and tracked private network.
	if err := eng.Down(stdcontext.Background(), nil, "engtest", compose.DownOptions{RemoveVolumes: true}); err != nil {
		t.Fatalf("store-only Down failed: %v", err)
	}
	rem, err := compose.ListProjectContainers(qdCtx.Store, "engtest", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rem) != 0 {
		t.Fatalf("expected 0 containers left, got %d", len(rem))
	}
	vols, err := compose.ListProjectVolumes(qdCtx.Store, "engtest")
	if err != nil {
		t.Fatal(err)
	}
	if len(vols) != 0 {
		t.Fatalf("expected 0 project volumes left, got %v", vols)
	}
	if len(deletedNets) != 1 || deletedNets[0] != netID {
		t.Fatalf("expected network %s deleted, got %v", netID, deletedNets)
	}
	_ = oci.AppConfig{}
}
