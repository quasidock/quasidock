package dockerfile

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"github.com/moby/buildkit/frontend/dockerfile/shell"
	"mvdan.cc/sh/v3/syntax"
)

var alpineTag = regexp.MustCompile(`(?:^|-)alpine(?:[0-9]+(?:\.[0-9]+)*)?$`)

func alpineVersionTag(tag string) bool {
	return strings.HasPrefix(tag, "alpine") && alpineTag.FindString(tag) == tag
}

func alpineBase(base string) bool {
	switch officialBaseName(base) {
	case "alpine":
		return true
	case "node", "golang", "python", "php":
		base, _, _ = strings.Cut(base, "@")
		_, tag, _ := strings.Cut(base, ":")
		return alpineTag.MatchString(tag)
	}
	return false
}

func (g *stageGraph) alpineStageBase(st *dockerStage) string {
	for st.parent >= 0 {
		st = g.stages[st.parent]
	}
	if alpineBase(st.base) {
		return st.base
	}
	return ""
}

func apkCommand(name string) bool {
	switch name {
	case "apk", "/sbin/apk", "/usr/sbin/apk", "/usr/bin/apk", "/bin/apk":
		return true
	}
	return false
}

var apkPackages = map[string][]string{
	"python3": {"python"}, "py3-pip": {"python"}, "python3-dev": {"python"},
	"nodejs": {"node"}, "npm": {"node"}, "go": {"go"}, "git": {"git"},
	"make": {"make"}, "cmake": {"cmake"}, "ninja": {"cmake"},
	"clang": {"compiler"}, "gcc": {"compiler"}, "g++": {"compiler"},
	"build-base": {"compiler", "make"},
}

func apkArguments(args []commandWord) ([]string, error) {
	var words []string
	for _, arg := range args {
		if !arg.resolved || arg.glob || arg.split || arg.value == "" || strings.ContainsAny(arg.value, " \t\r\n") {
			return nil, errors.New("apk arguments must resolve to individual literal options and package names")
		}
		if strings.HasPrefix(arg.value, "-") {
			if arg.value == "--no-cache" {
				continue
			}
			if arg.value == "-t" || arg.value == "--virtual" || strings.HasPrefix(arg.value, "--virtual=") {
				return nil, errors.New("apk virtual package groups are unsupported; use separate build stages for build tools")
			}
			return nil, fmt.Errorf("unsupported apk option %q; only --no-cache is supported", arg.value)
		}
		words = append(words, arg.value)
	}
	if len(words) == 0 {
		return nil, errors.New("apk needs add or update")
	}
	switch words[0] {
	case "update":
		if len(words) != 1 {
			return nil, errors.New("apk update does not accept operands")
		}
	case "add":
		if len(words) == 1 {
			return nil, errors.New("apk add needs at least one supported package")
		}
	default:
		return nil, fmt.Errorf("apk operation %q is unsupported; use add or update", words[0])
	}
	return words[1:], nil
}

const apkBuildOnly = "apk translation is available only in Alpine RUN instructions"
const apkUpdateNote = "apk update omitted: native images do not use Alpine package metadata"

func unmappedAPKPackage(pkg string) error {
	return fmt.Errorf("apk package %q has no supported mapping in this stage; version constraints and .apk files are unsupported; select native versions with --tool or --stage-tool", pkg)
}

func (s *state) compileAPK(args []commandWord, runtime bool) (string, error) {
	if runtime || !s.apk {
		return "", errors.New(apkBuildOnly)
	}
	packages, err := apkArguments(args)
	if err != nil {
		return "", err
	}
	for _, pkg := range packages {
		if _, ok := apkPackages[pkg]; !ok {
			return "", unmappedAPKPackage(pkg)
		}
	}
	if len(packages) == 0 {
		s.diagnostic(s.currentLine, "RUN", apkUpdateNote, true)
	}
	for _, pkg := range packages {
		tools := apkPackages[pkg]
		for _, tool := range tools {
			if err := s.addTool(tool, "", "", false); err != nil {
				return "", err
			}
		}
		message := fmt.Sprintf("apk package %s uses native %s", pkg, strings.Join(tools, ", "))
		if pkg == "gcc" || pkg == "g++" || pkg == "build-base" {
			message += " (Clang targeting Windows)"
		}
		s.diagnostic(s.currentLine, "RUN", message, true)
	}
	return "true", nil
}

