package recipe

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseAndValidateTagManifest(t *testing.T) {
	data := []byte(`{
  "id": "php",
  "streams": [
    {
      "name": "8.5-cli",
      "recipe": "8.5/cli.json",
      "tags": ["{version}-cli", "8.5-cli", "8-cli", "cli", "8.5", "8", "latest"],
      "default": true
    },
    {
      "name": "8.5-fpm",
      "recipe": "8.5/fpm.json",
      "tags": ["8.5-fpm", "8-fpm", "fpm"]
    }
  ]
}`)
	m, err := ParseTagManifest("recipes/php/tags.json", "php", data)
	if err != nil {
		t.Fatalf("ParseTagManifest: %v", err)
	}
	if m.DefaultStreamIndex() != 0 {
		t.Fatalf("DefaultStreamIndex = %d, want 0", m.DefaultStreamIndex())
	}
	expanded, err := ValidateRepoTags("recipes/php/tags.json", m, map[string]string{
		"8.5-cli": "8.5.13",
		"8.5-fpm": "8.5.13-fpm",
	})
	if err != nil {
		t.Fatalf("ValidateRepoTags: %v", err)
	}
	wantCLI := []string{"8.5.13-cli", "8.5-cli", "8-cli", "cli", "8.5", "8", "latest"}
	if !slices.Equal(expanded["8.5-cli"], wantCLI) {
		t.Fatalf("expanded cli = %v, want %v", expanded["8.5-cli"], wantCLI)
	}
	wantFPM := []string{"8.5-fpm", "8-fpm", "fpm"}
	if !slices.Equal(expanded["8.5-fpm"], wantFPM) {
		t.Fatalf("expanded fpm = %v, want %v", expanded["8.5-fpm"], wantFPM)
	}
}

