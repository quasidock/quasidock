package publishing

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/template"

	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/recipe"
)

// MatrixSpec defines optional per-repository template rendering parameters in
// recipes/<id>/matrix.json. Checked-in concrete recipes remain the sole input
// to `quasidock build` and CI; `quasidock-publish render --check` verifies
// that checked-in recipes match the rendered output.
type MatrixSpec struct {
	Template string                    `json:"template,omitempty"`
	Shared   map[string]any            `json:"shared,omitempty"`
	Streams  map[string]map[string]any `json:"streams"`
}

// RenderData is the template context passed when rendering one stream recipe.
type RenderData struct {
	ID      string
	Stream  string
	Recipe  string
	Tags    []string
	Default bool
	Shared  map[string]any
	Params  map[string]any
}

// RenderedFile describes one rendered recipe output.
type RenderedFile struct {
	RepoID  string
	Stream  string
	RelFile string // relative to recipes/, e.g. "php/8.5/cli.json"
	Bytes   []byte
	Changed bool
}

// RenderAll discovers and renders (or checks, when checkOnly is true) all
// recipes/<id>/matrix.json definitions, or only those listed in repoIDs.
func RenderAll(root string, repoIDs []string, checkOnly bool) ([]RenderedFile, error) {
	ids, err := matrixRepos(root, repoIDs)
	if err != nil {
		return nil, err
	}
	var results []RenderedFile
	var stale []string
	for _, id := range ids {
		rendered, err := RenderRepo(root, id, checkOnly)
		if err != nil {
			return nil, err
		}
		for _, rf := range rendered {
			if checkOnly && rf.Changed {
				stale = append(stale, "recipes/"+rf.RelFile)
			}
			results = append(results, rf)
		}
	}
	if checkOnly && len(stale) > 0 {
		return results, fmt.Errorf("rendered recipes are stale (%s): run go run ./cmd/quasidock-publish render", strings.Join(stale, ", "))
	}
	return results, nil
}

// RenderRepo renders every stream defined in recipes/<id>/matrix.json.
func RenderRepo(root, id string, checkOnly bool) ([]RenderedFile, error) {
	matrixPath := filepath.Join(root, "recipes", id, recipe.MatrixFileName)
	matrixBytes, err := os.ReadFile(matrixPath)
	if err != nil {
		return nil, err
	}
	rendered, err := renderRepoWithMatrix(root, id, matrixBytes)
	if err != nil {
		return nil, err
	}
	for i := range rendered {
		dest := filepath.Join(root, "recipes", filepath.FromSlash(rendered[i].RelFile))
		existing, readErr := os.ReadFile(dest)
		same := readErr == nil && normalizeLF(existing) == string(rendered[i].Bytes)
		rendered[i].Changed = !same
		if !checkOnly && !same {
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(dest, rendered[i].Bytes, 0o644); err != nil {
				return nil, err
			}
		}
	}
	return rendered, nil
}

