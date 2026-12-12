package compose

import (
	"bytes"
	"errors"
	"io/fs"
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/win32"
)

func testStoreContext(t *testing.T) (*context.Context, *bytes.Buffer) {
	t.Helper()
	st, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	var errBuf bytes.Buffer
	qdCtx := &context.Context{
		Store:  st,
		Env:    map[string]string{},
		Stdout: &bytes.Buffer{},
		Stderr: &errBuf,
	}
	return qdCtx, &errBuf
}

func TestEnsureNetworksDefaultZeroHCNCalls(t *testing.T) {
	qdCtx, _ := testStoreContext(t)
	proj := &types.Project{
		Name: "demo",
		Networks: types.Networks{
			"default": {},
			"app":     {Driver: "bridge"},
		},
	}
	called := false
	backend := NetworkBackend{
		List: func() ([]win32.HCNNetwork, error) {
			called = true
			return nil, errors.New("should not be called")
		},
	}
	plan, err := EnsureNetworks(qdCtx, proj, backend)
	if err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("expected zero HCN calls for default/bridge networks")
	}
	if len(plan.HCNByKey) != 0 {
		t.Fatalf("expected empty HCNByKey, got %v", plan.HCNByKey)
	}
}

func TestEnsureAndRemovePrivateNetworks(t *testing.T) {
	qdCtx, _ := testStoreContext(t)
	proj := &types.Project{
		Name: "demo",
		Networks: types.Networks{
			"priv": {Driver: "private"},
			"ext":  {Name: "corp_net", Driver: "private", External: true},
		},
	}

	networks := []win32.HCNNetwork{
		{ID: "11111111-1111-1111-1111-111111111111", Name: "corp_net", Driver: "private"},
	}
	createdID := "22222222-2222-2222-2222-222222222222"
	var deletedIDs []string

	backend := NetworkBackend{
		List: func() ([]win32.HCNNetwork, error) {
			return append([]win32.HCNNetwork(nil), networks...), nil
		},
		CreatePrivate: func(name string, track func(string) error) (string, error) {
			if err := track(createdID); err != nil {
				return "", err
			}
			networks = append(networks, win32.HCNNetwork{ID: createdID, Name: name, Driver: "private"})
			return createdID, nil
		},
		LockMutation:  func() (func(), error) { return func() {}, nil },
		HasEndpoints:  func(string) (bool, error) { return false, nil },
		DeleteNetwork: func(id string) error { deletedIDs = append(deletedIDs, id); return nil },
	}

	plan, err := EnsureNetworks(qdCtx, proj, backend)
	if err != nil {
		t.Fatal(err)
	}
	if plan.HCNByKey["priv"] != "demo_priv" || plan.HCNByKey["ext"] != "corp_net" {
		t.Fatalf("unexpected HCN plan: %+v", plan)
	}

	removed, err := RemoveNetworks(qdCtx, proj, backend)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != createdID || len(deletedIDs) != 1 || deletedIDs[0] != createdID {
		t.Fatalf("expected only tracked non-external network %s removed, got removed=%v deleted=%v", createdID, removed, deletedIDs)
	}
}

func TestEnsureNetworksPermissionErrorMessage(t *testing.T) {
	qdCtx, _ := testStoreContext(t)
	proj := &types.Project{
		Name: "demo",
		Networks: types.Networks{
			"priv": {Driver: "private"},
		},
	}
	backend := NetworkBackend{
		List: func() ([]win32.HCNNetwork, error) {
			return nil, fs.ErrPermission
		},
	}
	_, err := EnsureNetworks(qdCtx, proj, backend)
	if err == nil || !strings.Contains(err.Error(), "elevated PowerShell") {
		t.Fatalf("expected elevated PowerShell guidance, got %v", err)
	}
}

func TestResolveServiceLinks(t *testing.T) {
	qdCtx, errBuf := testStoreContext(t)
	proj := &types.Project{
		Name: "demo",
		Services: types.Services{
			"web": {
				Name:  "web",
				Links: []string{"cache:redis"},
				WorkloadSpec: types.WorkloadSpec{
					DependsOn: types.DependsOnConfig{
						"api": {Required: true},
					},
				},
			},
			"api":   {Name: "api"},
			"cache": {Name: "cache"},
		},
	}

	ac := oci.SandboxAppContainer
	ext := QuasidockExtension{Sandbox: &ac, Share: []string{"network"}}
	targets := map[string]string{"api": "ctr-api", "cache": "ctr-cache"}
	targetCfgs := map[string]oci.AppConfig{
		"api":   {ID: "api", Permissions: oci.Permissions{Services: []oci.Service{{Name: "http", Port: 8080}}}},
		"cache": {ID: "cache"},
	}

	reqs, err := ResolveServiceLinks(qdCtx, proj, proj.Services["web"], oci.AppConfig{ID: "web"}, ext, targets, targetCfgs, NetworkPlan{})
	if err != nil {
		t.Fatal(err)
	}
	if len(reqs) != 2 || reqs[0].Target != "ctr-cache" || reqs[0].Alias != "redis" || reqs[1].Target != "ctr-api" || reqs[1].Alias != "api" {
		t.Fatalf("unexpected link requests: %+v", reqs)
	}

	low := oci.SandboxLow
	reqsLow, err := ResolveServiceLinks(qdCtx, proj, proj.Services["web"], oci.AppConfig{ID: "web"}, QuasidockExtension{Sandbox: &low, Share: []string{"network"}}, targets, targetCfgs, NetworkPlan{})
	if err != nil {
		t.Fatal(err)
	}
	if len(reqsLow) != 1 || reqsLow[0] != reqs[0] {
		t.Fatalf("expected only the explicit link under low integrity, got %+v", reqsLow)
	}

	// Soft sandbox skips relay links with a note.
	soft := oci.SandboxSoft
	reqsSoft, err := ResolveServiceLinks(qdCtx, proj, proj.Services["web"], oci.AppConfig{ID: "web"}, QuasidockExtension{Sandbox: &soft}, targets, targetCfgs, NetworkPlan{})
	if err != nil {
		t.Fatal(err)
	}
	if len(reqsSoft) != 0 || !strings.Contains(errBuf.String(), "shares host loopback") {
		t.Fatalf("expected empty links + loopback note, got reqs=%v note=%q", reqsSoft, errBuf.String())
	}
}
