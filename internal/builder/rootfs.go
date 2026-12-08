package builder

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf16"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/dockerfile"
	"github.com/quasidock/quasidock/internal/environment"
	"github.com/quasidock/quasidock/internal/format"
	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/process"
	"github.com/quasidock/quasidock/internal/recipe"
	"github.com/quasidock/quasidock/internal/rootfs"
	"github.com/quasidock/quasidock/internal/roots"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/tree"
	"github.com/quasidock/quasidock/internal/win32"
)

// stripMSYS2HostFiles removes MSYS2 files that would conflict with or mislead
// per-container root layouts (mount tables and first-launch post-install scripts).
func stripMSYS2HostFiles(t *tree.Tree) {
	t.Delete("etc/fstab")
	t.Delete("etc/fstab.d")
	t.Delete("etc/mtab")
	for _, node := range t.Sorted() {
		lower := strings.ToLower(node.Path)
		if strings.HasPrefix(lower, "etc/post-install/") && strings.HasSuffix(lower, ".post") {
			t.Delete(node.Path)
		}
	}
}

// NormalizeNsswitchConf ensures db_home is pinned to /home/user so container
// processes see a consistent home path across hosts and account names.
func NormalizeNsswitchConf(content []byte) []byte {
	if len(content) == 0 {
		return []byte("passwd: files db\ngroup: files db\ndb_enum: cache builtin\ndb_home: /home/user\n")
	}
	text := strings.ReplaceAll(string(content), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	replaced := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "db_home:") {
			lines[i] = "db_home: /home/user"
			replaced = true
		}
	}
	if !replaced {
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = append(lines[:len(lines)-1], "db_home: /home/user", "")
		} else {
			lines = append(lines, "db_home: /home/user")
		}
	}
	out := strings.Join(lines, "\n")
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return []byte(out)
}

func prepareMSYS2DataLayer(ctx *context.Context, recipePath string, appTree *tree.Tree) (*tree.Tree, oci.Descriptor, error) {
	stripMSYS2HostFiles(appTree)
	if err := appTree.ResolveLinks(); err != nil {
		return nil, oci.Descriptor{}, fmt.Errorf("%s: %w", recipePath, err)
	}
	if !appTree.IsFile("usr/bin/msys-2.0.dll") {
		return nil, oci.Descriptor{}, fmt.Errorf("%s: rootfs \"msys2\" requires usr/bin/msys-2.0.dll in the app tree", recipePath)
	}

	existingNss, _, err := appTree.ReadBytes("etc/nsswitch.conf")
	if err != nil {
		return nil, oci.Descriptor{}, fmt.Errorf("%s: reading etc/nsswitch.conf: %w", recipePath, err)
	}
	normalizedNss := NormalizeNsswitchConf(existingNss)
	if err := appTree.AddFile("etc/nsswitch.conf", tree.Content{
		Kind: tree.ContentBytes,
		Data: normalizedNss,
	}); err != nil {
		return nil, oci.Descriptor{}, fmt.Errorf("%s: setting etc/nsswitch.conf: %w", recipePath, err)
	}

	dataTree := tree.New()
	etcTree, err := appTree.ExtractSubtree("etc", "posix/etc")
	if err != nil {
		return nil, oci.Descriptor{}, fmt.Errorf("%s: splitting etc/: %w", recipePath, err)
	}
	if err := dataTree.AddTree(etcTree, ""); err != nil {
		return nil, oci.Descriptor{}, err
	}
	varTree, err := appTree.ExtractSubtree("var", "posix/var")
	if err != nil {
		return nil, oci.Descriptor{}, fmt.Errorf("%s: splitting var/: %w", recipePath, err)
	}
	if err := dataTree.AddTree(varTree, ""); err != nil {
		return nil, oci.Descriptor{}, err
	}

	// Ensure standard writable runtime directories exist in the seed so fresh
	// containers start with a clean diff and working mount points.
	for _, dir := range []string{
		"posix/etc",
		"posix/var",
		"posix/tmp",
		"posix/home/user",
		"posix/dev/shm",
		"posix/dev/mqueue",
	} {
		if err := dataTree.AddDir(dir); err != nil {
			return nil, oci.Descriptor{}, err
		}
	}

	start := ctx.Now()
	dataTmp := ctx.Store.TmpPath("data-layer")
	defer func() { _ = os.Remove(dataTmp) }()
	dataBlob, err := format.WriteLayer(dataTmp, "", format.FormatGzip, dataTree.WriteTar, nil)
	if err != nil {
		return nil, oci.Descriptor{}, fmt.Errorf("writing rootfs data layer: %w", err)
	}
	ctx.Timed(start, "write rootfs data layer (%d entries)", len(dataTree.Sorted()))

	hHex := oci.DigestHex(dataBlob.Digest)
	desc, err := ctx.Store.PutBlobFile(dataBlob.Path, store.FileHash{Hex: hHex, Size: dataBlob.Size}, dataBlob.MediaType)
	if err != nil {
		return nil, oci.Descriptor{}, err
	}
	return dataTree, dataBlob.Descriptor(desc), nil
}

