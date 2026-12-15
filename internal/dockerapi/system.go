package dockerapi

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/quasidock/quasidock/internal/grants"
	"github.com/quasidock/quasidock/internal/lifecycle"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/version"
	"github.com/quasidock/quasidock/internal/win32"
)

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Builder-Version", "2")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte("OK"))
	}
}

func (s *Server) handleVersion(w http.ResponseWriter, _ *http.Request) {
	osVer, _ := win32.OSVersion()
	writeJSON(w, http.StatusOK, map[string]any{
		"Platform": map[string]string{
			"Name": "Quasidock " + version.Version,
		},
		"Components": []map[string]any{
			{
				"Name":    "Engine",
				"Version": version.Version,
				"Details": map[string]string{
					"ApiVersion":    APIVersion,
					"Arch":          runtime.GOARCH,
					"Experimental":  "false",
					"GoVersion":     runtime.Version(),
					"KernelVersion": osVer,
					"MinAPIVersion": MinAPIVersion,
					"Os":            runtime.GOOS,
				},
			},
		},
		"Version":       version.Version,
		"ApiVersion":    APIVersion,
		"MinAPIVersion": MinAPIVersion,
		"GoVersion":     runtime.Version(),
		"Os":            runtime.GOOS,
		"Arch":          runtime.GOARCH,
		"KernelVersion": osVer,
	})
}

func (s *Server) handleInfo(w http.ResponseWriter, _ *http.Request) {
	reqCtx := s.requestContext()
	st := reqCtx.Store
	lock, err := st.Lock(false)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	defer lock.Release()

	inventory, err := st.ReadSystemInventory(nil)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	osVer, _ := win32.OSVersion()
	cpus, _ := win32.ActiveProcessorCount()
	mem, _ := win32.TotalPhysicalMemory()
	hostname, _ := os.Hostname()

	var running, paused, stopped int
	for _, c := range inventory.Containers {
		switch c.Status {
		case "running", "restarting":
			running++
		case "paused":
			paused++
		default:
			stopped++
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ID":                "quasidock",
		"Containers":        len(inventory.Containers),
		"ContainersRunning": running,
		"ContainersPaused":  paused,
		"ContainersStopped": stopped,
		"Images":            len(inventory.Images.Images),
		"Driver":            "quasidock",
		"DriverStatus":      [][2]string{{"Store", st.FullRoot()}},
		"Plugins": map[string][]string{
			"Volume":        {"local"},
			"Network":       {"bridge", "private"},
			"Authorization": nil,
			"Log":           {"json-file"},
		},
		"MemoryLimit":        true,
		"SwapLimit":          false,
		"CpuCfsPeriod":       false,
		"CpuCfsQuota":        true,
		"CPUShares":          false,
		"CPUSet":             false,
		"PidsLimit":          true,
		"IPv4Forwarding":     true,
		"OomKillDisable":     false,
		"OSType":             runtime.GOOS,
		"OperatingSystem":    "Windows " + osVer,
		"OSVersion":          osVer,
		"KernelVersion":      osVer,
		"Architecture":       "x86_64",
		"NCPU":               cpus,
		"MemTotal":           mem,
		"Name":               hostname,
		"ServerVersion":      version.Version,
		"DockerRootDir":      st.FullRoot(),
		"LoggingDriver":      "json-file",
		"Isolation":          "process",
		"ExperimentalBuild":  false,
		"LiveRestoreEnabled": true,
		"SystemTime":         time.Now().UTC().Format(time.RFC3339Nano),
	})
}

