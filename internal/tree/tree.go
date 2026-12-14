package tree

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/quasidock/quasidock/internal/format"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/zipfile"
)

var (
	ErrPathConflict       = errors.New("path conflict")
	ErrTarBadPath         = errors.New("tar bad path")
	ErrTarLinkNotToAFile  = errors.New("tar link not to a file")
	ErrUnsupportedContent = errors.New("unsupported content type")
)

type ContentKind int

const (
	ContentDir ContentKind = iota
	ContentFile
	ContentZip
	ContentTar
	ContentBytes
)

type Content struct {
	Kind ContentKind

	// For ContentFile:
	FilePath string
	FileSize int64

	// For ContentZip:
	ZipEntry zipfile.Entry

	// For ContentTar:
	TarFile   io.ReaderAt
	TarOffset int64
	TarSize   int64

	// For ContentBytes:
	Data []byte
}

type Node struct {
	// Path is '/'-separated, spelled as first added.
	Path    string
	Content Content
}

// TarLink describes a symlink or hardlink entry preserved for deferred resolution
// across multiple archives in the same image tree.
type TarLink struct {
	Name   string
	Target string
	Hard   bool
}

// Tree represents an in-memory virtual filesystem tree of layer contents.
type Tree struct {
	// nodes is keyed by lowercased path for Windows case-insensitivity.
	nodes        map[string]Node
	pendingLinks map[string]TarLink
	conflict     string
}

func New() *Tree {
	return &Tree{nodes: make(map[string]Node)}
}

// Conflict returns the path that caused an ErrPathConflict.
func (t *Tree) Conflict() string {
	return t.conflict
}

// AddDir adds path and its parent directories.
func (t *Tree) AddDir(path string) error {
	norm := NormalizePath(path)
	if norm == "" {
		return nil
	}
	_, err := t.ensureDir(norm)
	return err
}

func (t *Tree) ensureDir(path string) (string, error) {
	var spelled string
	parts := strings.Split(path, "/")
	for _, part := range parts {
		if part == "" {
			continue
		}
		var candidate string
		if spelled == "" {
			candidate = part
		} else {
			candidate = spelled + "/" + part
		}
		key := strings.ToLower(candidate)
		existing, ok := t.nodes[key]
		if !ok {
			t.nodes[key] = Node{
				Path:    candidate,
				Content: Content{Kind: ContentDir},
			}
			spelled = candidate
		} else if existing.Content.Kind != ContentDir {
			t.conflict = existing.Path
			return "", ErrPathConflict
		} else {
			spelled = existing.Path
		}
	}
	return spelled, nil
}

// AddFile adds a file to the tree at path. Overwriting an existing file replaces it;
// overwriting a directory or vice-versa returns ErrPathConflict.
func (t *Tree) AddFile(path string, content Content) error {
	norm := NormalizePath(path)
	dir := filepath.ToSlash(filepath.Dir(norm))
	var parent string
	var err error
	if dir != "" && dir != "." {
		parent, err = t.ensureDir(dir)
		if err != nil {
			return err
		}
	}
	base := filepath.Base(norm)
	var full string
	if parent == "" {
		full = base
	} else {
		full = parent + "/" + base
	}

	key := strings.ToLower(full)
	if t.pendingLinks != nil {
		delete(t.pendingLinks, key)
	}
	existing, ok := t.nodes[key]
	if !ok {
		t.nodes[key] = Node{Path: full, Content: content}
	} else if existing.Content.Kind == ContentDir {
		t.conflict = existing.Path
		return ErrPathConflict
	} else {
		t.nodes[key] = Node{Path: existing.Path, Content: content}
	}
	return nil
}

// AddTree adds another tree's paths under base ("" for top).
func (t *Tree) AddTree(other *Tree, base string) error {
	normBase := NormalizePath(base)
	for _, node := range other.nodes {
		var p string
		if normBase == "" {
			p = node.Path
		} else {
			p = normBase + "/" + node.Path
		}
		if node.Content.Kind == ContentDir {
			if err := t.AddDir(p); err != nil {
				return err
			}
		} else {
			if err := t.AddFile(p, node.Content); err != nil {
				return err
			}
		}
	}
	for _, link := range other.pendingLinks {
		p := link.Name
		if normBase != "" {
			p = normBase + "/" + p
		}
		target := link.Target
		if link.Hard && normBase != "" {
			target = normBase + "/" + target
		}
		t.AddPendingLink(TarLink{Name: p, Target: target, Hard: link.Hard})
	}
	return nil
}

