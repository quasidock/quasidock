package buildx

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/ext/userfunc"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/quasidock/quasidock/internal/dockerfile"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	"github.com/zclconf/go-cty/cty/function"
)

type bakeFileSource struct {
	name    string
	baseDir string
	data    []byte
	isJSON  bool
}

var bakeRootSchema = &hcl.BodySchema{
	Blocks: []hcl.BlockHeaderSchema{
		{Type: "variable", LabelNames: []string{"name"}},
		{Type: "function", LabelNames: []string{"name"}},
		{Type: "group", LabelNames: []string{"name"}},
		{Type: "target", LabelNames: []string{"name"}},
	},
}

var bakeVarSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: "default"},
		{Name: "type"},
		{Name: "description"},
	},
}

var bakeGroupSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: "targets", Required: true},
	},
}

var bakeTargetSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: "inherits"},
		{Name: "context"},
		{Name: "dockerfile"},
		{Name: "dockerfile-inline"},
		{Name: "target"},
		{Name: "tags"},
		{Name: "args"},
		{Name: "labels"},
		{Name: "annotations"},
		{Name: "platforms"},
		{Name: "output"},
		{Name: "secret"},
		{Name: "contexts"},
		{Name: "cache-from"},
		{Name: "cache-to"},
		{Name: "no-cache"},
		{Name: "pull"},
		{Name: "matrix"},
		{Name: "name"},
		{Name: "x-quasidock-recipe"},
	},
}

