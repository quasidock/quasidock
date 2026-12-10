package dockerapi

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/quasidock/quasidock/internal/catalog"
	"github.com/quasidock/quasidock/internal/lazy"
	"github.com/quasidock/quasidock/internal/lifecycle"
	"github.com/quasidock/quasidock/internal/mirrors"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/registry"
	"github.com/quasidock/quasidock/internal/remote"
	"github.com/quasidock/quasidock/internal/store"
)

type dockerImageSummary struct {
	Id          string            `json:"Id"`
	ParentId    string            `json:"ParentId"`
	RepoTags    []string          `json:"RepoTags"`
	RepoDigests []string          `json:"RepoDigests"`
	Created     int64             `json:"Created"`
	Size        int64             `json:"Size"`
	SharedSize  int64             `json:"SharedSize"`
	VirtualSize int64             `json:"VirtualSize"`
	Labels      map[string]string `json:"Labels"`
	Containers  int64             `json:"Containers"`
}

func manifestSize(m *oci.Manifest) int64 {
	size := m.Config.Size
	seen := map[string]bool{}
	for _, l := range m.Layers {
		if !seen[l.Digest] {
			size += l.Size
			seen[l.Digest] = true
		}
	}
	return size
}

func imageCreatedTime(ref store.Ref, m *oci.Manifest) time.Time {
	if raw := m.Annotations["org.opencontainers.image.created"]; raw != "" {
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return t
		}
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			return t
		}
	}
	if ref.CachedAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, ref.CachedAt); err == nil {
			return t
		}
		if t, err := time.Parse(time.RFC3339, ref.CachedAt); err == nil {
			return t
		}
	}
	return time.Time{}
}

func collectImageTagsAndDigests(idx *store.ImageIndex, ref store.Ref) (tags, digests []string) {
	tags = []string{}
	digests = []string{}
	seenDigests := map[string]bool{}
	for _, repo := range ref.Repositories {
		d := repo + "@" + ref.Manifest
		if !seenDigests[d] {
			digests = append(digests, d)
			seenDigests[d] = true
		}
	}
	for name, digest := range idx.Names {
		if digest != ref.Manifest {
			continue
		}
		r, err := registry.ParseReference(name)
		if err != nil {
			continue
		}
		if r.Digest == "" {
			tags = append(tags, name)
		}
		d := r.Host + "/" + r.Repository + "@" + digest
		if !seenDigests[d] {
			digests = append(digests, d)
			seenDigests[d] = true
		}
	}
	sort.Strings(tags)
	sort.Strings(digests)
	return tags, digests
}