// AddPendingLink records a symlink or hardlink to be resolved after all sources are merged.
func (t *Tree) AddPendingLink(link TarLink) {
	norm := NormalizePath(link.Name)
	if norm == "" {
		return
	}
	if t.pendingLinks == nil {
		t.pendingLinks = make(map[string]TarLink)
	}
	key := strings.ToLower(norm)
	// If a later source overwrites this path with a concrete file/dir, clear any stale node.
	delete(t.nodes, key)
	t.pendingLinks[key] = TarLink{Name: norm, Target: link.Target, Hard: link.Hard}
}

// HasPendingLinks reports whether any deferred links remain unresolved.
func (t *Tree) HasPendingLinks() bool {
	return len(t.pendingLinks) > 0
}

// ReadBytes reads a file node's bytes out of the tree.
func (t *Tree) ReadBytes(path string) ([]byte, bool, error) {
	key := strings.ToLower(NormalizePath(path))
	node, ok := t.nodes[key]
	if !ok || node.Content.Kind == ContentDir {
		return nil, false, nil
	}
	r, _, closer, err := openContent(node.Content)
	if err != nil {
		return nil, true, err
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}
	data, err := io.ReadAll(r)
	return data, true, err
}

// IsDir returns true if path exists and is a directory.
func (t *Tree) IsDir(path string) bool {
	norm := NormalizePath(path)
	if norm == "" {
		return true
	}
	node, ok := t.nodes[strings.ToLower(norm)]
	return ok && node.Content.Kind == ContentDir
}

// Delete removes path and all descendants (or a pending link at path) from the tree.
func (t *Tree) Delete(path string) {
	norm := NormalizePath(path)
	if norm == "" {
		return
	}
	lower := strings.ToLower(norm)
	prefix := lower + "/"
	for key := range t.nodes {
		if key == lower || strings.HasPrefix(key, prefix) {
			delete(t.nodes, key)
		}
	}
	for key := range t.pendingLinks {
		if key == lower || strings.HasPrefix(key, prefix) {
			delete(t.pendingLinks, key)
		}
	}
}

// ExtractSubtree moves nodes under srcPrefix out of t into a new tree under dstPrefix.
func (t *Tree) ExtractSubtree(srcPrefix, dstPrefix string) (*Tree, error) {
	out := New()
	srcNorm := NormalizePath(srcPrefix)
	dstNorm := NormalizePath(dstPrefix)
	if srcNorm == "" {
		return out, nil
	}
	srcLower := strings.ToLower(srcNorm)
	matchPrefix := srcLower + "/"

	var movedKeys []string
	var movedNodes []Node
	for key, node := range t.nodes {
		if key == srcLower || strings.HasPrefix(key, matchPrefix) {
			movedKeys = append(movedKeys, key)
			movedNodes = append(movedNodes, node)
		}
	}
	sort.Slice(movedNodes, func(i, j int) bool {
		return movedNodes[i].Path < movedNodes[j].Path
	})
	for _, node := range movedNodes {
		rel := ""
		if len(node.Path) > len(srcNorm) {
			rel = strings.TrimPrefix(node.Path[len(srcNorm):], "/")
		}
		dest := dstNorm
		if rel != "" {
			if dest == "" {
				dest = rel
			} else {
				dest = dest + "/" + rel
			}
		}
		if dest == "" {
			continue
		}
		if node.Content.Kind == ContentDir {
			if err := out.AddDir(dest); err != nil {
				return nil, err
			}
		} else {
			if err := out.AddFile(dest, node.Content); err != nil {
				return nil, err
			}
		}
	}
	for _, key := range movedKeys {
		delete(t.nodes, key)
	}
	return out, nil
}