func isAPKCall(call *syntax.CallExpr) bool {
	if len(call.Args) == 0 {
		return false
	}
	if name := call.Args[0].Lit(); name != "" && !strings.ContainsRune(name, '\\') {
		return apkCommand(name)
	}
	s := state{lex: shell.NewLex('\\')}
	word, err := s.shellWord(call.Args[0], false)
	return err == nil && word.resolved && !word.dynamic && !word.glob && apkCommand(word.value)
}

func containsAPK(node syntax.Node) bool {
	found := false
	syntax.Walk(node, func(node syntax.Node) bool {
		if call, ok := node.(*syntax.CallExpr); ok && isAPKCall(call) {
			found = true
		}
		return !found
	})
	return found
}

func parseAPKShell(script string) *syntax.File {
	file, _ := syntax.NewParser(syntax.KeepComments(true)).Parse(strings.NewReader(script), "apk")
	return file
}

// visitAPK checks where a statically identified package command may run.
// Only a preceding APK setup command is allowed to gate it.
func visitAPK(file *syntax.File, runtime bool, visit func(*syntax.CallExpr) error) error {
	if runtime {
		if containsAPK(file) {
			return errors.New(apkBuildOnly)
		}
		return nil
	}
	var walk func(*syntax.Stmt, bool) (bool, error)
	walk = func(stmt *syntax.Stmt, gated bool) (bool, error) {
		if len(stmt.Redirs) != 0 && containsAPK(stmt) {
			return false, errors.New("apk redirection is unsupported")
		}
		if (stmt.Background || stmt.Negated || stmt.Coprocess || stmt.Disown) && containsAPK(stmt) {
			return false, errors.New("apk in background or negated commands is unsupported")
		}
		switch cmd := stmt.Cmd.(type) {
		case *syntax.BinaryCmd:
			if cmd.Op != syntax.AndStmt {
				if containsAPK(stmt) {
					return false, errors.New("apk in || or pipelines is unsupported; use a separate RUN instruction")
				}
				return false, nil
			}
			left, err := walk(cmd.X, gated)
			if err != nil {
				return false, err
			}
			right, err := walk(cmd.Y, gated || !left)
			return left && right, err
		case *syntax.CallExpr:
			if isAPKCall(cmd) {
				if gated {
					return false, errors.New("apk gated by other commands is ambiguous; use a separate RUN instruction")
				}
				if visit != nil {
					return true, visit(cmd)
				}
				return true, nil
			}
		}
		if containsAPK(stmt) {
			return false, errors.New("apk in compound commands or substitutions is unsupported; use a separate RUN instruction")
		}
		return false, nil
	}
	for _, stmt := range file.Stmts {
		if _, err := walk(stmt, false); err != nil {
			return err
		}
	}
	return nil
}

func (g *stageGraph) usesNativeAPK(selection stageSelection) bool {
	for _, st := range selection.ordered {
		base := g.alpineStageBase(st)
		if base == "" || officialBaseName(base) == "php" {
			continue
		}
		for _, inst := range st.commands {
			var line instructions.ShellDependantCmdLine
			switch c := inst.command.(type) {
			case *instructions.RunCommand:
				// Include heredocs so unsupported uses reach the converter.
				script, err := buildRunScript(c)
				if err == nil {
					file := parseAPKShell(script)
					if file != nil && containsAPK(file) {
						return true
					}
				}
				continue
			case *instructions.CmdCommand:
				line = c.ShellDependantCmdLine
			case *instructions.EntrypointCommand:
				line = c.ShellDependantCmdLine
			default:
				continue
			}
			if apkStartup(line.CmdLine, line.PrependShell) {
				return true
			}
		}
	}
	return false
}

func apkStartup(args []string, shellForm bool) bool {
	if len(args) == 0 {
		return false
	}
	if !shellForm {
		return apkCommand(args[0])
	}
	file := parseAPKShell(strings.Join(args, " "))
	return file != nil && containsAPK(file)
}
