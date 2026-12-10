package dockerfile

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/recipe"
	"mvdan.cc/sh/v3/syntax"
)

// Translate the existing Debian PHP package mappings before passing RUN to
// MSYS2. Rewrite actual apt invocations only, preserving surrounding shell code.
func phpAptRun(run *instructions.RunCommand) (string, map[string]bool, error) {
	script, err := buildRunScript(run)
	if err != nil || !strings.Contains(script, "apt") {
		return "", nil, err
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(script), "RUN")
	if err != nil {
		// The MSYS2 shell diagnoses its own syntax.
		return "", nil, nil
	}
	packages := map[string]bool{}
	changed := false
	syntax.Walk(file, func(n syntax.Node) bool {
		call, ok := n.(*syntax.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		name := call.Args[0].Lit()
		if name != "apt" && name != "apt-get" {
			return true
		}
		var operands []string
		for _, arg := range call.Args[1:] {
			word := arg.Lit()
			switch word {
			case "-y", "--yes", "--assume-yes", "-q", "-qq", "--no-install-recommends":
				continue
			}
			operands = append(operands, word)
		}
		if len(operands) == 0 {
			return true
		}
		switch operands[0] {
		case "update", "clean", "autoclean":
			if len(operands) != 1 {
				return true
			}
		case "install":
			for _, pkg := range operands[1:] {
				packages[pkg] = true
			}
		default:
			return true
		}
		call.Args = []*syntax.Word{{Parts: []syntax.WordPart{&syntax.Lit{Value: ":"}}}}
		changed = true
		return true
	})
	if !changed {
		return "", nil, nil
	}
	var b bytes.Buffer
	err = syntax.NewPrinter().Print(&b, file)
	return b.String(), packages, err
}

func (g *stageGraph) usesPHPFamily(selection stageSelection) bool {
	for _, st := range selection.ordered {
		if _, _, ok := PHPFamilyReference(st.base); ok {
			return true
		}
		if debianBase(st.base) {
			for _, inst := range st.commands {
				if run, ok := inst.command.(*instructions.RunCommand); ok {
					_, pkgs, _ := phpAptRun(run)
					if pkgs["php"] || pkgs["php-cli"] || pkgs["composer"] {
						return true
					}
				}
			}
		}
	}
	return false
}

func (g *stageGraph) convertPHPStage(st *dockerStage, opts Options, compiled map[int]*msys2StageState, notes *[]string) (*msys2StageState, []recipe.BuildUnit, error) {
	ref, id, family := PHPFamilyReference(st.base)
	parent := compiled[st.parent]
	inherited := parent != nil && parent.phpTools != nil
	if st.parent >= 0 && !inherited {
		return nil, nil, nil
	}
	if inherited {
		// A named Dockerfile stage takes precedence over an image of that name.
		ref, id, family = "", "", false
	}
	if !family && !inherited && !debianBase(st.base) {
		return nil, nil, nil
	}
	stage := *st
	stage.commands = append([]stageInstruction(nil), st.commands...)
	pkgs := map[string]bool{}
	if g.alpineStageBase(st) == "" {
		for i, inst := range stage.commands {
			if run, ok := inst.command.(*instructions.RunCommand); ok {
				script, found, err := phpAptRun(run)
				if err != nil {
					return nil, nil, err
				}
				if found == nil {
					continue
				}
				maps.Copy(pkgs, found)
				rewritten := *run
				rewritten.CmdLine = []string{script}
				rewritten.Files = nil
				rewritten.PrependShell = true
				stage.commands[i].command = &rewritten
			}
		}
	}
	if !family && !inherited {
		if !pkgs["php"] && !pkgs["php-cli"] && !pkgs["composer"] {
			return nil, nil, nil
		}
		id, ref = "php", "php:cli"
		if pkgs["composer"] {
			id, ref = "composer", "composer:2"
		}
	}
	selections := maps.Clone(opts.Tools)
	if selections == nil {
		selections = map[string]string{}
	}
	maps.Copy(selections, g.toolOverrides[st.index])
	if opts.Base != "" && selections[id] != "" {
		return nil, nil, fmt.Errorf("conflicting base and tool overrides for %s", id)
	}
	if selections[id] != "" {
		ref = selections[id]
	}
	if opts.Base != "" {
		ref = opts.Base
	}
	resolve := func(ref, id string) (MSYS2Base, error) {
		base, err := opts.resolveExact(ref)
		if err == nil && base.Config.ID != id {
			err = fmt.Errorf("%s must be a %s image", ref, id)
		}
		return base, err
	}
	var base, composer MSYS2Base
	if !inherited {
		var err error
		base, err = resolve(ref, id)
		if err != nil {
			return nil, nil, err
		}
		if base.Rootfs != oci.RootfsMSYS2 {
			return nil, nil, nil
		}
	}
	// Use the selected PHP ABI for execution, retaining Composer's startup
	// contract when Composer itself is the Dockerfile base.
	var inheritsComposer bool
	if inherited {
		_, inheritsComposer = parent.phpTools["composer"]
	}
	addComposer := pkgs["composer"] && id != "composer" && !inheritsComposer
	composerBase := id == "composer" && selections["php"] != ""
	if composerBase {
		addComposer = true
		composer = base
		var err error
		base, err = resolve(selections["php"], "php")
		if err != nil {
			return nil, nil, err
		}
		if base.Rootfs != oci.RootfsMSYS2 {
			return nil, nil, fmt.Errorf("%s requires an MSYS2 PHP image", selections["php"])
		}
		base.Config.Entrypoint, base.Config.Cmd = composer.Config.Entrypoint, composer.Config.Cmd
		base.Config.Workdir = composer.Config.Workdir
		base.Config.User = composer.Config.User
		base.Config.Env = maps.Clone(base.Config.Env)
		if base.Config.Env == nil {
			base.Config.Env = map[string]string{}
		}
		for key, value := range composer.Config.Env {
			if strings.HasPrefix(key, "COMPOSER_") {
				base.Config.Env[key] = value
			}
		}
	}
	for pkg := range pkgs {
		switch pkg {
		case "php", "php-cli", "composer", "gcc", "g++", "make", "build-essential":
			continue
		case "git":
			if id == "composer" && !composerBase {
				continue
			}
		}
		return nil, nil, fmt.Errorf("apt package %q has no mapping in the selected MSYS2 PHP image", pkg)
	}
	posix := MSYS2Options{
		Context: opts.Context, Output: opts.Output, Dockerfile: opts.Dockerfile,
		ID: opts.ID, Version: opts.Version, BuildArgs: opts.BuildArgs,
		BuildContexts: opts.BuildContexts, ArtifactOnly: opts.ArtifactOnly,
		ResolveBase: func(string) (MSYS2Base, error) { return base, nil },
	}
	s, err := compileMSYS2Stage(g, &stage, compiled, posix, notes, true)
	if err != nil {
		return nil, nil, err
	}
	for _, d := range s.apkDiagnostics {
		*notes = append(*notes, "note: "+d.String())
	}
	addComposer = addComposer || s.apkComposerAt != 0
	if !inherited {
		s.phpTools = map[string]int{"php": st.index}
		if id == "composer" {
			s.phpTools["composer"] = st.index
		}
	}
	if addComposer {
		s.phpTools["composer"] = st.index
	}
	for tool := range g.toolOverrides[st.index] {
		if first, ok := s.phpTools[tool]; !ok || first != st.index {
			return nil, nil, fmt.Errorf("tool %s is not introduced in this stage; override the stage that first supplies it", tool)
		}
	}
	if !addComposer {
		return s, nil, nil
	}
	if composer.Reference == "" {
		ref = selections["composer"]
		if ref == "" {
			ref = "composer:2"
		}
		composer, err = resolve(ref, "composer")
		if err != nil {
			return nil, nil, err
		}
		if composer.Rootfs != oci.RootfsMSYS2 {
			return nil, nil, fmt.Errorf("%s requires an MSYS2 Composer image", ref)
		}
	}
	unit := recipe.BuildUnit{
		Name: fmt.Sprintf("composer-phar-%d", st.index), Rootfs: oci.RootfsMSYS2,
		Stages: []recipe.Stage{{Name: "base", Sources: []recipe.Source{{Image: &composer.Reference}}}},
	}
	dest := "usr/local/bin/"
	paths := []string{dest + "composer"}
	if composerBase && len(composer.Config.Entrypoint) > 0 && composer.Config.Entrypoint[0] == "/usr/local/bin/docker-composer-entrypoint" {
		paths = append(paths, dest+"docker-composer-entrypoint")
	}
	install := recipe.Stage{Name: "composer-phar", Sources: []recipe.Source{{
		Build: &recipe.BuildSource{Name: unit.Name, Paths: paths}, Dest: &dest,
	}}}
	if composerBase && base.Config.Workdir != "" && base.Config.Workdir != "/" {
		install.Shell = recipe.ShellMSYS2
		install.Build = []string{"mkdir -p -- " + posixShellQuote(base.Config.Workdir)}
	}
	at := 1
	if s.apkComposerAt != 0 {
		at = s.apkComposerAt
	}
	s.stages = slices.Insert(s.stages, at, install)
	return s, []recipe.BuildUnit{unit}, nil
}
