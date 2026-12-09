package compose

import (
	stdcontext "context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	composecli "github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/store"
)

// ErrNoComposeFile reports that no Compose configuration file was supplied or discovered.
var ErrNoComposeFile = errors.New("no configuration file provided: not found")

// LoadOptions configures Compose project loading.
type LoadOptions struct {
	Files            []string
	ProjectName      string
	ProjectDirectory string
	EnvFiles         []string
	Profiles         []string
	Stdin            io.Reader

	// Config-only flags
	NoInterpolate bool
	NoNormalize   bool
	SkipPathRes   bool
}

// Load parses, merges, interpolates, and validates a Compose project.
func Load(ctx stdcontext.Context, qdCtx *context.Context, opts LoadOptions) (*types.Project, error) {
	if ctx == nil {
		ctx = stdcontext.Background()
	}

	var env []string
	if qdCtx != nil && len(qdCtx.Env) > 0 {
		env = make([]string, 0, len(qdCtx.Env))
		for k, v := range qdCtx.Env {
			env = append(env, k+"="+v)
		}
	}

	files := append([]string(nil), opts.Files...)
	// Support reading `-f -` from a test-injected reader when provided.
	if len(files) == 1 && files[0] == "-" && opts.Stdin != nil && opts.Stdin != os.Stdin {
		if opts.ProjectDirectory == "" {
			wd, err := os.Getwd()
			if err != nil {
				return nil, err
			}
			opts.ProjectDirectory = wd
		}
		data, err := io.ReadAll(opts.Stdin)
		if err != nil {
			return nil, err
		}
		tmp, err := os.CreateTemp("", "quasidock-compose-*.yaml")
		if err != nil {
			return nil, err
		}
		tmpName := tmp.Name()
		defer func() { _ = os.Remove(tmpName) }()
		if _, err := tmp.Write(data); err != nil {
			_ = tmp.Close()
			return nil, err
		}
		if err := tmp.Close(); err != nil {
			return nil, err
		}
		files[0] = tmpName
	}

	var fns []composecli.ProjectOptionsFn
	if len(env) > 0 {
		fns = append(fns, composecli.WithEnv(env))
	} else {
		fns = append(fns, composecli.WithOsEnv)
	}
	if opts.ProjectDirectory != "" {
		fns = append(fns, composecli.WithWorkingDirectory(opts.ProjectDirectory))
	}
	if opts.ProjectName != "" {
		norm, err := NormalizeProjectName(opts.ProjectName)
		if err != nil {
			return nil, err
		}
		fns = append(fns, composecli.WithName(norm))
	}
	fns = append(fns, composecli.WithConfigFileEnv, composecli.WithDefaultConfigPath)

	if len(opts.EnvFiles) > 0 {
		fns = append(fns, composecli.WithEnvFiles(opts.EnvFiles...))
	} else {
		fns = append(fns, composecli.WithEnvFiles())
	}
	fns = append(fns, composecli.WithDotEnv)

	if len(opts.Profiles) > 0 {
		fns = append(fns, composecli.WithProfiles(opts.Profiles))
	} else {
		fns = append(fns, composecli.WithDefaultProfiles())
	}
	if opts.NoInterpolate {
		fns = append(fns, composecli.WithInterpolation(false))
	}
	if opts.NoNormalize {
		fns = append(fns, composecli.WithNormalization(false))
	}
	if opts.SkipPathRes {
		fns = append(fns, composecli.WithResolvedPaths(false))
	}
	fns = append(fns, composecli.WithDiscardEnvFile)

	// Allow COMPOSE_FILE splitting with ';' on Windows when unset.
	projOpts, err := composecli.NewProjectOptions(files, fns...)
	if err != nil {
		return nil, err
	}
	if len(projOpts.ConfigPaths) == 0 {
		return nil, fmt.Errorf("%w (looked for %s)", ErrNoComposeFile, strings.Join(composecli.DefaultFileNames, ", "))
	}

	project, err := projOpts.LoadProject(ctx)
	if err != nil {
		return nil, err
	}

	// Ensure normalized project name satisfies Quasidock store rules.
	norm, err := NormalizeProjectName(project.Name)
	if err != nil {
		return nil, err
	}
	project.Name = norm

	if project.WorkingDir == "" {
		project.WorkingDir, _ = projOpts.GetWorkingDir()
	}
	if project.WorkingDir != "" {
		if abs, absErr := filepath.Abs(project.WorkingDir); absErr == nil {
			project.WorkingDir = abs
		}
	}

	if !opts.NoInterpolate {
		if err := validateProject(project); err != nil {
			return nil, err
		}
	}
	return project, nil
}

func validateProject(project *types.Project) error {
	for _, svc := range project.Services {
		if _, err := ParseQuasidockExtension(svc); err != nil {
			return err
		}
		if svc.ContainerName != "" {
			if _, err := store.ValidateContainerName(svc.ContainerName); err != nil {
				return fmt.Errorf("service %s container_name: %w", svc.Name, err)
			}
		}
		if svc.Scale != nil && *svc.Scale < 0 {
			return fmt.Errorf("service %s: scale must be non-negative", svc.Name)
		}
		for _, v := range svc.Volumes {
			if v.Type == types.VolumeTypeVolume && v.Source != "" {
				if _, exists := project.Volumes[v.Source]; !exists {
					return fmt.Errorf("service %s refers to undefined volume %q: please check volume declarations", svc.Name, v.Source)
				}
			}
		}
	}
	for key, vol := range project.Volumes {
		if !bool(vol.External) {
			name := DefaultVolumeName(project.Name, key, vol.Name)
			if err := mounts.ValidateName(name); err != nil {
				return fmt.Errorf("volume %q (%s): %w", key, name, err)
			}
			if vol.Driver != "" && vol.Driver != "local" {
				return fmt.Errorf("volume %q: unsupported driver %q (only local is supported)", key, vol.Driver)
			}
		} else if vol.Name != "" {
			if err := mounts.ValidateName(vol.Name); err != nil {
				return fmt.Errorf("external volume %q (%s): %w", key, vol.Name, err)
			}
		}
	}
	// Validate dependency graph and conditions up front.
	if _, err := StartupOrder(project, nil, true); err != nil {
		return err
	}
	return nil
}

// ConfigFilesValue formats a project's ComposeFiles as a comma-separated label
// string matching Docker Compose's `com.docker.compose.project.config_files`.
func ConfigFilesValue(project *types.Project) string {
	if project == nil || len(project.ComposeFiles) == 0 {
		return ""
	}
	return strings.Join(project.ComposeFiles, ",")
}
