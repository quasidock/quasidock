package compose

import (
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/quasidock/quasidock/internal/oci"
)

func TestParseQuasidockExtensionValidAndFallbacks(t *testing.T) {
	svc := types.ServiceConfig{
		Name: "api",
		ContainerSpec: types.ContainerSpec{
			SecurityOpt: []string{"sandbox=soft"},
			Labels: map[string]string{
				"io.quasidock.sandbox": "low",
				"io.quasidock.network": "false",
			},
		},
		Extensions: types.Extensions{
			"x-quasidock": map[string]any{
				"sandbox":           "appcontainer",
				"share":             []any{"network"},
				"unshare":           []any{"host"},
				"filesystem":        []any{"cwd:ro"},
				"nofilesystem":      []any{"cwd"},
				"high_entropy_aslr": true,
				"ports":             []any{"http=8080"},
				"recipe":            "recipes/api.json",
			},
		},
	}

	ext, err := ParseQuasidockExtension(svc)
	if err != nil {
		t.Fatal(err)
	}
	if ext.Sandbox == nil || *ext.Sandbox != oci.SandboxAppContainer {
		t.Fatalf("expected x-quasidock.sandbox appcontainer to override fallbacks, got %v", ext.Sandbox)
	}
	if ext.HighEntropyASLR == nil || !*ext.HighEntropyASLR {
		t.Fatal("expected high_entropy_aslr=true")
	}
	if len(ext.Ports) != 1 || ext.Ports[0] != "http=8080" {
		t.Fatalf("unexpected ports: %v", ext.Ports)
	}
	if ext.Recipe != "recipes/api.json" {
		t.Fatalf("recipe = %q", ext.Recipe)
	}
}

func TestParseQuasidockExtensionFallbacksOnly(t *testing.T) {
	svc := types.ServiceConfig{
		Name: "worker",
		ContainerSpec: types.ContainerSpec{
			SecurityOpt: []string{"sandbox=soft"},
			Labels: map[string]string{
				"io.quasidock.network": "true",
			},
		},
	}
	ext, err := ParseQuasidockExtension(svc)
	if err != nil {
		t.Fatal(err)
	}
	if ext.Sandbox == nil || *ext.Sandbox != oci.SandboxSoft {
		t.Fatalf("expected soft sandbox from security_opt, got %v", ext.Sandbox)
	}
	if len(ext.Share) != 1 || ext.Share[0] != "network" {
		t.Fatalf("expected share=[network], got %v", ext.Share)
	}
}

func TestParseQuasidockExtensionErrors(t *testing.T) {
	cases := []struct {
		name string
		svc  types.ServiceConfig
	}{
		{
			name: "unknown field",
			svc: types.ServiceConfig{
				Name: "a",
				Extensions: types.Extensions{
					"x-quasidock": map[string]any{"bogus": true},
				},
			},
		},
		{
			name: "invalid sandbox",
			svc: types.ServiceConfig{
				Name: "a",
				Extensions: types.Extensions{
					"x-quasidock": map[string]any{"sandbox": "strict"},
				},
			},
		},
		{
			name: "invalid share item",
			svc: types.ServiceConfig{
				Name: "a",
				Extensions: types.Extensions{
					"x-quasidock": map[string]any{"share": []any{"gpu"}},
				},
			},
		},
		{
			name: "nofilesystem with ro suffix",
			svc: types.ServiceConfig{
				Name: "a",
				Extensions: types.Extensions{
					"x-quasidock": map[string]any{"nofilesystem": []any{"cwd:ro"}},
				},
			},
		},
		{
			name: "invalid port spec",
			svc: types.ServiceConfig{
				Name: "a",
				Extensions: types.Extensions{
					"x-quasidock": map[string]any{"ports": []any{"http=99999"}},
				},
			},
		},
		{
			name: "empty recipe",
			svc: types.ServiceConfig{
				Name: "a",
				Extensions: types.Extensions{
					"x-quasidock": map[string]any{"recipe": "   "},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseQuasidockExtension(tc.svc); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}