func TestTagManifestValidationErrors(t *testing.T) {
	cases := []struct {
		name       string
		expectedID string
		body       string
		versions   map[string]string
		wantErr    string
	}{
		{
			name:       "id mismatch",
			expectedID: "node",
			body:       `{"id":"php","streams":[{"name":"24","recipe":"24.json","tags":["24"]}]}`,
			wantErr:    "does not match directory",
		},
		{
			name:       "reserved stream name",
			expectedID: "php",
			body:       `{"id":"php","streams":[{"name":"ci-123","recipe":"a.json"}]}`,
			wantErr:    "invalid stream name",
		},
		{
			name:       "double dash in stream name",
			expectedID: "php",
			body:       `{"id":"php","streams":[{"name":"8.5--cli","recipe":"a.json"}]}`,
			wantErr:    "invalid stream name",
		},
		{
			name:       "path escape",
			expectedID: "php",
			body:       `{"id":"php","streams":[{"name":"8.5","recipe":"../other.json"}]}`,
			wantErr:    "must stay inside",
		},
		{
			name:       "default conflicts with latest",
			expectedID: "node",
			body: `{"id":"node","streams":[
				{"name":"24","recipe":"24.json","tags":["24","latest"]},
				{"name":"22","recipe":"22.json","tags":["22"],"default":true}
			]}`,
			wantErr: "conflicts with stream",
		},
		{
			name:       "overlapping alias tag",
			expectedID: "node",
			body: `{"id":"node","streams":[
				{"name":"24","recipe":"24.json","tags":["24","lts"]},
				{"name":"22","recipe":"22.json","tags":["22","lts"]}
			]}`,
			versions: map[string]string{"24": "24.22.2", "22": "22.15.0"},
			wantErr:  `tag "lts" is claimed by both`,
		},
		{
			name:       "missing stream tracking tag in multi-stream repo",
			expectedID: "node",
			body: `{"id":"node","streams":[
				{"name":"24","recipe":"24.json","tags":["24","latest"]},
				{"name":"22","recipe":"22.json","tags":["lts"]}
			]}`,
			versions: map[string]string{"24": "24.22.2", "22": "22.15.0"},
			wantErr:  `must include "22"`,
		},
		{
			name:       "reserved alias tag",
			expectedID: "node",
			body:       `{"id":"node","streams":[{"name":"24","recipe":"24.json","tags":["seed-abc"]}]}`,
			versions:   map[string]string{"24": "24.22.2"},
			wantErr:    "reserved tag pattern",
		},
		{
			name:       "latest as canonical version",
			expectedID: "node",
			body:       `{"id":"node","streams":[{"name":"24","recipe":"24.json","tags":["24"]}]}`,
			versions:   map[string]string{"24": "latest"},
			wantErr:    "not a valid publishable OCI tag",
		},
		{
			name:       "duplicate canonical version across streams",
			expectedID: "php",
			body: `{"id":"php","streams":[
				{"name":"8.5-cli","recipe":"cli.json","tags":["8.5-cli"]},
				{"name":"8.5-fpm","recipe":"fpm.json","tags":["8.5-fpm"]}
			]}`,
			versions: map[string]string{"8.5-cli": "8.5.13", "8.5-fpm": "8.5.13"},
			wantErr:  `tag "8.5.13" is claimed by both`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := ParseTagManifest("tags.json", tc.expectedID, []byte(tc.body))
			if err == nil && tc.versions != nil {
				_, err = ValidateRepoTags("tags.json", m, tc.versions)
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestFindStreamTags(t *testing.T) {
	root := t.TempDir()
	phpDir := filepath.Join(root, "recipes", "php")
	if err := os.MkdirAll(filepath.Join(phpDir, "8.5"), 0o755); err != nil {
		t.Fatal(err)
	}
	tagsJSON := `{
  "id": "php",
  "streams": [
    {"name": "8.5-cli", "recipe": "8.5/cli.json", "tags": ["{version}-cli", "8.5-cli", "cli", "latest"], "default": true},
    {"name": "8.5-fpm", "recipe": "8.5/fpm.json", "tags": ["8.5-fpm", "fpm"]}
  ]
}`
	if err := os.WriteFile(filepath.Join(phpDir, "tags.json"), []byte(tagsJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	cliPath := filepath.Join(phpDir, "8.5", "cli.json")
	fpmPath := filepath.Join(phpDir, "8.5", "fpm.json")
	flatPath := filepath.Join(root, "recipes", "fzf.json")
	for _, p := range []string{cliPath, fpmPath, flatPath} {
		if err := os.WriteFile(p, []byte(`{}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cliGot, err := FindStreamTags(cliPath, "php", "8.5.13")
	if err != nil {
		t.Fatalf("FindStreamTags cli: %v", err)
	}
	if !cliGot.Found || !cliGot.IsDefault || cliGot.Stream != "8.5-cli" {
		t.Fatalf("unexpected cli lookup: %+v", cliGot)
	}
	wantCLI := []string{"8.5.13-cli", "8.5-cli", "cli", "latest"}
	if !slices.Equal(cliGot.AliasTags, wantCLI) {
		t.Fatalf("cli alias tags = %v, want %v", cliGot.AliasTags, wantCLI)
	}

	fpmGot, err := FindStreamTags(fpmPath, "php", "8.5.13-fpm")
	if err != nil {
		t.Fatalf("FindStreamTags fpm: %v", err)
	}
	if !fpmGot.Found || fpmGot.IsDefault || fpmGot.Stream != "8.5-fpm" {
		t.Fatalf("unexpected fpm lookup: %+v", fpmGot)
	}
	if !slices.Equal(fpmGot.AliasTags, []string{"8.5-fpm", "fpm"}) {
		t.Fatalf("fpm alias tags = %v", fpmGot.AliasTags)
	}

	flatGot, err := FindStreamTags(flatPath, "fzf", "0.74.5")
	if err != nil {
		t.Fatalf("FindStreamTags flat: %v", err)
	}
	if flatGot.Found {
		t.Fatalf("flat recipe should not find tags.json: %+v", flatGot)
	}
}

func TestRepoTagsManifestsValid(t *testing.T) {
	recipesDir := filepath.Join("..", "..", "recipes")
	matches, err := filepath.Glob(filepath.Join(recipesDir, "*", "tags.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) == 0 {
		t.Fatal("expected at least one recipes/*/tags.json (e.g. recipes/msys2/tags.json)")
	}
	for _, tagsPath := range matches {
		repoDir := filepath.Dir(tagsPath)
		repoID := filepath.Base(repoDir)
		data, err := os.ReadFile(tagsPath)
		if err != nil {
			t.Fatalf("reading %s: %v", tagsPath, err)
		}
		m, err := ParseTagManifest(tagsPath, repoID, data)
		if err != nil {
			t.Fatalf("ParseTagManifest(%s): %v", tagsPath, err)
		}
		versions := make(map[string]string, len(m.Streams))
		for _, s := range m.Streams {
			recipePath := filepath.Join(repoDir, filepath.FromSlash(s.Recipe))
			raw, err := os.ReadFile(recipePath)
			if err != nil {
				t.Fatalf("reading %s: %v", recipePath, err)
			}
			r, err := Parse(recipePath, raw)
			if err != nil {
				t.Fatalf("Parse(%s): %v", recipePath, err)
			}
			if r.ID != m.ID {
				t.Fatalf("%s has id %q, want %q", recipePath, r.ID, m.ID)
			}
			versions[s.Name] = r.Version
		}
		if _, err := ValidateRepoTags(tagsPath, m, versions); err != nil {
			t.Fatalf("ValidateRepoTags(%s): %v", tagsPath, err)
		}
	}
}
