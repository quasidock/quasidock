package dockerfile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"github.com/moby/buildkit/frontend/dockerfile/parser"
	"github.com/moby/buildkit/frontend/dockerfile/shell"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/recipe"
)

// MSYS2Base describes a resolved FROM base image for direct MSYS2 Dockerfile builds.
type MSYS2Base struct {
	Reference string // Pinned "id@sha256:..." reference, or "" for scratch
	Rootfs    oci.Rootfs
	Config    oci.AppConfig
	Note      string
}

// MSYS2Options configures direct Dockerfile compilation for the experimental MSYS2 runtime.
type MSYS2Options struct {
	Output        string
	Context       string
	Dockerfile    string
	ID            string
	Version       string
	Target        string
	BuildArgs     map[string]string
	BuildContexts map[string]NamedContext
	ArtifactOnly  bool
	ResolveBase   func(base string) (MSYS2Base, error)
	ResolveImage  func(ref string) (MSYS2Base, error)
}

// MSYS2Result holds the compiled in-memory recipe and informational notes.
type MSYS2Result struct {
	Recipe *recipe.Recipe
	Notes  []string
}

// ErrNativeAPK asks the direct build loader to translate a reachable Alpine stage.
var ErrNativeAPK = errors.New("Alpine apk requires native Dockerfile conversion")

