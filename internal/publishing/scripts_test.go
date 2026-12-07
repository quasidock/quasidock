package publishing

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func findBash(t *testing.T) string {
	t.Helper()
	// On Windows, System32\bash.exe is WSL (which cannot read Windows drive paths);
	// prefer Git Bash when present.
	for _, candidate := range []string{
		`C:\Program Files\Git\bin\bash.exe`,
		`C:\Program Files\Git\usr\bin\bash.exe`,
	} {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	if gitPath, err := exec.LookPath("git"); err == nil {
		// <git-root>\cmd\git.exe -> <git-root>\bin\bash.exe
		gitRoot := filepath.Dir(filepath.Dir(gitPath))
		for _, sub := range []string{filepath.Join("bin", "bash.exe"), filepath.Join("usr", "bin", "bash.exe")} {
			candidate := filepath.Join(gitRoot, sub)
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
		}
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	return bash
}

func TestScriptsRecipesLibParity(t *testing.T) {
	bash := findBash(t)
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	libPath := filepath.ToSlash(filepath.Join(repoRoot, "scripts", "recipes-lib.sh"))

	// Build a synthetic multi-version + flat fixture and compare Go Load() vs scripts/recipes-lib.sh.
	work := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		full := filepath.Join(work, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("scripts/published-recipes.txt", "solo.json\nnode/24.json\nnode/22.json\nphp/8.5/cli.json\nphp/8.5/fpm.json\n")
	write("recipes/solo.json", `{"id":"solo","version":"1.2.3","entrypoint":"solo.exe","stages":[{"name":"s","sources":[{"path":"a"}]}]}`)
	write("recipes/node/tags.json", `{"id":"node","streams":[{"name":"24","recipe":"24.json","tags":["24","lts","latest"],"default":true},{"name":"22","recipe":"22.json","tags":["22"]}]}`)
	write("recipes/node/24.json", `{"id":"node","version":"24.22.2","entrypoint":"node.exe","stages":[{"name":"s","sources":[{"path":"a"}]}]}`)
	write("recipes/node/22.json", `{"id":"node","version":"22.15.0","entrypoint":"node.exe","stages":[{"name":"s","sources":[{"path":"a"}]}]}`)
	write("recipes/php/tags.json", `{
  "id": "php",
  "streams": [
    {"name": "8.5-cli", "recipe": "8.5/cli.json", "tags": ["{version}-cli", "8.5-cli", "cli", "latest"], "default": true},
    {"name": "8.5-fpm", "recipe": "8.5/fpm.json", "tags": ["8.5-fpm", "fpm"]}
  ]
}`)
	write("recipes/php/8.5/cli.json", `{"id":"php","version":"8.5.13","rootfs":"msys2","entrypoint":["/usr/local/bin/php"],"stages":[{"name":"s","sources":[{"path":"a"}]}]}`)
	write("recipes/php/8.5/fpm.json", `{"id":"php","version":"8.5.13-fpm","rootfs":"msys2","entrypoint":["/usr/local/bin/php-fpm"],"stages":[{"name":"s","sources":[{"path":"a"}]}]}`)

	loaded, err := Load(work)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	recipesDir := filepath.ToSlash(filepath.Join(work, "recipes"))
	script := `set -euo pipefail
source "` + libPath + `"
while IFS= read -r rel; do
    IFS='|' read -r id stream key slug version is_def tags <<<"$(qd_recipe_meta "` + recipesDir + `" "$rel")"
    printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$rel" "$id" "$stream" "$key" "$slug" "$version" "$is_def" "$tags"
done < <(qd_recipe_files "` + recipesDir + `")
`
	cmd := exec.Command(bash, "-c", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bash recipes-lib.sh failed: %v\n%s", err, out)
	}
	gotByFile := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n")), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			t.Fatalf("malformed line: %q", line)
		}
		gotByFile[parts[0]] = parts[1]
	}
	if len(gotByFile) != len(loaded) {
		t.Fatalf("discovered %d recipes in bash, want %d:\n%s", len(gotByFile), len(loaded), out)
	}
	for _, r := range loaded {
		def := "0"
		if r.EffectiveDefault() {
			def = "1"
		}
		want := strings.Join([]string{
			r.ID, r.Stream, r.Key(), r.Slug(), r.Version, def, strings.Join(r.AllTags(), " "),
		}, "\t")
		if got := gotByFile[r.File]; got != want {
			t.Fatalf("%s:\n bash: %q\n   go: %q", r.File, got, want)
		}
	}
}
