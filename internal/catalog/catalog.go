package catalog

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/registry"
	"github.com/quasidock/quasidock/internal/remote"
	"github.com/quasidock/quasidock/internal/store"
)

const (
	MediaType = "application/vnd.quasidock.catalog.v1+json"
	Name      = "catalog"
)

type Catalog struct {
	Registry string  `json:"registry"`
	Apps     []Entry `json:"apps"`
}

type VersionEntry struct {
	Stream      string          `json:"stream"`
	Version     string          `json:"version"`
	Tags        []string        `json:"tags,omitempty"`
	Manifest    string          `json:"manifest"`
	Download    uint64          `json:"download"`
	Default     bool            `json:"default,omitempty"`
	Name        *string         `json:"name,omitempty"`
	Summary     *string         `json:"summary,omitempty"`
	Entrypoint  []string        `json:"entrypoint,omitempty"`
	Cmd         []string        `json:"cmd,omitempty"`
	Permissions oci.Permissions `json:"permissions,omitempty"`
	Registry    []string        `json:"registry,omitempty"`
	From        []string        `json:"from,omitempty"`
}

type Entry struct {
	ID          string          `json:"id"`
	Version     string          `json:"version"`
	Manifest    string          `json:"manifest"`
	Download    uint64          `json:"download"`
	Tags        []string        `json:"tags,omitempty"`
	Name        *string         `json:"name,omitempty"`
	Summary     *string         `json:"summary,omitempty"`
	Homepage    *string         `json:"homepage,omitempty"`
	License     *string         `json:"license,omitempty"`
	Entrypoint  []string        `json:"entrypoint,omitempty"`
	Cmd         []string        `json:"cmd,omitempty"`
	Permissions oci.Permissions `json:"permissions,omitempty"`
	Registry    []string        `json:"registry,omitempty"`
	From        []string        `json:"from,omitempty"`
	Versions    []VersionEntry  `json:"versions,omitempty"`
}

func EntryOf(info remote.Info) Entry {
	cfg := info.Config
	download := uint64(info.Manifest.Config.Size)
	for _, l := range info.Manifest.Layers {
		download += uint64(l.Size)
	}

	e := Entry{
		ID:          cfg.ID,
		Version:     cfg.Version,
		Manifest:    info.ManifestDigest,
		Download:    download,
		Name:        cfg.Name,
		Summary:     cfg.Summary,
		Homepage:    cfg.Homepage,
		License:     cfg.License,
		Entrypoint:  append([]string(nil), cfg.Entrypoint...),
		Cmd:         append([]string(nil), cfg.Cmd...),
		Permissions: cfg.Permissions,
		Registry:    cfg.Registry,
	}

	for _, r := range cfg.From {
		e.From = append(e.From, fmt.Sprintf("%s %s", r.ID, r.Version))
	}
	sort.Strings(e.From)

	return e
}

func VersionEntryOf(stream string, tags []string, isDefault bool, info remote.Info) VersionEntry {
	base := EntryOf(info)
	return VersionEntry{
		Stream:      stream,
		Version:     base.Version,
		Tags:        append([]string(nil), tags...),
		Manifest:    base.Manifest,
		Download:    base.Download,
		Default:     isDefault,
		Name:        base.Name,
		Summary:     base.Summary,
		Entrypoint:  base.Entrypoint,
		Cmd:         base.Cmd,
		Permissions: base.Permissions,
		Registry:    base.Registry,
		From:        base.From,
	}
}

func EntryFromVersions(id string, versions []VersionEntry, homepage, license *string) Entry {
	if len(versions) == 0 {
		return Entry{ID: id, Homepage: homepage, License: license}
	}
	primary := versions[0]
	for _, v := range versions {
		if v.Default {
			primary = v
			break
		}
	}
	e := Entry{
		ID:          id,
		Version:     primary.Version,
		Manifest:    primary.Manifest,
		Download:    primary.Download,
		Tags:        append([]string(nil), primary.Tags...),
		Name:        primary.Name,
		Summary:     primary.Summary,
		Homepage:    homepage,
		License:     license,
		Entrypoint:  append([]string(nil), primary.Entrypoint...),
		Cmd:         append([]string(nil), primary.Cmd...),
		Permissions: primary.Permissions,
		Registry:    append([]string(nil), primary.Registry...),
		From:        append([]string(nil), primary.From...),
	}
	if len(versions) > 1 || primary.Stream != "" {
		e.Versions = append([]VersionEntry(nil), versions...)
	}
	return e
}

