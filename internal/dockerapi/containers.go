package dockerapi

import (
	"bufio"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/quasidock/quasidock/internal/containercopy"
	"github.com/quasidock/quasidock/internal/grants"
	"github.com/quasidock/quasidock/internal/hkcu"
	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/run"
	"github.com/quasidock/quasidock/internal/services"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/win32"
)

type dockerPort struct {
	IP          string `json:"IP,omitempty"`
	PrivatePort uint16 `json:"PrivatePort"`
	PublicPort  uint16 `json:"PublicPort,omitempty"`
	Type        string `json:"Type"`
}

type dockerMountPoint struct {
	Type        string `json:"Type"`
	Name        string `json:"Name,omitempty"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
	Driver      string `json:"Driver,omitempty"`
	Mode        string `json:"Mode"`
	RW          bool   `json:"RW"`
	Propagation string `json:"Propagation"`
}

type dockerEndpointSettings struct {
	NetworkID           string   `json:"NetworkID"`
	EndpointID          string   `json:"EndpointID"`
	Gateway             string   `json:"Gateway"`
	IPAddress           string   `json:"IPAddress"`
	IPPrefixLen         int      `json:"IPPrefixLen"`
	IPv6Gateway         string   `json:"IPv6Gateway"`
	GlobalIPv6Address   string   `json:"GlobalIPv6Address"`
	GlobalIPv6PrefixLen int      `json:"GlobalIPv6PrefixLen"`
	MacAddress          string   `json:"MacAddress"`
	Aliases             []string `json:"Aliases,omitempty"`
}

func containerStateName(c store.ContainerRecord) string {
	if c.State.Restarting {
		return "restarting"
	}
	if c.State.Paused {
		return "paused"
	}
	if c.State.Running {
		return "running"
	}
	if c.State.Status == "created" {
		return "created"
	}
	return "exited"
}

func containerStatusText(c store.ContainerRecord, now time.Time) string {
	if c.State.Restarting {
		return fmt.Sprintf("Restarting (%d)", c.State.ExitCode)
	}
	if c.State.Running {
		s := "Up"
		if t, err := parseTS(c.State.StartedAt); err == nil {
			s += " " + shortDuration(now.Sub(t))
		}
		if c.State.Paused {
			s += " (Paused)"
		}
		return s
	}
	if c.State.Status == "created" {
		return "Created"
	}
	if t, err := parseTS(c.State.FinishedAt); err == nil {
		return fmt.Sprintf("Exited (%d) %s ago", c.State.ExitCode, shortDuration(now.Sub(t)))
	}
	return fmt.Sprintf("Exited (%d)", c.State.ExitCode)
}

func parseTS(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, raw)
}

func shortDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < 2*time.Second:
		return "Less than a second"
	case d < time.Minute:
		return fmt.Sprintf("%d seconds", int(d.Seconds()))
	case d < 2*time.Minute:
		return "About a minute"
	case d < time.Hour:
		return fmt.Sprintf("%d minutes", int(d.Minutes()))
	case d < 2*time.Hour:
		return "About an hour"
	case d < 48*time.Hour:
		return fmt.Sprintf("%d hours", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	}
}

func formatCommandString(c store.ContainerRecord) string {
	var parts []string
	if c.Path != "" {
		parts = append(parts, filepath.Base(c.Path))
		parts = append(parts, c.Args...)
	} else {
		parts = append(parts, c.Config.Entrypoint...)
		if len(c.Args) > 0 {
			parts = append(parts, c.Args...)
		} else {
			parts = append(parts, c.Config.Cmd...)
		}
	}
	return strings.Join(parts, " ")
}

func orderedPortBindings(in map[string][]store.PortBinding) map[string][]store.PortBinding {
	out := make(map[string][]store.PortBinding, len(in))
	for key, bindings := range in {
		sorted := append([]store.PortBinding(nil), bindings...)
		sort.SliceStable(sorted, func(i, j int) bool {
			return ipBindingRank(sorted[i].HostIP) < ipBindingRank(sorted[j].HostIP)
		})
		out[key] = sorted
	}
	return out
}

func ipBindingRank(ip string) int {
	switch ip {
	case "127.0.0.1":
		return 0
	case "0.0.0.0", "":
		return 1
	case "::1":
		return 3
	default:
		if strings.Contains(ip, ":") {
			return 4
		}
		return 2
	}
}

func containerSummaryPorts(c store.ContainerRecord) []dockerPort {
	out := []dockerPort{}
	if c.NetworkSettings == nil {
		return out
	}
	ordered := orderedPortBindings(c.NetworkSettings.Ports)
	keys := make([]string, 0, len(ordered))
	for k := range ordered {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		portStr, proto, _ := strings.Cut(key, "/")
		if proto == "" {
			proto = "tcp"
		}
		priv, err := strconv.ParseUint(portStr, 10, 16)
		if err != nil {
			continue
		}
		bindings := ordered[key]
		if len(bindings) == 0 {
			out = append(out, dockerPort{PrivatePort: uint16(priv), Type: proto})
			continue
		}
		for _, b := range bindings {
			pub, _ := strconv.ParseUint(b.HostPort, 10, 16)
			out = append(out, dockerPort{
				IP:          b.HostIP,
				PrivatePort: uint16(priv),
				PublicPort:  uint16(pub),
				Type:        proto,
			})
		}
	}
	return out
}

func containerDockerNetworks(c store.ContainerRecord) (mode, primaryIP string, nets map[string]dockerEndpointSettings) {
	nets = make(map[string]dockerEndpointSettings)
	if c.NetworkSettings != nil && len(c.NetworkSettings.Networks) > 0 {
		ids := make([]string, 0, len(c.NetworkSettings.Networks))
		for id := range c.NetworkSettings.Networks {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			att := c.NetworkSettings.Networks[id]
			name := att.Name
			if name == "" {
				name = id
			}
			if mode == "" {
				mode = name
				primaryIP = att.IPAddress
			}
			nets[name] = dockerEndpointSettings{
				NetworkID:   id,
				EndpointID:  att.EndpointID,
				IPAddress:   att.IPAddress,
				IPPrefixLen: att.IPPrefixLen,
			}
		}
	}
	if len(c.HostConfig.BridgeNetworks) > 0 {
		ids := make([]string, 0, len(c.HostConfig.BridgeNetworks))
		for id := range c.HostConfig.BridgeNetworks {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return c.HostConfig.BridgeNetworks[ids[i]] < c.HostConfig.BridgeNetworks[ids[j]] })
		for _, id := range ids {
			name := c.HostConfig.BridgeNetworks[id]
			endpoint := loopbackDockerEndpoint(c, id)
			endpoint.Aliases = c.HostConfig.BridgeAliases[id]
			nets[name] = endpoint
			if mode == "" {
				mode, primaryIP = name, endpoint.IPAddress
			}
		}
	}
	if mode != "" {
		return mode, primaryIP, nets
	}
	if c.HostConfig.Network != nil && !*c.HostConfig.Network {
		return "none", "", nets
	}
	endpoint := loopbackDockerEndpoint(c, defaultBridgeID)
	nets[defaultBridgeName] = endpoint
	return defaultBridgeName, endpoint.IPAddress, nets
}

func loopbackDockerEndpoint(c store.ContainerRecord, id string) dockerEndpointSettings {
	endpoint := dockerEndpointSettings{NetworkID: id, EndpointID: "qd-" + c.ShortID()}
	if id != defaultBridgeID {
		endpoint.EndpointID += "-" + id[:min(len(id), 12)]
	}
	if (c.HostConfig.Network == nil || *c.HostConfig.Network) && (id == defaultBridgeID || len(c.HostConfig.Networks) == 0) {
		endpoint.Gateway = "127.0.0.1"
		endpoint.IPAddress = "127.0.0.1"
		endpoint.IPPrefixLen = 8
	}
	return endpoint
}

func containerDockerMounts(c store.ContainerRecord) []dockerMountPoint {
	out := make([]dockerMountPoint, 0, len(c.Mounts))
	for _, m := range c.Mounts {
		driver := ""
		if m.Type == "volume" {
			driver = "local"
		}
		destination := m.Destination
		mode := "rw"
		if !m.RW {
			mode = "ro"
		}
		if m.POSIXTarget != "" {
			destination = m.POSIXTarget
		}
		out = append(out, dockerMountPoint{
			Type:        m.Type,
			Name:        m.Name,
			Source:      m.Source,
			Destination: destination,
			Driver:      driver,
			Mode:        mode,
			RW:          m.RW,
		})
	}
	return out
}

func (s *Server) handleContainerList(w http.ResponseWriter, r *http.Request) {
	showAll := queryBool(r, "all")
	showSize := queryBool(r, "size")
	limit, err := queryInt(r, "limit", -1)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	filters, err := parseDockerFilters(r.URL.Query().Get("filters"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	containers, err := s.base.Store.ListContainers(true)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	if limit > 0 || len(filters["status"]) > 0 || len(filters["exited"]) > 0 {
		showAll = true
	}

	now := time.Now()
	out := make([]map[string]any, 0, len(containers))
	for _, c := range containers {
		if !showAll && !c.State.Running && !c.State.Restarting {
			continue
		}
		if !containerMatchesFilters(c, filters) {
			continue
		}
		createdUnix := int64(0)
		if t, err := parseTS(c.Created); err == nil {
			createdUnix = t.Unix()
		}
		imgRef := c.ImageRef
		if imgRef == "" {
			imgRef = c.AppID
		}
		labels := c.Config.Labels
		if labels == nil {
			labels = map[string]string{}
		}
		netMode, _, nets := containerDockerNetworks(c)
		item := map[string]any{
			"Id":      c.ID,
			"Names":   []string{"/" + c.BareName()},
			"Image":   imgRef,
			"ImageID": c.Image,
			"Command": formatCommandString(c),
			"Created": createdUnix,
			"Ports":   containerSummaryPorts(c),
			"Labels":  labels,
			"State":   containerStateName(c),
			"Status":  containerStatusText(c, now),
			"HostConfig": map[string]any{
				"NetworkMode": netMode,
			},
			"NetworkSettings": map[string]any{
				"Networks": nets,
			},
			"Mounts": containerDockerMounts(c),
		}
		if health := s.containerHealth(&c); health != nil {
			item["Status"] = fmt.Sprintf("%s (%s)", item["Status"], health.Status)
		}
		if showSize {
			if sz, err := s.base.Store.ContainerSize(c.ID); err == nil {
				item["SizeRw"] = sz
				item["SizeRootFs"] = sz
			}
		}
		out = append(out, item)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func containerMatchesFilters(c store.ContainerRecord, filters map[string][]string) bool {
	status := containerStateName(c)
	for key, values := range filters {
		if len(values) == 0 {
			continue
		}
		if key == "label" {
			for _, val := range values {
				k, v, hasVal := strings.Cut(val, "=")
				if !(store.LabelFilter{Key: k, Value: v, HasValue: hasVal}).Matches(c.Config.Labels) {
					return false
				}
			}
			continue
		}
		matched := false
		for _, val := range values {
			switch key {
			case "id":
				matched = matched || strings.HasPrefix(strings.ToLower(c.ID), strings.ToLower(val))
			case "name":
				if re, err := regexp.Compile(val); err == nil {
					matched = matched || re.MatchString(c.Name) || re.MatchString(c.BareName())
				} else {
					matched = matched || strings.Contains(strings.ToLower(c.BareName()), strings.ToLower(strings.TrimPrefix(val, "/")))
				}
			case "status":
				matched = matched || strings.EqualFold(status, val)
			case "exited":
				if code, err := strconv.Atoi(val); err == nil {
					matched = matched || (status == "exited" && c.State.StartedAt != "" && c.State.ExitCode == code)
				}
			case "ancestor":
				matched = matched || c.Image == val || c.ImageRef == val || strings.EqualFold(c.AppID, val) ||
					strings.HasPrefix(strings.ToLower(oci.DigestHex(c.Image)), strings.ToLower(strings.TrimPrefix(val, "sha256:")))
			case "network":
				_, _, nets := containerDockerNetworks(c)
				for netName, ep := range nets {
					if strings.EqualFold(netName, val) || strings.EqualFold(ep.NetworkID, val) {
						matched = true
						break
					}
				}
			case "volume":
				for _, m := range c.Mounts {
					if strings.EqualFold(m.Name, val) || strings.EqualFold(m.Source, val) || strings.EqualFold(m.Destination, val) {
						matched = true
						break
					}
				}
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

func (s *Server) handleContainerInspect(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	rec, err := s.base.Store.ResolveContainer(target)
	if err != nil {
		writeMappedError(w, err)
		return
	}

	reqCtx := s.requestContext()
	exposed := make(map[string]struct{})
	if lock, lockErr := reqCtx.Store.Lock(false); lockErr == nil {
		if img, imgErr := reqCtx.Store.ReadImage(rec.AppID, rec.Image); imgErr == nil {
			for _, svc := range img.Config.Permissions.Services {
				exposed[services.PortKey(svc.Port)] = struct{}{}
			}
		}
		lock.Release()
	}
	for k := range rec.HostConfig.PortBindings {
		exposed[k] = struct{}{}
	}
	var ports map[string][]store.PortBinding
	if rec.NetworkSettings != nil {
		ports = orderedPortBindings(rec.NetworkSettings.Ports)
		for k := range ports {
			exposed[k] = struct{}{}
		}
	} else {
		ports = map[string][]store.PortBinding{}
	}

	netMode, primaryIP, nets := containerDockerNetworks(*rec)
	labels := rec.Config.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	args := rec.Args
	if args == nil {
		args = []string{}
	}
	startedAt := rec.State.StartedAt
	if startedAt == "" {
		startedAt = "0001-01-01T00:00:00Z"
	}
	finishedAt := rec.State.FinishedAt
	if finishedAt == "" {
		finishedAt = "0001-01-01T00:00:00Z"
	}
	binds := make([]string, 0, len(rec.HostConfig.Mounts))
	for _, m := range rec.HostConfig.Mounts {
		if m.Source != "" {
			binds = append(binds, m.Source+":"+m.Target)
		}
	}
	hostPorts := rec.HostConfig.PortBindings
	if hostPorts == nil {
		hostPorts = map[string][]store.PortBinding{}
	}
	restartName := rec.HostConfig.RestartPolicy.Name
	if restartName == "" {
		restartName = "no"
	}

	resp := map[string]any{
		"Id":           rec.ID,
		"Created":      rec.Created,
		"Path":         rec.Path,
		"Args":         args,
		"Image":        rec.Image,
		"Name":         rec.Name,
		"RestartCount": rec.RestartCount,
		"Driver":       "quasidock",
		"Platform":     "windows",
		"LogPath":      rec.LogPath,
		"State": map[string]any{
			"Status":     containerStateName(*rec),
			"Running":    rec.State.Running,
			"Paused":     rec.State.Paused,
			"Restarting": rec.State.Restarting,
			"OOMKilled":  false,
			"Dead":       false,
			"Pid":        rec.State.Pid,
			"ExitCode":   rec.State.ExitCode,
			"Error":      rec.State.Error,
			"StartedAt":  startedAt,
			"FinishedAt": finishedAt,
		},
		"HostConfig": map[string]any{
			"Binds":        binds,
			"NetworkMode":  netMode,
			"PortBindings": hostPorts,
			"RestartPolicy": map[string]any{
				"Name":              restartName,
				"MaximumRetryCount": rec.HostConfig.RestartPolicy.MaximumRetryCount,
			},
			"AutoRemove": rec.HostConfig.AutoRemove,
			"NanoCpus":   rec.HostConfig.NanoCPUs,
			"Memory":     rec.HostConfig.Memory,
			"PidsLimit":  rec.HostConfig.PidsLimit,
			"Isolation":  "process",
		},
		"Mounts": containerDockerMounts(*rec),
		"Config": map[string]any{
			"Hostname":     rec.ShortID(),
			"User":         rec.Config.User,
			"AttachStdin":  rec.Config.AttachStdin,
			"AttachStdout": true,
			"AttachStderr": true,
			"ExposedPorts": exposed,
			"Tty":          rec.Config.Tty,
			"OpenStdin":    rec.Config.OpenStdin,
			"StdinOnce":    false,
			"Env":          rec.Config.Env,
			"Cmd":          rec.Config.Cmd,
			"Image":        rec.Config.Image,
			"WorkingDir":   rec.Config.WorkingDir,
			"Entrypoint":   rec.Config.Entrypoint,
			"Labels":       labels,
			"StopSignal":   rec.Config.StopSignal,
			"StopTimeout":  rec.Config.StopTimeout,
		},
		"NetworkSettings": map[string]any{
			"Bridge":     "",
			"SandboxID":  rec.ID,
			"Ports":      ports,
			"Gateway":    "127.0.0.1",
			"IPAddress":  primaryIP,
			"Networks":   nets,
			"MacAddress": "",
		},
	}
	if rec.Config.Healthcheck != nil {
		resp["Config"].(map[string]any)["Healthcheck"] = rec.Config.Healthcheck
	}
	if health := s.containerHealth(rec); health != nil {
		resp["State"].(map[string]any)["Health"] = health
	}
	if queryBool(r, "size") {
		if sz, err := s.base.Store.ContainerSize(rec.ID); err == nil {
			resp["SizeRw"] = sz
			resp["SizeRootFs"] = sz
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

type dockerCreateRequest struct {
	Healthcheck  *store.HealthConfig  `json:"Healthcheck"`
	Image        string               `json:"Image"`
	Cmd          []string             `json:"Cmd"`
	Entrypoint   []string             `json:"Entrypoint"`
	Env          []string             `json:"Env"`
	WorkingDir   string               `json:"WorkingDir"`
	User         string               `json:"User"`
	Labels       map[string]string    `json:"Labels"`
	Tty          bool                 `json:"Tty"`
	OpenStdin    bool                 `json:"OpenStdin"`
	AttachStdin  bool                 `json:"AttachStdin"`
	AttachStdout bool                 `json:"AttachStdout"`
	AttachStderr bool                 `json:"AttachStderr"`
	ExposedPorts map[string]struct{}  `json:"ExposedPorts"`
	StopSignal   string               `json:"StopSignal"`
	StopTimeout  *int                 `json:"StopTimeout"`
	HostConfig   *dockerHostConfigReq `json:"HostConfig"`
	Networking   *dockerNetConfigReq  `json:"NetworkingConfig"`
}

type dockerHostConfigReq struct {
	Binds           []string                       `json:"Binds"`
	VolumesFrom     []string                       `json:"VolumesFrom"`
	Mounts          []dockerMountReq               `json:"Mounts"`
	PortBindings    map[string][]store.PortBinding `json:"PortBindings"`
	PublishAllPorts bool                           `json:"PublishAllPorts"`
	AutoRemove      bool                           `json:"AutoRemove"`
	RestartPolicy   store.RestartPolicy            `json:"RestartPolicy"`
	NanoCPUs        int64                          `json:"NanoCpus"`
	Memory          int64                          `json:"Memory"`
	PidsLimit       *int64                         `json:"PidsLimit"`
	NetworkMode     string                         `json:"NetworkMode"`
	Links           []string                       `json:"Links"`
	SecurityOpt     []string                       `json:"SecurityOpt"`
}

type dockerMountReq struct {
	Type     string `json:"Type"`
	Source   string `json:"Source"`
	Target   string `json:"Target"`
	ReadOnly bool   `json:"ReadOnly"`
}

type dockerNetConfigReq struct {
	EndpointsConfig map[string]dockerEndpointSettings `json:"EndpointsConfig"`
}

func parseDockerSignal(raw string) (run.KillSignal, error) {
	s := strings.ToUpper(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "SIG")
	switch s {
	case "", "KILL", "9":
		return run.SignalKILL, nil
	case "TERM", "15", "INT", "2":
		return run.SignalTERM, nil
	default:
		return run.ParseKillSignal(raw)
	}
}

func (s *Server) handleContainerCreate(w http.ResponseWriter, r *http.Request) {
	var body dockerCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid container create payload: "+err.Error())
		return
	}
	if strings.TrimSpace(body.Image) == "" {
		writeError(w, http.StatusBadRequest, "Image is required")
		return
	}

	reqCtx := s.requestContext()
	// Check local image first so Docker CLI gets 404 and triggers POST /images/create.
	lock, err := reqCtx.Store.Lock(false)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	ref, resolveErr := reqCtx.Store.ResolveLocalImage(reqCtx.Env["QUASIDOCK_REGISTRY"], body.Image)
	var imgCfg oci.AppConfig
	if resolveErr == nil {
		if loaded, readErr := reqCtx.Store.ReadImage(ref.ID, ref.Manifest); readErr == nil {
			imgCfg = loaded.Config
		}
	}
	lock.Release()
	if resolveErr != nil {
		if errors.Is(resolveErr, store.ErrImageNotFound) {
			writeError(w, http.StatusNotFound, "No such image: "+body.Image)
			return
		}
		writeMappedError(w, resolveErr)
		return
	}

	opts := run.Options{
		ID:          body.Image,
		Image:       ref,
		Name:        strings.TrimSpace(r.URL.Query().Get("name")),
		Workdir:     body.WorkingDir,
		User:        body.User,
		Labels:      maps.Clone(body.Labels),
		Interactive: body.OpenStdin || body.AttachStdin,
		TTY:         body.Tty,
		StopTimeout: body.StopTimeout,
		Healthcheck: body.Healthcheck,
		Settings: run.Settings{
			Env: append([]string(nil), body.Env...),
		},
	}
	if err := validateHealthcheck(opts.Healthcheck); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Entrypoint != nil {
		if len(body.Entrypoint) == 0 || body.Entrypoint[0] == "" {
			empty := ""
			opts.Entrypoint = &empty
			opts.Args = append([]string(nil), body.Cmd...)
		} else {
			ep := body.Entrypoint[0]
			opts.Entrypoint = &ep
			opts.Args = append(append([]string(nil), body.Entrypoint[1:]...), body.Cmd...)
		}
	} else if len(body.Cmd) > 0 {
		if len(imgCfg.Entrypoint) > 0 {
			// Docker passes Cmd as arguments to the image Entrypoint unless
			// Entrypoint is explicitly cleared. Prefixing imgCfg.ID invokes
			// Quasidock's entrypoint-preserving dispatch (expanding placeholders
			// and Entrypoint[1:] while replacing default Cmd).
			opts.Args = append([]string{imgCfg.ID}, body.Cmd...)
		} else {
			opts.Args = append([]string(nil), body.Cmd...)
		}
	}
	if body.StopSignal != "" {
		sig, err := parseDockerSignal(body.StopSignal)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		opts.StopSignal = sig
	}

	var requestedNetworks []string
	var warnings []string

	// Optional Quasidock sandbox/network overrides via labels or HostConfig.SecurityOpt.
	applySandboxOpt := func(raw string) error {
		sb := oci.Sandbox(strings.ToLower(strings.TrimSpace(raw)))
		if sb != oci.SandboxSoft && sb != oci.SandboxLow && sb != oci.SandboxAppContainer {
			return fmt.Errorf("invalid sandbox %q: must be soft, low, or appcontainer", raw)
		}
		opts.Settings.Sandbox = &sb
		return nil
	}
	if sbLabel := body.Labels["io.quasidock.sandbox"]; sbLabel != "" {
		if err := applySandboxOpt(sbLabel); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if netLabel := body.Labels["io.quasidock.network"]; netLabel != "" {
		b, parseErr := strconv.ParseBool(netLabel)
		if parseErr != nil {
			writeError(w, http.StatusBadRequest, "invalid io.quasidock.network label")
			return
		}
		opts.Settings.Network = &b
	}

	if hc := body.HostConfig; hc != nil {
		opts.AutoRemove = hc.AutoRemove
		opts.RestartPolicy = hc.RestartPolicy
		if hc.NanoCPUs > 0 {
			opts.Resources.NanoCPUs = hc.NanoCPUs
		}
		if hc.Memory > 0 {
			opts.Resources.Memory = hc.Memory
		}
		if hc.PidsLimit != nil && *hc.PidsLimit > 0 {
			opts.Resources.PidsLimit = *hc.PidsLimit
		}
		for _, opt := range hc.SecurityOpt {
			if val, ok := strings.CutPrefix(opt, "sandbox="); ok {
				if err := applySandboxOpt(val); err != nil {
					writeError(w, http.StatusBadRequest, err.Error())
					return
				}
			}
		}
		for _, bind := range hc.Binds {
			m, err := mounts.Parse(bind, true)
			if err != nil {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid bind %q: %v", bind, err))
				return
			}
			opts.Mounts = append(opts.Mounts, m)
		}
		for _, mr := range hc.Mounts {
			spec := mounts.Spec{
				Type:     strings.ToLower(strings.TrimSpace(mr.Type)),
				Source:   mr.Source,
				Target:   mr.Target,
				ReadOnly: mr.ReadOnly,
			}
			if mr.ReadOnly && (spec.Type != "bind" || imgCfg.Rootfs != oci.RootfsMSYS2 || !oci.IsSafePOSIXPath(spec.Target)) {
				writeError(w, http.StatusBadRequest, "read-only mounts require a regular file and a POSIX target on an MSYS2 image")
				return
			}
			if spec.Type == "" {
				spec.Type = "volume"
			}
			if spec.Type == "volume" && spec.Source == "" {
				spec.Anonymous = true
			}
			switch spec.Type {
			case "npipe":
				src, err := mounts.NormalizePipePath(spec.Source)
				if err != nil {
					writeError(w, http.StatusBadRequest, err.Error())
					return
				}
				dst, err := mounts.NormalizePipePath(spec.Target)
				if err != nil {
					writeError(w, http.StatusBadRequest, err.Error())
					return
				}
				if !strings.EqualFold(src, dst) {
					writeError(w, http.StatusBadRequest, fmt.Sprintf("named pipe mount source %q and target %q must match on Quasidock", src, dst))
					return
				}
				spec.Source, spec.Target = src, src
			case "volume", "bind":
				if imgCfg.Rootfs == oci.RootfsMSYS2 && oci.IsSafePOSIXPath(spec.Target) {
					spec.POSIXTarget = spec.Target
					break
				}
				norm, err := mounts.NormalizeTarget(spec.Target)
				if err != nil {
					writeError(w, http.StatusBadRequest, err.Error())
					return
				}
				spec.Target = norm
			default:
				writeError(w, http.StatusBadRequest, fmt.Sprintf("unsupported mount type %q", mr.Type))
				return
			}
			opts.Mounts = append(opts.Mounts, spec)
		}
		opts.Mounts, err = inheritNamedVolumes(reqCtx.Store, hc.VolumesFrom, opts.Mounts)
		if err != nil {
			writeMappedError(w, err)
			return
		}

		// Map PortBindings -> services.PublishSpec
		publishedKeys := map[string]bool{}
		portKeys := make([]string, 0, len(hc.PortBindings))
		for k := range hc.PortBindings {
			portKeys = append(portKeys, k)
		}
		sort.Strings(portKeys)
		for _, key := range portKeys {
			sel, err := services.ParseSelector(key)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			publishedKeys[sel] = true
			bindings := hc.PortBindings[key]
			if len(bindings) == 0 {
				opts.Publish = append(opts.Publish, services.PublishSpec{Target: sel})
				continue
			}
			for _, b := range bindings {
				hostPort := b.HostPort
				if hostPort == "0" {
					hostPort = ""
				}
				opts.Publish = append(opts.Publish, services.PublishSpec{
					Target:      sel,
					PortBinding: store.PortBinding{HostIP: b.HostIP, HostPort: hostPort},
				})
			}
		}
		if hc.PublishAllPorts {
			for _, svc := range imgCfg.Permissions.Services {
				if services.IsPrivateListener(imgCfg, svc) {
					continue
				}
				p := strconv.Itoa(int(svc.Port))
				if !publishedKeys[p] {
					opts.Publish = append(opts.Publish, services.PublishSpec{Target: p})
				}
			}
		}

		for _, link := range hc.Links {
			lr, err := store.ParseLinkRequest(link)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			opts.Links = append(opts.Links, lr)
		}

		switch strings.ToLower(strings.TrimSpace(hc.NetworkMode)) {
		case "", "default", defaultBridgeName, "host":
		case "none":
			off := false
			opts.Settings.Network = &off
		default:
			requestedNetworks = append(requestedNetworks, strings.TrimSpace(hc.NetworkMode))
		}
	}

	if body.Networking != nil {
		for netName := range body.Networking.EndpointsConfig {
			lower := strings.ToLower(strings.TrimSpace(netName))
			if lower == "" || lower == "default" || lower == defaultBridgeName || lower == "host" || lower == "none" {
				continue
			}
			already := false
			for _, existing := range requestedNetworks {
				if strings.EqualFold(existing, netName) {
					already = true
					break
				}
			}
			if !already {
				requestedNetworks = append(requestedNetworks, netName)
			}
		}
	}

	if err := mounts.ValidateParsedTargets(opts.Mounts); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	rec, err := run.Create(reqCtx, opts)
	if err != nil {
		writeMappedError(w, err)
		return
	}

	for _, netName := range requestedNetworks {
		var aliases []string
		if body.Networking != nil {
			aliases = body.Networking.EndpointsConfig[netName].Aliases
		}
		if err := s.changeContainerNetwork(reqCtx, rec.ID, netName, true, false, aliases); err != nil {
			_, _ = run.RemoveContainer(reqCtx, rec.ID, true, true)
			writeMappedError(w, err)
			return
		}
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"Id":       rec.ID,
		"Warnings": warnings,
	})
}

func (s *Server) handleContainerStart(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	reqCtx := s.requestContext()

	rec, err := reqCtx.Store.ResolveContainer(target)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	if reqCtx.Store.IsContainerRunning(rec.ID) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	waiters := s.popPendingAttach(rec.ID)
	var started *store.ContainerRecord
	if len(waiters) > 0 {
		started, err = run.StartContainerWithAttach(reqCtx, rec.ID, func(startedRec *store.ContainerRecord, supervisor win32.HANDLE) error {
			var firstErr error
			for _, waiter := range waiters {
				stream, dialErr := run.DialAttachStream(reqCtx, startedRec, waiter.opts, supervisor)
				if dialErr != nil {
					if firstErr == nil {
						firstErr = dialErr
					}
					waiter.deliver(nil, dialErr)
					continue
				}
				waiter.deliver(stream, nil)
			}
			return firstErr
		})
	} else {
		started, err = run.StartContainer(reqCtx, rec.ID)
	}
	if err != nil {
		writeMappedError(w, err)
		return
	}
	s.containerHealth(started)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleContainerStop(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	reqCtx := s.requestContext()
	rec, err := reqCtx.Store.ResolveContainer(target)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	if !reqCtx.Store.IsContainerRunning(rec.ID) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	var timeout *int
	if raw := r.URL.Query().Get("t"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || run.ValidateStopTimeout(v) != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid stop timeout %q", raw))
			return
		}
		timeout = &v
	}
	if _, err := run.StopContainer(r.Context(), reqCtx, rec.ID, timeout); err != nil {
		writeMappedError(w, err)
		return
	}
	s.cancelHealth(rec.ID, rec.State.RunID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleContainerRestart(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	reqCtx := s.requestContext()
	var timeout *int
	if raw := r.URL.Query().Get("t"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || run.ValidateStopTimeout(v) != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid stop timeout %q", raw))
			return
		}
		timeout = &v
	}
	started, err := run.RestartContainer(r.Context(), reqCtx, target, timeout)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	s.containerHealth(started)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleContainerKill(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	sig, err := parseDockerSignal(r.URL.Query().Get("signal"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	rec, err := run.KillContainer(s.requestContext(), target, sig)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	if !rec.State.Running {
		s.cancelHealth(rec.ID, rec.State.RunID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleContainerPause(w http.ResponseWriter, r *http.Request) {
	if _, err := run.PauseContainer(s.requestContext(), r.PathValue("id")); err != nil {
		writeMappedError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleContainerUnpause(w http.ResponseWriter, r *http.Request) {
	if _, err := run.UnpauseContainer(s.requestContext(), r.PathValue("id")); err != nil {
		writeMappedError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleContainerDelete(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	force := queryBool(r, "force")
	volumes := queryBool(r, "v")
	link := queryBool(r, "link")
	reqCtx := s.requestContext()
	if link {
		if err := run.RemoveContainerLink(reqCtx, target); err != nil {
			writeMappedError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	rec, err := run.RemoveContainer(reqCtx, target, force, volumes)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	s.cancelHealth(rec.ID, rec.State.RunID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleContainerRename(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		writeError(w, http.StatusBadRequest, "name query parameter is required")
		return
	}
	if _, err := run.RenameContainer(s.requestContext(), target, name); err != nil {
		writeMappedError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleContainerUpdate(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	var body struct {
		NanoCPUs      *int64               `json:"NanoCpus"`
		Memory        *int64               `json:"Memory"`
		PidsLimit     *int64               `json:"PidsLimit"`
		RestartPolicy *store.RestartPolicy `json:"RestartPolicy"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid update payload: "+err.Error())
		return
	}
	opts := run.UpdateOptions{
		NanoCPUs:      body.NanoCPUs,
		Memory:        body.Memory,
		PidsLimit:     body.PidsLimit,
		RestartPolicy: body.RestartPolicy,
	}
	if opts.Empty() {
		writeJSON(w, http.StatusOK, map[string]any{"Warnings": []string{}})
		return
	}
	if _, err := run.UpdateContainer(s.requestContext(), target, opts); err != nil {
		writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"Warnings": []string{}})
}