// ResolveLinks resolves all pending symlinks and hardlinks against the merged tree,
// replacing file and directory links with copies and failing on unresolved links.
func (t *Tree) ResolveLinks() error {
	if len(t.pendingLinks) == 0 {
		return nil
	}
	keys := make([]string, 0, len(t.pendingLinks))
	for k := range t.pendingLinks {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, key := range keys {
		link, exists := t.pendingLinks[key]
		if !exists {
			continue
		}
		// If a concrete file/dir already replaced this link in a later stage, skip.
		if _, hasConcrete := t.nodes[key]; hasConcrete {
			delete(t.pendingLinks, key)
			continue
		}
		targetKey, err := t.resolvePendingTarget(link)
		if err != nil {
			return fmt.Errorf("unresolved link %s -> %s: %w", link.Name, link.Target, err)
		}
		targetNode := t.nodes[targetKey]
		if targetNode.Content.Kind != ContentDir {
			if err := t.AddFile(link.Name, targetNode.Content); err != nil {
				return err
			}
			delete(t.pendingLinks, key)
			continue
		}
		// Copy directory subtree (without following loops into link.Name itself).
		if err := t.AddDir(link.Name); err != nil {
			return err
		}
		targetPrefix := targetKey + "/"
		linkPrefix := strings.ToLower(link.Name) + "/"
		if strings.HasPrefix(linkPrefix, targetPrefix) || targetKey == strings.ToLower(link.Name) {
			return fmt.Errorf("recursive directory link %s -> %s", link.Name, link.Target)
		}
		var subNodes []Node
		for nk, nn := range t.nodes {
			if strings.HasPrefix(nk, targetPrefix) {
				subNodes = append(subNodes, nn)
			}
		}
		sort.Slice(subNodes, func(i, j int) bool { return subNodes[i].Path < subNodes[j].Path })
		for _, nn := range subNodes {
			rel := nn.Path[len(targetNode.Path)+1:]
			dest := link.Name + "/" + rel
			if nn.Content.Kind == ContentDir {
				if err := t.AddDir(dest); err != nil {
					return err
				}
			} else {
				if err := t.AddFile(dest, nn.Content); err != nil {
					return err
				}
			}
		}
		delete(t.pendingLinks, key)
	}
	return nil
}

func (t *Tree) resolvePendingTarget(link TarLink) (string, error) {
	curr := link
	for hop := 0; hop < 64; hop++ {
		var resolvedPath string
		var ok bool
		if curr.Hard {
			resolvedPath = NormalizePath(curr.Target)
			ok = resolvedPath != "" && oci.IsSafeRelPath(resolvedPath)
		} else {
			resolvedPath, ok = rootfsLinkTargetPath(curr.Name, curr.Target)
		}
		if !ok {
			return "", ErrTarLinkNotToAFile
		}
		key := strings.ToLower(resolvedPath)
		if _, found := t.nodes[key]; found {
			return key, nil
		}
		if next, isLink := t.pendingLinks[key]; isLink {
			curr = next
			continue
		}
		// MSYS2/Cygwin symlinks often omit .exe (e.g. awk -> gawk when gawk.exe exists).
		if !strings.HasSuffix(key, ".exe") {
			if _, found := t.nodes[key+".exe"]; found {
				return key + ".exe", nil
			}
			if next, isLink := t.pendingLinks[key+".exe"]; isLink {
				curr = next
				continue
			}
		}
		return "", ErrTarLinkNotToAFile
	}
	return "", ErrTarLinkNotToAFile
}

func rootfsLinkTargetPath(linkName, target string) (string, bool) {
	if target == "" || strings.Contains(target, ":") || strings.ContainsRune(target, '\\') {
		return "", false
	}
	var parts []string
	if target[0] == '/' {
		// Root-relative symlink inside rootfs image (e.g. /usr/bin/gawk.exe).
		parts = nil
	} else {
		parts = strings.Split(NormalizePath(linkName), "/")
		if len(parts) > 0 {
			parts = parts[:len(parts)-1]
		}
	}
	for _, part := range strings.Split(target, "/") {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if len(parts) == 0 {
				return "", false
			}
			parts = parts[:len(parts)-1]
			continue
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, "/"), true
}

// IsFile returns true if path exists and is a file.
func (t *Tree) IsFile(path string) bool {
	p, ok := t.FilePath(path)
	return ok && p != ""
}

// FilePath returns the file's path as spelled in the tree, or false if not found/dir.
func (t *Tree) FilePath(path string) (string, bool) {
	key := strings.ToLower(NormalizePath(path))
	node, ok := t.nodes[key]
	if !ok || node.Content.Kind == ContentDir {
		return "", false
	}
	return node.Path, true
}

// Cleanup removes nodes matching any of the cleanup patterns.
func (t *Tree) Cleanup(patterns []string) {
	if len(patterns) == 0 {
		return
	}
	for key, node := range t.nodes {
		if CleanupMatches(patterns, node.Path) {
			delete(t.nodes, key)
		}
	}
	for key, link := range t.pendingLinks {
		if CleanupMatches(patterns, link.Name) {
			delete(t.pendingLinks, key)
		}
	}
}

// Sorted returns all nodes sorted alphabetically by Path, placing parent dirs before children.
func (t *Tree) Sorted() []Node {
	nodes := make([]Node, 0, len(t.nodes))
	for _, n := range t.nodes {
		nodes = append(nodes, n)
	}
	sort.Slice(nodes, func(i, j int) bool {
		return nodes[i].Path < nodes[j].Path
	})
	return nodes
}

// WriteTar writes the tree as a deterministic uncompressed tar layer.
func (t *Tree) WriteTar(w io.Writer) error {
	lw := format.NewLayerWriter(w)
	sorted := t.Sorted()
	if len(sorted) < 64 {
		for _, node := range sorted {
			if node.Content.Kind == ContentDir {
				if err := lw.AddDir(node.Path); err != nil {
					return err
				}
				continue
			}

			r, size, closer, err := openContent(node.Content)
			if err != nil {
				return fmt.Errorf("adding %s to layer: %w", node.Path, err)
			}
			addErr := lw.AddFile(node.Path, size, r)
			if closer != nil {
				_ = closer.Close()
			}
			if addErr != nil {
				return fmt.Errorf("adding %s to layer: %w", node.Path, addErr)
			}
		}
		return lw.Finish()
	}

	const (
		prefetchWindow  = 64
		maxPrefetchSize = 256 * 1024
		prefetchWorkers = 4
	)

	type prefetchedFile struct {
		data []byte
		err  error
	}

	results := make([]*prefetchedFile, len(sorted))
	var resMu sync.Mutex
	resCond := sync.NewCond(&resMu)

	sem := make(chan struct{}, prefetchWindow)
	jobs := make(chan int, prefetchWindow)
	cancel := make(chan struct{})
	var cancelOnce sync.Once
	stopPrefetch := func() {
		cancelOnce.Do(func() { close(cancel) })
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(jobs)
		for i, node := range sorted {
			if node.Content.Kind != ContentFile || node.Content.FileSize > maxPrefetchSize {
				continue
			}
			select {
			case sem <- struct{}{}:
			case <-cancel:
				return
			}
			select {
			case jobs <- i:
			case <-cancel:
				<-sem
				return
			}
		}
	}()

	for w := 0; w < prefetchWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				c := sorted[idx].Content
				data, err := readExactFile(c.FilePath, c.FileSize)
				resMu.Lock()
				results[idx] = &prefetchedFile{data: data, err: err}
				resCond.Broadcast()
				resMu.Unlock()
			}
		}()
	}

	defer func() {
		stopPrefetch()
		wg.Wait()
	}()

	for idx, node := range sorted {
		if node.Content.Kind == ContentDir {
			if err := lw.AddDir(node.Path); err != nil {
				return err
			}
			continue
		}

		if node.Content.Kind == ContentFile && node.Content.FileSize <= maxPrefetchSize {
			resMu.Lock()
			for results[idx] == nil {
				resCond.Wait()
			}
			res := results[idx]
			results[idx] = nil
			resMu.Unlock()
			<-sem

			if res.err != nil {
				return fmt.Errorf("adding %s to layer: %w", node.Path, res.err)
			}
			if err := lw.AddFile(node.Path, int64(len(res.data)), bytes.NewReader(res.data)); err != nil {
				return fmt.Errorf("adding %s to layer: %w", node.Path, err)
			}
			continue
		}

		r, size, closer, err := openContent(node.Content)
		if err != nil {
			return fmt.Errorf("adding %s to layer: %w", node.Path, err)
		}
		addErr := lw.AddFile(node.Path, size, r)
		if closer != nil {
			_ = closer.Close()
		}
		if addErr != nil {
			return fmt.Errorf("adding %s to layer: %w", node.Path, addErr)
		}
	}
	return lw.Finish()
}