func renderRepoWithMatrix(root, id string, matrixBytes []byte) ([]RenderedFile, error) {
	repoDir := filepath.Join(root, "recipes", id)
	tagsPath := filepath.Join(repoDir, recipe.TagManifestName)
	tagsData, err := os.ReadFile(tagsPath)
	if err != nil {
		return nil, fmt.Errorf("recipes/%s/%s: matrix rendering requires %s: %w", id, recipe.MatrixFileName, recipe.TagManifestName, err)
	}
	manifest, err := recipe.ParseTagManifest("recipes/"+id+"/"+recipe.TagManifestName, id, tagsData)
	if err != nil {
		return nil, err
	}

	var spec MatrixSpec
	dec := json.NewDecoder(bytes.NewReader(matrixBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return nil, fmt.Errorf("recipes/%s/%s: %w", id, recipe.MatrixFileName, err)
	}
	if len(spec.Streams) == 0 {
		return nil, fmt.Errorf("recipes/%s/%s: streams must not be empty", id, recipe.MatrixFileName)
	}
	defaultTemplate := spec.Template
	if defaultTemplate == "" {
		defaultTemplate = "recipe.json.tmpl"
	}

	streamByName := make(map[string]recipe.Stream, len(manifest.Streams))
	for _, s := range manifest.Streams {
		streamByName[s.Name] = s
	}
	for name := range spec.Streams {
		if _, ok := streamByName[name]; !ok {
			return nil, fmt.Errorf("recipes/%s/%s: stream %q is not declared in %s", id, recipe.MatrixFileName, name, recipe.TagManifestName)
		}
	}

	defaultIdx := manifest.DefaultStreamIndex()
	var out []RenderedFile
	for i, s := range manifest.Streams {
		rawParams, ok := spec.Streams[s.Name]
		if !ok {
			continue
		}
		tmplRel := defaultTemplate
		if rawTmpl, has := rawParams["template"]; has {
			tStr, ok := rawTmpl.(string)
			if !ok || tStr == "" {
				return nil, fmt.Errorf("recipes/%s/%s: stream %s template must be a non-empty string", id, recipe.MatrixFileName, s.Name)
			}
			tmplRel = tStr
		}
		if strings.ContainsAny(tmplRel, "\\:") || strings.HasPrefix(tmplRel, "/") || !oci.IsSafeRelPath(path.Clean(tmplRel)) {
			return nil, fmt.Errorf("recipes/%s/%s: template path %q must stay inside recipes/%s", id, recipe.MatrixFileName, tmplRel, id)
		}
		tmplFile := filepath.Join(repoDir, filepath.FromSlash(path.Clean(tmplRel)))
		tmplBytes, err := os.ReadFile(tmplFile)
		if err != nil {
			return nil, fmt.Errorf("recipes/%s/%s: reading template %s: %w", id, recipe.MatrixFileName, tmplRel, err)
		}

		params := map[string]any{}
		maps.Copy(params, spec.Shared)
		for k, v := range rawParams {
			if k == "template" {
				continue
			}
			params[k] = v
		}
		relFile := path.Join(id, s.Recipe)
		data := RenderData{
			ID:      manifest.ID,
			Stream:  s.Name,
			Recipe:  s.Recipe,
			Tags:    append([]string(nil), s.Tags...),
			Default: i == defaultIdx,
			Shared:  spec.Shared,
			Params:  params,
		}

		rendered, err := executeRecipeTemplate(id, relFile, tmplRel, tmplBytes, data)
		if err != nil {
			return nil, fmt.Errorf("recipes/%s: stream %s: %w", id, s.Name, err)
		}
		parsed, err := recipe.Parse("recipes/"+relFile, rendered)
		if err != nil {
			return nil, fmt.Errorf("recipes/%s: rendered %s is invalid: %w", id, relFile, err)
		}
		if parsed.ID != manifest.ID {
			return nil, fmt.Errorf("recipes/%s: rendered %s has id %q, want %q", id, relFile, parsed.ID, manifest.ID)
		}
		out = append(out, RenderedFile{
			RepoID:  id,
			Stream:  s.Name,
			RelFile: relFile,
			Bytes:   rendered,
		})
	}
	return out, nil
}

func executeRecipeTemplate(repoID, relFile, tmplName string, tmplBytes []byte, data RenderData) ([]byte, error) {
	recipeDir := path.Dir(relFile) // relative to recipes/, e.g. "php/8.5" or "node"
	funcs := template.FuncMap{
		"json": func(v any) (string, error) {
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			if err := enc.Encode(v); err != nil {
				return "", err
			}
			return strings.TrimSuffix(buf.String(), "\n"), nil
		},
		"rel": func(target string) (string, error) {
			cleanTarget := path.Clean(strings.ReplaceAll(target, `\`, "/"))
			if cleanTarget == "." || cleanTarget == ".." || strings.HasPrefix(cleanTarget, "/") || strings.HasPrefix(cleanTarget, "../") || strings.Contains(cleanTarget, ":") {
				return "", fmt.Errorf("rel target %q must stay inside recipes/", target)
			}
			var fromRecipes string
			if cleanTarget == "_shared" || strings.HasPrefix(cleanTarget, "_shared/") {
				fromRecipes = cleanTarget
			} else {
				fromRecipes = path.Join(repoID, cleanTarget)
			}
			relPath, err := filepath.Rel(filepath.FromSlash(recipeDir), filepath.FromSlash(fromRecipes))
			if err != nil {
				return "", err
			}
			return filepath.ToSlash(relPath), nil
		},
		"join":       strings.Join,
		"split":      strings.Split,
		"replace":    strings.ReplaceAll,
		"hasPrefix":  strings.HasPrefix,
		"hasSuffix":  strings.HasSuffix,
		"trimPrefix": strings.TrimPrefix,
		"trimSuffix": strings.TrimSuffix,
		"lower":      strings.ToLower,
		"upper":      strings.ToUpper,
		"default": func(fallback, val any) any {
			if val == nil {
				return fallback
			}
			if s, ok := val.(string); ok && s == "" {
				return fallback
			}
			return val
		},
		"list": func(items ...any) []any { return items },
		"dict": func(kv ...any) (map[string]any, error) {
			if len(kv)%2 != 0 {
				return nil, fmt.Errorf("dict requires an even number of arguments")
			}
			m := make(map[string]any, len(kv)/2)
			for i := 0; i < len(kv); i += 2 {
				k, ok := kv[i].(string)
				if !ok {
					return nil, fmt.Errorf("dict key %v must be a string", kv[i])
				}
				m[k] = kv[i+1]
			}
			return m, nil
		},
	}

	tmpl, err := template.New(tmplName).Option("missingkey=error").Funcs(funcs).Parse(string(tmplBytes))
	if err != nil {
		return nil, err
	}
	var raw bytes.Buffer
	if err := tmpl.Execute(&raw, data); err != nil {
		return nil, err
	}
	return canonicalJSON(raw.Bytes())
}

func canonicalJSON(raw []byte) ([]byte, error) {
	// Verify the document is a single valid JSON value while preserving key order.
	dec := json.NewDecoder(bytes.NewReader(raw))
	var check any
	if err := dec.Decode(&check); err != nil {
		return nil, fmt.Errorf("template did not produce valid JSON: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("template produced trailing content after JSON document")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return nil, err
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, compact.Bytes(), "", "  "); err != nil {
		return nil, err
	}
	indented.WriteByte('\n')
	return indented.Bytes(), nil
}

// SyncMatrixPins updates matching pinned image references inside recipes/<id>/matrix.json
// files whenever rendered recipes in that repo had their pins refreshed during a
// publication run, and verifies re-rendering reproduces every built recipe exactly.
func SyncMatrixPins(root string, replacements map[string]string, builtByFile map[string][]byte) (map[string][]byte, error) {
	if len(replacements) == 0 || len(builtByFile) == 0 {
		return nil, nil
	}
	ids, err := matrixRepos(root, nil)
	if err != nil {
		return nil, err
	}
	oldKeys := slices.Sorted(maps.Keys(replacements))
	patched := map[string][]byte{}
	for _, id := range ids {
		matrixRel := path.Join("recipes", id, recipe.MatrixFileName)
		matrixPath := filepath.Join(root, filepath.FromSlash(matrixRel))
		origBytes, err := os.ReadFile(matrixPath)
		if err != nil {
			return nil, err
		}
		updated := string(origBytes)
		for _, oldPin := range oldKeys {
			updated = strings.ReplaceAll(updated, oldPin, replacements[oldPin])
		}
		if updated == string(origBytes) {
			continue
		}
		rendered, err := renderRepoWithMatrix(root, id, []byte(updated))
		if err != nil {
			return nil, fmt.Errorf("syncing %s: %w", matrixRel, err)
		}
		for _, rf := range rendered {
			want, built := builtByFile[rf.RelFile]
			if !built {
				continue
			}
			if normalizeLF(want) != string(rf.Bytes) {
				return nil, fmt.Errorf("syncing %s: re-rendered %s does not match prepared recipe", matrixRel, rf.RelFile)
			}
		}
		patched[matrixRel] = []byte(updated)
	}
	return patched, nil
}

func matrixRepos(root string, requested []string) ([]string, error) {
	if len(requested) > 0 {
		ids := make([]string, 0, len(requested))
		seen := map[string]bool{}
		for _, id := range requested {
			id = strings.Trim(strings.ReplaceAll(id, `\`, "/"), "/")
			id = strings.TrimPrefix(id, "recipes/")
			if !oci.IsValidID(id) {
				return nil, fmt.Errorf("invalid repository id %q", id)
			}
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		return ids, nil
	}
	entries, err := os.ReadDir(filepath.Join(root, "recipes"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var ids []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, "_") || name == "no-publish" {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, "recipes", name, recipe.MatrixFileName)); err == nil {
			ids = append(ids, name)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

func normalizeLF(b []byte) string {
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}
