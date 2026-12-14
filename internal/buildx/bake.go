package buildx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/dockerfile"
)

// BakeOptions configures `quasidock buildx bake`.
type BakeOptions struct {
	Files        []string
	Targets      []string
	Overrides    []string
	Stdin        io.Reader
	Print        bool
	Load         bool
	Push         bool
	NoCache      bool
	Pull         bool
	MetadataFile string
	Progress     string
}

// BakeConfig is the decoded collection of groups and targets from bake/compose files.
type BakeConfig struct {
	Groups  map[string]*BakeGroup  `json:"group,omitempty"`
	Targets map[string]*BakeTarget `json:"target,omitempty"`
}

// BakeGroup represents a named group of bake targets.
type BakeGroup struct {
	Targets []string `json:"targets"`
}

// BakeTarget represents a resolved or partial bake build target.
type BakeTarget struct {
	Name             string             `json:"-"`
	BaseDir          string             `json:"-"`
	Inherits         []string           `json:"inherits,omitempty"`
	Context          *string            `json:"context,omitempty"`
	Dockerfile       *string            `json:"dockerfile,omitempty"`
	DockerfileInline *string            `json:"dockerfile-inline,omitempty"`
	Target           *string            `json:"target,omitempty"`
	Recipe           *string            `json:"x-quasidock-recipe,omitempty"`
	Tags             []string           `json:"tags,omitempty"`
	Args             map[string]*string `json:"args,omitempty"`
	Labels           map[string]*string `json:"labels,omitempty"`
	Annotations      []string           `json:"annotations,omitempty"`
	Platforms        []string           `json:"platforms,omitempty"`
	Outputs          []string           `json:"output,omitempty"`
	Secrets          []string           `json:"secret,omitempty"`
	Contexts         map[string]string  `json:"contexts,omitempty"`
	CacheFrom        []string           `json:"cache-from,omitempty"`
	CacheTo          []string           `json:"cache-to,omitempty"`
	NoCache          *bool              `json:"no-cache,omitempty"`
	Pull             *bool              `json:"pull,omitempty"`
}

var defaultBakeFiles = []string{
	"compose.yaml",
	"compose.yml",
	"docker-compose.yml",
	"docker-compose.yaml",
	"docker-bake.json",
	"docker-bake.override.json",
	"docker-bake.hcl",
	"docker-bake.override.hcl",
}