func (s *Server) handleImageList(w http.ResponseWriter, r *http.Request) {
	showAll := queryBool(r, "all")
	filters, err := parseDockerFilters(r.URL.Query().Get("filters"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	reqCtx := s.requestContext()
	lock, err := reqCtx.Store.Lock(false)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	defer lock.Release()

	idx, err := reqCtx.Store.ImageCatalog()
	if err != nil {
		writeMappedError(w, err)
		return
	}

	envReg := reqCtx.Env["QUASIDOCK_REGISTRY"]
	regPrefix := envReg
	if regPrefix == "" {
		regPrefix = store.DefaultImageRegistry
	}
	regPrefix = strings.TrimRight(regPrefix, "/") + "/"

	var danglingFilter []bool
	for _, val := range filters["dangling"] {
		b, parseErr := strconv.ParseBool(val)
		if parseErr != nil {
			writeError(w, http.StatusBadRequest, "invalid dangling filter")
			return
		}
		danglingFilter = append(danglingFilter, b)
	}
	showDangling := showAll || slices.Contains(danglingFilter, true)

	out := make([]dockerImageSummary, 0, len(idx.Images))
	for _, digest := range slices.Sorted(maps.Keys(idx.Images)) {
		ref := idx.Images[digest]
		tags, digests := collectImageTagsAndDigests(idx, ref)
		dangling := len(tags) == 0 && idx.Defaults[strings.ToLower(ref.ID)] != digest
		if dangling && !showDangling {
			continue
		}
		if len(danglingFilter) > 0 && !slices.Contains(danglingFilter, dangling) {
			continue
		}
		if refs := filters["reference"]; len(refs) > 0 {
			if !imageMatchesReferenceFilter(tags, ref, refs, regPrefix) {
				continue
			}
		}
		img, err := reqCtx.Store.ReadImage(ref.ID, digest)
		if err != nil {
			continue
		}
		if labels := filters["label"]; len(labels) > 0 && !matchesLabelFilter(img.Config.Labels, labels) {
			continue
		}
		created := imageCreatedTime(ref, &img.Manifest)
		var createdUnix int64
		if !created.IsZero() {
			createdUnix = created.Unix()
		}
		sz := manifestSize(&img.Manifest)
		lbls := img.Config.Labels
		if lbls == nil {
			lbls = map[string]string{}
		}
		out = append(out, dockerImageSummary{
			Id:          digest,
			ParentId:    "",
			RepoTags:    tags,
			RepoDigests: digests,
			Created:     createdUnix,
			Size:        sz,
			SharedSize:  -1,
			VirtualSize: sz,
			Labels:      lbls,
			Containers:  -1,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func imageMatchesReferenceFilter(tags []string, ref store.Ref, patterns []string, regPrefix string) bool {
	candidates := append([]string(nil), tags...)
	candidates = append(candidates, ref.ID, ref.ID+":"+ref.Version)
	for _, pat := range patterns {
		hasSlash := strings.ContainsRune(pat, '/')
		noHost := hasSlash && !mirrors.StartsWithHost(pat)
		for _, cand := range candidates {
			targets := []string{cand}
			if !hasSlash {
				if trimmed, ok := strings.CutPrefix(cand, regPrefix); ok {
					targets = []string{trimmed}
				} else if trimmed, ok := strings.CutPrefix(cand, "docker.io/library/"); ok {
					targets = []string{trimmed}
				}
			} else if noHost {
				if trimmed, ok := strings.CutPrefix(cand, "docker.io/"); ok {
					targets = append(targets, trimmed)
				}
			}
			for _, target := range targets {
				if ok, _ := path.Match(pat, target); ok || target == pat {
					return true
				}
				// Match repository without tag when pattern has no ':'.
				if !strings.ContainsRune(pat, ':') {
					if repo, _, hasTag := strings.Cut(target, ":"); hasTag {
						if ok, _ := path.Match(pat, repo); ok || repo == pat {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

func matchesLabelFilter(labels map[string]string, wanted []string) bool {
	for _, item := range wanted {
		k, v, hasVal := strings.Cut(item, "=")
		actual, ok := labels[k]
		if !ok || (hasVal && actual != v) {
			return false
		}
	}
	return true
}

func (s *Server) handleImageSubpath(w http.ResponseWriter, r *http.Request) {
	rawRest := strings.TrimPrefix(r.URL.Path, "/images/")
	if rawRest == "" {
		writeError(w, http.StatusNotFound, "image name required")
		return
	}

	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(rawRest, "/json"):
		name := decodeImagePath(strings.TrimSuffix(rawRest, "/json"))
		s.handleImageInspect(w, r, name)
	case r.Method == http.MethodGet && strings.HasSuffix(rawRest, "/history"):
		name := decodeImagePath(strings.TrimSuffix(rawRest, "/history"))
		s.handleImageHistory(w, r, name)
	case r.Method == http.MethodPost && strings.HasSuffix(rawRest, "/tag"):
		name := decodeImagePath(strings.TrimSuffix(rawRest, "/tag"))
		s.handleImageTag(w, r, name)
	case r.Method == http.MethodDelete:
		name := decodeImagePath(rawRest)
		s.handleImageDelete(w, r, name)
	default:
		writeError(w, http.StatusNotFound, fmt.Sprintf("page not found: %s %s", r.Method, r.URL.Path))
	}
}

func decodeImagePath(s string) string {
	if unescaped, err := url.PathUnescape(s); err == nil {
		return unescaped
	}
	return s
}

func (s *Server) resolveImageByNameOrPrefix(st *store.Store, idx *store.ImageIndex, envReg, target string) (*store.Ref, error) {
	if ref, err := idx.ResolveForStore(st, envReg, target); err == nil {
		return ref, nil
	}
	// Support short 12+ hex digest IDs used by Docker CLI.
	hexTarget := strings.ToLower(strings.TrimPrefix(target, "sha256:"))
	if len(hexTarget) >= 4 && len(hexTarget) <= 64 {
		var matched *store.Ref
		for digest, ref := range idx.Images {
			if strings.HasPrefix(oci.DigestHex(digest), hexTarget) {
				if matched != nil {
					return nil, fmt.Errorf("ambiguous image ID %q", target)
				}
				copyRef := ref
				matched = &copyRef
			}
		}
		if matched != nil {
			return matched, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", store.ErrImageNotFound, target)
}

func (s *Server) handleImageInspect(w http.ResponseWriter, _ *http.Request, name string) {
	reqCtx := s.requestContext()
	lock, err := reqCtx.Store.Lock(false)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	defer lock.Release()

	idx, err := reqCtx.Store.ImageCatalog()
	if err != nil {
		writeMappedError(w, err)
		return
	}
	ref, err := s.resolveImageByNameOrPrefix(reqCtx.Store, idx, reqCtx.Env["QUASIDOCK_REGISTRY"], name)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	img, err := reqCtx.Store.ReadImage(ref.ID, ref.Manifest)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	tags, digests := collectImageTagsAndDigests(idx, *ref)
	envList := make([]string, 0, len(img.Config.Env))
	for k, v := range img.Config.Env {
		envList = append(envList, k+"="+v)
	}
	sort.Strings(envList)

	exposed := make(map[string]struct{}, len(img.Config.Permissions.Services))
	for _, svc := range img.Config.Permissions.Services {
		exposed[fmt.Sprintf("%d/tcp", svc.Port)] = struct{}{}
	}
	layers := make([]string, 0, len(img.Manifest.Layers))
	for _, l := range img.Manifest.Layers {
		layers = append(layers, l.Digest)
	}
	created := imageCreatedTime(*ref, &img.Manifest)
	createdStr := ""
	if !created.IsZero() {
		createdStr = created.UTC().Format(time.RFC3339Nano)
	}
	labels := img.Config.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	sz := manifestSize(&img.Manifest)

	writeJSON(w, http.StatusOK, map[string]any{
		"Id":           ref.Manifest,
		"RepoTags":     tags,
		"RepoDigests":  digests,
		"Parent":       "",
		"Comment":      img.Manifest.Annotations["io.quasidock.commit.message"],
		"Created":      createdStr,
		"Author":       img.Manifest.Annotations["org.opencontainers.image.authors"],
		"Architecture": "amd64",
		"Os":           "windows",
		"Size":         sz,
		"VirtualSize":  sz,
		"Config": map[string]any{
			"User":         img.Config.User,
			"Env":          envList,
			"Cmd":          img.Config.Cmd,
			"Entrypoint":   img.Config.Entrypoint,
			"WorkingDir":   img.Config.Workdir,
			"Labels":       labels,
			"ExposedPorts": exposed,
		},
		"RootFS": map[string]any{
			"Type":   "layers",
			"Layers": layers,
		},
	})
}

func (s *Server) handleImageHistory(w http.ResponseWriter, _ *http.Request, name string) {
	reqCtx := s.requestContext()
	lock, err := reqCtx.Store.Lock(false)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	defer lock.Release()

	idx, err := reqCtx.Store.ImageCatalog()
	if err != nil {
		writeMappedError(w, err)
		return
	}
	ref, err := s.resolveImageByNameOrPrefix(reqCtx.Store, idx, reqCtx.Env["QUASIDOCK_REGISTRY"], name)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	img, err := reqCtx.Store.ReadImage(ref.ID, ref.Manifest)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	tags, _ := collectImageTagsAndDigests(idx, *ref)
	created := imageCreatedTime(*ref, &img.Manifest)
	var createdUnix int64
	if !created.IsZero() {
		createdUnix = created.Unix()
	}

	type historyItem struct {
		Id        string   `json:"Id"`
		Created   int64    `json:"Created"`
		CreatedBy string   `json:"CreatedBy"`
		Tags      []string `json:"Tags"`
		Size      int64    `json:"Size"`
		Comment   string   `json:"Comment"`
	}
	var items []historyItem
	m, cfg := &img.Manifest, &img.Config
	appID := ref.Manifest
	if cfg.DataLayer != "" {
		desc := "DATA snapshot"
		if !cfg.IsCommitted(m) {
			desc = "ROOTFS seed"
		} else if parent := m.Annotations["io.quasidock.commit.parent"]; parent != "" {
			desc = "COMMIT " + parent
		}
		items = append(items, historyItem{
			Id:        ref.Manifest,
			Created:   createdUnix,
			CreatedBy: desc,
			Tags:      tags,
			Size:      oci.DataDescriptor(m, cfg).Size,
			Comment:   m.Annotations["io.quasidock.commit.message"],
		})
		appID = "<missing>"
		tags = nil
	}
	items = append(items, historyItem{
		Id:        appID,
		Created:   createdUnix,
		CreatedBy: "APP " + cfg.ID + ":" + cfg.Version,
		Tags:      tags,
		Size:      oci.OwnLayer(m).Size,
		Comment:   m.Annotations["io.quasidock.commit.message"],
	})
	for i := len(cfg.From) - 1; i >= 0 && i < len(m.Layers); i-- {
		layer := m.Layers[i]
		items = append(items, historyItem{
			Id:        layer.Digest,
			Created:   0,
			CreatedBy: "FROM " + layer.Digest,
			Size:      layer.Size,
		})
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleImageCreate(w http.ResponseWriter, r *http.Request) {
	fromImage := strings.TrimSpace(r.URL.Query().Get("fromImage"))
	tag := strings.TrimSpace(r.URL.Query().Get("tag"))
	if fromImage == "" {
		writeError(w, http.StatusBadRequest, "fromImage query parameter is required (image import via /images/create is not supported)")
		return
	}
	refStr := fromImage
	if tag != "" && !strings.Contains(fromImage, "@") {
		if strings.HasPrefix(tag, "sha256:") {
			refStr = fromImage + "@" + tag
		} else {
			// Append :tag unless fromImage already has a tag after its last '/'.
			lastSlash := strings.LastIndexByte(fromImage, '/')
			if !strings.Contains(fromImage[lastSlash+1:], ":") {
				refStr = fromImage + ":" + tag
			}
		}
	}

	reqCtx := s.requestContext()
	lock, err := reqCtx.Store.Lock(false)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	defer lock.Release()

	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	sendStatus := func(status string) {
		_ = enc.Encode(map[string]string{"status": status})
		if flusher != nil {
			flusher.Flush()
		}
	}

	sendStatus("Pulling from " + refStr)
	if target, rErr := remote.ResolveForStore(reqCtx.Store, reqCtx.Env["QUASIDOCK_REGISTRY"], refStr); rErr == nil && target.Redirected {
		sendStatus("Redirecting to " + target.Text)
	}
	img, err := remote.FetchPrepared(reqCtx.Store, reqCtx.Env["QUASIDOCK_REGISTRY"], refStr, reqCtx.Verbose, nil)
	if err != nil {
		_ = enc.Encode(map[string]any{
			"error":       err.Error(),
			"errorDetail": map[string]string{"message": err.Error()},
		})
		if flusher != nil {
			flusher.Flush()
		}
		return
	}
	if err := lifecycle.Install(reqCtx, img); err != nil {
		_ = enc.Encode(map[string]any{
			"error":       err.Error(),
			"errorDetail": map[string]string{"message": err.Error()},
		})
		if flusher != nil {
			flusher.Flush()
		}
		return
	}
	sendStatus("Digest: " + img.ManifestDigest)
	sendStatus("Status: Downloaded newer image for " + refStr)
}

func (s *Server) handleImageTag(w http.ResponseWriter, r *http.Request, name string) {
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	tag := strings.TrimSpace(r.URL.Query().Get("tag"))
	if repo == "" {
		writeError(w, http.StatusBadRequest, "repo query parameter is required")
		return
	}
	target := repo
	if tag != "" {
		target = repo + ":" + tag
	}
	reqCtx := s.requestContext()
	lock, err := reqCtx.Store.Lock(false)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	defer lock.Release()

	if err := reqCtx.Store.TagImage(reqCtx.Env["QUASIDOCK_REGISTRY"], name, target); err != nil {
		writeMappedError(w, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (s *Server) handleImageDelete(w http.ResponseWriter, _ *http.Request, name string) {
	reqCtx := s.requestContext()
	lock, err := reqCtx.Store.Lock(true)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	defer lock.Release()

	ref, last, err := reqCtx.Store.RemoveImage(reqCtx.Env["QUASIDOCK_REGISTRY"], name)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	if last {
		if err := lifecycle.CleanRemovedApp(reqCtx, ref.ID); err != nil {
			writeMappedError(w, err)
			return
		}
	}
	_, _ = lazy.Prune(reqCtx.Store, "")
	_, _ = reqCtx.Store.DeleteUnusedDeployments(ref.Manifest)

	resp := []map[string]string{
		{"Untagged": name},
		{"Deleted": ref.Manifest},
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleImagePrune(w http.ResponseWriter, r *http.Request) {
	filters, err := parseDockerFilters(r.URL.Query().Get("filters"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	opts := store.ImagePruneOptions{All: false}
	for _, val := range filters["dangling"] {
		b, parseErr := strconv.ParseBool(val)
		if parseErr != nil {
			writeError(w, http.StatusBadRequest, "invalid dangling filter")
			return
		}
		if !b {
			opts.All = true
		}
	}
	for _, raw := range filters["until"] {
		ts, parseErr := parseDockerTime(raw, time.Now())
		if parseErr != nil {
			writeError(w, http.StatusBadRequest, parseErr.Error())
			return
		}
		opts.Until = append(opts.Until, ts)
	}
	for _, val := range filters["label"] {
		k, v, has := strings.Cut(val, "=")
		opts.Labels = append(opts.Labels, store.ImageLabelFilter{Key: k, Value: v, HasValue: has})
	}
	for _, val := range filters["label!"] {
		k, v, has := strings.Cut(val, "=")
		opts.NotLabels = append(opts.NotLabels, store.ImageLabelFilter{Key: k, Value: v, HasValue: has})
	}

	reqCtx := s.requestContext()
	lock, err := reqCtx.Store.Lock(true)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	defer lock.Release()

	res, err := lifecycle.PruneImagesStructured(reqCtx, opts, false)
	if err != nil && len(res.Images) == 0 && len(res.Names) == 0 {
		writeMappedError(w, err)
		return
	}
	deleted := make([]map[string]string, 0, len(res.Names)+len(res.Images))
	for _, name := range res.Names {
		deleted = append(deleted, map[string]string{"Untagged": name})
	}
	for _, ref := range res.Images {
		deleted = append(deleted, map[string]string{"Deleted": ref.Manifest})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ImagesDeleted":  deleted,
		"SpaceReclaimed": res.Reclaimed,
	})
}

func (s *Server) handleImageSearch(w http.ResponseWriter, r *http.Request) {
	term := strings.TrimSpace(r.URL.Query().Get("term"))
	limit, err := queryInt(r, "limit", 0)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	reqCtx := s.requestContext()
	lock, err := reqCtx.Store.Lock(false)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	defer lock.Release()

	var words []string
	if term != "" {
		words = strings.Fields(term)
	}
	matches, err := catalog.Search(reqCtx.Store, reqCtx.Env["QUASIDOCK_REGISTRY"], words, reqCtx.Verbose)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	if limit > 0 && len(matches) > limit {
		matches = matches[:limit]
	}
	out := make([]map[string]any, 0, len(matches))
	for _, m := range matches {
		out = append(out, map[string]any{
			"name":         m.Entry.ID,
			"description":  m.Entry.Describe(),
			"is_official":  true,
			"is_automated": false,
			"star_count":   0,
		})
	}
	writeJSON(w, http.StatusOK, out)
}
