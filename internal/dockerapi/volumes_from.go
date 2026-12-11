package dockerapi

import (
	"fmt"
	"strings"

	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/store"
)

func inheritNamedVolumes(st *store.Store, sources []string, specs []mounts.Spec) ([]mounts.Spec, error) {
	for _, source := range sources {
		name, mode, set := strings.Cut(source, ":")
		if name == "" || set && mode != "rw" {
			return nil, fmt.Errorf("invalid volumes-from source %q: expected container[:rw]", source)
		}
		container, err := st.ResolveContainer(name)
		if err != nil {
			return nil, fmt.Errorf("volumes-from %q: %w", name, err)
		}
		for _, mount := range container.HostConfig.Mounts {
			if mount.Type != "volume" || mount.Source == "" || mount.Anonymous {
				continue
			}
			if mount.POSIXTarget != "" {
				mount.Target = mount.POSIXTarget
			}
			specs = append(specs, mount)
		}
	}
	return specs, nil
}