func checkMSYS2Workdir(recipePath string, appTree, dataTree *tree.Tree, workdir string) error {
	if workdir == "" || workdir == "." || workdir == "/" {
		return nil
	}
	if strings.HasPrefix(workdir, "/") {
		clean := path.Clean(workdir)
		if clean == "/" || clean == "/tmp" || clean == "/home" || clean == "/home/user" || clean == "/etc" || clean == "/var" || clean == "/dev/shm" || clean == "/dev/mqueue" {
			return nil
		}
		if strings.HasPrefix(clean, "/home/user/") {
			return nil
		}
		rel := strings.TrimPrefix(clean, "/")
		if strings.HasPrefix(clean, "/etc/") || strings.HasPrefix(clean, "/var/") || strings.HasPrefix(clean, "/tmp/") {
			if dataTree != nil && dataTree.IsDir("posix/"+rel) {
				return nil
			}
			return fmt.Errorf("%s: workdir %q is not a directory in the rootfs seed", recipePath, workdir)
		}
		if strings.HasPrefix(clean, "/bin") && (clean == "/bin" || strings.HasPrefix(clean, "/bin/")) {
			rel = "usr/bin" + strings.TrimPrefix(clean, "/bin")
		}
		if appTree.IsDir(rel) {
			return nil
		}
		return fmt.Errorf("%s: workdir %q is not a directory in the rootfs", recipePath, workdir)
	}
	if appTree.IsDir(workdir) {
		return nil
	}
	return fmt.Errorf("%s: workdir %q is not a directory in the app", recipePath, workdir)
}