func (v VersionEntry) Describe() string {
	return describeApp(v.Name, v.Summary, v.Entrypoint)
}

func (e Entry) Describe() string {
	return describeApp(e.Name, e.Summary, e.Entrypoint)
}

func describeApp(name, summary *string, entrypoint []string) string {
	if name != nil && *name != "" {
		if summary != nil && *summary != "" {
			return fmt.Sprintf("%s: %s", *name, *summary)
		}
		return *name
	}
	if summary != nil && *summary != "" {
		return *summary
	}
	if len(entrypoint) > 0 {
		return "entrypoint: " + strings.Join(entrypoint, " ")
	}
	return ""
}

// RankOf checks whether all words match the entry.
// Returns (0, true) if all words are in id, name, entrypoint, tags, or stream names.
// Returns (1, true) if all words match, but some only in summary, cmd, or from.
// Returns (0, false) if any word is not found.
func RankOf(e Entry, words []string) (int, bool) {
	var mainFields []string
	mainFields = append(mainFields, e.ID)
	if e.Name != nil {
		mainFields = append(mainFields, *e.Name)
	}
	mainFields = append(mainFields, e.Entrypoint...)
	mainFields = append(mainFields, e.Tags...)

	var otherFields []string
	if e.Summary != nil {
		otherFields = append(otherFields, *e.Summary)
	}
	otherFields = append(otherFields, e.Cmd...)
	otherFields = append(otherFields, e.From...)

	for _, v := range e.Versions {
		mainFields = append(mainFields, v.Stream, v.Version)
		mainFields = append(mainFields, v.Tags...)
		if v.Name != nil {
			mainFields = append(mainFields, *v.Name)
		}
		mainFields = append(mainFields, v.Entrypoint...)
		if v.Summary != nil {
			otherFields = append(otherFields, *v.Summary)
		}
		otherFields = append(otherFields, v.Cmd...)
		otherFields = append(otherFields, v.From...)
	}

	rank := 0
	for _, word := range words {
		if containsSubstr(mainFields, word) {
			continue
		}
		if !containsSubstr(otherFields, word) {
			return 0, false
		}
		rank = 1
	}
	return rank, true
}