type dockerEvent struct {
	Status   string           `json:"status,omitempty"`
	ID       string           `json:"id,omitempty"`
	From     string           `json:"from,omitempty"`
	Type     string           `json:"Type"`
	Action   string           `json:"Action"`
	Actor    store.EventActor `json:"Actor"`
	Scope    string           `json:"scope"`
	Time     int64            `json:"time"`
	TimeNano int64            `json:"timeNano"`
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	var since, until *time.Time
	if raw := r.URL.Query().Get("since"); raw != "" {
		ts, err := parseDockerTime(raw, now)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		since = &ts
	}
	if raw := r.URL.Query().Get("until"); raw != "" {
		ts, err := parseDockerTime(raw, now)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		until = &ts
	}
	if since != nil && until != nil && since.After(*until) {
		writeError(w, http.StatusBadRequest, "since must not be later than until")
		return
	}
	filters, err := parseDockerFilters(r.URL.Query().Get("filters"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	st := s.base.Store
	notifyCh, unsub := s.subscribeEvents()
	if unsub != nil {
		defer unsub()
	}
	snapshot, err := st.ReadEventSnapshot(r.Context())
	if err != nil {
		writeMappedError(w, err)
		return
	}

	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if flusher != nil {
		flusher.Flush()
	}

	var cursor uint64
	if since == nil {
		cursor = snapshot.LastSequence
	}
	enc := json.NewEncoder(w)

	emit := func(snap store.EventSnapshot) error {
		if snap.LastSequence < cursor {
			return fmt.Errorf("event journal was reset")
		}
		for _, entry := range snap.Events {
			if err := r.Context().Err(); err != nil {
				return err
			}
			if entry.Sequence <= cursor {
				continue
			}
			ev := entry.Event
			if !eventMatchesFilters(ev, since, until, filters) {
				continue
			}
			attrs := maps.Clone(ev.Actor.Attributes)
			if attrs == nil {
				attrs = map[string]string{}
			}
			out := dockerEvent{
				Type:     ev.Type,
				Action:   ev.Action,
				Actor:    store.EventActor{ID: ev.Actor.ID, Attributes: attrs},
				Scope:    ev.Scope,
				Time:     ev.Time,
				TimeNano: ev.TimeNano,
			}
			if ev.Type == "container" {
				out.Status = ev.Action
				out.ID = ev.Actor.ID
				out.From = attrs["image"]
			}
			if err := enc.Encode(out); err != nil {
				return err
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		cursor = snap.LastSequence
		return nil
	}

	if err := emit(snapshot); err != nil {
		return
	}
	if until != nil && !time.Now().Before(*until) {
		if snap, err := st.ReadEventSnapshot(r.Context()); err == nil {
			_ = emit(snap)
		}
		return
	}

	pollInterval := 5 * time.Second
	if notifyCh == nil {
		pollInterval = 100 * time.Millisecond
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var untilCh <-chan time.Time
	if until != nil {
		timer := time.NewTimer(max(time.Duration(0), time.Until(*until)))
		defer timer.Stop()
		untilCh = timer.C
	}

	for {
		finished := false
		select {
		case <-r.Context().Done():
			return
		case <-notifyCh:
		case <-ticker.C:
		case <-untilCh:
			finished = true
		}
		snap, err := st.ReadEventSnapshot(r.Context())
		if err != nil {
			return
		}
		if err := emit(snap); err != nil {
			return
		}
		if finished {
			return
		}
	}
}

func eventMatchesFilters(ev store.Event, since, until *time.Time, filters map[string][]string) bool {
	ts := time.Unix(0, ev.TimeNano)
	if since != nil && ts.Before(*since) {
		return false
	}
	if until != nil && !ts.Before(*until) {
		return false
	}
	for key, values := range filters {
		if len(values) == 0 {
			continue
		}
		matched := false
		for _, val := range values {
			switch key {
			case "event":
				matched = matched || val == ev.Action || (val == "health_status" && strings.HasPrefix(ev.Action, "health_status:"))
			case "type":
				matched = matched || val == ev.Type
			case "image":
				matched = matched || val == ev.Actor.Attributes["image"] || val == ev.Actor.Attributes["imageID"]
			case "container":
				trimmed := strings.TrimPrefix(val, "/")
				matched = matched || strings.EqualFold(trimmed, ev.Actor.Attributes["name"]) ||
					strings.HasPrefix(strings.ToLower(ev.Actor.ID), strings.ToLower(trimmed))
			case "label":
				k, v, hasVal := strings.Cut(val, "=")
				actual, exists := ev.Actor.Attributes[k]
				matched = matched || (exists && (!hasVal || actual == v))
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

func (s *Server) handleSystemDF(w http.ResponseWriter, _ *http.Request) {
	st := s.base.Store
	lock, err := st.Lock(true)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	defer lock.Release()
	guard, err := grants.LockMountSources(st)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	inventory, err := st.ReadSystemInventory(guard.Protected)
	guard.Close()
	if err != nil {
		writeMappedError(w, err)
		return
	}
	usage, err := st.DiskUsage(inventory)
	if err != nil {
		writeMappedError(w, err)
		return
	}

	images := make([]map[string]any, 0, len(usage.Images))
	for _, img := range usage.Images {
		tags := img.Names
		if tags == nil {
			tags = []string{}
		}
		images = append(images, map[string]any{
			"Id":          img.ID,
			"RepoTags":    tags,
			"Size":        img.SharedSize + img.UniqueSize,
			"SharedSize":  img.SharedSize,
			"Containers":  img.Containers,
			"Labels":      map[string]string{},
			"RepoDigests": []string{},
		})
	}
	containers := make([]map[string]any, 0, len(usage.Containers))
	for _, c := range usage.Containers {
		containers = append(containers, map[string]any{
			"Id":         c.ID,
			"Names":      []string{"/" + strings.TrimPrefix(c.Name, "/")},
			"Image":      c.Image,
			"State":      c.Status,
			"Status":     c.Status,
			"SizeRw":     c.Size,
			"SizeRootFs": c.Size,
		})
	}
	volumes := make([]map[string]any, 0, len(usage.Volumes))
	for _, v := range usage.Volumes {
		volumes = append(volumes, map[string]any{
			"Name":   v.Name,
			"Driver": "local",
			"Scope":  "local",
			"UsageData": map[string]any{
				"RefCount": v.References,
				"Size":     v.Size,
			},
		})
	}
	buildCache := make([]map[string]any, 0, len(usage.Cache))
	for _, c := range usage.Cache {
		recType := "regular"
		switch c.Area {
		case "downloads":
			recType = "source.local"
		case "images", "builds":
			recType = "exec.cachemount"
		}
		buildCache = append(buildCache, map[string]any{
			"ID":          c.Area + "/" + c.Name,
			"Type":        recType,
			"Description": c.Area + " cache " + c.Name,
			"InUse":       false,
			"Shared":      false,
			"Size":        c.Size,
			"UsageCount":  1,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"LayersSize": usage.ImageTotals.Size,
		"Images":     images,
		"Containers": containers,
		"Volumes":    volumes,
		"BuildCache": buildCache,
	})
}

func (s *Server) handleBuildPrune(w http.ResponseWriter, r *http.Request) {
	filters, err := parseDockerFilters(r.URL.Query().Get("filters"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	now := time.Now()
	var until []time.Time
	for _, raw := range filters["until"] {
		ts, parseErr := parseDockerTime(raw, now)
		if parseErr != nil {
			writeError(w, http.StatusBadRequest, parseErr.Error())
			return
		}
		until = append(until, ts)
	}

	reqCtx := s.requestContext()
	lock, err := reqCtx.Store.Lock(true)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	defer lock.Release()

	res, err := lifecycle.PruneBuildCache(reqCtx, until, false)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	deleted := make([]string, 0, len(res.Entries))
	for _, entry := range res.Entries {
		deleted = append(deleted, entry.Area+"/"+entry.Name)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"CachesDeleted":  deleted,
		"SpaceReclaimed": res.Bytes,
	})
}