func loadBakeHCLFiles(sources []bakeFileSource, env map[string]string, cmdContext string) (*BakeConfig, error) {
	type parsedFile struct {
		file    *hcl.File
		baseDir string
	}
	var parsedFiles []parsedFile
	var allBodies []hcl.Body

	for _, src := range sources {
		var (
			f     *hcl.File
			diags hcl.Diagnostics
		)
		if src.isJSON {
			f, diags = parseJSONFile(src.data, src.name)
		} else {
			f, diags = hclsyntax.ParseConfig(src.data, src.name, hcl.Pos{Line: 1, Column: 1})
		}
		if diags.HasErrors() {
			return nil, fmt.Errorf("%s: %s", src.name, diags.Error())
		}
		parsedFiles = append(parsedFiles, parsedFile{file: f, baseDir: src.baseDir})
		allBodies = append(allBodies, f.Body)
	}

	evalCtx := &hcl.EvalContext{
		Variables: map[string]cty.Value{
			"BAKE_CMD_CONTEXT":    cty.StringVal(cmdContext),
			"BAKE_LOCAL_PLATFORM": cty.StringVal(dockerfile.DefaultPlatform),
		},
		Functions: bakeFunctions(),
	}

	// Collect user-defined functions across all files so they close over evalCtx.
	for _, pf := range parsedFiles {
		funcs, _, fDiags := userfunc.DecodeUserFunctions(pf.file.Body, "function", func() *hcl.EvalContext {
			return evalCtx
		})
		if fDiags.HasErrors() {
			return nil, fmt.Errorf("decoding bake functions: %s", fDiags.Error())
		}
		for name, fn := range funcs {
			evalCtx.Functions[name] = fn
		}
	}

	// Collect variable blocks (later files override earlier defaults).
	varBlocks := map[string]*hcl.Block{}
	var varOrder []string
	for _, pf := range parsedFiles {
		content, _, diags := pf.file.Body.PartialContent(&hcl.BodySchema{
			Blocks: []hcl.BlockHeaderSchema{
				{Type: "variable", LabelNames: []string{"name"}},
			},
		})
		if diags.HasErrors() {
			return nil, fmt.Errorf("reading bake variables: %s", diags.Error())
		}
		for _, blk := range content.Blocks {
			name := blk.Labels[0]
			if _, seen := varBlocks[name]; !seen {
				varOrder = append(varOrder, name)
			}
			varBlocks[name] = blk
		}
	}

	// Evaluate variables in multiple passes to resolve inter-variable references,
	// then overlay environment variables while preserving declared types.
	for pass := 0; pass <= len(varOrder); pass++ {
		progressed := false
		for _, name := range varOrder {
			if _, ok := evalCtx.Variables[name]; ok && pass > 0 {
				continue
			}
			blk := varBlocks[name]
			vc, diags := blk.Body.Content(bakeVarSchema)
			if diags.HasErrors() {
				return nil, fmt.Errorf("variable %q: %s", name, diags.Error())
			}
			val := cty.StringVal("")
			if attr, ok := vc.Attributes["default"]; ok {
				v, vDiags := attr.Expr.Value(evalCtx)
				if vDiags.HasErrors() {
					if pass < len(varOrder) {
						continue
					}
					return nil, fmt.Errorf("variable %q: %s", name, vDiags.Error())
				}
				val = v
			}
			if rawEnv, ok := env[name]; ok {
				coerced, cErr := coerceEnvToCty(rawEnv, val.Type())
				if cErr != nil {
					return nil, fmt.Errorf("variable %q from environment: %w", name, cErr)
				}
				val = coerced
			}
			evalCtx.Variables[name] = val
			progressed = true
		}
		if !progressed {
			break
		}
	}
	// Inject any remaining environment variables not declared as `variable` blocks
	// if they weren't already evaluated (do not overwrite declared variables).
	for k, v := range env {
		if _, exists := evalCtx.Variables[k]; !exists && k != "" {
			evalCtx.Variables[k] = cty.StringVal(v)
		}
	}

	cfg := &BakeConfig{
		Groups:  map[string]*BakeGroup{},
		Targets: map[string]*BakeTarget{},
	}
	matrixAliases := map[string][]string{}

	for _, pf := range parsedFiles {
		content, diags := pf.file.Body.Content(bakeRootSchema)
		if diags.HasErrors() {
			return nil, fmt.Errorf("%s", diags.Error())
		}
		for _, blk := range content.Blocks {
			switch blk.Type {
			case "group":
				gc, gDiags := blk.Body.Content(bakeGroupSchema)
				if gDiags.HasErrors() {
					return nil, fmt.Errorf("group %q: %s", blk.Labels[0], gDiags.Error())
				}
				targets, err := evalStringList(gc.Attributes["targets"].Expr, evalCtx)
				if err != nil {
					return nil, fmt.Errorf("group %q targets: %w", blk.Labels[0], err)
				}
				cfg.Groups[blk.Labels[0]] = &BakeGroup{Targets: targets}

			case "target":
				tName := blk.Labels[0]
				tc, tDiags := blk.Body.Content(bakeTargetSchema)
				if tDiags.HasErrors() {
					return nil, fmt.Errorf("target %q: %s", tName, tDiags.Error())
				}
				if matAttr, hasMatrix := tc.Attributes["matrix"]; hasMatrix {
					expanded, names, err := decodeMatrixTargets(tName, tc, matAttr.Expr, evalCtx, pf.baseDir)
					if err != nil {
						return nil, err
					}
					for _, et := range expanded {
						cfg.Targets[et.Name] = mergeBakeTarget(cfg.Targets[et.Name], et)
					}
					matrixAliases[tName] = names
					continue
				}
				bt, err := decodeTargetContent(tName, tc, evalCtx, pf.baseDir)
				if err != nil {
					return nil, err
				}
				cfg.Targets[tName] = mergeBakeTarget(cfg.Targets[tName], bt)
			}
		}
	}
	_ = allBodies

	// Rewrite group references pointing to matrix target base names.
	for _, grp := range cfg.Groups {
		var expanded []string
		for _, ref := range grp.Targets {
			if names, ok := matrixAliases[ref]; ok {
				expanded = append(expanded, names...)
			} else {
				expanded = append(expanded, ref)
			}
		}
		grp.Targets = expanded
	}
	return cfg, nil
}

