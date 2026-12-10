package remote

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/estargz"
	"github.com/quasidock/quasidock/internal/format"
	"github.com/quasidock/quasidock/internal/mirrors"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/registry"
	"github.com/quasidock/quasidock/internal/signature"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/trust"
)

const (
	DefaultRegistry = mirrors.DefaultRegistry
	RegistryVar     = mirrors.RegistryVar
	MaxBlobWorkers  = 4
	MinReuseTenths  = 1
)

var (
	ErrInvalidID = errors.New("invalid app id")
)

type Target struct {
	Text         string
	Ref          registry.Reference
	AppID        *string
	OriginalText string
	Redirected   bool
	RedirectRule string
}

type Short struct {
	Text  string
	AppID string
}

// ExpandShort expands <app-id>[:tag][@digest] into <registry>/<app id, lowercased>[:tag][@digest].
// Returns nil for a full reference (which contains a '/').
func ExpandShort(reg, text string) (*Short, error) {
	if strings.ContainsRune(text, '/') {
		return nil, nil
	}
	idEnd := strings.IndexAny(text, ":@")
	if idEnd == -1 {
		idEnd = len(text)
	}
	id := text[:idEnd]
	if !oci.IsValidID(id) {
		return nil, ErrInvalidID
	}
	baseReg := strings.TrimRight(reg, "/")
	full := fmt.Sprintf("%s/%s%s", baseReg, strings.ToLower(id), text[idEnd:])
	return &Short{
		Text:  full,
		AppID: id,
	}, nil
}

// Resolve resolves an image text (short app ID or full reference) into a Target,
// applying mirror and Docker Hub redirection rules from the environment.
func Resolve(envRegistry, text string) (Target, error) {
	return ResolveForStore(nil, envRegistry, text)
}

// ResolveForStore resolves an image text using mirror and Docker Hub
// redirection rules from st (mirrors.json / st.Env) and the environment.
func ResolveForStore(st *store.Store, envRegistry, text string) (Target, error) {
	if oci.DigestHex(text) != "" {
		return Target{}, fmt.Errorf("%s is a local image ID; use a repository@digest reference for registry operations", text)
	}
	var storeRoot string
	var storeEnv map[string]string
	if st != nil {
		storeRoot = st.Root
		storeEnv = st.Env
	}
	cfg, err := mirrors.Load(storeRoot, storeEnv)
	if err != nil {
		return Target{}, err
	}
	res, err := cfg.Resolve(envRegistry, text)
	if err != nil {
		return Target{}, err
	}
	var appID *string
	if !res.Redirected && res.Input.BareAppID != "" {
		id := res.Input.BareAppID
		appID = &id
	}
	return Target{
		Text:         res.Target.String(),
		Ref:          res.Target,
		AppID:        appID,
		OriginalText: res.Original.String(),
		Redirected:   res.Redirected,
		RedirectRule: res.RuleDesc,
	}, nil
}

// ResolveDirect parses an image reference without applying pull mirror or
// redirection rules (used for push and signing targets).
func ResolveDirect(envRegistry, text string) (Target, error) {
	parsed, err := mirrors.ParseInput(envRegistry, text)
	if err != nil {
		return Target{}, err
	}
	var appID *string
	if parsed.BareAppID != "" {
		id := parsed.BareAppID
		appID = &id
	}
	return Target{
		Text:         parsed.Canonical.String(),
		Ref:          parsed.Canonical,
		AppID:        appID,
		OriginalText: parsed.Canonical.String(),
	}, nil
}

// ---------------------------------------------------------------------------
// Index and Manifest Classification

type IndexEntry struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	Platform  *struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Variant      string `json:"variant"`
	} `json:"platform"`
}

type ClassifiedManifest struct {
	IsIndex  bool
	Image    *oci.Manifest
	Index    []IndexEntry
	RawBytes []byte
}