func containsSubstr(fields []string, word string) bool {
	wLower := strings.ToLower(word)
	for _, f := range fields {
		if strings.Contains(strings.ToLower(f), wLower) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Pushing & Loading

func Push(st *store.Store, envRegistry string, ids []string, verbose bool) error {
	refs := make([]string, len(ids))
	for i, id := range ids {
		refs[i] = id + ":latest"
	}
	return PushRefs(st, envRegistry, refs, "latest", verbose)
}

// PushRefs publishes a catalog from exact image references, including staged digests.
func PushRefs(st *store.Store, envRegistry string, refs []string, tag string, verbose bool) error {
	entries := make([]Entry, 0, len(refs))

	for _, ref := range refs {
		info, err := remote.FetchInfo(st, envRegistry, ref, verbose)
		if err != nil {
			return err
		}
		entries = append(entries, EntryOf(info))
	}
	_, err := PushEntries(st, envRegistry, entries, tag, nil, verbose)
	return err
}

// PushEntries writes a catalog built from already-resolved images and returns
// the digest of the manifest it wrote.
func PushEntries(st *store.Store, envRegistry string, entries []Entry, tag string, annotations map[string]string, verbose bool) (string, error) {
	entries = append([]Entry{}, entries...)
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		lower := strings.ToLower(entry.ID)
		if seen[lower] {
			return "", fmt.Errorf("%s is named twice", entry.ID)
		}
		seen[lower] = true
	}

	sort.Slice(entries, func(i, j int) bool {
		return strings.ToLower(entries[i].ID) < strings.ToLower(entries[j].ID)
	})

	target, err := remote.Resolve(envRegistry, Name+":"+tag)
	if err != nil {
		return "", err
	}

	cat := Catalog{
		Registry: registryOf(target),
		Apps:     entries,
	}

	reg, err := registry.New(target.Ref, "pull,push", verbose)
	if err != nil {
		return "", err
	}

	data, err := json.MarshalIndent(cat, "", "  ")
	if err != nil {
		return "", err
	}

	configDesc, err := st.PutBlob(data, MediaType)
	if err != nil {
		return "", err
	}

	blobPath := st.BlobPath(oci.DigestHex(configDesc.Digest))
	if err := remote.UploadIfMissing(st, reg, configDesc, blobPath, "", verbose); err != nil {
		return "", err
	}

	manifest := oci.Manifest{
		SchemaVersion: 2,
		MediaType:     oci.MediaTypeManifest,
		Config:        configDesc,
		Layers:        []oci.Descriptor{},
		Annotations: map[string]string{
			"org.opencontainers.image.title":       "quasidock catalog",
			"org.opencontainers.image.description": fmt.Sprintf("The %d apps in %s, for `quasidock search`", len(entries), cat.Registry),
		},
	}
	for key, value := range annotations {
		manifest.Annotations[key] = value
	}
	mBytes, err := json.Marshal(manifest)
	if err != nil {
		return "", err
	}

	if err := reg.PushManifest(tag, mBytes); err != nil {
		return "", err
	}

	if verbose {
		fmt.Fprintf(os.Stderr, "pushed the catalog of %d app(s) to %s\n", len(entries), target.Ref)
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(mBytes)), nil
}

type Loaded struct {
	Catalog Catalog
	Source  string
}

func Load(st *store.Store, envRegistry string, verbose bool) (Loaded, error) {
	target, err := remote.Resolve(envRegistry, Name+":latest")
	if err != nil {
		return Loaded{}, err
	}

	cacheDir := filepath.Join(st.Root, "cache", "catalog")
	_ = os.MkdirAll(cacheDir, 0755)

	baseName := sanitizeFileName(target.Text)
	cachedPath := filepath.Join(cacheDir, baseName+".json")
	digestPath := filepath.Join(cacheDir, baseName+".digest")

	cachedDigest := readSmall(digestPath)

	fresh, err := fetchCatalog(st, target, cachedDigest, cachedPath, digestPath, verbose)
	if err != nil {
		if cachedDigest != "" {
			if data, errRead := os.ReadFile(cachedPath); errRead == nil {
				if verbose {
					fmt.Fprintf(os.Stderr, "using the catalog of %s fetched %s instead\n", registryOf(target), fetchedWhen(cachedDigest))
				}
				cat, errParse := parseCatalog(target.Text, data)
				if errParse == nil {
					return Loaded{Catalog: cat, Source: target.Text}, nil
				}
			}
		}
		return Loaded{}, err
	}

	cat, err := parseCatalog(target.Text, fresh)
	if err != nil {
		return Loaded{}, err
	}
	return Loaded{Catalog: cat, Source: target.Text}, nil
}

func fetchCatalog(st *store.Store, target remote.Target, cachedDigest string, cachedPath, digestPath string, verbose bool) ([]byte, error) {
	reg, err := registry.New(target.Ref, "pull", verbose)
	if err != nil {
		return nil, err
	}

	m, err := reg.FetchManifest()
	if err != nil {
		if verbose {
			fmt.Fprintf(os.Stderr, "%s has no catalog of its apps, or it can't be read; `quasidock push --catalog` makes one\n", registryOf(target))
		}
		return nil, err
	}

	manifest, err := catalogManifest(reg.Ref, m.Bytes)
	if err != nil {
		return nil, err
	}

	nowSec := time.Now().Unix()
	if cachedDigest != "" && strings.HasPrefix(cachedDigest, manifest.Config.Digest) {
		if data, err := os.ReadFile(cachedPath); err == nil {
			_ = os.WriteFile(digestPath, []byte(fmt.Sprintf("%s %d", manifest.Config.Digest, nowSec)), 0644)
			return data, nil
		}
	}
	data, err := downloadCatalog(st, reg, manifest.Config)
	if err != nil {
		return nil, err
	}
	_ = os.WriteFile(cachedPath, data, 0644)
	_ = os.WriteFile(digestPath, []byte(fmt.Sprintf("%s %d", manifest.Config.Digest, nowSec)), 0644)
	return data, nil
}

// ReadManifest loads the catalog for the supplied manifest without a cache
// fallback. Publication uses this to verify exactly what the registry served.
func ReadManifest(st *store.Store, reg *registry.Registry, m registry.Manifest) (Catalog, map[string]string, error) {
	manifest, err := catalogManifest(reg.Ref, m.Bytes)
	if err != nil {
		return Catalog{}, nil, err
	}
	data, err := downloadCatalog(st, reg, manifest.Config)
	if err != nil {
		return Catalog{}, nil, err
	}
	cat, err := parseCatalog(reg.Ref.String(), data)
	return cat, manifest.Annotations, err
}

func catalogManifest(ref registry.Reference, data []byte) (*oci.Manifest, error) {
	cls, err := remote.Classify(ref, data)
	if err != nil {
		return nil, err
	}
	if cls.IsIndex || cls.Image == nil {
		return nil, fmt.Errorf("%s is not a single image", ref)
	}
	if cls.Image.Config.MediaType != MediaType {
		return nil, fmt.Errorf("%s isn't a quasidock catalog (its config type is %s)", ref, cls.Image.Config.MediaType)
	}
	return cls.Image, nil
}

func downloadCatalog(st *store.Store, reg *registry.Registry, config oci.Descriptor) ([]byte, error) {
	tmpPath := st.TmpPath("catalog")
	defer func() { _ = os.Remove(tmpPath) }()
	if _, err := reg.DownloadBlob(config, tmpPath); err != nil {
		return nil, err
	}
	return os.ReadFile(tmpPath)
}

func parseCatalog(source string, data []byte) (Catalog, error) {
	var cat Catalog
	if err := json.Unmarshal(data, &cat); err != nil {
		return Catalog{}, fmt.Errorf("%s: the catalog can't be read: %w", source, err)
	}
	return cat, nil
}

func registryOf(target remote.Target) string {
	text := target.Text
	if idx := strings.LastIndexByte(text, '/'); idx != -1 {
		return text[:idx]
	}
	return text
}

func sanitizeFileName(text string) string {
	var sb strings.Builder
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9'):
			sb.WriteByte(c)
		case c == '.' || c == '-':
			sb.WriteByte(c)
		default:
			sb.WriteByte('_')
		}
	}
	return sb.String()
}

func readSmall(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

func fetchedWhen(digestLine string) string {
	fields := strings.Fields(digestLine)
	if len(fields) < 2 {
		return "earlier"
	}
	sec, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return "earlier"
	}
	t := time.Unix(sec, 0).UTC()
	return "on " + t.Format("2006-01-02")
}

// ---------------------------------------------------------------------------
// Search

type Match struct {
	Entry Entry
	Rank  int
}

func Search(st *store.Store, envRegistry string, words []string, verbose bool) ([]Match, error) {
	loaded, err := Load(st, envRegistry, verbose)
	if err != nil {
		return nil, err
	}

	var matches []Match
	for _, e := range loaded.Catalog.Apps {
		if rank, ok := RankOf(e, words); ok {
			matches = append(matches, Match{Entry: e, Rank: rank})
		}
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Rank != matches[j].Rank {
			return matches[i].Rank < matches[j].Rank
		}
		return strings.ToLower(matches[i].Entry.ID) < strings.ToLower(matches[j].Entry.ID)
	})

	return matches, nil
}
