package dockerfile

import (
	"bytes"
	"errors"
	"fmt"

	"mvdan.cc/sh/v3/syntax"
)

func phpAPKPackage(pkg string) bool {
	switch pkg {
	case "bash", "autoconf", "pkgconf", "re2c", "gcc", "g++", "make", "cmake", "ninja", "build-base", "composer":
		return true
	}
	return false
}

func (s *msys2StageState) phpAPKRun(g *stageGraph, stage *dockerStage, inst stageInstruction, script string) (string, error) {
	file := parseAPKShell(script)
	if file == nil || !containsAPK(file) {
		return script, nil
	}
	if g.alpineStageBase(stage) == "" {
		return "", errors.New(apkBuildOnly)
	}
	addNote := func(message string) {
		d := g.diagnostic(Options{Dockerfile: s.opts.Dockerfile}, stage, inst.node, message)
		d.Warning = true
		s.apkDiagnostics = append(s.apkDiagnostics, d)
	}
	words := state{lex: s.lex, stageConfig: stageConfig{args: s.args, env: s.env}}
	err := visitAPK(file, false, func(call *syntax.CallExpr) error {
		args := make([]commandWord, 0, len(call.Args)-1)
		for _, arg := range call.Args[1:] {
			word, err := words.shellWord(arg, false)
			if err != nil {
				return err
			}
			args = append(args, word)
		}
		packages, err := apkArguments(args)
		if err != nil {
			return err
		}
		for _, pkg := range packages {
			if !phpAPKPackage(pkg) {
				return unmappedAPKPackage(pkg)
			}
		}
		if len(packages) == 0 {
			addNote(apkUpdateNote)
		}
		for _, pkg := range packages {
			if pkg == "composer" {
				if _, inherited := s.phpTools["composer"]; !inherited && s.apkComposerAt == 0 {
					s.apkComposerAt = len(s.stages)
				}
				addNote("apk package composer uses the pinned MSYS2 Composer PHAR")
			} else {
				addNote(fmt.Sprintf("apk package %s uses tools bundled with the MSYS2 PHP stream", pkg))
			}
		}
		call.Args = []*syntax.Word{{Parts: []syntax.WordPart{&syntax.Lit{Value: "true"}}}}
		return nil
	})
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	if err := syntax.NewPrinter().Print(&out, file); err != nil {
		return "", err
	}
	return out.String(), nil
}