func Classify(ref registry.Reference, data []byte) (*ClassifiedManifest, error) {
	var probe struct {
		MediaType string            `json:"mediaType"`
		Manifests []json.RawMessage `json:"manifests"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil, fmt.Errorf("%s returned a manifest that isn't JSON: %w", ref, err)
	}

	if probe.Manifests != nil {
		var index struct {
			Manifests []IndexEntry `json:"manifests"`
		}
		if err := json.Unmarshal(data, &index); err != nil {
			return nil, fmt.Errorf("%s returned an index quasidock can't read: %w", ref, err)
		}
		return &ClassifiedManifest{
			IsIndex:  true,
			Index:    index.Manifests,
			RawBytes: data,
		}, nil
	}

	var m oci.Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%s returned a manifest quasidock can't read: %w", ref, err)
	}
	return &ClassifiedManifest{
		IsIndex:  false,
		Image:    &m,
		RawBytes: data,
	}, nil
}

func PickPlatform(entries []IndexEntry) *IndexEntry {
	for i := range entries {
		p := entries[i].Platform
		if p == nil {
			continue
		}
		if strings.EqualFold(p.OS, "windows") && strings.EqualFold(p.Architecture, "amd64") {
			return &entries[i]
		}
	}
	return nil
}

func DescribePlatforms(entries []IndexEntry) string {
	var names []string
	seen := make(map[string]bool)
	for _, e := range entries {
		p := e.Platform
		if p == nil || p.OS == "unknown" {
			continue
		}
		name := fmt.Sprintf("%s/%s", p.OS, p.Architecture)
		if p.Variant != "" {
			name = fmt.Sprintf("%s/%s/%s", p.OS, p.Architecture, p.Variant)
		}
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "without platforms"
	}
	return "with images for " + strings.Join(names, ", ")
}

type ResolvedImage struct {
	Bytes    []byte
	Digest   string
	Manifest *oci.Manifest
	Index    *string // index digest if multi-platform
}

func ResolveImage(reg *registry.Registry, ref registry.Reference, unless string) (*ResolvedImage, error) {
	top, err := reg.FetchManifest()
	if err != nil {
		return nil, err
	}
	if ref.Digest != "" && ref.Digest != top.Digest {
		return nil, fmt.Errorf("%s returned a manifest with digest %s", ref, top.Digest)
	}

	cls, err := Classify(ref, top.Bytes)
	if err != nil {
		return nil, err
	}

	if !cls.IsIndex {
		if unless != "" && unless == top.Digest {
			return nil, nil
		}
		return &ResolvedImage{
			Bytes:    top.Bytes,
			Digest:   top.Digest,
			Manifest: cls.Image,
		}, nil
	}

	entry := PickPlatform(cls.Index)
	if entry == nil {
		return nil, fmt.Errorf("%s is a multi-platform index %s; none for windows/amd64, which quasidock runs", ref, DescribePlatforms(cls.Index))
	}
	if unless != "" && unless == entry.Digest {
		return nil, nil
	}

	child, err := reg.FetchManifestRef(entry.Digest)
	if err != nil {
		return nil, err
	}
	if child.Digest != entry.Digest {
		return nil, fmt.Errorf("%s returned a manifest with digest %s for %s", ref, child.Digest, entry.Digest)
	}

	childCls, err := Classify(ref, child.Bytes)
	if err != nil {
		return nil, err
	}
	if childCls.IsIndex {
		return nil, fmt.Errorf("%s: its entry for windows/amd64 is an index too, which quasidock doesn't follow", ref)
	}

	return &ResolvedImage{
		Bytes:    child.Bytes,
		Digest:   child.Digest,
		Manifest: childCls.Image,
		Index:    &top.Digest,
	}, nil
}

// ---------------------------------------------------------------------------
// Signatures

type SignatureCheckKind int

const (
	SigNoKey SignatureCheckKind = iota
	SigMissing
	SigSigned
	SigWrong
)

type SignatureCheck struct {
	Kind        SignatureCheckKind
	Fingerprint string
	Why         string
}

func CheckSignature(st *store.Store, reg *registry.Registry, ref registry.Reference, index *string, digest string) (SignatureCheck, error) {
	repository := fmt.Sprintf("%s/%s", ref.Host, ref.Repository)
	keys, err := trust.ForImage(st, repository)
	if err != nil {
		return SignatureCheck{}, err
	}
	if len(keys) == 0 {
		return SignatureCheck{Kind: SigNoKey}, nil
	}

	if index != nil {
		res, err := checkSignatureOf(reg, keys, repository, *index)
		if err != nil {
			return SignatureCheck{}, err
		}
		if res.Kind != SigMissing {
			return res, nil
		}
	}
	return checkSignatureOf(reg, keys, repository, digest)
}

func checkSignatureOf(reg *registry.Registry, keys []*signature.Key, repository, digest string) (SignatureCheck, error) {
	tag, err := signature.TagFor(digest)
	if err != nil {
		return SignatureCheck{}, err
	}

	found, err := reg.FetchManifestIfThere(tag)
	if err != nil {
		return SignatureCheck{}, err
	}
	if found == nil {
		return SignatureCheck{Kind: SigMissing}, nil
	}

	cls, err := Classify(reg.Ref, found.Bytes)
	if err != nil {
		return SignatureCheck{}, err
	}
	if cls.IsIndex {
		return SignatureCheck{Kind: SigWrong, Why: "what's where its signature goes isn't a signature"}, nil
	}

	why := "what's where its signature goes has no signature in it"
	byAKey := false

	for _, layer := range cls.Image.Layers {
		if layer.MediaType != signature.PayloadMediaType {
			continue
		}
		if layer.Annotations == nil {
			continue
		}
		sigText, ok := layer.Annotations[signature.SignatureAnnotation]
		if !ok {
			continue
		}
		if layer.Size > signature.MaxPayloadSize {
			why = "its signature is about something too big to be an image's"
			continue
		}

		payload := make([]byte, layer.Size)
		buf := &fixedBufferWriter{buf: payload}
		there, err := reg.GetBlob(layer.Digest, registry.Span{Len: uint64Ptr(uint64(layer.Size))}, buf)
		if err != nil {
			return SignatureCheck{}, err
		}
		if !there || buf.n != int(layer.Size) {
			why = "what its signature is about isn't there"
			continue
		}

		var matchedKey *signature.Key
		for _, k := range keys {
			if k.Verifies(string(payload), sigText) {
				matchedKey = k
				break
			}
		}
		if matchedKey == nil {
			if !byAKey {
				why = "it's signed, but not by any key that counts for it"
			}
			continue
		}
		byAKey = true

		if err := signature.CheckPayload(payload, repository, digest); err != nil {
			switch {
			case errors.Is(err, signature.ErrNotAPayload):
				why = "what its signature says isn't what an image's says"
			case errors.Is(err, signature.ErrOtherImage):
				why = "its signature is of another image"
			case errors.Is(err, signature.ErrOtherRepository):
				why = "its signature is of an image in another repository"
			default:
				why = "invalid signature payload"
			}
			continue
		}

		return SignatureCheck{
			Kind:        SigSigned,
			Fingerprint: matchedKey.Fingerprint,
		}, nil
	}

	return SignatureCheck{Kind: SigWrong, Why: why}, nil
}

type fixedBufferWriter struct {
	buf []byte
	n   int
}

func (w *fixedBufferWriter) Write(p []byte) (int, error) {
	avail := len(w.buf) - w.n
	if len(p) > avail {
		return 0, io.ErrShortWrite
	}
	copy(w.buf[w.n:], p)
	w.n += len(p)
	return len(p), nil
}

func uint64Ptr(v uint64) *uint64 {
	return &v
}

// ---------------------------------------------------------------------------
// RemoteBlob & Streaming

type RemoteBlob struct {
	StoreBlob string
	Reg       *registry.Registry
	Desc      oci.Descriptor
	File      *os.File
	Tail      []byte
	TailStart uint64
	Requests  int
	Fetched   uint64
	mu        sync.Mutex
}

func TailLen(size uint64) uint64 {
	val := size / 64
	if val < 16<<10 {
		val = 16 << 10
	}
	if val > 1<<20 {
		val = 1 << 20
	}
	if size < val {
		return size
	}
	return val
}

func OpenRemoteBlob(st *store.Store, reg *registry.Registry, desc oci.Descriptor) (*RemoteBlob, error) {
	b := &RemoteBlob{
		Reg:  reg,
		Desc: desc,
	}
	hexDig := oci.DigestHex(desc.Digest)
	if hexDig != "" && st != nil {
		p := st.BlobPath(hexDig)
		if f, err := os.Open(p); err == nil {
			b.File = f
			b.StoreBlob = p
		}
	}
	return b, nil
}

func (b *RemoteBlob) Close() error {
	if b.File != nil {
		return b.File.Close()
	}
	return nil
}

func (b *RemoteBlob) ReadAt(p []byte, offset int64) (int, error) {
	if b.File != nil {
		return b.File.ReadAt(p, offset)
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	size := uint64(b.Desc.Size)
	uOffset := uint64(offset)
	if uOffset >= size || len(p) == 0 {
		return 0, io.EOF
	}

	if b.Tail == nil {
		tLen := TailLen(size)
		b.TailStart = size - tLen
		tailBuf := make([]byte, tLen)
		w := &fixedBufferWriter{buf: tailBuf}
		if err := b.fetchTo(b.TailStart, size, w); err != nil {
			return 0, err
		}
		b.Tail = tailBuf
	}

	n := len(p)
	if uint64(n) > size-uOffset {
		n = int(size - uOffset)
	}

	w := &fixedBufferWriter{buf: p[:n]}
	if err := b.fetchTo(uOffset, uOffset+uint64(n), w); err != nil {
		return 0, err
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (b *RemoteBlob) fetchTo(start, end uint64, out io.Writer) error {
	sentEnd := end
	if b.Tail != nil && b.TailStart < sentEnd {
		sentEnd = b.TailStart
	}
	if start < sentEnd {
		b.Requests++
		span := registry.Span{Start: start, End: &sentEnd}
		ok, err := b.Reg.GetBlob(b.Desc.Digest, span, out)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%s doesn't have layer %s", b.Reg.Ref, b.Desc.Digest)
		}
		b.Fetched += (sentEnd - start)
	}
	if b.Tail != nil && end > b.TailStart {
		_, err := out.Write(b.Tail[max(start, b.TailStart)-b.TailStart : end-b.TailStart])
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// Info

type Info struct {
	Target         Target
	ManifestDigest string
	Index          *string
	Manifest       *oci.Manifest
	Config         *oci.AppConfig
	ManifestBytes  []byte
}

func FetchInfo(st *store.Store, envRegistry, imageText string, verbose bool) (Info, error) {
	return fetchInfo(st, envRegistry, imageText, verbose, false)
}

func fetchInfo(st *store.Store, envRegistry, imageText string, verbose, verify bool) (Info, error) {
	target, err := ResolveForStore(st, envRegistry, imageText)
	if err != nil {
		return Info{}, err
	}
	if target.Redirected {
		fmt.Fprintf(st.DiagnosticWriter(), "redirecting %s -> %s\n", target.OriginalText, target.Text)
	}

	reg, err := registry.NewWithDiagnostics(target.Ref, "pull", verbose, st.DiagnosticWriter())
	if err != nil {
		return Info{}, err
	}

	resolved, err := ResolveImage(reg, target.Ref, "")
	if err != nil {
		return Info{}, err
	}

	if !oci.IsConfigType(resolved.Manifest.Config.MediaType) {
		return Info{}, fmt.Errorf("%s is not a quasidock app (its config type is %s; it may be a container image)", target.Ref, resolved.Manifest.Config.MediaType)
	}
	if verify {
		check, err := CheckSignature(st, reg, target.Ref, resolved.Index, resolved.Digest)
		if err != nil {
			return Info{}, err
		}
		switch check.Kind {
		case SigWrong:
			return Info{}, fmt.Errorf("%s: %s. Nothing was installed", target.Text, check.Why)
		case SigMissing:
			fmt.Fprintf(reg.DiagnosticWriter(), "warning: %s isn't signed; nothing says who made it\n", target.Text)
		case SigNoKey:
			fmt.Fprintln(reg.DiagnosticWriter(), "signature not checked: no key here for its registry")
		case SigSigned:
			fmt.Fprintf(reg.DiagnosticWriter(), "signed, by key %s\n", check.Fingerprint)
		}
	}

	// Read or download config
	cfgHex := oci.DigestHex(resolved.Manifest.Config.Digest)
	var cfgBytes []byte
	if st != nil && cfgHex != "" {
		if b, err := st.ReadBlob(resolved.Manifest.Config.Digest); err == nil {
			cfgBytes = b
		}
	}
	if cfgBytes == nil {
		// PutBlobFile commits with a rename, so cached downloads must start on
		// the store's filesystem rather than a possibly different TEMP drive.
		tmpDir := ""
		if st != nil {
			tmpDir = st.Path("tmp")
		}
		tmp, err := os.CreateTemp(tmpDir, "quasidock-cfg-*.json")
		if err != nil {
			return Info{}, err
		}
		tmpPath := tmp.Name()
		defer func() { _ = os.Remove(tmpPath) }()
		if err := tmp.Close(); err != nil {
			return Info{}, err
		}
		h, err := reg.DownloadBlob(resolved.Manifest.Config, tmpPath)
		if err != nil {
			return Info{}, err
		}
		data, err := os.ReadFile(tmpPath)
		if err != nil {
			return Info{}, err
		}
		if st != nil {
			_, err = st.PutBlobFile(tmpPath, store.FileHash{Hex: h.Hex, Size: int64(h.Size)}, resolved.Manifest.Config.MediaType)
			if err != nil {
				return Info{}, err
			}
		}
		cfgBytes = data
	}

	cfg, err := oci.ParseConfig(target.Text, resolved.Manifest.Config.MediaType, cfgBytes)
	if err != nil {
		return Info{}, err
	}
	if err := oci.ValidateLayers(target.Text, resolved.Manifest, cfg); err != nil {
		return Info{}, err
	}
	if target.AppID != nil && !strings.EqualFold(*target.AppID, cfg.ID) {
		return Info{}, fmt.Errorf("%s holds %s, not %s", target.Ref, cfg.ID, *target.AppID)
	}

	return Info{
		Target:         target,
		ManifestDigest: resolved.Digest,
		Index:          resolved.Index,
		Manifest:       resolved.Manifest,
		Config:         cfg,
		ManifestBytes:  resolved.Bytes,
	}, nil
}

func Fetch(st *store.Store, envRegistry, imageText string, verbose bool) (*oci.Image, error) {
	return FetchPrepared(st, envRegistry, imageText, verbose, nil)
}

// FetchPrepared permits the lazy layer implementation to prepare verified layers
// without introducing a package cycle. Returning true skips the whole download.
func FetchPrepared(st *store.Store, envRegistry, imageText string, verbose bool, prepare func(*registry.Registry, oci.Descriptor) (bool, error)) (*oci.Image, error) {
	info, err := fetchInfo(st, envRegistry, imageText, verbose, true)
	if err != nil {
		return nil, err
	}

	var sb strings.Builder
	WriteName(&sb, *info.Config)
	WriteContents(st, &sb, *info.Manifest, *info.Config)
	_, _ = io.WriteString(st.DiagnosticWriter(), sb.String())

	reg, err := registry.NewWithDiagnostics(info.Target.Ref, "pull", verbose, st.DiagnosticWriter())
	if err != nil {
		return nil, err
	}

	layers := make([]oci.Descriptor, 0, len(info.Manifest.Layers))
	for _, layer := range info.Manifest.Layers {
		// rootfs layers are always downloaded whole: hardlinks cannot safely
		// target Cloud Files placeholders and helper swaps replace deploy/<hex>.
		if prepare != nil && info.Config.Rootfs == "" && !st.HasBlob(layer.Digest) {
			prepared, err := prepare(reg, layer)
			if err != nil {
				return nil, err
			}
			if prepared {
				continue
			}
		}
		layers = append(layers, layer)
	}
	if err := DownloadBlobs(st, reg, layers, verbose); err != nil {
		return nil, err
	}
	manifest, err := st.PutBlob(info.ManifestBytes, oci.MediaTypeManifest)
	if err != nil {
		return nil, err
	}
	if manifest.Digest != info.ManifestDigest {
		return nil, errors.New("downloaded manifest digest mismatch")
	}

	var extraTags []string
	if info.Target.Redirected && info.Target.OriginalText != "" {
		extraTags = []string{info.Target.OriginalText}
	}

	return &oci.Image{
		ManifestDigest: info.ManifestDigest,
		Manifest:       *info.Manifest,
		Config:         *info.Config,
		Source:         info.Target.Ref.String(),
		Described:      true,
		ExtraTags:      extraTags,
	}, nil
}

// ---------------------------------------------------------------------------
// Concurrent Blob Downloads

func DownloadBlobs(st *store.Store, reg *registry.Registry, descs []oci.Descriptor, verbose bool) error {
	var missing []oci.Descriptor
	for _, desc := range descs {
		hexDig := oci.DigestHex(desc.Digest)
		if hexDig == "" {
			return fmt.Errorf("%s: malformed digest %s", reg.Ref, desc.Digest)
		}
		if !st.HasBlob(desc.Digest) {
			missing = append(missing, desc)
		}
	}

	if len(missing) == 0 {
		return nil
	}
	if len(missing) == 1 {
		return downloadBlob(st, reg, missing[0], verbose)
	}

	workerCount := MaxBlobWorkers
	if len(missing) < workerCount {
		workerCount = len(missing)
	}

	var nextIdx atomic.Uint64
	var firstErr error
	var errMu sync.Mutex

	var wg sync.WaitGroup
	for w := 0; w < workerCount; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			workerReg, err := registry.NewWithDiagnostics(reg.Ref, reg.Actions, verbose, reg.DiagnosticWriter())
			if err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
				return
			}
			workerReg.SetPullFrom(reg.PullFrom)
			workerReg.Authorization = reg.Authorization
			workerReg.Credential = reg.Credential
			workerReg.LookedUp = reg.LookedUp

			for {
				i := int(nextIdx.Add(1) - 1)
				if i >= len(missing) {
					return
				}
				err := downloadBlob(st, workerReg, missing[i], verbose)
				if err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
					nextIdx.Store(uint64(len(missing)))
					return
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}

func downloadBlob(st *store.Store, reg *registry.Registry, desc oci.Descriptor, verbose bool) error {
	hexDig := oci.DigestHex(desc.Digest)
	if hexDig == "" {
		return fmt.Errorf("%s: malformed digest %s", reg.Ref, desc.Digest)
	}
	if st.HasBlob(desc.Digest) {
		return nil
	}

	// Try delta update downloadByPlan
	if ok, err := downloadByPlan(st, reg, desc, verbose); err == nil && ok {
		return nil
	}

	if desc.Size > 1<<20 && verbose {
		fmt.Fprintf(reg.DiagnosticWriter(), "downloading %s (%d bytes)\n", desc.Digest, desc.Size)
	}

	tmpPath := st.TmpPath("pull")
	defer func() { _ = os.Remove(tmpPath) }()

	hash, err := reg.DownloadBlob(desc, tmpPath)
	if err != nil {
		return err
	}

	_, err = st.PutBlobFile(tmpPath, store.FileHash{Hex: hash.Hex, Size: int64(hash.Size)}, desc.MediaType)
	return err
}

func downloadByPlan(st *store.Store, reg *registry.Registry, desc oci.Descriptor, verbose bool) (bool, error) {
	fmtKind, ok := format.FormatOfDescriptor(desc)
	if !ok || !fmtKind.Indexed() {
		return false, nil
	}

	pool := indexedLayers(st, desc.Digest)
	if len(pool) == 0 {
		return false, nil
	}

	// Open old blobs and readers
	var olds []*estargz.Reader
	var oldBlobs []*RemoteBlob
	defer func() {
		for _, b := range oldBlobs {
			_ = b.Close()
		}
	}()

	for _, d := range pool {
		b, err := OpenRemoteBlob(st, reg, d)
		if err != nil {
			continue
		}
		sr := io.NewSectionReader(b, 0, d.Size)
		r, err := estargz.Open(sr)
		if err != nil {
			_ = b.Close()
			continue
		}
		olds = append(olds, r)
		oldBlobs = append(oldBlobs, b)
	}
	if len(olds) == 0 {
		return false, nil
	}

	newBlob, err := OpenRemoteBlob(st, reg, desc)
	if err != nil {
		return false, err
	}
	defer func() { _ = newBlob.Close() }()

	newSR := io.NewSectionReader(newBlob, 0, desc.Size)
	newReader, err := estargz.Open(newSR)
	if err != nil {
		return false, err
	}

	plan, err := estargz.MakePlan(newReader, olds, desc.Size)
	if err != nil {
		return false, err
	}
	plan.Coalesce(int64(newBlob.TailStart))

	copied := plan.Copied()
	if copied*10 < desc.Size*MinReuseTenths {
		if verbose {
			fmt.Fprintf(reg.DiagnosticWriter(), "  %s: store layers have %d of %d bytes; downloading whole\n",
				oci.ShortDigest(desc.Digest), copied, desc.Size)
		}
		return false, nil
	}

	if verbose {
		fmt.Fprintf(reg.DiagnosticWriter(), "downloading %s: %d of %d bytes, rest from layers in store\n",
			desc.Digest, desc.Size-copied, desc.Size)
	}

	tmpPath := st.TmpPath("pull")
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()

	f, err := os.Create(tmpPath)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()

	hasher := sha256.New()
	mw := io.MultiWriter(f, hasher)
	copyBuf := make([]byte, 64*1024)
	var at uint64

	for _, piece := range plan.Pieces {
		switch piece.Type {
		case estargz.PieceCopy:
			src := oldBlobs[piece.SourceIndex]
			var done int64
			for done < piece.Length {
				toRead := int64(len(copyBuf))
				if piece.Length-done < toRead {
					toRead = piece.Length - done
				}
				n, err := src.ReadAt(copyBuf[:toRead], piece.SourceOffset+done)
				if err != nil && !errors.Is(err, io.EOF) {
					return false, err
				}
				if n == 0 {
					return false, io.ErrUnexpectedEOF
				}
				if _, err := mw.Write(copyBuf[:n]); err != nil {
					return false, err
				}
				done += int64(n)
			}
		case estargz.PieceFetch:
			if err := newBlob.fetchTo(uint64(piece.Offset), uint64(piece.Offset+piece.Length), mw); err != nil {
				return false, err
			}
		}
		at += uint64(piece.Length)
	}

	if err := f.Close(); err != nil {
		return false, err
	}

	hashHex := hex.EncodeToString(hasher.Sum(nil))
	expectedHex := oci.DigestHex(desc.Digest)
	if at != uint64(desc.Size) || hashHex != expectedHex {
		if verbose {
			fmt.Fprintf(reg.DiagnosticWriter(), "%s built from layers isn't matching digest; downloading whole\n", desc.Digest)
		}
		return false, nil
	}

	_, err = st.PutBlobFile(tmpPath, store.FileHash{Hex: hashHex, Size: int64(at)}, desc.MediaType)
	if err != nil {
		return false, err
	}
	keep = true
	return true, nil
}

func indexedLayers(st *store.Store, except string) []oci.Descriptor {
	if st == nil {
		return nil
	}
	refs, _ := st.ListImages()
	var manifests []string
	for _, ref := range refs {
		manifests = append(manifests, ref.Manifest)
	}

	seen := make(map[string]bool)
	var found []oci.Descriptor

	for _, mDig := range manifests {
		m, err := st.ReadManifest(mDig)
		if err != nil {
			continue
		}
		for _, l := range m.Layers {
			f, ok := format.FormatOfDescriptor(l)
			if !ok || !f.Indexed() || l.Digest == except {
				continue
			}
			if seen[l.Digest] {
				continue
			}
			seen[l.Digest] = true
			if st.HasBlob(l.Digest) {
				found = append(found, l)
			}
		}
	}
	return found
}

// ---------------------------------------------------------------------------
// Push & Mounts

type Mounts struct {
	ByDigest map[string]string // digest -> repository
}

func (m Mounts) Repositories() []string {
	var repos []string
	seen := make(map[string]bool)
	for _, r := range m.ByDigest {
		if !seen[r] {
			seen[r] = true
			repos = append(repos, r)
		}
	}
	return repos
}

func MountSources(target registry.Reference, pulledFrom string, manifest oci.Manifest, config oci.AppConfig) Mounts {
	m := Mounts{ByDigest: make(map[string]string)}
	if pulledFrom != "" {
		if pulled, err := registry.ParseReference(pulledFrom); err == nil {
			if strings.EqualFold(pulled.Host, target.Host) && pulled.Repository != target.Repository {
				m.ByDigest[manifest.Config.Digest] = pulled.Repository
				for _, l := range manifest.Layers {
					m.ByDigest[l.Digest] = pulled.Repository
				}
				return m
			}
		}
	}

	namespace := ""
	if idx := strings.LastIndexByte(target.Repository, '/'); idx != -1 {
		namespace = target.Repository[:idx+1]
	}
	for _, r := range config.From {
		repo := namespace + strings.ToLower(r.ID)
		if repo != target.Repository {
			m.ByDigest[r.Layer] = repo
		}
	}
	return m
}

func UploadIfMissing(st *store.Store, reg *registry.Registry, desc oci.Descriptor, filePath string, mountFrom string, verbose bool) error {
	has, err := reg.HasBlob(desc.Digest)
	if err != nil {
		return err
	}
	if has {
		return nil
	}

	up, err := reg.StartUpload(desc.Digest, mountFrom)
	if err != nil {
		return err
	}
	if up.Kind == registry.UploadMounted {
		if verbose {
			fmt.Fprintf(reg.DiagnosticWriter(), "mounted %s (%d bytes) from %s\n", desc.Digest, desc.Size, mountFrom)
		}
		return nil
	}

	if mountFrom != "" && verbose {
		fmt.Fprintf(reg.DiagnosticWriter(), "  couldn't mount %s from %s\n", oci.ShortDigest(desc.Digest), mountFrom)
	}
	if desc.Size > 1<<20 && verbose {
		fmt.Fprintf(reg.DiagnosticWriter(), "uploading %s (%d bytes)\n", desc.Digest, desc.Size)
	}

	return reg.FinishUpload(up.Started, desc, filePath)
}

func formatBytes(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}

func WriteName(w io.Writer, cfg oci.AppConfig) {
	if cfg.Name != nil && *cfg.Name != "" {
		fmt.Fprintf(w, "%s %s: %s\n", cfg.ID, cfg.Version, *cfg.Name)
	} else {
		fmt.Fprintf(w, "%s %s\n", cfg.ID, cfg.Version)
	}
	if cfg.Summary != nil && *cfg.Summary != "" {
		fmt.Fprintf(w, "  %s\n", *cfg.Summary)
	}
}

func WriteContents(st *store.Store, w io.Writer, manifest oci.Manifest, cfg oci.AppConfig) {
	total := uint64(manifest.Config.Size)
	var missing uint64 = 0

	for _, l := range manifest.Layers {
		total += uint64(l.Size)
		if st == nil || !st.HasBlob(l.Digest) {
			missing += uint64(l.Size)
		}
	}

	cfgSize := uint64(manifest.Config.Size)
	var dlStr string
	switch missing {
	case total - cfgSize:
		dlStr = formatBytes(total)
	case 0:
		dlStr = fmt.Sprintf("%s, all in the store already", formatBytes(total))
	default:
		dlStr = fmt.Sprintf("%s, of which %s isn't in the store yet", formatBytes(total), formatBytes(missing))
	}
	WriteLine(w, "download", dlStr)

	var from []string
	for _, r := range cfg.From {
		from = append(from, fmt.Sprintf("%s %s", r.ID, r.Version))
	}
	sort.Strings(from)
	WriteLine(w, "from", strings.Join(from, ", "))

	ownLayer := oci.OwnLayer(&manifest)
	if ownLayer.Digest != "" {
		if f, ok := format.FormatOfDescriptor(ownLayer); ok && f != format.FormatGzip {
			WriteLine(w, "layer", f.String())
		}
	}

	if cfg.Rootfs != "" {
		WriteLine(w, "rootfs", string(cfg.Rootfs))
	}

	if len(cfg.Entrypoint) > 0 {
		WriteLine(w, "entrypoint", strings.Join(cfg.Entrypoint, " "))
	}
	if len(cfg.Cmd) > 0 {
		WriteLine(w, "cmd", strings.Join(cfg.Cmd, " "))
	}

	if len(cfg.Permissions.Services) > 0 {
		WriteLine(w, "serves", oci.DescribeServices(cfg.Permissions.Services))
	}

	if cfg.Permissions.Unsupported != nil {
		for _, sb := range []oci.Sandbox{oci.SandboxAppContainer, oci.SandboxLow, oci.SandboxSoft} {
			if why := cfg.Permissions.Unsupported.Of(sb); why != nil && *why != "" {
				WriteLine(w, "can't run", fmt.Sprintf("under %s: %s", sb, *why))
			}
		}
	}

	WriteAccess(w, oci.AccessInfoOf(cfg))
	WriteLine(w, "relaxes", oci.DescribeRelaxedConfig(cfg))
}

func WriteAccess(w io.Writer, access oci.AccessInfo) {
	WriteLine(w, "permits", oci.DescribePermissions(access.Permissions))
	if len(access.Uses) > 0 {
		WriteLine(w, "uses", oci.DescribeUses(access.Uses))
	}
	if len(access.Registry) > 0 {
		WriteLine(w, "keeps", fmt.Sprintf("%s with its data", oci.DescribeRegistry(access.Registry)))
	}
}

func WriteLine(w io.Writer, label, value string) {
	if len(value) > 0 {
		fmt.Fprintf(w, "  %-9s %s\n", label, value)
	}
}

func manifestDigest(ctx *context.Context, imageText string, target Target) (string, error) {
	verbose := ctx != nil && ctx.Verbose
	reg, err := registry.New(target.Ref, "pull", verbose)
	if err != nil {
		return "", err
	}
	tag := target.Ref.Tag
	if tag == "" {
		tag = target.Ref.Digest
	}
	res, err := reg.FetchManifestIfThere(tag)
	if err != nil {
		return "", err
	}
	if res == nil {
		return "", fmt.Errorf("manifest not found for %s", imageText)
	}
	return res.Digest, nil
}

func ManifestDigest(ctx *context.Context, imageText string) (string, error) {
	envReg := ""
	var st *store.Store
	if ctx != nil {
		st = ctx.Store
		if ctx.Env != nil {
			envReg = ctx.Env["QUASIDOCK_REGISTRY"]
		}
	}
	target, err := ResolveForStore(st, envReg, imageText)
	if err != nil {
		return "", err
	}
	return manifestDigest(ctx, imageText, target)
}

func SignaturePayload(ctx *context.Context, imageText string) ([]byte, error) {
	envReg := ""
	if ctx != nil && ctx.Env != nil {
		envReg = ctx.Env["QUASIDOCK_REGISTRY"]
	}
	target, err := ResolveDirect(envReg, imageText)
	if err != nil {
		return nil, err
	}
	dig, err := manifestDigest(ctx, imageText, target)
	if err != nil {
		return nil, err
	}
	repo := fmt.Sprintf("%s/%s", target.Ref.Host, target.Ref.Repository)
	return []byte(signature.MakePayload(repo, dig)), nil
}

func PushSignature(ctx *context.Context, imageText string, payload []byte, text []byte) error {
	envReg := ""
	if ctx != nil && ctx.Env != nil {
		envReg = ctx.Env["QUASIDOCK_REGISTRY"]
	}
	target, err := ResolveDirect(envReg, imageText)
	if err != nil {
		return err
	}
	parsed, err := signature.ParsePayload(payload)
	if err != nil {
		return errors.New("that isn't what `quasidock signature payload` prints")
	}
	repo := fmt.Sprintf("%s/%s", target.Ref.Host, target.Ref.Repository)
	if !strings.EqualFold(parsed.Repository, repo) {
		return fmt.Errorf("that payload is about %s, not %s", parsed.Repository, repo)
	}
	if oci.DigestHex(parsed.Digest) == "" {
		return fmt.Errorf("that payload's digest isn't one: %s", parsed.Digest)
	}

	reg, err := registry.New(target.Ref, "pull,push", ctx.Verbose)
	if err != nil {
		return err
	}
	tag, err := signature.TagFor(parsed.Digest)
	if err != nil {
		return err
	}

	var layers []oci.Descriptor
	if found, err := reg.FetchManifestIfThere(tag); err == nil && found != nil {
		classified, err := Classify(target.Ref, found.Bytes)
		if err == nil && classified.Image != nil {
			layers = append(layers, classified.Image.Layers...)
		}
	}
	trimmed := strings.Trim(string(text), " \t\r\n")
	for _, layer := range layers {
		if layer.Annotations != nil && layer.Annotations[signature.SignatureAnnotation] == trimmed {
			context.Note("%s has that signature already", tag)
			return nil
		}
	}

	layer, err := ctx.Store.PutBlob(payload, signature.PayloadMediaType)
	if err != nil {
		return err
	}
	if layer.Annotations == nil {
		layer.Annotations = make(map[string]string)
	}
	layer.Annotations[signature.SignatureAnnotation] = trimmed
	if err := UploadIfMissing(ctx.Store, reg, layer, ctx.Store.BlobPath(oci.DigestHex(layer.Digest)), "", ctx.Verbose); err != nil {
		return err
	}
	layers = append(layers, layer)

	var diffIDs []string
	for _, l := range layers {
		diffIDs = append(diffIDs, fmt.Sprintf("%q", l.Digest))
	}
	cfgData := fmt.Sprintf(`{"architecture":"","config":{},"created":"0001-01-01T00:00:00Z","history":[{"created":"0001-01-01T00:00:00Z"}],"os":"","rootfs":{"type":"layers","diff_ids":[%s]}}`, strings.Join(diffIDs, ","))
	cfgDesc, err := ctx.Store.PutBlob([]byte(cfgData), "application/vnd.oci.image.config.v1+json")
	if err != nil {
		return err
	}
	if err := UploadIfMissing(ctx.Store, reg, cfgDesc, ctx.Store.BlobPath(oci.DigestHex(cfgDesc.Digest)), "", ctx.Verbose); err != nil {
		return err
	}

	manifest := oci.Manifest{
		SchemaVersion: 2,
		MediaType:     oci.MediaTypeManifest,
		Config:        cfgDesc,
		Layers:        layers,
	}
	mBytes, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if err := reg.PushManifest(tag, mBytes); err != nil {
		return err
	}
	context.Note("signed %s, as %s", parsed.Digest, tag)
	return nil
}

type PushOptions struct {
	Sources bool
}

func Push(ctx *context.Context, imageText string, opts PushOptions) error {
	if oci.DigestHex(imageText) != "" {
		return errors.New("push needs a local repository tag; tag IMAGE TARGET first")
	}
	envReg := ""
	if ctx != nil && ctx.Env != nil {
		envReg = ctx.Env["QUASIDOCK_REGISTRY"]
	}
	installed, err := ctx.Store.ResolveLocalImage(envReg, imageText)
	if err != nil {
		return err
	}
	id := installed.ID
	targetText := imageText
	if oci.IsValidID(imageText) {
		targetText = id + ":" + installed.Version
	}
	loaded, err := ctx.Store.ReadImage(id, installed.Manifest)
	if err != nil || loaded == nil {
		return fmt.Errorf("reading image for %s: %w", id, err)
	}
	img := &oci.Image{
		ManifestDigest: installed.Manifest,
		Manifest:       loaded.Manifest,
		Config:         loaded.Config,
		Source:         installed.Source,
	}
	return PushImage(ctx, img, targetText, opts)
}

// PushImage uploads img and its referenced blobs directly to targetText without
// requiring img to be registered in the local image catalog.
func PushImage(ctx *context.Context, img *oci.Image, targetText string, opts PushOptions) error {
	if img == nil {
		return errors.New("push requires an image")
	}
	if oci.DigestHex(targetText) != "" {
		return errors.New("push needs a repository tag, not a manifest digest")
	}
	envReg := ""
	if ctx != nil && ctx.Env != nil {
		envReg = ctx.Env["QUASIDOCK_REGISTRY"]
	}
	name, err := store.ImageName(envReg, targetText)
	if err != nil {
		return err
	}
	ref, err := registry.ParseReference(name)
	if err != nil {
		return err
	}
	if ref.Digest != "" {
		return fmt.Errorf("push to a tag, not a digest: %s", name)
	}

	manifestBytes, err := ctx.Store.ReadBlob(img.ManifestDigest)
	if err != nil {
		return err
	}
	id := img.Config.ID
	if opts.Sources && img.Config.IsCommitted(&img.Manifest) {
		return errors.New("push --sources is unsupported for committed images: private state has no reproducible recipe")
	}

	for _, l := range img.Manifest.Layers {
		hex := oci.DigestHex(l.Digest)
		if ctx.Store.IsLazy(hex) && !store.Exists(ctx.Store.BlobPath(hex)) {
			return fmt.Errorf("%s is still being downloaded: push it once it's in", id)
		}
	}

	mounts := MountSources(ref, img.Source, img.Manifest, img.Config)
	reg, err := registry.NewWithDiagnostics(ref, "pull,push", ctx.Verbose, ctx.Store.DiagnosticWriter())
	if err != nil {
		return err
	}
	reg.PullFrom = mounts.Repositories()

	allDescs := append([]oci.Descriptor{img.Manifest.Config}, img.Manifest.Layers...)
	for _, desc := range allDescs {
		hex := oci.DigestHex(desc.Digest)
		bPath := ctx.Store.BlobPath(hex)
		mountFrom := mounts.ByDigest[desc.Digest]
		if err := UploadIfMissing(ctx.Store, reg, desc, bPath, mountFrom, ctx.Verbose); err != nil {
			return err
		}
	}

	if err := reg.PushManifest(ref.Tag, manifestBytes); err != nil {
		return err
	}
	ctx.Note("pushed %s %s to %s\n  manifest %s", id, img.Config.Version, ref.String(), img.ManifestDigest)
	if opts.Sources {
		return pushSources(ctx, reg, img.Config, img.ManifestDigest, img.Source)
	}
	return nil
}