func decodeMatrixTargets(baseName string, tc *hcl.BodyContent, matrixExpr hcl.Expression, baseCtx *hcl.EvalContext, baseDir string) ([]*BakeTarget, []string, error) {
	mVal, diags := matrixExpr.Value(baseCtx)
	if diags.HasErrors() {
		return nil, nil, fmt.Errorf("target %q matrix: %s", baseName, diags.Error())
	}
	if !mVal.Type().IsObjectType() && !mVal.Type().IsMapType() {
		return nil, nil, fmt.Errorf("target %q matrix must be an object/map", baseName)
	}
	mMap := mVal.AsValueMap()
	if len(mMap) == 0 {
		return nil, nil, fmt.Errorf("target %q matrix cannot be empty", baseName)
	}

	axes := make([]string, 0, len(mMap))
	for k := range mMap {
		axes = append(axes, k)
	}
	slices.Sort(axes)

	type combo map[string]cty.Value
	combos := []combo{{}}
	for _, axis := range axes {
		listVal := mMap[axis]
		if !listVal.Type().IsTupleType() && !listVal.Type().IsListType() && !listVal.Type().IsSetType() {
			return nil, nil, fmt.Errorf("target %q matrix.%s must be a list", baseName, axis)
		}
		items := listVal.AsValueSlice()
		if len(items) == 0 {
			return nil, nil, fmt.Errorf("target %q matrix.%s cannot be empty", baseName, axis)
		}
		var next []combo
		for _, existing := range combos {
			for _, item := range items {
				c := maps.Clone(existing)
				c[axis] = item
				next = append(next, c)
			}
		}
		combos = next
	}

	var out []*BakeTarget
	var names []string
	seen := map[string]bool{}
	for _, c := range combos {
		childCtx := baseCtx.NewChild()
		childCtx.Variables = make(map[string]cty.Value, len(c))
		for k, v := range c {
			childCtx.Variables[k] = v
		}
		name := ""
		if nameAttr, ok := tc.Attributes["name"]; ok {
			var err error
			name, err = evalString(nameAttr.Expr, childCtx)
			if err != nil {
				return nil, nil, fmt.Errorf("target %q name: %w", baseName, err)
			}
		} else {
			parts := make([]string, 0, len(axes)+1)
			parts = append(parts, baseName)
			for _, axis := range axes {
				parts = append(parts, ctyValueString(c[axis]))
			}
			name = strings.Join(parts, "-")
		}
		if name == "" {
			return nil, nil, fmt.Errorf("target %q matrix produced an empty target name", baseName)
		}
		if seen[name] {
			return nil, nil, fmt.Errorf("target %q matrix produced duplicate name %q", baseName, name)
		}
		seen[name] = true
		bt, err := decodeTargetContent(name, tc, childCtx, baseDir)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, bt)
		names = append(names, name)
	}
	return out, names, nil
}

func decodeTargetContent(name string, tc *hcl.BodyContent, evalCtx *hcl.EvalContext, baseDir string) (*BakeTarget, error) {
	bt := &BakeTarget{
		Name:    name,
		BaseDir: baseDir,
	}
	for attrName, attr := range tc.Attributes {
		switch attrName {
		case "matrix", "name":
			continue
		case "inherits":
			vals, err := evalStringList(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q inherits: %w", name, err)
			}
			bt.Inherits = vals
		case "context":
			s, err := evalString(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q context: %w", name, err)
			}
			bt.Context = &s
		case "dockerfile":
			s, err := evalString(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q dockerfile: %w", name, err)
			}
			bt.Dockerfile = &s
		case "dockerfile-inline":
			s, err := evalString(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q dockerfile-inline: %w", name, err)
			}
			bt.DockerfileInline = &s
		case "target":
			s, err := evalString(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q target: %w", name, err)
			}
			bt.Target = &s
		case "x-quasidock-recipe":
			s, err := evalString(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q x-quasidock-recipe: %w", name, err)
			}
			bt.Recipe = &s
		case "tags":
			vals, err := evalStringList(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q tags: %w", name, err)
			}
			bt.Tags = vals
		case "args":
			m, err := evalNullableStringMap(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q args: %w", name, err)
			}
			bt.Args = m
		case "labels":
			m, err := evalNullableStringMap(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q labels: %w", name, err)
			}
			bt.Labels = m
		case "annotations":
			vals, err := evalStringList(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q annotations: %w", name, err)
			}
			bt.Annotations = vals
		case "platforms":
			vals, err := evalStringList(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q platforms: %w", name, err)
			}
			bt.Platforms = vals
		case "output":
			vals, err := evalStringList(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q output: %w", name, err)
			}
			bt.Outputs = vals
		case "secret":
			vals, err := evalStringList(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q secret: %w", name, err)
			}
			bt.Secrets = vals
		case "contexts":
			m, err := evalStringMap(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q contexts: %w", name, err)
			}
			bt.Contexts = m
		case "cache-from":
			vals, err := evalStringList(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q cache-from: %w", name, err)
			}
			bt.CacheFrom = vals
		case "cache-to":
			vals, err := evalStringList(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q cache-to: %w", name, err)
			}
			bt.CacheTo = vals
		case "no-cache":
			b, err := evalBool(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q no-cache: %w", name, err)
			}
			bt.NoCache = &b
		case "pull":
			b, err := evalBool(attr.Expr, evalCtx)
			if err != nil {
				return nil, fmt.Errorf("target %q pull: %w", name, err)
			}
			bt.Pull = &b
		}
	}
	return bt, nil
}