func checkMSYS2Command(appTree, dataTree *tree.Tree, placeholders oci.Placeholders, dirs []string, what, command string) error {
	if !strings.HasPrefix(command, "/") {
		if !strings.ContainsAny(command, `/\`) && !oci.IsPlaceholderPath(command) {
			for _, dir := range dirs {
				candidate := path.Join(dir, command)
				if appTree.IsFile(candidate) || appTree.IsFile(candidate+".exe") {
					return nil
				}
			}
		}
		return checkCommand(nil, appTree, placeholders, what, command)
	}
	clean := path.Clean(command)
	rel := strings.TrimPrefix(clean, "/")
	if strings.HasPrefix(clean, "/bin/") {
		rel = "usr/bin/" + strings.TrimPrefix(clean, "/bin/")
	}
	checkIn := func(t *tree.Tree, p string) bool {
		if t == nil {
			return false
		}
		if t.IsFile(p) {
			return true
		}
		if !strings.HasSuffix(strings.ToLower(p), ".exe") && t.IsFile(p+".exe") {
			return true
		}
		return false
	}
	if strings.HasPrefix(clean, "/etc/") || strings.HasPrefix(clean, "/var/") {
		if checkIn(dataTree, "posix/"+rel) {
			return nil
		}
	} else if checkIn(appTree, rel) {
		return nil
	}
	return fmt.Errorf("%s %q, which is not a file in the rootfs the stages produce", what, command)
}

// IsDockerfile reports whether path refers to a Dockerfile by filename convention.
func IsDockerfile(p string) bool {
	base := strings.ToLower(filepath.Base(p))
	return base == "dockerfile" || strings.HasPrefix(base, "dockerfile.") || strings.HasSuffix(base, ".dockerfile")
}

func compileDockerfileForBuild(ctx *context.Context, dockerfilePath string, data []byte) (*recipe.Recipe, error) {
	absPath, err := filepath.Abs(dockerfilePath)
	if err != nil {
		absPath = dockerfilePath
	}
	contextDir := filepath.Dir(absPath)
	res, err := dockerfile.CompileMSYS2(data, dockerfile.MSYS2Options{
		Context:    contextDir,
		Dockerfile: absPath,
		ResolveBase: func(base string) (dockerfile.MSYS2Base, error) {
			return resolveDockerfileMSYS2Base(ctx, base)
		},
	})
	if err != nil {
		return nil, err
	}
	for _, note := range res.Notes {
		ctx.Note("%s", note)
	}
	return res.Recipe, nil
}

func resolveDockerfileMSYS2Base(ctx *context.Context, base string) (dockerfile.MSYS2Base, error) {
	envRegistry := ""
	if ctx != nil && ctx.Env != nil {
		envRegistry = ctx.Env["QUASIDOCK_REGISTRY"]
	}
	lookup := func(refName string) (dockerfile.MSYS2Base, bool, error) {
		ref, err := ctx.Store.ResolveLocalImage(envRegistry, refName)
		if err != nil || ref == nil {
			return dockerfile.MSYS2Base{}, false, nil
		}
		img, err := ctx.Store.ReadImage(ref.ID, ref.Manifest)
		if err != nil {
			return dockerfile.MSYS2Base{}, false, err
		}
		if img.Config.Rootfs != oci.RootfsMSYS2 {
			return dockerfile.MSYS2Base{}, false, fmt.Errorf("image %q is not an MSYS2 rootfs image (rootfs=%q); direct Dockerfile builds require an MSYS2 rootfs base or scratch", refName, img.Config.Rootfs)
		}
		return dockerfile.MSYS2Base{
			Reference: fmt.Sprintf("%s@%s", img.Config.ID, ref.Manifest),
			Rootfs:    img.Config.Rootfs,
			Config:    img.Config,
		}, true, nil
	}

	if resolved, ok, err := lookup(base); err != nil {
		return dockerfile.MSYS2Base{}, err
	} else if ok {
		return resolved, nil
	}

	if ref, _, ok := dockerfile.PHPFamilyReference(base); ok {
		if resolved, found, err := lookup(ref); err != nil || found {
			return resolved, err
		}
		return dockerfile.MSYS2Base{}, fmt.Errorf("PHP family base %q is missing from the local store; pull %s first", base, ref)
	}
	// Never substitute the digest of another image for an explicit manifest.
	if strings.Contains(base, "@") {
		return dockerfile.MSYS2Base{}, fmt.Errorf("pinned base image %q not found in local store", base)
	}

	short := base
	tag := ""
	if colon := strings.LastIndexByte(short, ':'); colon >= 0 && !strings.Contains(short[colon:], "/") {
		tag = strings.ToLower(short[colon+1:])
		short = short[:colon]
	}
	if slash := strings.LastIndexByte(short, '/'); slash >= 0 {
		short = short[slash+1:]
	}
	lowerShort := strings.ToLower(short)

	if strings.Contains(base, "/") && (lowerShort == "php" || lowerShort == "composer") {
		return dockerfile.MSYS2Base{}, fmt.Errorf("base image %q not found in local store", base)
	}

	// Try direct <short>:<cleaned-tag> lookup after stripping common Linux distro suffixes
	// (e.g. docker.io/library/php:8.5-fpm-bookworm -> php:8.5-fpm, php:8.5-cli-alpine -> php:8.5-cli).
	cleanedTag := dockerfile.StripDistroTagSuffix(tag)
	if tag != "" {
		for _, candidateTag := range []string{tag, cleanedTag} {
			if candidateTag == "" {
				continue
			}
			refCandidate := lowerShort + ":" + candidateTag
			if resolved, ok, err := lookup(refCandidate); err != nil {
				return dockerfile.MSYS2Base{}, err
			} else if ok {
				if !strings.EqualFold(refCandidate, base) {
					resolved.Note = fmt.Sprintf("note: mapping FROM %s to local MSYS2 rootfs %s %s", base, resolved.Config.ID, resolved.Config.Version)
				}
				return resolved, nil
			}
		}
	}

	switch lowerShort {
	case "msys2-base":
		if resolved, ok, err := lookup("msys2:base"); err == nil && ok {
			resolved.Note = fmt.Sprintf("note: mapping FROM %s to local MSYS2 rootfs %s %s", base, resolved.Config.ID, resolved.Config.Version)
			return resolved, nil
		}
	case "msys2-minimal":
		if resolved, ok, err := lookup("msys2:minimal"); err == nil && ok {
			resolved.Note = fmt.Sprintf("note: mapping FROM %s to local MSYS2 rootfs %s %s", base, resolved.Config.ID, resolved.Config.Version)
			return resolved, nil
		}
	case "msys2-devel":
		if resolved, ok, err := lookup("msys2:devel"); err == nil && ok {
			resolved.Note = fmt.Sprintf("note: mapping FROM %s to local MSYS2 rootfs %s %s", base, resolved.Config.ID, resolved.Config.Version)
			return resolved, nil
		}
	case "ubuntu", "debian", "alpine", "archlinux", "fedora", "rockylinux", "almalinux", "bash", "busybox":
		for _, candidate := range []string{"msys2:base", "msys2:minimal", "msys2-base", "msys2-minimal"} {
			if resolved, ok, err := lookup(candidate); err == nil && ok {
				resolved.Note = fmt.Sprintf("note: mapping FROM %s to local MSYS2 rootfs %s %s", base, resolved.Config.ID, resolved.Config.Version)
				return resolved, nil
			}
		}

	}

	return dockerfile.MSYS2Base{}, fmt.Errorf("base image %q not found in local store (build recipes/msys2/base.json or recipes/msys2/minimal.json first)", base)
}

func (b *BuildRoot) runMSYS2Commands(ctx *context.Context, m recipe.Stage, step string, warnOnly bool, systemRoot string, recipePaths []string) error {
	prefix := filepath.Join(b.path, "prefix")
	if err := os.MkdirAll(prefix, 0o755); err != nil {
		return err
	}
	realPrefix, err := mounts.CanonicalPath(prefix)
	if err != nil {
		return fmt.Errorf("stage %s: resolving MSYS2 build prefix: %w", m.Name, err)
	}
	bashExe := filepath.Join(realPrefix, "usr", "bin", "bash.exe")
	if !store.Exists(bashExe) {
		bashExe = filepath.Join(realPrefix, "usr", "bin", "sh.exe")
		if !store.Exists(bashExe) {
			return fmt.Errorf("stage %s: shell \"msys2\" requires /usr/bin/bash.exe or /usr/bin/sh.exe in the build prefix", m.Name)
		}
	}

	buildTmp := filepath.Join(b.path, "msys-tmp")
	buildHome := filepath.Join(b.path, "msys-home")
	for _, dir := range []string{
		buildTmp,
		buildHome,
		filepath.Join(realPrefix, "etc"),
		filepath.Join(realPrefix, "var"),
		filepath.Join(realPrefix, "tmp"),
		filepath.Join(realPrefix, "home", "user"),
		filepath.Join(realPrefix, "dev", "shm"),
		filepath.Join(realPrefix, "dev", "mqueue"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	realTmp, err := mounts.CanonicalPath(buildTmp)
	if err != nil {
		realTmp = buildTmp
	}
	realHome, err := mounts.CanonicalPath(buildHome)
	if err != nil {
		realHome = buildHome
	}

	escape := func(p string) string {
		return strings.ReplaceAll(filepath.ToSlash(filepath.Clean(p)), " ", `\040`)
	}
	fstab := fmt.Sprintf("# generated by quasidock build\n"+
		"none / cygdrive binary,posix=0,noacl 0 0\n"+
		"%s / ntfs override,binary,posix=0,noacl 0 0\n"+
		"%s /usr/bin ntfs binary,posix=0,noacl 0 0\n"+
		"%s /bin ntfs binary,posix=0,noacl 0 0\n"+
		"%s /tmp ntfs binary,posix=0,noacl 0 0\n"+
		"%s /home/user ntfs binary,posix=0,noacl 0 0\n",
		escape(realPrefix),
		escape(filepath.Join(realPrefix, "usr", "bin")),
		escape(filepath.Join(realPrefix, "usr", "bin")),
		escape(realTmp),
		escape(realHome),
	)
	if err := os.WriteFile(filepath.Join(realPrefix, "etc", "fstab"), []byte(fstab), 0o644); err != nil {
		return fmt.Errorf("stage %s: writing build fstab: %w", m.Name, err)
	}
	nssPath := filepath.Join(realPrefix, "etc", "nsswitch.conf")
	existingNss, _ := os.ReadFile(nssPath)
	if err := os.WriteFile(nssPath, NormalizeNsswitchConf(existingNss), 0o644); err != nil {
		return fmt.Errorf("stage %s: writing build nsswitch.conf: %w", m.Name, err)
	}

	var pathDirs []string
	seenPath := map[string]bool{}
	addPath := func(dir string) {
		clean := filepath.Clean(dir)
		key := strings.ToLower(clean)
		if !seenPath[key] {
			seenPath[key] = true
			pathDirs = append(pathDirs, clean)
		}
	}
	for _, rp := range recipePaths {
		rel := strings.Trim(strings.ReplaceAll(rp, `\`, "/"), "/")
		if rel != "" && rel != "." && !strings.EqualFold(rel, "usr/bin") {
			addPath(filepath.Join(realPrefix, filepath.FromSlash(rel)))
		}
	}
	for _, sub := range []string{"clang64/bin", "ucrt64/bin", "mingw64/bin", "usr/local/bin", "usr/bin"} {
		addPath(filepath.Join(realPrefix, filepath.FromSlash(sub)))
	}
	for _, d := range b.pathDirs {
		addPath(d)
	}

	vars := append([]environment.Var(nil), b.toolVars...)
	environment.Set(&vars, "MSYS2_PATH_TYPE", "inherit")
	environment.Set(&vars, "CHERE_INVOKING", "1")
	environment.Set(&vars, "SOURCE_DATE_EPOCH", sourceDateEpoch)
	environment.Set(&vars, "QUASIDOCK_BUILD", "1")
	if step == stepBuild && !m.Network {
		for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
			environment.Set(&vars, name, "http://127.0.0.1:9")
		}
		environment.Set(&vars, "NO_PROXY", "")
	}
	placeholders := oci.Placeholders{App: realPrefix}
	if oci.UsesRoots(m.Env, nil) {
		placeholders.Roots, err = roots.File(ctx.Store)
		if err != nil {
			return fmt.Errorf("stage %s: loading trusted roots: %w", m.Name, err)
		}
		placeholders.Roots = rootfs.CygdrivePath(placeholders.Roots)
	}
	if err := environment.Expand(&vars, placeholders, m.Env); err != nil {
		return err
	}

	profile := b.profile
	profile.Home = realHome
	profile.Temp = realTmp

	envBuilt, err := environment.Build(ctx.Env, environment.Spec{
		ID:         b.id,
		Profile:    profile,
		Path:       pathDirs,
		SystemRoot: systemRoot,
		Vars:       vars,
		Proxies:    m.Network || step == stepVendor,
	})
	if err != nil {
		return err
	}
	envBlock, err := environment.EncodeBlock(envBuilt)
	if err != nil {
		return err
	}

	cwd := realPrefix
	if m.Vendor != nil {
		cwd = b.vendorDir(m)
	}
	if step != stepVendor && m.Workdir != "" && m.Workdir != "/" && m.Workdir != "." {
		rel := strings.TrimPrefix(path.Clean(strings.ReplaceAll(m.Workdir, `\`, "/")), "/")
		if rel != "" && rel != "." {
			cwd = filepath.Join(realPrefix, filepath.FromSlash(rel))
		}
	}
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		return fmt.Errorf("stage %s: creating workdir %s: %w", m.Name, m.Workdir, err)
	}

	commands := m.Build
	if step == stepVendor && m.Vendor != nil {
		commands = m.Vendor.Commands
	}
	label := ""
	if step == stepVendor {
		label = " vendor"
	}

	for n, command := range commands {
		ctx.Note("[%s%s %d/%d] %s", m.Name, label, n+1, len(commands), command)
		start := ctx.Now()
		code, err := process.Spawn(process.SpawnSpec{
			Exe:         bashExe,
			CommandLine: process.BuildCommandLine(bashExe, []string{"-c", command}),
			Cwd:         cwd,
			EnvBlock:    envBlock,
		})
		if err != nil {
			return err
		}
		took := ctx.Since(start)
		if took.Milliseconds() >= 1000 {
			ctx.Note("[%s%s %d/%d] took %s", m.Name, label, n+1, len(commands), took)
		}
		if code != 0 {
			if warnOnly {
				ctx.Note("warning: module %s: %s command %d exited with code %d", m.Name, step, n+1, code)
				return fmt.Errorf("command failed with code %d", code)
			}
			return fmt.Errorf("module %s: %s command %d exited with code %d:\n  %s", m.Name, step, n+1, code, command)
		}
	}
	return nil
}

// cleanMSYS2BuildPrefix removes temporary build-time fstab, host mtab, and
// ephemeral Cygwin socket files, and materializes Cygwin !<symlink> files into
// plain copies before capturing the final image tree.
func cleanMSYS2BuildPrefix(prefix string) error {
	_ = win32.UnlinkFile(filepath.Join(prefix, "etc", "fstab"))
	_ = win32.UnlinkFile(filepath.Join(prefix, "etc", "mtab"))

	symlinks := map[string]string{} // lower rel POSIX path -> target
	origRel := map[string]string{}  // lower rel POSIX path -> original rel POSIX path

	err := filepath.WalkDir(prefix, func(full string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		attrs, err := win32.GetFileAttributes(full)
		if err != nil || attrs&win32.FILE_ATTRIBUTE_SYSTEM == 0 {
			return nil
		}
		data, err := os.ReadFile(full)
		if err != nil {
			return nil
		}
		if bytes.HasPrefix(data, []byte("!<socket >")) {
			_ = win32.UnlinkFile(full)
			return nil
		}
		if target, ok := parseCygwinSymlink(data); ok {
			rel, relErr := filepath.Rel(prefix, full)
			if relErr != nil {
				return relErr
			}
			relSlash := filepath.ToSlash(rel)
			// Virtual /proc or /dev symlink targets (such as /dev/fd -> /proc/self/fd)
			// cannot be materialized into static image layers and are served by Cygwin's
			// virtual /dev and /proc mounts at runtime.
			if strings.HasPrefix(target, "/proc/") || strings.HasPrefix(target, "/dev/") {
				_ = win32.UnlinkFile(full)
				return nil
			}
			key := strings.ToLower(relSlash)
			symlinks[key] = target
			origRel[key] = relSlash
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(symlinks) == 0 {
		return nil
	}

	keys := make([]string, 0, len(symlinks))
	for k := range symlinks {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	resolveTarget := func(startKey string) (string, fs.FileInfo, error) {
		currKey := startKey
		for hop := 0; hop < 64; hop++ {
			target := symlinks[currKey]
			resolvedRel, ok := resolvePrefixSymlinkPath(origRel[currKey], target)
			if !ok {
				return "", nil, fmt.Errorf("invalid symlink target %q", target)
			}
			nextKey := strings.ToLower(resolvedRel)
			if _, isLink := symlinks[nextKey]; isLink {
				currKey = nextKey
				continue
			}
			if !strings.HasSuffix(nextKey, ".exe") {
				if _, isLink := symlinks[nextKey+".exe"]; isLink {
					currKey = nextKey + ".exe"
					continue
				}
			}
			candidate := filepath.Join(prefix, filepath.FromSlash(resolvedRel))
			if info, statErr := os.Stat(candidate); statErr == nil {
				return candidate, info, nil
			}
			if !strings.HasSuffix(nextKey, ".exe") {
				exeCandidate := candidate + ".exe"
				if info, statErr := os.Stat(exeCandidate); statErr == nil {
					return exeCandidate, info, nil
				}
			}
			return "", nil, fmt.Errorf("dangling symlink target %q", target)
		}
		return "", nil, fmt.Errorf("symlink loop")
	}

	// Materialize file symlinks first so directory copies see regular files.
	type dirCopy struct {
		linkPath   string
		targetPath string
		rel        string
		targetRel  string
	}
	var dirCopies []dirCopy
	for _, key := range keys {
		linkRel := origRel[key]
		linkFull := filepath.Join(prefix, filepath.FromSlash(linkRel))
		targetFull, info, err := resolveTarget(key)
		if err != nil {
			return fmt.Errorf("MSYS2 build prefix symlink %s -> %s: %w", linkRel, symlinks[key], err)
		}
		if info.IsDir() {
			tRel, _ := filepath.Rel(prefix, targetFull)
			dirCopies = append(dirCopies, dirCopy{
				linkPath:   linkFull,
				targetPath: targetFull,
				rel:        linkRel,
				targetRel:  filepath.ToSlash(tRel),
			})
			continue
		}
		if err := win32.UnlinkFile(linkFull); err != nil {
			return fmt.Errorf("removing MSYS2 symlink %s: %w", linkRel, err)
		}
		if err := copyPlainFile(targetFull, linkFull); err != nil {
			return fmt.Errorf("materializing MSYS2 symlink %s -> %s: %w", linkRel, symlinks[key], err)
		}
	}
	for _, dc := range dirCopies {
		linkLow := strings.ToLower(dc.rel)
		targetLow := strings.ToLower(dc.targetRel)
		if linkLow == targetLow || strings.HasPrefix(linkLow+"/", targetLow+"/") {
			return fmt.Errorf("MSYS2 build prefix recursive directory symlink %s -> %s", dc.rel, dc.targetRel)
		}
		if err := win32.UnlinkFile(dc.linkPath); err != nil {
			return fmt.Errorf("removing MSYS2 directory symlink %s: %w", dc.rel, err)
		}
		if err := copyPlainDir(dc.targetPath, dc.linkPath); err != nil {
			return fmt.Errorf("materializing MSYS2 directory symlink %s -> %s: %w", dc.rel, dc.targetRel, err)
		}
	}
	return nil
}

func parseCygwinSymlink(data []byte) (string, bool) {
	const prefix = "!<symlink>"
	if !bytes.HasPrefix(data, []byte(prefix)) {
		return "", false
	}
	rest := data[len(prefix):]
	if len(rest) >= 2 && rest[0] == 0xff && rest[1] == 0xfe {
		raw := rest[2:]
		u16 := make([]uint16, 0, len(raw)/2)
		for i := 0; i+1 < len(raw); i += 2 {
			v := binary.LittleEndian.Uint16(raw[i : i+2])
			if v == 0 {
				break
			}
			u16 = append(u16, v)
		}
		return string(utf16.Decode(u16)), true
	}
	if idx := bytes.IndexByte(rest, 0); idx >= 0 {
		rest = rest[:idx]
	}
	return string(rest), true
}

func resolvePrefixSymlinkPath(linkRel, target string) (string, bool) {
	if target == "" || strings.Contains(target, ":") || strings.ContainsRune(target, '\\') {
		return "", false
	}
	var parts []string
	if target[0] == '/' {
		clean := path.Clean(target)
		if clean == "/bin" || strings.HasPrefix(clean, "/bin/") {
			clean = "/usr/bin" + strings.TrimPrefix(clean, "/bin")
		}
		target = clean
	} else {
		parts = strings.Split(tree.NormalizePath(linkRel), "/")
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

func copyPlainFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dst)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(dst)
		return closeErr
	}
	return nil
}

func copyPlainDir(srcDir, dstDir string) error {
	return filepath.WalkDir(srcDir, func(full string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcDir, full)
		if err != nil {
			return err
		}
		target := filepath.Join(dstDir, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return copyPlainFile(full, target)
	})
}