func readExactFile(filePath string, expectedSize int64) ([]byte, error) {
	if expectedSize == 0 {
		f, err := os.Open(filePath)
		if err != nil {
			return nil, err
		}
		_ = f.Close()
		return nil, nil
	}
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	data := make([]byte, expectedSize)
	if _, err := io.ReadFull(f, data); err != nil {
		return nil, err
	}
	return data, nil
}

// ContentHash returns the SHA256 digest of the tree as an uncompressed tar layer.
func (t *Tree) ContentHash() ([32]byte, string, error) {
	h := sha256.New()
	if err := t.WriteTar(h); err != nil {
		return [32]byte{}, "", err
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum, hex.EncodeToString(sum[:]), nil
}

// FromDir scans the directory at dirPath and creates a Tree of its contents.
func FromDir(dirPath string) (*Tree, error) {
	t := New()
	if err := t.AddDirFiles(dirPath, ""); err != nil {
		return nil, err
	}
	return t, nil
}

// AddDirFiles walks dirPath and adds all files and directories below it under base.
func (t *Tree) AddDirFiles(dirPath, base string) error {
	normBase := NormalizePath(base)
	if normBase != "" {
		if err := t.AddDir(normBase); err != nil {
			return err
		}
	}

	return filepath.Walk(dirPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dirPath, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		var p string
		if normBase == "" {
			p = rel
		} else {
			p = normBase + "/" + rel
		}

		// Reject symlinks/reparse points
		if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return fmt.Errorf("%s is a link or special file; app files can only be files and directories", path)
		}

		if info.IsDir() {
			return t.AddDir(p)
		}
		return t.AddFile(p, Content{
			Kind:     ContentFile,
			FilePath: path,
			FileSize: info.Size(),
		})
	})
}

