// Package publishing describes the allowlisted recipe graph and staged results.
package publishing

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/quasidock/quasidock/internal/oci"
)

const Registry = "ghcr.io/quasidock/quasidock"

var pinPattern = regexp.MustCompile(`"([A-Za-z0-9_.-]+):([^"@ ]+)@(sha256:[0-9a-f]{64})"`)
var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

type Pin struct{ ID, Version, Digest string }
type Recipe struct {
	File    string `json:"-"`
	ID      string `json:"id"`
	Version string `json:"version"`
	Pins    []Pin  `json:"-"`
	Bytes   []byte `json:"-"`
}
type Report struct {
	Recipe     string   `json:"recipe"`
	ID         string   `json:"id"`
	Version    string   `json:"version"`
	Digest     string   `json:"digest"`
	Commit     string   `json:"commit"`
	Tag        string   `json:"tag"`
	Registry   string   `json:"registry"`
	Pins       []Pin    `json:"pins"`
	Sources    []string `json:"sources"`
	RecipeJSON []byte   `json:"recipe_bytes"`
}

func (r Report) Ref() string { return r.Registry + "/" + r.ID + "@" + r.Digest }
func (r Recipe) Job() string {
	return "image_" + strings.ReplaceAll(strings.ReplaceAll(r.ID, "-", "_"), ".", "_")
}

func Parse(file string, data []byte) (Recipe, error) {
	r := Recipe{File: file, Bytes: data}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, err
	}
	if r.ID == "" || r.Version == "" {
		return r, fmt.Errorf("%s: missing id or version", file)
	}
	if !oci.IsValidID(r.ID) {
		return r, fmt.Errorf("%s: invalid recipe id %q", file, r.ID)
	}
	seen := map[string]Pin{}
	for _, match := range pinPattern.FindAllSubmatch(data, -1) {
		p := Pin{string(match[1]), string(match[2]), string(match[3])}
		if prior, ok := seen[p.ID]; ok && prior != p {
			return r, fmt.Errorf("%s pins conflicting versions of %s", file, p.ID)
		}
		seen[p.ID] = p
	}
	for _, p := range seen {
		r.Pins = append(r.Pins, p)
	}
	sort.Slice(r.Pins, func(i, j int) bool { return r.Pins[i].ID < r.Pins[j].ID })
	return r, nil
}

func Load(root string) ([]Recipe, error) {
	list, err := os.ReadFile(filepath.Join(root, "scripts", "published-recipes.txt"))
	if err != nil {
		return nil, err
	}
	var recipes []Recipe
	ids, jobs := map[string]bool{}, map[string]bool{}
	for _, line := range strings.Split(string(list), "\n") {
		file := strings.TrimSpace(line)
		if file == "" || strings.HasPrefix(file, "#") {
			continue
		}
		if filepath.Base(file) != file || !strings.HasSuffix(file, ".json") {
			return nil, fmt.Errorf("recipe is outside publish allowlist directory: %s", file)
		}
		data, err := os.ReadFile(filepath.Join(root, "recipes", file))
		if err != nil {
			return nil, err
		}
		r, err := Parse(file, data)
		if err != nil {
			return nil, err
		}
		if ids[r.ID] || jobs[r.Job()] {
			return nil, fmt.Errorf("duplicate recipe id or workflow job: %s", r.ID)
		}
		ids[r.ID], jobs[r.Job()] = true, true
		recipes = append(recipes, r)
	}
	for _, r := range recipes {
		for _, p := range r.Pins {
			if !ids[p.ID] {
				return nil, fmt.Errorf("%s depends on %s outside the publish allowlist", r.File, p.ID)
			}
			if p.ID == r.ID {
				return nil, fmt.Errorf("%s pins itself; publication requires an explicit seed", r.File)
			}
		}
	}
	if _, err := Order(recipes); err != nil {
		return nil, err
	}
	return recipes, nil
}

func Order(recipes []Recipe) ([]Recipe, error) {
	var ordered []Recipe
	done := map[string]bool{}
	for len(ordered) < len(recipes) {
		progress := false
		for _, r := range recipes {
			if done[r.ID] {
				continue
			}
			ready := true
			for _, p := range r.Pins {
				if !done[p.ID] {
					ready = false
				}
			}
			if ready {
				done[r.ID] = true
				ordered = append(ordered, r)
				progress = true
			}
		}
		if !progress {
			return nil, fmt.Errorf("cycle in published recipe dependencies")
		}
	}
	return ordered, nil
}

// Prepare updates only dependency references; source URLs and hashes stay exact.
func (p Plan) Prepare(r Recipe, recipes []Recipe, reports map[string]Report) ([]byte, error) {
	if _, selected := p.Selected[r.ID]; !selected {
		return nil, fmt.Errorf("%s is not selected for this run", r.File)
	}
	data := string(r.Bytes)
	for _, pin := range r.Pins {
		if _, selected := p.Selected[pin.ID]; !selected {
			continue
		}
		dep, ok := reports[pin.ID]
		if !ok {
			return nil, fmt.Errorf("%s: missing result for dependency %s", r.File, pin.ID)
		}
		index := slices.IndexFunc(recipes, func(candidate Recipe) bool { return candidate.ID == pin.ID })
		if index == -1 {
			return nil, fmt.Errorf("%s: unknown dependency %s", r.File, pin.ID)
		}
		if err := p.checkReport(recipes[index], dep); err != nil {
			return nil, err
		}
		old := fmt.Sprintf("\"%s:%s@%s\"", pin.ID, pin.Version, pin.Digest)
		updated := fmt.Sprintf("\"%s:%s@%s\"", pin.ID, dep.Version, dep.Digest)
		data = strings.ReplaceAll(data, old, updated)
	}
	return []byte(data), nil
}

func ReadReports(dir string) (map[string]Report, error) {
	reports := map[string]Report{}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return reports, err
	}
	defer func() { _ = root.Close() }()
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".report.json") {
			return nil
		}
		data, err := root.ReadFile(path)
		if err != nil {
			return err
		}
		var r Report
		if err := json.Unmarshal(data, &r); err != nil {
			return err
		}
		if _, exists := reports[r.ID]; exists {
			return fmt.Errorf("duplicate result for %s", r.ID)
		}
		reports[r.ID] = r
		return nil
	})
	return reports, err
}

func (p Plan) ValidateReports(recipes []Recipe, reports map[string]Report) error {
	if len(p.Selected) != len(reports) {
		return fmt.Errorf("expected %d recipe reports, got %d", len(p.Selected), len(reports))
	}
	for _, r := range recipes {
		if _, selected := p.Selected[r.ID]; !selected {
			continue
		}
		report := reports[r.ID]
		if err := p.checkReport(r, report); err != nil {
			return err
		}
		prepared, err := p.Prepare(r, recipes, reports)
		if err != nil {
			return err
		}
		if string(prepared) != string(report.RecipeJSON) {
			return fmt.Errorf("%s report does not match prepared recipe", r.File)
		}
		preparedRecipe, err := Parse(r.File, prepared)
		if err != nil {
			return err
		}
		if !slices.Equal(report.Pins, preparedRecipe.Pins) {
			return fmt.Errorf("%s report pins do not match prepared recipe", r.File)
		}
	}
	return nil
}

func (p Plan) checkReport(r Recipe, report Report) error {
	if report.ID != r.ID || report.Recipe != r.File || report.Version != r.Version || report.Commit != p.Commit || report.Tag != p.Tag || report.Registry != Registry || !digestPattern.MatchString(report.Digest) {
		return fmt.Errorf("invalid or missing report for %s in this publishing run", r.File)
	}
	return nil
}
