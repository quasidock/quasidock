// Package compose implements native Docker Compose specification loading and
// orchestration on top of Quasidock's Windows container runtime and store.
package compose

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/store"
)

const (
	LabelProject     = "com.docker.compose.project"
	LabelService     = "com.docker.compose.service"
	LabelNumber      = "com.docker.compose.container-number"
	LabelOneoff      = "com.docker.compose.oneoff"
	LabelWorkingDir  = "com.docker.compose.project.working_dir"
	LabelConfigFiles = "com.docker.compose.project.config_files"
	LabelConfigHash  = "com.docker.compose.config-hash"
	LabelDependsOn   = "com.docker.compose.depends_on"
	LabelVolume      = "com.docker.compose.volume"
)

// ProjectSummary aggregates containers belonging to a Compose project in the store.
type ProjectSummary struct {
	Name        string `json:"Name"`
	Status      string `json:"Status"`
	ConfigFiles string `json:"ConfigFiles"`
	Running     int    `json:"-"`
	Paused      int    `json:"-"`
	Stopped     int    `json:"-"`
	Created     int    `json:"-"`
}

// NormalizeProjectName converts a directory or user-supplied name into a valid
// lowercase Compose project identifier compatible with Quasidock container and
// volume names ([a-z0-9][a-z0-9_-]*).
func NormalizeProjectName(raw string) (string, error) {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	name := strings.TrimLeft(b.String(), "_-")
	if name == "" {
		return "", fmt.Errorf("invalid project name %q: must contain at least one ASCII letter or digit", raw)
	}
	if _, err := store.ValidateContainerName(name); err != nil {
		return "", fmt.Errorf("invalid project name %q: %w", raw, err)
	}
	if err := mounts.ValidateName(name); err != nil {
		return "", fmt.Errorf("invalid project name %q: %w", raw, err)
	}
	return name, nil
}

// ContainerName returns the explicit container_name if provided, otherwise
// <project>-<service>-<number>.
func ContainerName(project, service string, number int, explicit string) string {
	if explicit != "" {
		return explicit
	}
	return fmt.Sprintf("%s-%s-%d", project, service, number)
}

// OneOffContainerName generates a unique container name for `compose run`.
func OneOffContainerName(project, service string) (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s-%s-run-%s", project, service, hex.EncodeToString(b[:])), nil
}

// DefaultImageName returns the default local image tag used when a buildable
// service omits `image:`.
func DefaultImageName(project, service string) string {
	return fmt.Sprintf("%s-%s:latest", project, service)
}

// DefaultVolumeName returns the Quasidock store volume name for a Compose
// top-level volume declaration.
func DefaultVolumeName(project, key, explicit string) string {
	if explicit != "" {
		return explicit
	}
	return fmt.Sprintf("%s_%s", project, key)
}

// DefaultNetworkName returns the HCN network name for a Compose top-level
// network declaration.
func DefaultNetworkName(project, key, explicit string) string {
	if explicit != "" {
		return explicit
	}
	return fmt.Sprintf("%s_%s", project, key)
}

// ContainerNumber parses the container replica index from labels.
func ContainerNumber(rec store.ContainerRecord) int {
	n, err := strconv.Atoi(rec.Config.Labels[LabelNumber])
	if err != nil || n < 1 {
		return 1
	}
	return n
}

// IsOneOff reports whether rec was created by `compose run`.
func IsOneOff(rec store.ContainerRecord) bool {
	return strings.EqualFold(rec.Config.Labels[LabelOneoff], "True")
}

// ListProjectContainers returns all containers in st belonging to project.
// Results are sorted by service name, replica number, and container ID.
func ListProjectContainers(st *store.Store, project string, includeOneOff bool) ([]store.ContainerRecord, error) {
	all, err := st.ListContainers(true)
	if err != nil {
		return nil, err
	}
	var out []store.ContainerRecord
	for _, c := range all {
		if c.Config.Labels[LabelProject] != project {
			continue
		}
		if !includeOneOff && IsOneOff(c) {
			continue
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		si, sj := out[i].Config.Labels[LabelService], out[j].Config.Labels[LabelService]
		if si != sj {
			return si < sj
		}
		ni, nj := ContainerNumber(out[i]), ContainerNumber(out[j])
		if ni != nj {
			return ni < nj
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// ListProjectVolumes returns all named volumes in st labeled with project.
func ListProjectVolumes(st *store.Store, project string) ([]store.Volume, error) {
	all, err := st.ListVolumes()
	if err != nil {
		return nil, err
	}
	var out []store.Volume
	for _, v := range all {
		if v.Labels[LabelProject] == project {
			out = append(out, v)
		}
	}
	return out, nil
}

// ListProjects summarizes every Compose project present in st.
func ListProjects(st *store.Store, all bool) ([]ProjectSummary, error) {
	if st == nil {
		return nil, errors.New("store is required")
	}
	containers, err := st.ListContainers(true)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]*ProjectSummary)
	for _, c := range containers {
		proj := c.Config.Labels[LabelProject]
		if proj == "" {
			continue
		}
		sum := byName[proj]
		if sum == nil {
			sum = &ProjectSummary{
				Name:        proj,
				ConfigFiles: c.Config.Labels[LabelConfigFiles],
			}
			byName[proj] = sum
		} else if sum.ConfigFiles == "" && c.Config.Labels[LabelConfigFiles] != "" {
			sum.ConfigFiles = c.Config.Labels[LabelConfigFiles]
		}
		switch {
		case c.State.Paused:
			sum.Paused++
		case c.State.Running || c.State.Restarting:
			sum.Running++
		case c.State.Status == "created":
			sum.Created++
		default:
			sum.Stopped++
		}
	}
	out := make([]ProjectSummary, 0, len(byName))
	for _, sum := range byName {
		if !all && sum.Running == 0 && sum.Paused == 0 {
			continue
		}
		sum.Status = formatProjectStatus(*sum)
		out = append(out, *sum)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func formatProjectStatus(sum ProjectSummary) string {
	var parts []string
	if sum.Running > 0 {
		parts = append(parts, fmt.Sprintf("running(%d)", sum.Running))
	}
	if sum.Paused > 0 {
		parts = append(parts, fmt.Sprintf("paused(%d)", sum.Paused))
	}
	if sum.Created > 0 {
		parts = append(parts, fmt.Sprintf("created(%d)", sum.Created))
	}
	if sum.Stopped > 0 {
		parts = append(parts, fmt.Sprintf("exited(%d)", sum.Stopped))
	}
	if len(parts) == 0 {
		return "unknown"
	}
	return strings.Join(parts, ", ")
}