func coerceEnvToCty(raw string, targetType cty.Type) (cty.Value, error) {
	switch targetType {
	case cty.Bool:
		b, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return cty.NilVal, err
		}
		return cty.BoolVal(b), nil
	case cty.Number:
		v, err := convert.Convert(cty.StringVal(raw), cty.Number)
		if err != nil {
			return cty.NilVal, err
		}
		return v, nil
	default:
		if targetType.IsListType() || targetType.IsTupleType() || targetType.IsSetType() {
			parts := strings.Split(raw, ",")
			vals := make([]cty.Value, 0, len(parts))
			for _, p := range parts {
				vals = append(vals, cty.StringVal(strings.TrimSpace(p)))
			}
			return cty.TupleVal(vals), nil
		}
		return cty.StringVal(raw), nil
	}
}

func evalString(expr hcl.Expression, ctx *hcl.EvalContext) (string, error) {
	v, diags := expr.Value(ctx)
	if diags.HasErrors() {
		return "", fmt.Errorf("%s", diags.Error())
	}
	if v.IsNull() {
		return "", nil
	}
	return ctyValueString(v), nil
}

func evalBool(expr hcl.Expression, ctx *hcl.EvalContext) (bool, error) {
	v, diags := expr.Value(ctx)
	if diags.HasErrors() {
		return false, fmt.Errorf("%s", diags.Error())
	}
	if v.Type() == cty.Bool {
		return v.True(), nil
	}
	if v.Type() == cty.String {
		return strconv.ParseBool(strings.TrimSpace(v.AsString()))
	}
	return false, fmt.Errorf("expected boolean, got %s", v.Type().FriendlyName())
}

func evalStringList(expr hcl.Expression, ctx *hcl.EvalContext) ([]string, error) {
	v, diags := expr.Value(ctx)
	if diags.HasErrors() {
		return nil, fmt.Errorf("%s", diags.Error())
	}
	if v.IsNull() {
		return nil, nil
	}
	if !v.Type().IsTupleType() && !v.Type().IsListType() && !v.Type().IsSetType() {
		return nil, fmt.Errorf("expected list, got %s", v.Type().FriendlyName())
	}
	items := v.AsValueSlice()
	out := make([]string, 0, len(items))
	for _, item := range items {
		if item.IsNull() {
			continue
		}
		out = append(out, ctyValueString(item))
	}
	return out, nil
}

func evalStringMap(expr hcl.Expression, ctx *hcl.EvalContext) (map[string]string, error) {
	v, diags := expr.Value(ctx)
	if diags.HasErrors() {
		return nil, fmt.Errorf("%s", diags.Error())
	}
	if v.IsNull() {
		return nil, nil
	}
	if !v.Type().IsObjectType() && !v.Type().IsMapType() {
		return nil, fmt.Errorf("expected map/object, got %s", v.Type().FriendlyName())
	}
	m := v.AsValueMap()
	out := make(map[string]string, len(m))
	for k, item := range m {
		if item.IsNull() {
			continue
		}
		out[k] = ctyValueString(item)
	}
	return out, nil
}

func evalNullableStringMap(expr hcl.Expression, ctx *hcl.EvalContext) (map[string]*string, error) {
	v, diags := expr.Value(ctx)
	if diags.HasErrors() {
		return nil, fmt.Errorf("%s", diags.Error())
	}
	if v.IsNull() {
		return nil, nil
	}
	if !v.Type().IsObjectType() && !v.Type().IsMapType() {
		return nil, fmt.Errorf("expected map/object, got %s", v.Type().FriendlyName())
	}
	m := v.AsValueMap()
	out := make(map[string]*string, len(m))
	for k, item := range m {
		if item.IsNull() {
			out[k] = nil
			continue
		}
		s := ctyValueString(item)
		out[k] = &s
	}
	return out, nil
}

func ctyValueString(v cty.Value) string {
	if v.IsNull() || !v.IsKnown() {
		return ""
	}
	switch v.Type() {
	case cty.String:
		return v.AsString()
	case cty.Bool:
		return strconv.FormatBool(v.True())
	case cty.Number:
		s, err := convert.Convert(v, cty.String)
		if err == nil && s.Type() == cty.String {
			return s.AsString()
		}
	}
	return ""
}

func resolveBakePath(p, baseDir string) string {
	if p == "" || filepath.IsAbs(p) || baseDir == "" {
		return p
	}
	return filepath.Clean(filepath.Join(baseDir, p))
}

var _ = function.Function{}
