package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/quasidock/quasidock/internal/buildcontext"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/dockerfile"
	"github.com/quasidock/quasidock/internal/recipe"
)

const convertUsage = "usage: quasidock convert [CONTEXT] [-f DOCKERFILE] [-o RECIPE|-] [--id ID] [--version VERSION] [--build-arg NAME=VALUE] [--target NAME] [--base IMAGE] [--stage-base NAME_OR_INDEX=IMAGE]... [--tool TOOL=IMAGE]... [--stage-tool NAME_OR_INDEX:TOOL=IMAGE]... [--force]"

func newConvertCmd(ctx *context.Context) *cobra.Command {
	opts := dockerfile.Options{
		BuildArgs:  map[string]string{},
		StageBases: map[string]string{},
		Tools:      map[string]string{},
		StageTools: map[string]map[string]string{},
	}
	var force bool

	cmd := &cobra.Command{
		Use:   "convert [OPTIONS] [CONTEXT]",
		Short: "Convert a supported Linux Dockerfile to a Quasidock recipe",
		Long:  convertUsage,
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				opts.Context = args[0]
			}
			return runConvert(ctx, opts, force)
		},
	}

	fs := cmd.Flags()
	fs.BoolVar(&force, "force", false, "Overwrite existing output recipe")
	fs.StringVarP(&opts.Dockerfile, "file", "f", "", "Name of the Dockerfile (default \"CONTEXT/Dockerfile\")")
	fs.StringVarP(&opts.Output, "output", "o", "", "Output recipe file or - for stdout (default \"CONTEXT/quasidock.json\")")
	fs.StringVar(&opts.ID, "id", "", "Override recipe app ID")
	fs.StringVar(&opts.Version, "version", "", "Override recipe version")
	fs.StringVar(&opts.Base, "base", "", "Override default base image")
	fs.Var(newFuncValue("NAME", func(value string) error {
		if value == "" || strings.HasPrefix(value, "-") {
			return errors.New("--target needs a stage name")
		}
		if opts.Target != "" {
			return errors.New("--target may only be supplied once")
		}
		opts.Target = value
		return nil
	}), "target", "Set the target build stage to convert")
	fs.Var(newFuncValue("NAME_OR_INDEX=IMAGE", func(value string) error {
		selector, image, ok := strings.Cut(value, "=")
		if !ok || selector == "" || strings.TrimSpace(image) == "" {
			return errors.New("--stage-base needs NAME_OR_INDEX=IMAGE")
		}
		selector = strings.ToLower(selector)
		if _, exists := opts.StageBases[selector]; exists {
			return fmt.Errorf("duplicate --stage-base override for %q", selector)
		}
		opts.StageBases[selector] = image
		return nil
	}), "stage-base", "Override base image for a named or indexed stage")

	addToolOverride := func(flagName string, staged bool) *funcValue {
		return newFuncValue("SPEC", func(value string) error {
			selector, spec := "", value
			if staged {
				var ok bool
				selector, spec, ok = strings.Cut(value, ":")
				if !ok || selector == "" {
					return errors.New("--stage-tool needs NAME_OR_INDEX:TOOL=IMAGE")
				}
				selector = strings.ToLower(selector)
			}
			alias, image, ok := strings.Cut(spec, "=")
			if !ok || alias == "" || strings.TrimSpace(image) == "" {
				return fmt.Errorf("%s needs a tool alias and a nonempty IMAGE separated by =", flagName)
			}
			alias = strings.ToLower(alias)
			destination := opts.Tools
			if staged {
				if opts.StageTools[selector] == nil {
					opts.StageTools[selector] = map[string]string{}
				}
				destination = opts.StageTools[selector]
			}
			if _, exists := destination[alias]; exists {
				return fmt.Errorf("duplicate %s override for tool %q", flagName, alias)
			}
			destination[alias] = image
			return nil
		})
	}
	fs.Var(addToolOverride("--tool", false), "tool", "Override tool image (TOOL=IMAGE)")
	fs.Var(addToolOverride("--stage-tool", true), "stage-tool", "Override tool image for a stage (NAME_OR_INDEX:TOOL=IMAGE)")
	fs.Var(newFuncValue("NAME=VALUE", func(value string) error {
		k, v, ok := strings.Cut(value, "=")
		if !ok || k == "" {
			return errors.New("--build-arg needs NAME=VALUE")
		}
		opts.BuildArgs[k] = v
		return nil
	}), "build-arg", "Set build-time variables")

	return cmd
}