// WriteFiles writes all nodes in the tree below destPath.
func (t *Tree) WriteFiles(destPath string) error {
	if err := os.MkdirAll(destPath, 0o755); err != nil {
		return err
	}
	sorted := t.Sorted()
	createdDirs := make(map[string]struct{})
	ensureDir := func(relDir string) error {
		if relDir == "" || relDir == "." {
			return nil
		}
		if _, ok := createdDirs[relDir]; ok {
			return nil
		}
		if err := os.MkdirAll(filepath.Join(destPath, filepath.FromSlash(relDir)), 0o755); err != nil {
			return err
		}
		createdDirs[relDir] = struct{}{}
		return nil
	}

	var files []Node
	for _, node := range sorted {
		if node.Content.Kind == ContentDir {
			if err := ensureDir(node.Path); err != nil {
				return err
			}
			continue
		}
		parent := filepath.ToSlash(filepath.Dir(node.Path))
		if err := ensureDir(parent); err != nil {
			return err
		}
		files = append(files, node)
	}
	if len(files) == 0 {
		return nil
	}

	numWorkers := min(max(runtime.NumCPU(), 4), 8, len(files))
	var next atomic.Int64
	var zipMu sync.Mutex
	var firstErr error
	var errOnce sync.Once
	setErr := func(err error) {
		if err != nil {
			errOnce.Do(func() {
				firstErr = err
				next.Store(int64(len(files)))
			})
		}
	}

	var wg sync.WaitGroup
	wg.Add(numWorkers)
	for w := 0; w < numWorkers; w++ {
		go func() {
			defer wg.Done()
			buf := make([]byte, 64*1024)
			for {
				idx := next.Add(1) - 1
				if idx >= int64(len(files)) {
					return
				}
				node := files[idx]
				target := filepath.Join(destPath, filepath.FromSlash(node.Path))

				var (
					r      io.Reader
					closer io.Closer
					err    error
				)
				if node.Content.Kind == ContentZip {
					zipMu.Lock()
					r, _, closer, err = openContent(node.Content)
					zipMu.Unlock()
				} else {
					r, _, closer, err = openContent(node.Content)
				}
				if err != nil {
					setErr(err)
					return
				}

				out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
				if err != nil {
					if closer != nil {
						_ = closer.Close()
					}
					setErr(err)
					return
				}

				_, copyErr := io.CopyBuffer(out, r, buf)
				closeErr := out.Close()
				if closer != nil {
					_ = closer.Close()
				}
				if copyErr != nil {
					setErr(copyErr)
					return
				}
				if closeErr != nil {
					setErr(closeErr)
					return
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}

type Synced struct {
	Files   []string
	Written int
	Removed int
}

// SyncFiles syncs tree contents into destPath, preserving unchanged files
// and deleting obsolete files listed in previous.
func (t *Tree) SyncFiles(destPath string, previous []string) (*Synced, error) {
	sorted := t.Sorted()
	var files []string
	written := 0

	for _, node := range sorted {
		target := filepath.Join(destPath, filepath.FromSlash(node.Path))
		if node.Content.Kind == ContentDir {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return nil, err
			}
			continue
		}

		files = append(files, node.Path)
		same, err := sameContents(target, node.Content)
		if err == nil && same {
			continue
		}

		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}

		r, _, closer, err := openContent(node.Content)
		if err != nil {
			return nil, err
		}

		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			if closer != nil {
				_ = closer.Close()
			}
			return nil, err
		}

		_, copyErr := io.Copy(out, r)
		closeErr := out.Close()
		if closer != nil {
			_ = closer.Close()
		}
		if copyErr != nil {
			return nil, copyErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		written++
	}

	removed := 0
	for _, p := range previous {
		key := strings.ToLower(NormalizePath(p))
		if node, ok := t.nodes[key]; ok && node.Content.Kind != ContentDir {
			continue
		}
		target := filepath.Join(destPath, filepath.FromSlash(p))
		if err := os.Remove(target); err == nil {
			removed++
		}
	}

	return &Synced{
		Files:   files,
		Written: written,
		Removed: removed,
	}, nil
}

func sameContents(diskPath string, content Content) (bool, error) {
	fi, err := os.Stat(diskPath)
	if err != nil {
		return false, err
	}
	r, size, closer, err := openContent(content)
	if err != nil {
		return false, err
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}
	if fi.Size() != size {
		return false, nil
	}

	f, err := os.Open(diskPath)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()

	buf1 := make([]byte, 4096)
	buf2 := make([]byte, 4096)
	for {
		n1, err1 := io.ReadFull(r, buf1)
		n2, err2 := io.ReadFull(f, buf2)
		if n1 != n2 || !bytes.Equal(buf1[:n1], buf2[:n2]) {
			return false, nil
		}
		if errors.Is(err1, io.EOF) || errors.Is(err1, io.ErrUnexpectedEOF) {
			break
		}
		if err1 != nil || err2 != nil {
			return false, nil
		}
	}
	return true, nil
}

func openContent(c Content) (io.Reader, int64, io.Closer, error) {
	switch c.Kind {
	case ContentDir:
		return nil, 0, nil, errors.New("cannot open directory content")
	case ContentFile:
		f, err := os.Open(c.FilePath)
		if err != nil {
			return nil, 0, nil, err
		}
		return f, c.FileSize, f, nil
	case ContentZip:
		rc, err := c.ZipEntry.Open()
		if err != nil {
			return nil, 0, nil, err
		}
		return rc, c.ZipEntry.Size, rc, nil
	case ContentTar:
		sr := io.NewSectionReader(c.TarFile, c.TarOffset, c.TarSize)
		return sr, c.TarSize, nil, nil
	case ContentBytes:
		return bytes.NewReader(c.Data), int64(len(c.Data)), nil, nil
	default:
		return nil, 0, nil, ErrUnsupportedContent
	}
}

// NormalizePath normalizes a path: converts backslashes to slashes, strips empty and "." components.
func NormalizePath(p string) string {
	parts := strings.FieldsFunc(p, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	var clean []string
	for _, part := range parts {
		if part != "." && part != "" {
			clean = append(clean, part)
		}
	}
	return strings.Join(clean, "/")
}

// StripComponents drops the first n components of a '/'-separated path.
func StripComponents(path string, n int) (string, bool) {
	rest := path
	for i := 0; i < n; i++ {
		slash := strings.IndexByte(rest, '/')
		if slash == -1 {
			return "", false
		}
		rest = rest[slash+1:]
	}
	if rest == "" {
		return "", false
	}
	return rest, true
}

// CleanupMatches checks if path matches any cleanup pattern.
// Patterns starting with '/' match component prefixes ("/include" matches "include", "include/zlib.h").
// Other patterns match file names using globMatch ("*.pdb", "__pycache__").
func CleanupMatches(patterns []string, path string) bool {
	for _, pattern := range patterns {
		if strings.HasPrefix(pattern, "/") {
			want := strings.Trim(pattern, "/")
			if startsWithComponents(path, want) {
				return true
			}
		} else {
			parts := strings.Split(path, "/")
			for _, part := range parts {
				if GlobMatch(pattern, part) {
					return true
				}
			}
		}
	}
	return false
}

func startsWithComponents(path, prefix string) bool {
	wantParts := strings.FieldsFunc(prefix, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	haveParts := strings.Split(path, "/")
	if len(haveParts) < len(wantParts) {
		return false
	}
	for i, w := range wantParts {
		if !strings.EqualFold(w, haveParts[i]) {
			return false
		}
	}
	return true
}

// GlobMatch matches a filename against a pattern with '*' and '?', case-insensitively.
func GlobMatch(pattern, name string) bool {
	p := 0
	n := 0
	starP := -1
	starN := 0

	for n < len(name) {
		if p < len(pattern) && (pattern[p] == '?' || strings.EqualFold(string(pattern[p]), string(name[n]))) {
			p++
			n++
		} else if p < len(pattern) && pattern[p] == '*' {
			starP = p
			starN = n
			p++
		} else if starP != -1 {
			p = starP + 1
			starN++
			n = starN
		} else {
			return false
		}
	}

	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

// AddZipEntries adds entries from a zip archive under dest with strip components.
func (t *Tree) AddZipEntries(entries []zipfile.Entry, dest string, strip int) error {
	base := NormalizePath(dest)
	for _, e := range entries {
		p, ok := entryPath(base, e.Name, strip)
		if !ok {
			continue
		}
		if e.IsDir {
			if err := t.AddDir(p); err != nil {
				return err
			}
		} else {
			if err := t.AddFile(p, Content{
				Kind:     ContentZip,
				ZipEntry: e,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// TarEntry describes an entry in a plain tar archive.
type TarEntry struct {
	Name   string
	IsDir  bool
	Offset int64
	Size   int64
}

type tarLink struct {
	name   string
	target string
	hard   bool
}

type resolvedType int

const (
	resDir resolvedType = iota
	resFile
	resLink
)

type resolved struct {
	kind   resolvedType
	entry  TarEntry
	target tarLink
}

// ListTar lists entries in a plain tar archive, resolving hardlinks and symlinks
// to other files in the tar.
func ListTar(r io.ReaderAt, size int64) ([]TarEntry, error) {
	entries, unresolved, err := listTar(r, size, false)
	if err != nil {
		return nil, err
	}
	if len(unresolved) > 0 {
		return nil, ErrTarLinkNotToAFile
	}
	return entries, nil
}

// ListTarAllowUnresolved resolves intra-archive hardlinks and file symlinks and
// returns any remaining links (such as cross-package or root-relative symlinks)
// for deferred resolution once all archives in a rootfs image are merged.
func ListTarAllowUnresolved(r io.ReaderAt, size int64) ([]TarEntry, []TarLink, error) {
	return listTar(r, size, true)
}

func listTar(r io.ReaderAt, size int64, allowUnresolved bool) ([]TarEntry, []TarLink, error) {
	sr := io.NewSectionReader(r, 0, size)
	cr := &countingReader{r: sr}
	tr := tar.NewReader(cr)

	var entries []TarEntry
	var links []tarLink

	for {
		hdr, err := tr.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, nil, err
		}

		name := strings.Trim(hdr.Name, "/")
		if name == "" || name == "." {
			continue
		}
		if !oci.IsSafeRelPath(name) {
			return nil, nil, ErrTarBadPath
		}

		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			links = append(links, tarLink{
				name:   name,
				target: hdr.Linkname,
				hard:   hdr.Typeflag == tar.TypeLink,
			})
			continue
		}

		entries = append(entries, TarEntry{
			Name:   name,
			IsDir:  hdr.Typeflag == tar.TypeDir,
			Offset: cr.pos,
			Size:   hdr.Size,
		})
	}

	if len(links) == 0 {
		return entries, nil, nil
	}

	byName := make(map[string]resolved)
	for _, e := range entries {
		norm := NormalizePath(e.Name)
		if e.IsDir {
			byName[strings.ToLower(norm)] = resolved{kind: resDir}
		} else {
			byName[strings.ToLower(norm)] = resolved{kind: resFile, entry: e}
		}
	}
	for _, l := range links {
		norm := NormalizePath(l.name)
		byName[strings.ToLower(norm)] = resolved{kind: resLink, target: l}
	}

	var unresolved []TarLink
	for _, l := range links {
		target, ok := resolveLink(byName, l)
		if !ok {
			if !allowUnresolved {
				return nil, nil, ErrTarLinkNotToAFile
			}
			unresolved = append(unresolved, TarLink{
				Name:   l.name,
				Target: l.target,
				Hard:   l.hard,
			})
			continue
		}
		entries = append(entries, TarEntry{
			Name:   l.name,
			IsDir:  false,
			Offset: target.Offset,
			Size:   target.Size,
		})
	}

	return entries, unresolved, nil
}

func resolveLink(byName map[string]resolved, link tarLink) (TarEntry, bool) {
	curr := link
	for hop := 0; hop < 64; hop++ {
		var p string
		var ok bool
		if curr.hard {
			clean := strings.Trim(curr.target, "/")
			if oci.IsSafeRelPath(clean) {
				p = NormalizePath(clean)
				ok = p != ""
			}
		} else {
			p, ok = linkTargetPath(curr.name, curr.target)
		}
		if !ok {
			return TarEntry{}, false
		}
		res, ok := byName[strings.ToLower(p)]
		if !ok {
			return TarEntry{}, false
		}
		if res.kind == resFile {
			return res.entry, true
		}
		if res.kind == resDir {
			return TarEntry{}, false
		}
		curr = res.target
	}
	return TarEntry{}, false
}

func linkTargetPath(linkName, target string) (string, bool) {
	if target == "" || target[0] == '/' || target[0] == '\\' || strings.Contains(target, ":") {
		return "", false
	}
	parts := strings.Split(NormalizePath(linkName), "/")
	if len(parts) > 0 {
		parts = parts[:len(parts)-1]
	}

	targetParts := strings.FieldsFunc(target, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	for _, part := range targetParts {
		if part == "." {
			continue
		}
		if part == ".." {
			if len(parts) == 0 {
				return "", false
			}
			parts = parts[:len(parts)-1]
			continue
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "/"), true
}

// AddTarEntries adds entries from a tar archive under dest with strip components.
func (t *Tree) AddTarEntries(archive io.ReaderAt, entries []TarEntry, dest string, strip int) error {
	base := NormalizePath(dest)
	for _, e := range entries {
		p, ok := entryPath(base, e.Name, strip)
		if !ok {
			continue
		}
		if e.IsDir {
			if err := t.AddDir(p); err != nil {
				return err
			}
		} else {
			if err := t.AddFile(p, Content{
				Kind:      ContentTar,
				TarFile:   archive,
				TarOffset: e.Offset,
				TarSize:   e.Size,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// AddTarLinks records unresolved tar links under dest after stripping components.
func (t *Tree) AddTarLinks(links []TarLink, dest string, strip int) {
	base := NormalizePath(dest)
	for _, l := range links {
		p, ok := entryPath(base, l.Name, strip)
		if !ok {
			continue
		}
		target := l.Target
		if l.Hard {
			tp, ok := entryPath(base, l.Target, strip)
			if !ok {
				continue
			}
			target = tp
		}
		t.AddPendingLink(TarLink{Name: p, Target: target, Hard: l.Hard})
	}
}

func entryPath(base, name string, strip int) (string, bool) {
	rel, ok := StripComponents(NormalizePath(name), strip)
	if !ok {
		return "", false
	}
	rel = NormalizePath(rel)
	if rel == "" {
		return "", false
	}
	if base == "" {
		return rel, true
	}
	return base + "/" + rel, true
}

type countingReader struct {
	r   io.Reader
	pos int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.pos += int64(n)
	return n, err
}
