package dockerapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/quasidock/quasidock/internal/grants"
	"github.com/quasidock/quasidock/internal/hkcu"
	"github.com/quasidock/quasidock/internal/store"
)

type dockerVolume struct {
	CreatedAt  string            `json:"CreatedAt"`
	Driver     string            `json:"Driver"`
	Labels     map[string]string `json:"Labels"`
	Mountpoint string            `json:"Mountpoint"`
	Name       string            `json:"Name"`
	Options    map[string]string `json:"Options"`
	Scope      string            `json:"Scope"`
}

func toDockerVolume(v store.Volume) dockerVolume {
	labels := v.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	return dockerVolume{
		CreatedAt:  v.CreatedAt,
		Driver:     v.Driver,
		Labels:     labels,
		Mountpoint: v.Mountpoint,
		Name:       v.Name,
		Options:    map[string]string{},
		Scope:      "local",
	}
}

func (s *Server) handleVolumeList(w http.ResponseWriter, r *http.Request) {
	filters, err := parseDockerFilters(r.URL.Query().Get("filters"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	var volumes []store.Volume
	if vals := filters["dangling"]; len(vals) == 1 {
		b, parseErr := strconv.ParseBool(vals[0])
		if parseErr != nil {
			writeError(w, http.StatusBadRequest, "invalid dangling filter")
			return
		}
		volumes, err = s.base.Store.ListVolumesByDangling(b)
	} else {
		volumes, err = s.base.Store.ListVolumes()
	}
	if err != nil {
		writeMappedError(w, err)
		return
	}

	out := make([]dockerVolume, 0, len(volumes))
	for _, v := range volumes {
		if !volumeMatchesFilters(v, filters) {
			continue
		}
		out = append(out, toDockerVolume(v))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Volumes":  out,
		"Warnings": []string{},
	})
}

func volumeMatchesFilters(v store.Volume, filters map[string][]string) bool {
	for key, values := range filters {
		if len(values) == 0 || key == "dangling" {
			continue
		}
		matched := false
		for _, val := range values {
			switch key {
			case "name":
				if re, err := regexp.Compile(val); err == nil {
					matched = matched || re.MatchString(v.Name)
				} else {
					matched = matched || strings.Contains(strings.ToLower(v.Name), strings.ToLower(val))
				}
			case "driver":
				matched = matched || strings.EqualFold(v.Driver, val)
			case "label":
				k, expected, hasVal := strings.Cut(val, "=")
				actual, exists := v.Labels[k]
				matched = matched || (exists && (!hasVal || actual == expected))
			default:
				matched = true
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func (s *Server) handleVolumeCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name       string            `json:"Name"`
		Driver     string            `json:"Driver"`
		DriverOpts map[string]string `json:"DriverOpts"`
		Labels     map[string]string `json:"Labels"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid volume create payload: "+err.Error())
		return
	}
	if body.Driver != "" && body.Driver != "local" {
		writeError(w, http.StatusBadRequest, "unsupported volume driver "+body.Driver+": only local is supported")
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		var err error
		name, err = randomHexID()
		if err != nil {
			writeMappedError(w, err)
			return
		}
	}
	v, err := s.base.Store.CreateVolumeWithLabels(name, body.Labels)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toDockerVolume(*v))
}

func (s *Server) handleVolumeInspect(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	v, err := s.base.Store.ReadVolume(name)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toDockerVolume(*v))
}

func (s *Server) handleVolumeDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	st := s.base.Store
	if err := hkcu.SettleLeftovers(st, ""); err != nil {
		writeMappedError(w, err)
		return
	}
	if err := grants.RepairMounts(st); err != nil {
		writeMappedError(w, err)
		return
	}
	guard, err := grants.LockMountSources(st)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	defer guard.Close()
	if err := st.RemoveVolume(name, guard.Protected); err != nil {
		writeMappedError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleVolumePrune(w http.ResponseWriter, r *http.Request) {
	filters, err := parseDockerFilters(r.URL.Query().Get("filters"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var opts store.VolumePruneOptions
	for _, val := range filters["all"] {
		if b, parseErr := strconv.ParseBool(val); parseErr == nil && b {
			opts.All = true
		}
	}
	for _, val := range filters["label"] {
		k, v, has := strings.Cut(val, "=")
		opts.Labels = append(opts.Labels, store.LabelFilter{Key: k, Value: v, HasValue: has})
	}
	for _, val := range filters["label!"] {
		k, v, has := strings.Cut(val, "=")
		opts.ExcludeLabels = append(opts.ExcludeLabels, store.LabelFilter{Key: k, Value: v, HasValue: has})
	}

	st := s.base.Store
	if err := hkcu.SettleLeftovers(st, ""); err != nil {
		writeMappedError(w, err)
		return
	}
	if err := grants.RepairMounts(st); err != nil {
		writeMappedError(w, err)
		return
	}
	guard, err := grants.LockMountSources(st)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	defer guard.Close()
	removed, freed, err := st.PruneVolumes(false, opts, guard.Protected)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	names := make([]string, 0, len(removed))
	for _, v := range removed {
		names = append(names, v.Name)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"VolumesDeleted": names,
		"SpaceReclaimed": freed,
	})
}