// RunBake loads bake/compose files, resolves inheritance, overrides, groups, and
// cross-target dependencies, and executes or prints the build plan.
func RunBake(ctx *context.Context, opts BakeOptions) (map[string]*BuildOutcome, error) {
	if opts.Progress != "" {
		if _, err := ParseProgress(opts.Progress); err != nil {
			return nil, err
		}
	}

	cfg, err := LoadBakeConfig(ctx, opts.Files, opts.Stdin)
	if err != nil {
		return nil, err
	}

	resolvedTargets, err := resolveAllInheritance(cfg.Targets)
	if err != nil {
		return nil, err
	}
	cfg.Targets = resolvedTargets

	if err := applyBakeSetOverrides(cfg.Targets, opts.Overrides); err != nil {
		return nil, err
	}

	requested := opts.Targets
	if len(requested) == 0 {
		requested = []string{"default"}
	}
	selectedNames, err := expandBakeTargets(cfg, requested)
	if err != nil {
		return nil, err
	}

	planOrder, neededTargets, err := topoSortBakeTargets(cfg.Targets, selectedNames)
	if err != nil {
		return nil, err
	}

	for _, name := range planOrder {
		bt := cfg.Targets[name]
		if _, err := ParsePlatforms(bt.Platforms); err != nil {
			return nil, fmt.Errorf("target %q: %w", name, err)
		}
		if opts.NoCache {
			v := true
			bt.NoCache = &v
		}
		if opts.Pull {
			v := true
			bt.Pull = &v
		}
	}

	if opts.Print {
		printed := struct {
			Group  map[string]*BakeGroup  `json:"group,omitempty"`
			Target map[string]*BakeTarget `json:"target"`
		}{
			Group:  map[string]*BakeGroup{},
			Target: map[string]*BakeTarget{},
		}
		for _, name := range planOrder {
			printed.Target[name] = cfg.Targets[name]
		}
		for _, name := range requested {
			if grp, ok := cfg.Groups[name]; ok {
				printed.Group[name] = grp
			}
		}
		var out io.Writer = os.Stdout
		if ctx != nil && ctx.Stdout != nil {
			out = ctx.Stdout
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return nil, enc.Encode(printed)
	}

	if ctx == nil || ctx.Store == nil {
		return nil, errors.New("bake requires an open store")
	}

	outcomes := make(map[string]*BuildOutcome, len(planOrder))
	depRefs := make(map[string]string, len(planOrder))
	metadata := make(map[string]BuildMetadata, len(planOrder))

	if len(planOrder) > 0 {
		bakeCtx := *ctx
		var ioMu sync.Mutex
		if ctx.Stdout != nil {
			bakeCtx.Stdout = &bakeSyncWriter{mu: &ioMu, w: ctx.Stdout}
		} else {
			bakeCtx.Stdout = &bakeSyncWriter{mu: &ioMu, w: os.Stdout}
		}
		if ctx.Stderr != nil {
			bakeCtx.Stderr = &bakeSyncWriter{mu: &ioMu, w: ctx.Stderr}
		} else {
			bakeCtx.Stderr = &bakeSyncWriter{mu: &ioMu, w: os.Stderr}
		}

		inDegree := make(map[string]int, len(planOrder))
		dependents := make(map[string][]string, len(planOrder))
		for _, name := range planOrder {
			bt := cfg.Targets[name]
			seenDeps := make(map[string]bool)
			for _, v := range bt.Contexts {
				if dep, isTarget := strings.CutPrefix(v, "target:"); isTarget && !seenDeps[dep] {
					seenDeps[dep] = true
					inDegree[name]++
					dependents[dep] = append(dependents[dep], name)
				}
			}
		}

		var queue []string
		for _, name := range planOrder {
			if inDegree[name] == 0 {
				queue = append(queue, name)
			}
		}

		var (
			mu       sync.Mutex
			cond     = sync.NewCond(&mu)
			active   int
			firstErr error
		)

		numWorkers := min(len(planOrder), 4)
		var wg sync.WaitGroup
		wg.Add(numWorkers)
		for w := 0; w < numWorkers; w++ {
			go func() {
				defer wg.Done()
				for {
					mu.Lock()
					for firstErr == nil && len(queue) == 0 && active > 0 {
						cond.Wait()
					}
					if firstErr != nil || (len(queue) == 0 && active == 0) {
						mu.Unlock()
						return
					}
					name := queue[0]
					queue = queue[1:]
					active++
					bt := cfg.Targets[name]
					depRefsSnap := maps.Clone(depRefs)
					mu.Unlock()

					req, reqErr := bakeTargetToBuildRequest(bt, opts, neededTargets[name], depRefsSnap)
					var outcome *BuildOutcome
					if reqErr != nil {
						reqErr = fmt.Errorf("target %q: %w", name, reqErr)
					} else {
						bakeCtx.Note("baking target %s", name)
						outcome, reqErr = RunBuild(&bakeCtx, req)
						if reqErr != nil {
							reqErr = fmt.Errorf("target %q: %w", name, reqErr)
						}
					}

					mu.Lock()
					active--
					if reqErr != nil {
						if firstErr == nil {
							firstErr = reqErr
						}
						cond.Broadcast()
						mu.Unlock()
						continue
					}

					outcomes[name] = outcome
					metadata[name] = outcome.Metadata
					if outcome.Image != nil {
						ref := outcome.Image.ManifestDigest
						if len(req.Tags) > 0 {
							tagBase, _, _ := strings.Cut(req.Tags[0], "@")
							ref = tagBase + "@" + outcome.Image.ManifestDigest
						} else if outcome.Image.Config.ID != "" {
							ref = outcome.Image.Config.ID + "@" + outcome.Image.ManifestDigest
						}
						depRefs[name] = ref
					}
					for _, child := range dependents[name] {
						inDegree[child]--
						if inDegree[child] == 0 {
							queue = append(queue, child)
						}
					}
					cond.Broadcast()
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if firstErr != nil {
			return nil, firstErr
		}
	}

	if opts.MetadataFile != "" {
		if err := WriteMetadataFile(opts.MetadataFile, metadata); err != nil {
			return nil, fmt.Errorf("writing metadata-file %s: %w", opts.MetadataFile, err)
		}
	}

	return outcomes, nil
}

type bakeSyncWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (s *bakeSyncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// LoadBakeConfig reads the specified bake/compose files (or discovers default files in cwd).
func LoadBakeConfig(ctx *context.Context, files []string, stdin io.Reader) (*BakeConfig, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		for _, candidate := range defaultBakeFiles {
			if _, statErr := os.Stat(candidate); statErr == nil {
				files = append(files, candidate)
			}
		}
		if len(files) == 0 {
			return nil, errors.New("couldn't find a bake definition (checked compose.yaml, docker-compose.yml, docker-bake.json, docker-bake.hcl)")
		}
	}

	var composeFiles []string
	var hclSources []bakeFileSource
	var tempComposeFiles []string
	defer func() {
		for _, tmp := range tempComposeFiles {
			_ = os.Remove(tmp)
		}
	}()

	for _, f := range files {
		if f == "-" {
			if stdin == nil {
				stdin = os.Stdin
			}
			data, readErr := io.ReadAll(stdin)
			if readErr != nil {
				return nil, fmt.Errorf("reading bake definition from stdin: %w", readErr)
			}
			trimmed := bytes.TrimSpace(data)
			if len(trimmed) == 0 {
				return nil, errors.New("bake definition read from stdin is empty")
			}
			if trimmed[0] == '{' {
				hclSources = append(hclSources, bakeFileSource{
					name:    "stdin.json",
					baseDir: cwd,
					data:    data,
					isJSON:  true,
				})
				continue
			}
			if looksLikeComposeYAML(trimmed) {
				tmpFile, tmpErr := os.CreateTemp("", "quasidock-bake-*.yaml")
				if tmpErr != nil {
					return nil, tmpErr
				}
				tmpPath := tmpFile.Name()
				tempComposeFiles = append(tempComposeFiles, tmpPath)
				if _, wErr := tmpFile.Write(data); wErr != nil {
					_ = tmpFile.Close()
					return nil, wErr
				}
				if cErr := tmpFile.Close(); cErr != nil {
					return nil, cErr
				}
				composeFiles = append(composeFiles, tmpPath)
				continue
			}
			hclSources = append(hclSources, bakeFileSource{
				name:    "stdin.hcl",
				baseDir: cwd,
				data:    data,
				isJSON:  false,
			})
			continue
		}

		absPath, err := filepath.Abs(f)
		if err != nil {
			return nil, err
		}
		lower := strings.ToLower(absPath)
		switch {
		case strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml"):
			composeFiles = append(composeFiles, absPath)
		default:
			data, err := os.ReadFile(absPath)
			if err != nil {
				return nil, fmt.Errorf("reading %s: %w", f, err)
			}
			isJSON := sniffBakeFormat(absPath, data) == "json"
			hclSources = append(hclSources, bakeFileSource{
				name:    absPath,
				baseDir: filepath.Dir(absPath),
				data:    data,
				isJSON:  isJSON,
			})
		}
	}

	merged := &BakeConfig{
		Groups:  map[string]*BakeGroup{},
		Targets: map[string]*BakeTarget{},
	}

	if len(composeFiles) > 0 {
		compCfg, err := loadBakeComposeFiles(ctx, composeFiles, cwd)
		if err != nil {
			return nil, err
		}
		mergeBakeConfig(merged, compCfg)
	}

	if len(hclSources) > 0 {
		var env map[string]string
		if ctx != nil && ctx.Env != nil {
			env = ctx.Env
		} else {
			env = currentEnvMap()
		}
		hclCfg, err := loadBakeHCLFiles(hclSources, env, cwd)
		if err != nil {
			return nil, err
		}
		mergeBakeConfig(merged, hclCfg)
	}

	return merged, nil
}

func looksLikeComposeYAML(data []byte) bool {
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		s := strings.TrimSpace(string(line))
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		if strings.HasPrefix(s, "services:") || strings.HasPrefix(s, "name:") || strings.HasPrefix(s, "version:") {
			return true
		}
		return false
	}
	return false
}

func currentEnvMap() map[string]string {
	raw := os.Environ()
	out := make(map[string]string, len(raw))
	for _, entry := range raw {
		if k, v, ok := strings.Cut(entry, "="); ok {
			out[k] = v
		}
	}
	return out
}

func mergeBakeConfig(dst, src *BakeConfig) {
	if src == nil {
		return
	}
	for name, grp := range src.Groups {
		if grp == nil {
			continue
		}
		dst.Groups[name] = &BakeGroup{Targets: slices.Clone(grp.Targets)}
	}
	for name, tgt := range src.Targets {
		if tgt == nil {
			continue
		}
		dst.Targets[name] = mergeBakeTarget(dst.Targets[name], tgt)
	}
}

func mergeBakeTarget(dst, src *BakeTarget) *BakeTarget {
	if src == nil {
		return dst
	}
	if dst == nil {
		cp := *src
		cp.Inherits = slices.Clone(src.Inherits)
		cp.Tags = slices.Clone(src.Tags)
		cp.Annotations = slices.Clone(src.Annotations)
		cp.Platforms = slices.Clone(src.Platforms)
		cp.Outputs = slices.Clone(src.Outputs)
		cp.Secrets = slices.Clone(src.Secrets)
		cp.CacheFrom = slices.Clone(src.CacheFrom)
		cp.CacheTo = slices.Clone(src.CacheTo)
		cp.Args = clonePtrMap(src.Args)
		cp.Labels = clonePtrMap(src.Labels)
		cp.Contexts = maps.Clone(src.Contexts)
		return &cp
	}

	out := *dst
	if src.Name != "" {
		out.Name = src.Name
	}
	if src.BaseDir != "" {
		out.BaseDir = src.BaseDir
	}
	if src.Inherits != nil {
		out.Inherits = slices.Clone(src.Inherits)
	} else {
		out.Inherits = slices.Clone(dst.Inherits)
	}
	if src.Context != nil {
		v := *src.Context
		out.Context = &v
	}
	if src.Dockerfile != nil {
		v := *src.Dockerfile
		out.Dockerfile = &v
	}
	if src.DockerfileInline != nil {
		v := *src.DockerfileInline
		out.DockerfileInline = &v
	}
	if src.Target != nil {
		v := *src.Target
		out.Target = &v
	}
	if src.Recipe != nil {
		v := *src.Recipe
		out.Recipe = &v
	}
	if src.NoCache != nil {
		v := *src.NoCache
		out.NoCache = &v
	}
	if src.Pull != nil {
		v := *src.Pull
		out.Pull = &v
	}

	if src.Tags != nil {
		out.Tags = slices.Clone(src.Tags)
	} else {
		out.Tags = slices.Clone(dst.Tags)
	}
	if src.Annotations != nil {
		out.Annotations = slices.Clone(src.Annotations)
	} else {
		out.Annotations = slices.Clone(dst.Annotations)
	}
	if src.Platforms != nil {
		out.Platforms = slices.Clone(src.Platforms)
	} else {
		out.Platforms = slices.Clone(dst.Platforms)
	}
	if src.Outputs != nil {
		out.Outputs = slices.Clone(src.Outputs)
	} else {
		out.Outputs = slices.Clone(dst.Outputs)
	}
	if src.Secrets != nil {
		out.Secrets = slices.Clone(src.Secrets)
	} else {
		out.Secrets = slices.Clone(dst.Secrets)
	}
	if src.CacheFrom != nil {
		out.CacheFrom = slices.Clone(src.CacheFrom)
	} else {
		out.CacheFrom = slices.Clone(dst.CacheFrom)
	}
	if src.CacheTo != nil {
		out.CacheTo = slices.Clone(src.CacheTo)
	} else {
		out.CacheTo = slices.Clone(dst.CacheTo)
	}

	out.Args = mergePtrMap(dst.Args, src.Args)
	out.Labels = mergePtrMap(dst.Labels, src.Labels)
	out.Contexts = mergeStringMap(dst.Contexts, src.Contexts)
	return &out
}

func clonePtrMap(src map[string]*string) map[string]*string {
	if src == nil {
		return nil
	}
	out := make(map[string]*string, len(src))
	for k, v := range src {
		if v == nil {
			out[k] = nil
		} else {
			cp := *v
			out[k] = &cp
		}
	}
	return out
}

func mergePtrMap(dst, src map[string]*string) map[string]*string {
	if dst == nil && src == nil {
		return nil
	}
	out := clonePtrMap(dst)
	if out == nil {
		out = map[string]*string{}
	}
	for k, v := range src {
		if v == nil {
			out[k] = nil
		} else {
			cp := *v
			out[k] = &cp
		}
	}
	return out
}

func mergeStringMap(dst, src map[string]string) map[string]string {
	if dst == nil && src == nil {
		return nil
	}
	out := maps.Clone(dst)
	if out == nil {
		out = map[string]string{}
	}
	for k, v := range src {
		out[k] = v
	}
	return out
}

func resolveAllInheritance(targets map[string]*BakeTarget) (map[string]*BakeTarget, error) {
	resolved := make(map[string]*BakeTarget, len(targets))
	state := make(map[string]int, len(targets)) // 0=unvisited, 1=visiting, 2=done

	var resolveOne func(name string) (*BakeTarget, error)
	resolveOne = func(name string) (*BakeTarget, error) {
		if state[name] == 2 {
			return resolved[name], nil
		}
		if state[name] == 1 {
			return nil, fmt.Errorf("inheritance cycle involving target %q", name)
		}
		bt, ok := targets[name]
		if !ok {
			return nil, fmt.Errorf("unknown inherited target %q", name)
		}
		state[name] = 1
		var acc *BakeTarget
		for _, parent := range bt.Inherits {
			parentResolved, err := resolveOne(parent)
			if err != nil {
				return nil, err
			}
			acc = mergeBakeTarget(acc, parentResolved)
		}
		acc = mergeBakeTarget(acc, bt)
		acc.Inherits = nil
		acc.Name = name
		state[name] = 2
		resolved[name] = acc
		return acc, nil
	}

	for name := range targets {
		if _, err := resolveOne(name); err != nil {
			return nil, err
		}
	}
	return resolved, nil
}

func applyBakeSetOverrides(targets map[string]*BakeTarget, overrides []string) error {
	for _, raw := range overrides {
		lhs, rhs, hasVal := strings.Cut(raw, "=")
		targetPattern, attrPath, ok := strings.Cut(lhs, ".")
		if !ok || targetPattern == "" || attrPath == "" {
			return fmt.Errorf("invalid --set override %q: expected TARGET.ATTR[=VALUE]", raw)
		}
		matched := false
		for name, bt := range targets {
			isMatch, err := path.Match(targetPattern, name)
			if err != nil {
				return fmt.Errorf("invalid target pattern %q in --set %q: %w", targetPattern, raw, err)
			}
			if !isMatch {
				continue
			}
			matched = true
			if err := applyTargetOverride(bt, attrPath, rhs, hasVal); err != nil {
				return fmt.Errorf("--set %q on target %q: %w", raw, name, err)
			}
		}
		if !matched {
			return fmt.Errorf("--set %q matched no targets", raw)
		}
	}
	return nil
}

func applyTargetOverride(bt *BakeTarget, attrPath, val string, hasVal bool) error {
	key, subKey, hasSub := strings.Cut(attrPath, ".")
	switch key {
	case "context":
		if !hasVal {
			return errors.New("context requires a value")
		}
		v := val
		bt.Context = &v
	case "dockerfile":
		if !hasVal {
			return errors.New("dockerfile requires a value")
		}
		v := val
		bt.Dockerfile = &v
	case "dockerfile-inline":
		if !hasVal {
			return errors.New("dockerfile-inline requires a value")
		}
		v := val
		bt.DockerfileInline = &v
	case "target":
		if !hasVal {
			return errors.New("target requires a value")
		}
		v := val
		bt.Target = &v
	case "x-quasidock-recipe":
		if !hasVal {
			return errors.New("x-quasidock-recipe requires a value")
		}
		v := val
		bt.Recipe = &v
	case "tags":
		bt.Tags = parseBakeSetList(val, hasVal)
	case "platforms":
		bt.Platforms = parseBakeSetList(val, hasVal)
	case "output":
		if !hasVal || val == "" {
			bt.Outputs = nil
		} else {
			bt.Outputs = []string{val}
		}
	case "secret":
		if !hasVal || val == "" {
			bt.Secrets = nil
		} else {
			bt.Secrets = append(bt.Secrets, val)
		}
	case "cache-from":
		if !hasVal || val == "" {
			bt.CacheFrom = nil
		} else {
			bt.CacheFrom = append(bt.CacheFrom, val)
		}
	case "cache-to":
		if !hasVal || val == "" {
			bt.CacheTo = nil
		} else {
			bt.CacheTo = append(bt.CacheTo, val)
		}
	case "annotations":
		if !hasVal || val == "" {
			bt.Annotations = nil
		} else {
			bt.Annotations = append(bt.Annotations, val)
		}
	case "args":
		if !hasSub || subKey == "" {
			return errors.New("args override must be args.NAME=VALUE")
		}
		if bt.Args == nil {
			bt.Args = map[string]*string{}
		}
		if !hasVal {
			bt.Args[subKey] = nil
		} else {
			cp := val
			bt.Args[subKey] = &cp
		}
	case "labels":
		if !hasSub || subKey == "" {
			return errors.New("labels override must be labels.NAME=VALUE")
		}
		if bt.Labels == nil {
			bt.Labels = map[string]*string{}
		}
		if !hasVal {
			bt.Labels[subKey] = nil
		} else {
			cp := val
			bt.Labels[subKey] = &cp
		}
	case "contexts":
		if !hasSub || subKey == "" {
			return errors.New("contexts override must be contexts.NAME=VALUE")
		}
		if bt.Contexts == nil {
			bt.Contexts = map[string]string{}
		}
		if !hasVal || val == "" {
			delete(bt.Contexts, subKey)
		} else {
			bt.Contexts[subKey] = val
		}
	case "no-cache":
		b := true
		if hasVal {
			parsed, err := strconv.ParseBool(val)
			if err != nil {
				return fmt.Errorf("invalid bool %q for no-cache", val)
			}
			b = parsed
		}
		bt.NoCache = &b
	case "pull":
		b := true
		if hasVal {
			parsed, err := strconv.ParseBool(val)
			if err != nil {
				return fmt.Errorf("invalid bool %q for pull", val)
			}
			b = parsed
		}
		bt.Pull = &b
	default:
		return fmt.Errorf("unsupported target attribute %q in --set", attrPath)
	}
	return nil
}

func parseBakeSetList(val string, hasVal bool) []string {
	if !hasVal || strings.TrimSpace(val) == "" {
		return nil
	}
	return splitComma(val)
}

func expandBakeTargets(cfg *BakeConfig, requested []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	visiting := map[string]bool{}

	var expand func(name string) error
	expand = func(name string) error {
		if grp, ok := cfg.Groups[name]; ok {
			if visiting[name] {
				return fmt.Errorf("group expansion cycle involving %q", name)
			}
			visiting[name] = true
			for _, ref := range grp.Targets {
				if err := expand(ref); err != nil {
					return err
				}
			}
			visiting[name] = false
			return nil
		}
		if _, ok := cfg.Targets[name]; ok {
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
			return nil
		}
		return fmt.Errorf("failed to find target %s", name)
	}

	for _, name := range requested {
		if err := expand(name); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func topoSortBakeTargets(targets map[string]*BakeTarget, seeds []string) ([]string, map[string]bool, error) {
	order := make([]string, 0, len(seeds))
	neededAsDep := make(map[string]bool)
	state := make(map[string]int, len(targets))

	var visit func(name string) error
	visit = func(name string) error {
		switch state[name] {
		case 2:
			return nil
		case 1:
			return fmt.Errorf("target context dependency cycle involving %q", name)
		}
		bt, ok := targets[name]
		if !ok {
			return fmt.Errorf("failed to find target %s", name)
		}
		state[name] = 1

		ctxNames := make([]string, 0, len(bt.Contexts))
		for k := range bt.Contexts {
			ctxNames = append(ctxNames, k)
		}
		sort.Strings(ctxNames)
		for _, k := range ctxNames {
			val := bt.Contexts[k]
			if dep, isTarget := strings.CutPrefix(val, "target:"); isTarget {
				if dep == "" {
					return fmt.Errorf("target %q contexts.%s has empty target: reference", name, k)
				}
				neededAsDep[dep] = true
				if err := visit(dep); err != nil {
					return err
				}
			}
		}

		state[name] = 2
		order = append(order, name)
		return nil
	}

	for _, s := range seeds {
		if err := visit(s); err != nil {
			return nil, nil, err
		}
	}
	return order, neededAsDep, nil
}

func bakeTargetToBuildRequest(bt *BakeTarget, opts BakeOptions, isDep bool, depRefs map[string]string) (BuildRequest, error) {
	req := BuildRequest{
		Tags:        slices.Clone(bt.Tags),
		Platforms:   slices.Clone(bt.Platforms),
		Outputs:     slices.Clone(bt.Outputs),
		Annotations: slices.Clone(bt.Annotations),
		Secrets:     slices.Clone(bt.Secrets),
		CacheFrom:   slices.Clone(bt.CacheFrom),
		CacheTo:     slices.Clone(bt.CacheTo),
		Load:        opts.Load || isDep,
		Push:        opts.Push,
		Progress:    opts.Progress,
	}

	contextDir := ""
	if bt.Context != nil && *bt.Context != "" {
		contextDir = resolveBakePath(*bt.Context, bt.BaseDir)
	} else if bt.BaseDir != "" {
		contextDir = bt.BaseDir
	}
	req.ContextDir = contextDir

	if bt.Recipe != nil && *bt.Recipe != "" {
		req.PositionalPath = resolveBakePath(*bt.Recipe, bt.BaseDir)
	}
	if bt.DockerfileInline != nil && *bt.DockerfileInline != "" {
		req.DockerfileInline = *bt.DockerfileInline
	} else if bt.Dockerfile != nil && *bt.Dockerfile != "" {
		df := *bt.Dockerfile
		if !filepath.IsAbs(df) && contextDir != "" {
			df = filepath.Join(contextDir, df)
		} else {
			df = resolveBakePath(df, bt.BaseDir)
		}
		req.File = df
	}
	if bt.Target != nil {
		req.Target = *bt.Target
	}
	if bt.NoCache != nil {
		req.NoCache = *bt.NoCache
	}
	if bt.Pull != nil {
		req.Pull = *bt.Pull
	}

	if len(bt.Args) > 0 {
		req.BuildArgs = make(map[string]string, len(bt.Args))
		for k, v := range bt.Args {
			if v != nil {
				req.BuildArgs[k] = *v
			}
		}
	}
	if len(bt.Labels) > 0 {
		keys := make([]string, 0, len(bt.Labels))
		for k := range bt.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if bt.Labels[k] != nil {
				req.Labels = append(req.Labels, k+"="+*bt.Labels[k])
			}
		}
	}

	if len(bt.Contexts) > 0 {
		req.ResolvedContexts = make(map[string]dockerfile.NamedContext, len(bt.Contexts))
		for k, v := range bt.Contexts {
			if depName, isTarget := strings.CutPrefix(v, "target:"); isTarget {
				ref, ok := depRefs[depName]
				if !ok || ref == "" {
					return BuildRequest{}, fmt.Errorf("context %q references target:%s which produced no image", k, depName)
				}
				req.ResolvedContexts[k] = dockerfile.NamedContext{
					Kind:  dockerfile.ContextKindImage,
					Value: ref,
				}
				continue
			}
			base := bt.BaseDir
			if base == "" {
				base = contextDir
			}
			_, nc, _, err := ParseBuildContext(k+"="+v, base, true)
			if err != nil {
				return BuildRequest{}, err
			}
			req.ResolvedContexts[k] = nc
		}
	}

	return req, nil
}
