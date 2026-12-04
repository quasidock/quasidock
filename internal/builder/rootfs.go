package builder

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/dockerfile"
	"github.com/quasidock/quasidock/internal/environment"
	"github.com/quasidock/quasidock/internal/format"
	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/process"
	"github.com/quasidock/quasidock/internal/recipe"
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

func checkMSYS2Command(appTree, dataTree *tree.Tree, placeholders oci.Placeholders, what, command string) error {
	if !strings.HasPrefix(command, "/") {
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

	short := base
	if at := strings.IndexByte(short, '@'); at >= 0 {
		short = short[:at]
	}
	if colon := strings.LastIndexByte(short, ':'); colon >= 0 && !strings.Contains(short[colon:], "/") {
		short = short[:colon]
	}
	if slash := strings.LastIndexByte(short, '/'); slash >= 0 {
		short = short[slash+1:]
	}
	switch strings.ToLower(short) {
	case "ubuntu", "debian", "alpine", "archlinux", "fedora", "rockylinux", "almalinux", "bash", "busybox":
		for _, candidate := range []string{"msys2-base", "msys2-minimal"} {
			if resolved, ok, err := lookup(candidate); err == nil && ok {
				resolved.Note = fmt.Sprintf("note: mapping FROM %s to local MSYS2 rootfs %s %s", base, resolved.Config.ID, resolved.Config.Version)
				return resolved, nil
			}
		}
	}

	return dockerfile.MSYS2Base{}, fmt.Errorf("base image %q not found in local store (build run-msys2/recipes/msys2-base.json or run-msys2/recipes/msys2-minimal.json first)", base)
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
	if err := environment.Expand(&vars, oci.Placeholders{App: realPrefix, Data: ""}, m.Env); err != nil {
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
		Proxies:    m.Network,
	})
	if err != nil {
		return err
	}
	envBlock, err := environment.EncodeBlock(envBuilt)
	if err != nil {
		return err
	}

	cwd := realPrefix
	if m.Workdir != "" && m.Workdir != "/" && m.Workdir != "." {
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

// cleanMSYS2BuildPrefix removes temporary build-time fstab and ephemeral Cygwin
// socket files (such as gpg-agent sockets) before capturing the final image tree.
func cleanMSYS2BuildPrefix(prefix string) error {
	_ = win32.UnlinkFile(filepath.Join(prefix, "etc", "fstab"))
	return filepath.WalkDir(prefix, func(full string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		attrs, err := win32.GetFileAttributes(full)
		if err != nil || attrs&win32.FILE_ATTRIBUTE_SYSTEM == 0 {
			return nil
		}
		f, err := os.Open(full)
		if err != nil {
			return nil
		}
		var head [16]byte
		n, _ := f.Read(head[:])
		_ = f.Close()
		if bytes.HasPrefix(head[:n], []byte("!<socket >")) {
			_ = win32.UnlinkFile(full)
		}
		return nil
	})
}