func convertCommand(ctx *context.Context, args []string) (uint32, error) {
	cmd := newConvertCmd(ctx)
	if ctx.Stdout != nil {
		cmd.SetOut(ctx.Stdout)
	}
	if ctx.Stderr != nil {
		cmd.SetErr(ctx.Stderr)
	}
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	return executeCobra(cmd, args)
}

func runConvert(ctx *context.Context, opts dockerfile.Options, force bool) error {
	stdout := false
	if opts.Context == "" {
		opts.Context = "."
	}
	var err error
	opts.Context, err = filepath.Abs(opts.Context)
	if err != nil {
		return err
	}
	if opts.Dockerfile == "" {
		opts.Dockerfile = filepath.Join(opts.Context, "Dockerfile")
	}
	opts.Dockerfile, err = filepath.Abs(opts.Dockerfile)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(opts.Context, opts.Dockerfile)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("Dockerfile must be inside the selected build context")
	}
	if opts.Output == "-" {
		stdout = true
		opts.Output = ""
	}
	if opts.Output == "" {
		opts.Output = filepath.Join(opts.Context, "quasidock.json")
	}
	opts.Output, err = filepath.Abs(opts.Output)
	if err != nil {
		return err
	}
	if strings.EqualFold(opts.Output, opts.Dockerfile) {
		return errors.New("output must not overwrite the Dockerfile")
	}
	if !stdout && !force {
		if _, err := os.Lstat(opts.Output); err == nil {
			return fmt.Errorf("%s already exists; use --force to replace it", opts.Output)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	data, err := os.ReadFile(opts.Dockerfile)
	if err != nil {
		return err
	}
	if !utf8.Valid(data) {
		return errors.New("Dockerfile must be UTF-8")
	}
	if err := openCommandStore(ctx); err != nil {
		return err
	}
	lock, err := ctx.Store.Lock(false)
	if err != nil {
		return err
	}
	defer lock.Release()
	result, err := dockerfile.Convert(data, opts, dockerfile.ImageResolver{Context: ctx})
	for _, d := range result.Diagnostics {
		level := "error"
		if d.Warning {
			level = "note"
		}
		fmt.Fprintf(ctx.Stderr, "%s: %s\n", level, d.String())
	}
	if err != nil {
		return err
	}
	// Check COPY metadata now; only builds need content hashes and full snapshots.
	var paths []string
	collectPaths := func(stages []recipe.Stage) {
		for _, stage := range stages {
			for _, src := range stage.Sources {
				if src.Context != nil {
					paths = append(paths, src.Context.Paths...)
				}
			}
		}
	}
	for _, unit := range result.Recipe.Builds {
		collectPaths(unit.Stages)
	}
	collectPaths(result.Recipe.Stages)
	var captured *buildcontext.Snapshot
	if len(paths) > 0 {
		captured, err = buildcontext.Inspect(opts.Context, filepath.ToSlash(rel), opts.Output, paths)
		if err != nil {
			return fmt.Errorf("%s:1: context: %w", opts.Dockerfile, err)
		}
	}
	validateContext := func(stages []recipe.Stage, prefix string, executables []string) error {
		for _, stage := range stages {
			for _, src := range stage.Sources {
				if src.Context == nil {
					continue
				}
				copied, err := captured.Copy(src.Context.Paths, *src.Dest, false)
				if err == nil {
					err = copied.CheckExecutableCollisions(executables, nil)
				}
				if err != nil {
					key := prefix + stage.Name
					where := ""
					if name := result.SourceStages[key]; name != "" {
						where = "stage " + name + ": "
					}
					return fmt.Errorf("%s:%d: COPY: %s%w", opts.Dockerfile, result.SourceLines[key], where, err)
				}
			}
		}
		return nil
	}
	for _, unit := range result.Recipe.Builds {
		if err := validateContext(unit.Stages, unit.Name+"/", unit.Executables); err != nil {
			return err
		}
	}
	if err := validateContext(result.Recipe.Stages, "", result.Recipe.Executables); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(result.Recipe, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	if stdout {
		_, err = ctx.Stdout.Write(encoded)
		return err
	}
	if err := writeConvertedRecipe(opts.Output, encoded, force); err != nil {
		return err
	}
	fmt.Fprintf(ctx.Stderr, "wrote %s; review it, then run quasidock build %s\n", opts.Output, opts.Output)
	return nil
}

func writeConvertedRecipe(name string, data []byte, force bool) error {
	f, err := os.CreateTemp(filepath.Dir(name), ".quasidock-convert-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if !force {
		return os.Link(tmp, name)
	} // Atomic publication without replacing a competing writer.
	return os.Rename(tmp, name)
}