// CompileMSYS2 compiles a Dockerfile directly into a runnable Quasidock recipe
// executing verbatim POSIX RUN commands inside an MSYS2 rootfs build prefix.
func CompileMSYS2(data []byte, opts MSYS2Options) (MSYS2Result, error) {
	if opts.ResolveBase == nil {
		return MSYS2Result{}, errors.New("Dockerfile build requires a base image resolver")
	}
	if frontend, _, location, ok := parser.DetectSyntax(data); ok {
		ref, digest, pinned := strings.Cut(strings.TrimPrefix(frontend, "docker.io/"), "@")
		if !standardFrontend.MatchString(ref) || (pinned && oci.DigestHex(digest) == "") {
			line := 1
			if len(location) > 0 {
				line = location[0].Start.Line
			}
			return MSYS2Result{}, fmt.Errorf("%s:%d: syntax: custom Dockerfile frontends are unsupported", opts.Dockerfile, line)
		}
	}
	parsed, err := parser.Parse(bytes.NewReader(data))
	if err != nil {
		return MSYS2Result{}, fmt.Errorf("%s: %w", opts.Dockerfile, err)
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	if opts.ID == "" {
		opts.ID = SanitizeImageID(filepath.Base(opts.Context))
	}
	parseOpts := Options{
		Context:       opts.Context,
		Dockerfile:    opts.Dockerfile,
		ID:            opts.ID,
		Version:       opts.Version,
		BuildArgs:     opts.BuildArgs,
		BuildContexts: opts.BuildContexts,
		ArtifactOnly:  opts.ArtifactOnly,
		resolveExact:  opts.ResolveBase,
	}
	graph, diags := parseStageGraph(parsed, parseOpts)
	if len(diags) > 0 {
		return MSYS2Result{}, formatDiagnostics(diags)
	}
	selection, err := graph.selectTarget(opts.Target)
	if err != nil {
		return MSYS2Result{}, fmt.Errorf("%s: %w", opts.Dockerfile, err)
	}
	if graph.usesNativeAPK(selection) {
		return MSYS2Result{}, ErrNativeAPK
	}

	var notes []string
	var tools []recipe.BuildUnit
	compiled := map[int]*msys2StageState{}
	for _, st := range selection.ordered {
		s, units, err := graph.convertPHPStage(st, parseOpts, compiled, &notes)
		if err != nil {
			return MSYS2Result{}, err
		}
		if s == nil {
			s, err = compileMSYS2Stage(graph, st, compiled, opts, &notes, false)
			if err != nil {
				return MSYS2Result{}, err
			}
		}
		tools = append(tools, units...)
		compiled[st.index] = s
	}

	final := compiled[selection.target.index]
	rec, err := final.recipe(opts.ID, opts.Version)
	if err != nil {
		return MSYS2Result{}, fmt.Errorf("%s: %w", opts.Dockerfile, err)
	}
	rec.Builds = tools

	for _, st := range selection.ordered {
		if st == selection.target {
			continue
		}
		s := compiled[st.index]
		rec.Builds = append(rec.Builds, recipe.BuildUnit{
			Name:   st.unitName(),
			Rootfs: s.rootfs,
			Stages: s.stages,
		})
	}

	// Ensure final recipe satisfies all schema validation rules.
	encoded, err := json.Marshal(rec)
	if err != nil {
		return MSYS2Result{}, err
	}
	var validated *recipe.Recipe
	if opts.ArtifactOnly && rec.Rootfs == "" && len(rec.Entrypoint) == 0 && len(rec.Cmd) == 0 {
		validated, err = recipe.ParseArtifact(opts.Dockerfile, encoded)
	} else {
		validated, err = recipe.Parse(opts.Dockerfile, encoded)
	}
	if err != nil {
		return MSYS2Result{}, err
	}
	return MSYS2Result{Recipe: validated, Notes: notes}, nil
}

// SanitizeImageID converts a directory or file name into a valid Quasidock app ID.
func SanitizeImageID(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	id := strings.TrimLeft(b.String(), ".-")
	id = strings.TrimRight(id, "-")
	if len(id) > 57 {
		id = id[:57]
	}
	if !oci.IsValidID(id) {
		return "app"
	}
	return id
}

type msys2StageState struct {
	phpConversion  bool
	apkComposerAt  int
	apkDiagnostics []Diagnostic
	phpTools       map[string]int // Stage index that introduced each PHP-family tool.
	rootfs         oci.Rootfs
	user           string
	workdir        string // Always clean POSIX path ("/" or "/app")
	workdirTouched bool
	args           map[string]string
	env            map[string]string
	labels         map[string]string
	pathDirs       []string
	entrypoint     []string
	entrypointSet  bool
	cmd            []string
	cmdSet         bool
	network        bool
	services       []oci.Service
	uses           []oci.Use
	stages         []recipe.Stage
	copyLines      map[string]int
	seq            int
	lex            *shell.Lex
	opts           MSYS2Options
}

type msys2InstructionError struct {
	Diagnostic
	cause error
}

func (e msys2InstructionError) Error() string { return e.String() }
func (e msys2InstructionError) Unwrap() error { return e.cause }

func compileMSYS2Stage(
	graph *stageGraph,
	st *dockerStage,
	compiled map[int]*msys2StageState,
	opts MSYS2Options,
	notes *[]string,
	phpConversion bool,
) (*msys2StageState, error) {
	s := &msys2StageState{
		workdir:       "/",
		args:          map[string]string{},
		env:           map[string]string{},
		labels:        map[string]string{},
		copyLines:     map[string]int{},
		lex:           shell.NewLex(graph.escape),
		opts:          opts,
		phpConversion: phpConversion,
	}

	if fromCmd, ok := st.from.command.(*instructions.Stage); ok && fromCmd.Platform != "" {
		r, err := s.lex.ProcessWordWithMatches(fromCmd.Platform, envMap(graph.globals))
		if err != nil {
			return nil, fmt.Errorf("%s:%d: FROM --platform: %w", opts.Dockerfile, st.from.node.StartLine, err)
		}
		if _, err := NormalizePlatform(r.Result); err != nil {
			return nil, fmt.Errorf("%s:%d: FROM: %w", opts.Dockerfile, st.from.node.StartLine, err)
		}
	}

	// Initialize from parent stage or external FROM image.
	if st.parent >= 0 {
		parent := compiled[st.parent]
		s.phpTools = maps.Clone(parent.phpTools)
		s.rootfs = parent.rootfs
		s.user = parent.user
		s.workdir = parent.workdir
		s.env = maps.Clone(parent.env)
		if s.phpConversion && graph.alpineStageBase(st) != "" {
			s.args = maps.Clone(parent.args)
		}
		s.labels = maps.Clone(parent.labels)
		if s.labels == nil {
			s.labels = map[string]string{}
		}
		s.pathDirs = append([]string(nil), parent.pathDirs...)
		s.entrypoint = append([]string(nil), parent.entrypoint...)
		s.entrypointSet = parent.entrypointSet
		s.cmd = append([]string(nil), parent.cmd...)
		s.cmdSet = parent.cmdSet
		s.network = parent.network
		s.services = append([]oci.Service(nil), parent.services...)
		s.uses = append([]oci.Use(nil), parent.uses...)
		dest := "."
		s.addStage("from", recipe.Stage{
			Sources: []recipe.Source{{
				Build: &recipe.BuildSource{
					Name:  graph.stages[st.parent].unitName(),
					Paths: []string{"."},
				},
				Dest: &dest,
			}},
		})
	} else if strings.EqualFold(st.base, "scratch") {
		s.rootfs = ""
	} else {
		base, err := opts.ResolveBase(st.base)
		if err != nil {
			return nil, fmt.Errorf("%s:%d: FROM %s: %w", opts.Dockerfile, st.from.node.StartLine, st.base, err)
		}
		if base.Note != "" {
			*notes = append(*notes, base.Note)
		}
		s.rootfs = base.Rootfs
		s.user = base.Config.User
		if base.Config.Workdir != "" && strings.HasPrefix(base.Config.Workdir, "/") {
			s.workdir = path.Clean(base.Config.Workdir)
		}
		for k, v := range base.Config.Env {
			s.env[k] = v
		}
		for k, v := range base.Config.Labels {
			s.labels[k] = v
		}
		for _, p := range base.Config.Path {
			s.appendPathDir(p)
		}
		if base.Config.Permissions.Network {
			s.network = true
		}
		if len(base.Config.Permissions.Services) > 0 {
			s.services = append([]oci.Service(nil), base.Config.Permissions.Services...)
		}
		if len(base.Config.Permissions.Uses) > 0 {
			s.uses = append([]oci.Use(nil), base.Config.Permissions.Uses...)
		}
		if len(base.Config.Entrypoint) == 1 && len(base.Config.Cmd) == 0 && isDefaultMSYS2Shell(base.Config.Entrypoint[0]) {
			// Treat base shell images (like msys2-base / msys2-minimal) like
			// Docker base images whose default shell is CMD, so child CMD
			// replaces it cleanly instead of passing binaries to bash.
			s.cmd = append([]string(nil), base.Config.Entrypoint...)
			s.cmdSet = true
		} else {
			if len(base.Config.Entrypoint) > 0 {
				s.entrypoint = append([]string(nil), base.Config.Entrypoint...)
				s.entrypointSet = true
			}
			if len(base.Config.Cmd) > 0 {
				s.cmd = append([]string(nil), base.Config.Cmd...)
				s.cmdSet = true
			}
		}
		ref := base.Reference
		s.addStage("base", recipe.Stage{
			Sources: []recipe.Source{{Image: &ref}},
		})
	}

	for _, inst := range st.commands {
		if err := s.applyInstruction(graph, st, inst, notes); err != nil {
			return nil, msys2InstructionError{
				Diagnostic: graph.diagnostic(Options{Dockerfile: opts.Dockerfile}, st, inst.node, err.Error()),
				cause:      err,
			}
		}
	}

	// Ensure a declared WORKDIR exists in the produced filesystem even if no
	// subsequent COPY or RUN wrote inside it.
	if s.workdirTouched && s.workdir != "/" && s.rootfs == oci.RootfsMSYS2 {
		s.addStage("workdir", recipe.Stage{
			Shell:   recipe.ShellMSYS2,
			Workdir: s.workdir,
			Build:   []string{"mkdir -p " + posixShellQuote(s.workdir)},
		})
	}
	if len(s.stages) == 0 {
		return nil, fmt.Errorf("%s:%d: stage %s produces no files", opts.Dockerfile, st.from.node.StartLine, st.label())
	}
	return s, nil
}

func (s *msys2StageState) addStage(prefix string, stage recipe.Stage) {
	s.seq++
	stage.Name = fmt.Sprintf("%s-%d", prefix, s.seq)
	s.stages = append(s.stages, stage)
}

func (s *msys2StageState) variables() map[string]string {
	out := maps.Clone(s.args)
	maps.Copy(out, s.env)
	return out
}

func (s *msys2StageState) expand(word string) (string, error) {
	r, err := s.lex.ProcessWordWithMatches(word, envMap(s.variables()))
	if err != nil {
		return "", err
	}
	return r.Result, nil
}

func (s *msys2StageState) appendPathDir(dir string) {
	norm := strings.Trim(strings.ReplaceAll(dir, `\`, "/"), "/")
	if norm == "" || norm == "." || !oci.IsSafeRelPath(norm) {
		return
	}
	for _, existing := range s.pathDirs {
		if strings.EqualFold(existing, norm) {
			return
		}
	}
	s.pathDirs = append(s.pathDirs, norm)
}

func (s *msys2StageState) prependPathDirs(dirs []string) {
	var merged []string
	seen := map[string]bool{}
	add := func(d string) {
		norm := strings.Trim(strings.ReplaceAll(d, `\`, "/"), "/")
		if norm == "" || norm == "." || !oci.IsSafeRelPath(norm) {
			return
		}
		key := strings.ToLower(norm)
		if !seen[key] {
			seen[key] = true
			merged = append(merged, norm)
		}
	}
	for _, d := range dirs {
		add(d)
	}
	for _, d := range s.pathDirs {
		add(d)
	}
	s.pathDirs = merged
}

func (s *msys2StageState) applyInstruction(graph *stageGraph, st *dockerStage, inst stageInstruction, notes *[]string) error {
	switch c := inst.command.(type) {
	case *instructions.ArgCommand:
		for _, kv := range c.Args {
			if override, ok := s.opts.BuildArgs[kv.Key]; ok {
				s.args[kv.Key] = override
			} else if kv.Value != nil {
				val, err := s.expand(*kv.Value)
				if err != nil {
					return err
				}
				s.args[kv.Key] = val
			} else if g, ok := graph.globals[kv.Key]; ok {
				s.args[kv.Key] = g
			}
		}
		return nil

	case *instructions.EnvCommand:
		for _, kv := range c.Env {
			if strings.EqualFold(kv.Key, "PATH") {
				s.applyEnvPath(kv.Value)
				continue
			}
			val, err := s.expand(kv.Value)
			if err != nil {
				return err
			}
			s.env[kv.Key] = val
		}
		return nil

	case *instructions.WorkdirCommand:
		dir, err := s.expand(c.Path)
		if err != nil {
			return err
		}
		dir = strings.ReplaceAll(dir, `\`, "/")
		if strings.HasPrefix(dir, "/") {
			s.workdir = path.Clean(dir)
		} else {
			s.workdir = path.Clean(path.Join(s.workdir, dir))
		}
		if !oci.IsSafePOSIXPath(s.workdir) {
			return fmt.Errorf("invalid WORKDIR %q", dir)
		}
		s.workdirTouched = true
		return nil

	case *instructions.CopyCommand:
		return s.applyCopy(graph, st, c, inst.node)

	case *instructions.AddCommand:
		for _, src := range c.SourcePaths {
			if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
				return fmt.Errorf("ADD from remote URL %q is unsupported; use RUN curl or COPY", src)
			}
		}
		cp := &instructions.CopyCommand{SourcesAndDest: c.SourcesAndDest}
		return s.applyCopy(graph, st, cp, inst.node)

	case *instructions.RunCommand:
		if s.rootfs != oci.RootfsMSYS2 {
			return errors.New("RUN is not supported in a FROM scratch stage")
		}
		secretMounts, err := parseRunSecretMounts(c, inst.node, s.expand, true)
		if err != nil {
			return err
		}
		script, err := buildRunScript(c)
		if err != nil {
			return err
		}
		if s.phpConversion {
			script, err = s.phpAPKRun(graph, st, inst, script)
			if err != nil {
				return err
			}
		}
		stageEnv := maps.Clone(s.args)
		maps.Copy(stageEnv, s.env)
		// RUN uses the image's default ports. Runtime allocations are resolved
		// later from the final image's services when a container is created.
		var ports oci.Placeholders
		for _, svc := range s.services {
			port := fmt.Sprint(svc.Port)
			ports.Services = append(ports.Services, oci.ServicePorts{Name: svc.Name, Port: port, Listen: port})
		}
		for _, use := range s.uses {
			ports.Uses = append(ports.Uses, oci.UsedPort{Name: use.Name, Port: fmt.Sprint(use.Port)})
		}
		for key, value := range stageEnv {
			stageEnv[key] = ports.Expand(value)
		}
		// Build units have their own image and ENV paths, independently of
		// the target recipe's path. The build shell already supplies /usr/bin.
		var parts []string
		for _, dir := range s.pathDirs {
			if dir != "usr/bin" {
				parts = append(parts, "/"+dir)
			}
		}
		if len(parts) > 0 {
			script = fmt.Sprintf("export PATH=%s:\"$PATH\"\n%s", posixShellQuote(strings.Join(parts, ":")), script)
		}
		s.addStage("run", recipe.Stage{
			Shell:   recipe.ShellMSYS2,
			Workdir: s.workdir,
			User:    s.user,
			Env:     stageEnv,
			Secrets: secretMounts,
			Network: true,
			Build:   []string{script},
		})
		s.workdirTouched = false
		return nil

	case *instructions.EntrypointCommand:
		if s.phpConversion && apkStartup(c.CmdLine, c.PrependShell) {
			return errors.New(apkBuildOnly)
		}
		ep, err := s.compileCommandSlice(c.CmdLine, c.PrependShell)
		if err != nil {
			return err
		}
		s.entrypoint = ep
		s.entrypointSet = true
		// Docker clears inherited CMD whenever ENTRYPOINT is redefined.
		s.cmd = nil
		s.cmdSet = false
		return nil

	case *instructions.CmdCommand:
		if s.phpConversion && apkStartup(c.CmdLine, c.PrependShell) {
			return errors.New(apkBuildOnly)
		}
		cmd, err := s.compileCommandSlice(c.CmdLine, c.PrependShell)
		if err != nil {
			return err
		}
		s.cmd = cmd
		s.cmdSet = true
		return nil

	case *instructions.UserCommand:
		userVal, err := s.expand(c.User)
		if err != nil {
			return err
		}
		if s.rootfs != oci.RootfsMSYS2 {
			*notes = append(*notes, fmt.Sprintf("note: %s:%d: USER %s ignored (FROM scratch runs as the current Windows user)", s.opts.Dockerfile, inst.node.StartLine, userVal))
			return nil
		}
		if !oci.IsValidPOSIXUser(userVal) {
			return fmt.Errorf("invalid USER %q; expected user[:group] or uid[:gid]", userVal)
		}
		s.user = userVal
		return nil

	case *instructions.LabelCommand:
		if s.labels == nil {
			s.labels = map[string]string{}
		}
		for _, kv := range c.Labels {
			val, err := s.expand(kv.Value)
			if err != nil {
				return err
			}
			s.labels[kv.Key] = val
		}
		return nil

	case *instructions.ExposeCommand, *instructions.VolumeCommand,
		*instructions.StopSignalCommand, *instructions.HealthCheckCommand, *instructions.ShellCommand:
		return nil

	default:
		return fmt.Errorf("unsupported Dockerfile instruction %q", inst.node.Value)
	}
}

func (s *msys2StageState) applyEnvPath(raw string) {
	// Expand quotes and ARG/ENV variables while preserving $PATH/${PATH} as a placeholder.
	vars := s.variables()
	vars["PATH"] = "$PATH"
	expanded := raw
	if r, err := s.lex.ProcessWordWithMatches(raw, envMap(vars)); err == nil {
		expanded = r.Result
	}
	var added []string
	for _, seg := range strings.Split(expanded, ":") {
		seg = strings.TrimSpace(seg)
		if seg == "" || seg == "$PATH" || seg == "${PATH}" {
			continue
		}
		if strings.HasPrefix(seg, "/") {
			clean := strings.TrimPrefix(path.Clean(seg), "/")
			if clean != "" && oci.IsSafeRelPath(clean) {
				added = append(added, clean)
			}
		}
	}
	if len(added) > 0 {
		s.prependPathDirs(added)
	}
}

func isDefaultMSYS2Shell(cmd string) bool {
	switch strings.ToLower(cmd) {
	case "/usr/bin/bash", "/usr/bin/sh", "/bin/bash", "/bin/sh", "bash", "sh", "usr/bin/bash.exe", "usr/bin/sh.exe":
		return true
	}
	return false
}

func (s *msys2StageState) applyCopy(graph *stageGraph, st *dockerStage, command *instructions.CopyCommand, node *parser.Node) error {
	if command.Chown != "" {
		chownVal, err := s.expand(command.Chown)
		if err != nil {
			return err
		}
		if !oci.IsValidPOSIXUser(chownVal) {
			return fmt.Errorf("invalid COPY --chown=%q; expected user[:group] or uid[:gid]", chownVal)
		}
	}
	destRaw, err := s.expand(command.DestPath)
	if err != nil {
		return err
	}
	destRaw = strings.ReplaceAll(destRaw, `\`, "/")
	isDirHint := strings.HasSuffix(destRaw, "/") || destRaw == "." || destRaw == "./" || destRaw == "/"
	var fullPOSIX string
	if strings.HasPrefix(destRaw, "/") {
		fullPOSIX = path.Clean(destRaw)
	} else {
		fullPOSIX = path.Clean(path.Join(s.workdir, destRaw))
	}
	relDest := strings.TrimPrefix(fullPOSIX, "/")
	if relDest == "" {
		relDest = "."
	}

	paths := make([]string, len(command.SourcePaths))
	for i, raw := range command.SourcePaths {
		val, err := s.expand(raw)
		if err != nil {
			return err
		}
		val = strings.ReplaceAll(val, `\`, "/")
		if command.From != "" {
			val = strings.TrimLeft(val, "/")
			if val == "" {
				val = "."
			}
		} else {
			val = strings.TrimPrefix(val, "./")
			if val == "" {
				val = "."
			}
		}
		if strings.HasPrefix(val, "/") || !oci.IsSafeRelPath(val) || strings.ContainsAny(val, "\\:\x00") {
			return fmt.Errorf("COPY source %q must stay inside its source root", raw)
		}
		if _, err := path.Match(val, ""); err != nil {
			return fmt.Errorf("invalid COPY selector %q: %w", raw, err)
		}
		paths[i] = path.Clean(val)
	}

	if len(paths) > 1 && !isDirHint {
		return errors.New("COPY with multiple sources requires a destination ending in '/'")
	}
	if isDirHint {
		if relDest == "." {
			if len(paths) > 1 {
				relDest = "./"
			}
		} else if !strings.HasSuffix(relDest, "/") {
			relDest += "/"
		}
	}

	var src recipe.Source
	if command.From == "" {
		dockerfileRel, err := filepath.Rel(s.opts.Context, s.opts.Dockerfile)
		if err != nil || dockerfileRel == ".." || strings.HasPrefix(dockerfileRel, ".."+string(filepath.Separator)) {
			dockerfileRel = ""
		}
		root := "."
		if s.opts.Output != "" {
			root, err = filepath.Rel(filepath.Dir(s.opts.Output), s.opts.Context)
			if err != nil {
				root = s.opts.Context
			}
		}
		src.Context = &recipe.ContextSource{
			Root:       filepath.ToSlash(root),
			Dockerfile: filepath.ToSlash(dockerfileRel),
			Paths:      paths,
		}
		// Mirror Docker COPY semantics when copying a literal local directory.
		if len(paths) == 1 && !strings.ContainsAny(paths[0], "*?[") && !strings.HasSuffix(relDest, "/") && relDest != "." {
			if info, err := os.Lstat(filepath.Join(s.opts.Context, filepath.FromSlash(paths[0]))); err == nil && info.IsDir() {
				relDest += "/"
			}
		}
	} else {
		idx, err := graph.copySource(st, command.From)
		if err != nil {
			nc, ok := lookupNamedContext(s.opts.BuildContexts, command.From)
			if !ok {
				return err
			}
			switch nc.Kind {
			case ContextKindDir:
				root := nc.Value
				if s.opts.Output != "" {
					if rel, relErr := filepath.Rel(filepath.Dir(s.opts.Output), nc.Value); relErr == nil {
						root = rel
					}
				}
				src.Context = &recipe.ContextSource{
					Root:       filepath.ToSlash(root),
					Dockerfile: "",
					Paths:      paths,
				}
				if len(paths) == 1 && !strings.ContainsAny(paths[0], "*?[") && !strings.HasSuffix(relDest, "/") && relDest != "." {
					if info, statErr := os.Lstat(filepath.Join(nc.Value, filepath.FromSlash(paths[0]))); statErr == nil && info.IsDir() {
						relDest += "/"
					}
				}
			case ContextKindImage:
				resolveImg := s.opts.ResolveImage
				if resolveImg == nil {
					resolveImg = s.opts.ResolveBase
				}
				base, baseErr := resolveImg(nc.Value)
				if baseErr != nil {
					return fmt.Errorf("COPY --from=%s: %w", command.From, baseErr)
				}
				ref := base.Reference
				src.Image = &ref
				src.ImagePaths = paths
			default:
				return fmt.Errorf("COPY --from=%s: unsupported named context kind %q", command.From, nc.Kind)
			}
		} else {
			src.Build = &recipe.BuildSource{
				Name:  graph.stages[idx].unitName(),
				Paths: paths,
			}
		}
	}
	src.Dest = &relDest
	s.addStage("copy", recipe.Stage{Sources: []recipe.Source{src}})
	s.copyLines[s.stages[len(s.stages)-1].Name] = node.StartLine
	return nil
}

func (s *msys2StageState) compileCommandSlice(cmdLine []string, prependShell bool) ([]string, error) {
	if len(cmdLine) == 0 {
		return nil, nil
	}
	if prependShell {
		if s.rootfs != oci.RootfsMSYS2 {
			return nil, errors.New("shell-form CMD/ENTRYPOINT requires an MSYS2 rootfs base (use JSON exec form for FROM scratch)")
		}
		return []string{"/usr/bin/sh", "-c", strings.Join(cmdLine, " ")}, nil
	}
	out := append([]string(nil), cmdLine...)
	if s.rootfs == "" && len(out) > 0 && strings.HasPrefix(out[0], "/") {
		out[0] = strings.TrimPrefix(path.Clean(out[0]), "/")
	}
	return out, nil
}

func (s *msys2StageState) finalWorkdir() string {
	if s.rootfs == oci.RootfsMSYS2 {
		if s.workdir == "" || s.workdir == "/" {
			return ""
		}
		return s.workdir
	}
	rel := strings.TrimPrefix(path.Clean(s.workdir), "/")
	if rel == "" {
		return "."
	}
	return rel
}

func (s *msys2StageState) finalEnv() map[string]string {
	if len(s.env) == 0 {
		return nil
	}
	return maps.Clone(s.env)
}

func (s *msys2StageState) finalPath() []string {
	if s.rootfs == oci.RootfsMSYS2 {
		s.appendPathDir("usr/bin")
	}
	if len(s.pathDirs) == 0 {
		return nil
	}
	return append([]string(nil), s.pathDirs...)
}

func (s *msys2StageState) finalStartup() (recipe.Entrypoint, []string, error) {
	if s.entrypointSet {
		return recipe.Entrypoint(s.entrypoint), s.cmd, nil
	}
	if s.cmdSet && len(s.cmd) > 0 {
		if s.rootfs == oci.RootfsMSYS2 {
			return nil, s.cmd, nil
		}
		return recipe.Entrypoint(s.cmd), nil, nil
	}
	if s.rootfs == oci.RootfsMSYS2 {
		return nil, []string{"/usr/bin/bash"}, nil
	}
	if s.opts.ArtifactOnly {
		return nil, nil, nil
	}
	return nil, nil, errors.New("FROM scratch stage requires ENTRYPOINT or CMD")
}

// buildRunScript converts a BuildKit RunCommand (shell form, exec form, or
// heredoc) into a verbatim POSIX shell script for bash -c.
func buildRunScript(cmd *instructions.RunCommand) (string, error) {
	if len(cmd.Files) > 0 {
		trimmed := strings.TrimSpace(strings.Join(cmd.CmdLine, " "))
		// Pure script heredoc: RUN <<EOF ... EOF
		if len(cmd.Files) == 1 && strings.HasPrefix(trimmed, "<<") && !strings.ContainsAny(trimmed, " \t") {
			return cmd.Files[0].Data, nil
		}
		// Command with inline heredoc(s), e.g. RUN cat <<'EOF' > /etc/app.conf
		var b strings.Builder
		b.WriteString(strings.Join(cmd.CmdLine, " "))
		b.WriteByte('\n')
		for _, f := range cmd.Files {
			b.WriteString(f.Data)
			if !strings.HasSuffix(f.Data, "\n") {
				b.WriteByte('\n')
			}
			b.WriteString(f.Name)
			b.WriteByte('\n')
		}
		return b.String(), nil
	}
	if len(cmd.CmdLine) == 0 {
		return "", errors.New("empty RUN instruction")
	}
	if cmd.PrependShell {
		return strings.Join(cmd.CmdLine, " "), nil
	}
	quoted := make([]string, len(cmd.CmdLine))
	for i, arg := range cmd.CmdLine {
		quoted[i] = posixShellQuote(arg)
	}
	return strings.Join(quoted, " "), nil
}

func posixShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '/' || c == '.' || c == '_' || c == '-' || c == ':' || c == '=' || c == '+') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func formatDiagnostics(diags []Diagnostic) error {
	lines := make([]string, 0, len(diags))
	for _, d := range diags {
		lines = append(lines, d.String())
	}
	slices.Sort(lines)
	return errors.New(strings.Join(lines, "\n"))
}

func (final *msys2StageState) recipe(id, version string) (*recipe.Recipe, error) {
	var labels map[string]string
	if len(final.labels) > 0 {
		labels = maps.Clone(final.labels)
	}
	rec := &recipe.Recipe{
		ID:      id,
		Version: version,
		Rootfs:  final.rootfs,
		User:    final.user,
		Workdir: final.finalWorkdir(),
		Env:     final.finalEnv(),
		Labels:  labels,
		Path:    final.finalPath(),
		Stages:  final.stages,
	}
	if final.rootfs == oci.RootfsMSYS2 {
		rec.Permissions.Sandbox = oci.SandboxLow
	}
	if final.network {
		rec.Permissions.Network = true
	}
	if len(final.services) > 0 {
		rec.Permissions.Services = append([]oci.Service(nil), final.services...)
	}
	if len(final.uses) > 0 {
		rec.Permissions.Uses = append([]oci.Use(nil), final.uses...)
	}

	ep, cmd, err := final.finalStartup()
	if err != nil {
		return nil, err
	}
	rec.Entrypoint = ep
	rec.Cmd = cmd

	return rec, nil
}
