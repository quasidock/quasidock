package buildx

import (
	stdcontext "context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	composeTypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/quasidock/quasidock/internal/compose"
	"github.com/quasidock/quasidock/internal/context"
)

func loadBakeComposeFiles(qdCtx *context.Context, files []string, baseDir string) (*BakeConfig, error) {
	proj, err := compose.Load(stdcontext.Background(), qdCtx, compose.LoadOptions{
		Files:            files,
		ProjectDirectory: baseDir,
	})
	if err != nil {
		return nil, err
	}

	cfg := &BakeConfig{
		Groups:  map[string]*BakeGroup{},
		Targets: map[string]*BakeTarget{},
	}

	var defaultTargets []string
	svcNames := make([]string, 0, len(proj.Services))
	for name := range proj.Services {
		svcNames = append(svcNames, name)
	}
	sort.Strings(svcNames)

	for _, name := range svcNames {
		svc := proj.Services[name]
		ext, err := compose.ParseQuasidockExtension(svc)
		if err != nil {
			return nil, err
		}
		if svc.Build == nil && ext.Recipe == "" {
			continue
		}
		bt := composeServiceToBakeTarget(proj, svc, ext)
		cfg.Targets[name] = bt
		defaultTargets = append(defaultTargets, name)
	}
	if len(defaultTargets) > 0 {
		cfg.Groups["default"] = &BakeGroup{Targets: defaultTargets}
	}
	return cfg, nil
}

func composeServiceToBakeTarget(project *composeTypes.Project, svc composeTypes.ServiceConfig, ext compose.QuasidockExtension) *BakeTarget {
	bt := &BakeTarget{
		Name:    svc.Name,
		BaseDir: project.WorkingDir,
	}
	if ext.Recipe != "" {
		r := ext.Recipe
		bt.Recipe = &r
	}
	imgRef := strings.TrimSpace(svc.Image)
	if imgRef == "" {
		imgRef = fmt.Sprintf("%s-%s:latest", project.Name, svc.Name)
	}
	bt.Tags = []string{imgRef}

	if svc.Build != nil {
		if svc.Build.Context != "" {
			c := svc.Build.Context
			bt.Context = &c
		}
		if svc.Build.Dockerfile != "" {
			d := svc.Build.Dockerfile
			bt.Dockerfile = &d
		}
		if svc.Build.DockerfileInline != "" {
			di := svc.Build.DockerfileInline
			bt.DockerfileInline = &di
		}
		if svc.Build.Target != "" {
			t := svc.Build.Target
			bt.Target = &t
		}
		if len(svc.Build.Tags) > 0 {
			bt.Tags = append(bt.Tags, svc.Build.Tags...)
		}
		if len(svc.Build.Args) > 0 {
			bt.Args = make(map[string]*string, len(svc.Build.Args))
			for k, v := range svc.Build.Args {
				if v != nil {
					cp := *v
					bt.Args[k] = &cp
				} else {
					bt.Args[k] = nil
				}
			}
		}
		if len(svc.Build.Labels) > 0 {
			bt.Labels = make(map[string]*string, len(svc.Build.Labels))
			for k, v := range svc.Build.Labels {
				cp := v
				bt.Labels[k] = &cp
			}
		}
		if len(svc.Build.AdditionalContexts) > 0 {
			bt.Contexts = make(map[string]string, len(svc.Build.AdditionalContexts))
			for k, v := range svc.Build.AdditionalContexts {
				bt.Contexts[k] = v
			}
		}
		if len(svc.Build.CacheFrom) > 0 {
			bt.CacheFrom = append([]string(nil), svc.Build.CacheFrom...)
		}
		if len(svc.Build.CacheTo) > 0 {
			bt.CacheTo = append([]string(nil), svc.Build.CacheTo...)
		}
		if len(svc.Build.Platforms) > 0 {
			bt.Platforms = append([]string(nil), svc.Build.Platforms...)
		}
		if svc.Build.NoCache {
			nc := true
			bt.NoCache = &nc
		}
		if svc.Build.Pull {
			p := true
			bt.Pull = &p
		}
		if len(svc.Build.Secrets) > 0 {
			for _, sec := range svc.Build.Secrets {
				if sec.Source != "" {
					if sCfg, ok := project.Secrets[sec.Source]; ok && sCfg.File != "" {
						fPath := sCfg.File
						if !filepath.IsAbs(fPath) && project.WorkingDir != "" {
							fPath = filepath.Join(project.WorkingDir, fPath)
						}
						bt.Secrets = append(bt.Secrets, fmt.Sprintf("id=%s,src=%s", sec.Source, fPath))
					} else if ok && sCfg.Environment != "" {
						bt.Secrets = append(bt.Secrets, fmt.Sprintf("id=%s,env=%s", sec.Source, sCfg.Environment))
					}
				}
			}
		}
	}
	return bt
}