func (s *Server) handleContainerWait(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	condition := r.URL.Query().Get("condition")
	code, err := run.WaitContainerCondition(r.Context(), s.requestContext(), target, condition)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"StatusCode": code,
	})
}

func (s *Server) handleContainerTop(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	reqCtx := s.requestContext()
	rec, err := reqCtx.Store.ResolveContainer(target)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	snap, err := run.ContainerTop(r.Context(), reqCtx, rec)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	rows := make([][]string, 0, len(snap.Processes))
	for _, p := range snap.Processes {
		ppid := "--"
		if p.PPID != nil {
			ppid = strconv.FormatUint(uint64(*p.PPID), 10)
		}
		cpuTime := "--"
		if p.CPUTime != nil {
			cpuTime = (time.Duration(*p.CPUTime) * 100 * time.Nanosecond).Round(time.Millisecond).String()
		}
		rows = append(rows, []string{
			strconv.FormatUint(uint64(p.PID), 10),
			ppid,
			cpuTime,
			p.Command,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Titles":    []string{"PID", "PPID", "TIME", "COMMAND"},
		"Processes": rows,
	})
}

func (s *Server) handleContainerStats(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	stream := queryBoolDefault(r, "stream", true)
	oneShot := queryBool(r, "one-shot")
	if oneShot {
		stream = false
	}

	reqCtx := s.requestContext()
	rec, err := reqCtx.Store.ResolveContainer(target)
	if err != nil {
		writeMappedError(w, err)
		return
	}

	cpus, _ := win32.ActiveProcessorCount()
	memTotal, _ := win32.TotalPhysicalMemory()
	flusher, _ := w.(http.Flusher)

	buildPayload := func(sample run.StatsSample, prev *run.StatsSample) map[string]any {
		now := sample.SampledAt.UTC()
		if now.IsZero() {
			now = time.Now().UTC()
		}
		preRead := "0001-01-01T00:00:00Z"
		var preCPU uint64
		if prev != nil {
			preRead = prev.SampledAt.UTC().Format(time.RFC3339Nano)
			preCPU = prev.CPUTime * 100
		}
		limit := memTotal
		if rec.HostConfig.Memory > 0 {
			limit = uint64(rec.HostConfig.Memory)
		}
		return map[string]any{
			"read":    now.Format(time.RFC3339Nano),
			"preread": preRead,
			"name":    rec.Name,
			"id":      rec.ID,
			"pids_stats": map[string]any{
				"current": sample.PIDs,
			},
			"cpu_stats": map[string]any{
				"cpu_usage": map[string]any{
					"total_usage": sample.CPUTime * 100,
				},
				"system_cpu_usage": uint64(now.UnixNano()),
				"online_cpus":      cpus,
			},
			"precpu_stats": map[string]any{
				"cpu_usage": map[string]any{
					"total_usage": preCPU,
				},
				"online_cpus": cpus,
			},
			"memory_stats": map[string]any{
				"usage": sample.PrivateMemory,
				"limit": limit,
			},
			"storage_stats": map[string]any{
				"read_size_bytes":  sample.ReadBytes,
				"write_size_bytes": sample.WriteBytes,
			},
		}
	}

	sample, sampleErr := run.ContainerStats(r.Context(), reqCtx, rec)
	if sampleErr != nil && !errors.Is(sampleErr, run.ErrStatsRunChanged) {
		writeMappedError(w, sampleErr)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	_ = enc.Encode(buildPayload(sample, nil))
	if flusher != nil {
		flusher.Flush()
	}
	if !stream || errors.Is(sampleErr, run.ErrStatsRunChanged) {
		return
	}

	prev := sample
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
		next, err := run.ContainerStats(r.Context(), reqCtx, rec)
		if err != nil {
			return
		}
		if err := enc.Encode(buildPayload(next, &prev)); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
		prev = next
	}
}

func (s *Server) handleContainerChanges(w http.ResponseWriter, r *http.Request) {
	entries, err := s.base.Store.ContainerDiff(r.PathValue("id"))
	if err != nil {
		writeMappedError(w, err)
		return
	}
	type dockerChange struct {
		Path string `json:"Path"`
		Kind int    `json:"Kind"`
	}
	out := make([]dockerChange, 0, len(entries))
	for _, e := range entries {
		kind := 0 // Modified
		switch e.Kind {
		case 'A':
			kind = 1
		case 'D':
			kind = 2
		}
		out = append(out, dockerChange{Path: e.Path, Kind: kind})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleContainerArchiveHead(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	pathParam := r.URL.Query().Get("path")
	if pathParam == "" {
		writeError(w, http.StatusBadRequest, "path query parameter is required")
		return
	}
	rec, err := s.base.Store.ResolveContainer(target)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	rel := strings.TrimPrefix(strings.ReplaceAll(s.archivePath(rec, pathParam), `\`, "/"), "/")
	full := filepath.Join(rec.DataDir, filepath.FromSlash(rel))
	info, err := os.Stat(full)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	statJSON, _ := json.Marshal(map[string]any{
		"name":  info.Name(),
		"size":  info.Size(),
		"mode":  uint32(info.Mode()),
		"mtime": info.ModTime().UTC().Format(time.RFC3339Nano),
	})
	w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(statJSON))
	w.WriteHeader(http.StatusOK)
}

func (s *Server) archivePath(rec *store.ContainerRecord, target string) string {
	if strings.HasPrefix(target, "/") {
		image, err := s.base.Store.ReadImage(rec.AppID, rec.Image)
		if err == nil && image.Config.Rootfs == oci.RootfsMSYS2 {
			return "/posix" + target
		}
	}
	return target
}

func (s *Server) handleContainerArchiveGet(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	pathParam := r.URL.Query().Get("path")
	if pathParam == "" {
		writeError(w, http.StatusBadRequest, "path query parameter is required")
		return
	}
	rec, err := s.base.Store.ResolveContainer(target)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	var wrote bool
	dst := streamFuncWriter(func(p []byte) error {
		if !wrote {
			w.Header().Set("Content-Type", "application/x-tar")
			w.WriteHeader(http.StatusOK)
			wrote = true
		}
		_, err := w.Write(p)
		return err
	})
	if err := containercopy.Copy(r.Context(), s.base.Store, rec.ID+":"+s.archivePath(rec, pathParam), "-", nil, dst); err != nil {
		if !wrote {
			writeMappedError(w, err)
		}
	}
}

func (s *Server) handleContainerArchivePut(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	pathParam := r.URL.Query().Get("path")
	if pathParam == "" {
		writeError(w, http.StatusBadRequest, "path query parameter is required")
		return
	}
	rec, err := s.base.Store.ResolveContainer(target)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	body := bufio.NewReader(r.Body)
	var input io.Reader = body
	if magic, _ := body.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gzipInput, err := gzip.NewReader(body)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid gzip archive: %v", err))
			return
		}
		defer func() { _ = gzipInput.Close() }()
		input = gzipInput
	}
	if err := containercopy.Copy(r.Context(), s.base.Store, "-", rec.ID+":"+s.archivePath(rec, pathParam), input, nil); err != nil {
		writeMappedError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleContainerPrune(w http.ResponseWriter, _ *http.Request) {
	st := s.base.Store
	removed, freed, _, err := st.PruneContainers(false)
	if err == nil {
		err = grants.RepairMounts(st)
	}
	if err != nil {
		writeMappedError(w, err)
		return
	}
	if len(removed) > 0 {
		_ = hkcu.SettleLeftovers(st, "")
	}
	ids := make([]string, 0, len(removed))
	for _, c := range removed {
		ids = append(ids, c.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ContainersDeleted": ids,
		"SpaceReclaimed":    freed,
	})
}
