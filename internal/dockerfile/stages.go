package dockerfile

import (
	"encoding/json"
	"errors"
	"maps"

	"github.com/quasidock/quasidock/internal/recipe"
)

func (g *stageGraph) convertStages(opts Options, resolver Resolver, selection stageSelection, overrides map[int]string) (Result, error) {
	result := Result{SourceLines: map[string]int{}, SourceStages: map[string]string{}}
	result.Diagnostics = append(result.Diagnostics, g.targetDiagnostic(opts, selection))
	translated := map[int]*state{}
	posix := map[int]*msys2StageState{}
	var tools []recipe.BuildUnit
	failed := false
	for _, stage := range selection.ordered {
		local := opts
		local.Base = overrides[stage.index]
		if opts.resolveExact != nil {
			var notes []string
			ms, units, err := g.convertPHPStage(stage, local, posix, &notes)
			if err != nil {
				var instructionError msys2InstructionError
				if errors.As(err, &instructionError) {
					result.Diagnostics = append(result.Diagnostics, instructionError.Diagnostic)
				} else {
					result.Diagnostics = append(result.Diagnostics, g.diagnostic(opts, stage, stage.from.node, err.Error()))
				}
				return result, conversionError()
			}
			if ms != nil {
				result.Diagnostics = append(result.Diagnostics, ms.apkDiagnostics...)
				posix[stage.index] = ms
				tools = append(tools, units...)
				s := newState(local, g.escape, g.globals)
				s.r.Rootfs, s.r.Stages = ms.rootfs, ms.stages
				s.result.SourceLines = ms.copyLines
				for tool, origin := range ms.phpTools {
					s.tools[tool] = toolRequest{origin: origin}
				}
				translated[stage.index] = s
				continue
			}
		}
		s := g.translateStage(stage, translated[stage.parent], local, translated)
		if len(s.r.Stages) == 0 {
			s.mkdir(".")
		}
		translated[stage.index] = s
		failed = failed || s.failed()
	}
	final := translated[selection.target.index]
	if !failed && posix[selection.target.index] == nil {
		artifact := opts.ArtifactOnly && final.family == "scratch" && final.entry == nil && final.cmd == nil
		if !artifact {
			if err := final.startup(); err != nil {
				final.diagnostic(final.startupLine, "CMD/ENTRYPOINT", err.Error(), false)
				failed = true
			}
		}
	}
	// Validate all reachable commands before any metadata resolution. The cache
	// avoids resolving identical native toolchains repeatedly across stages.
	cache := map[string]Dependency{}
	resolve := func(image, version, override string) (Dependency, error) {
		key := image + "\x00" + version + "\x00" + override
		if dependency, exists := cache[key]; exists {
			return dependency, nil
		}
		dependency, err := resolver.Resolve(image, version, override)
		if err == nil {
			cache[key] = dependency
		}
		return dependency, err
	}
	if !failed {
		for _, stage := range selection.ordered {
			s := translated[stage.index]
			if posix[stage.index] != nil {
				continue
			}
			if stage.parent >= 0 {
				parent := translated[stage.parent]
				s.r.From = maps.Clone(parent.r.From)
				// BusyBox used by a parent's startup is not inherited into a
				// builder; startup is compiled only for the selected final stage.
				s.r.Permissions.Sandbox = parent.r.Permissions.Sandbox
			}
			s.resolveTools(resolve)
			if !s.failed() && s.needShell {
				dep, err := resolve("busybox", "", "")
				if err != nil {
					s.diagnostic(s.fromLine, "RUN", "resolving BusyBox: "+err.Error(), false)
				} else if s.runtimeShell {
					s.r.From["busybox"] = dep.Reference
				} else {
					s.r.SDK["busybox"] = dep.Reference
				}
			}
		}
	}
	if ms := posix[selection.target.index]; ms != nil {
		rec, err := ms.recipe(opts.ID, opts.Version)
		if err != nil {
			return result, err
		}
		final.r = *rec
	}
	final.r.Builds = append(final.r.Builds, tools...)
	for _, stage := range selection.ordered {
		s := translated[stage.index]
		result.Diagnostics = append(result.Diagnostics, s.result.Diagnostics...)
		failed = failed || s.failed()
		s.r.Executables = s.executablePaths()
		prefix := ""
		if stage != selection.target {
			prefix = stage.unitName() + "/"
			final.r.Builds = append(final.r.Builds, recipe.BuildUnit{Name: stage.unitName(), Rootfs: s.r.Rootfs, From: s.r.From, SDK: s.r.SDK, Stages: s.r.Stages, Executables: s.r.Executables})
		}
		for name, line := range s.result.SourceLines {
			result.SourceLines[prefix+name] = line
			result.SourceStages[prefix+name] = stage.label()
		}
	}
	for _, stage := range selection.skipped {
		d := g.diagnostic(opts, stage, stage.from.node, "unused stage skipped")
		if overrides[stage.index] != "" {
			d.Message = "unused stage and its native base override skipped"
		}
		if len(g.toolOverrides[stage.index]) > 0 {
			d.Message = "unused stage and its native tool overrides skipped"
		}
		d.Warning = true
		result.Diagnostics = append(result.Diagnostics, d)
	}
	result.Diagnostics = append(result.Diagnostics, g.unusedToolDiagnostics(opts, translated)...)
	if failed {
		return result, conversionError()
	}
	if posix[selection.target.index] == nil {
		final.r.Workdir = final.workdir
		if final.r.Workdir == "" {
			final.r.Workdir = "."
		}
		final.r.Env = final.translatedEnv(false)
		if final.hasTool("python") {
			final.r.Env["PYTHONPATH"] = "${app}/.python"
			final.r.Env["PYTHONDONTWRITEBYTECODE"] = "1"
		}
	}
	encoded, err := json.Marshal(final.r)
	if err == nil {
		if opts.ArtifactOnly && final.r.Rootfs == "" && len(final.r.Entrypoint) == 0 && len(final.r.Cmd) == 0 {
			_, err = recipe.ParseArtifact(opts.Output, encoded)
		} else {
			_, err = recipe.Parse(opts.Output, encoded)
		}
	}
	if err != nil {
		result.Diagnostics = append(result.Diagnostics, Diagnostic{File: opts.Dockerfile, Line: 1, Instruction: "recipe", Message: err.Error(), Stage: selection.target.label()})
		return result, conversionError()
	}
	result.Recipe = &final.r
	return result, nil
}
