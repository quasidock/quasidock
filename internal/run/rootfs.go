package run

import (
	"bytes"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/quasidock/quasidock/internal/acl"
	"github.com/quasidock/quasidock/internal/environment"
	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/rootfs"
)

func buildRootfsMountTable(containerDir, deployDir, dataDir string, containerMounts []mounts.Mount) (*rootfs.MountTable, error) {
	return buildRootfsMountTableWithRoot(filepath.Join(containerDir, "root"), deployDir, dataDir, containerMounts)
}

func buildRootfsMountTableWithRoot(rootDir, deployDir, dataDir string, containerMounts []mounts.Mount) (*rootfs.MountTable, error) {
	var volMounts []rootfs.VolumeMount
	fileParents := make(map[string]bool)
	for _, m := range containerMounts {
		if m.Type == "npipe" {
			continue
		}
		pt := m.POSIXTarget
		if m.Type == "bind" && !m.RW {
			parent := path.Dir(pt)
			key := strings.ToLower(parent)
			if !fileParents[key] {
				volMounts = append(volMounts, rootfs.VolumeMount{Source: fileMountDir(filepath.Dir(dataDir), pt), POSIXTarget: parent})
				fileParents[key] = true
			}
			continue
		}
		if pt == "" {
			if rel, err := filepath.Rel(dataDir, m.Destination); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
				if derived, ok := rootfs.POSIXTargetForDataTarget("${data}/" + filepath.ToSlash(rel)); ok {
					pt = derived
				}
			}
		}
		if pt != "" {
			volMounts = append(volMounts, rootfs.VolumeMount{
				Source:      m.Source,
				POSIXTarget: pt,
			})
		}
	}
	return rootfs.BuildMountTable(deployDir, rootDir, dataDir, volMounts)
}

// msys2AppPath rewrites any deploy\usr\bin entries to root\usr\bin and ensures
// root\usr\bin is present after native toolchain entries (such as clang64\bin).
func msys2AppPath(table *rootfs.MountTable, appPath []string) []string {
	out := make([]string, 0, len(appPath)+1)
	seen := make(map[string]bool, len(appPath)+1)
	rootUsrBin := filepath.Clean(table.RootUsrBin())
	add := func(dir string) {
		if dir == "" {
			return
		}
		rewritten := filepath.Clean(table.RewriteUsrBin(dir))
		key := strings.ToLower(rewritten)
		if !seen[key] {
			seen[key] = true
			out = append(out, rewritten)
		}
	}
	for _, dir := range appPath {
		add(dir)
	}
	add(rootUsrBin)
	return out
}

// findPOSIXCommand translates an absolute POSIX path through the mount table
// and resolves executable extensions (such as /bin/sh -> root\usr\bin\sh.exe).
func findPOSIXCommand(table *rootfs.MountTable, posixPath string) (string, bool) {
	winPath, ok := table.TranslatePOSIX(posixPath)
	if !ok {
		return "", false
	}
	for _, ext := range commandExtensions(winPath, true) {
		candidate := winPath + ext
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return table.RewriteUsrBin(candidate), true
		}
	}
	return "", false
}

// resolveShebang checks whether exe is a POSIX #! script inside a rootfs container
// and, if so, resolves its interpreter through the mount table so Win32
// CreateProcessW can launch it.
func resolveShebang(table *rootfs.MountTable, exe string, args []string) (string, []string, bool) {
	if table == nil {
		return "", nil, false
	}
	ext := strings.ToLower(filepath.Ext(exe))
	if ext == ".exe" || ext == ".com" || ext == ".bat" || ext == ".cmd" {
		return "", nil, false
	}
	f, err := os.Open(exe)
	if err != nil {
		return "", nil, false
	}
	var buf [512]byte
	n, _ := f.Read(buf[:])
	_ = f.Close()
	if n < 3 || buf[0] != '#' || buf[1] != '!' {
		return "", nil, false
	}
	line := buf[2:n]
	if idx := bytes.IndexByte(line, '\n'); idx >= 0 {
		line = line[:idx]
	}
	text := strings.TrimSpace(strings.TrimSuffix(string(line), "\r"))
	if text == "" {
		return "", nil, false
	}
	interp, optArg, hasArg := strings.Cut(text, " ")
	if !hasArg {
		interp, optArg, hasArg = strings.Cut(text, "\t")
	}
	interp = strings.TrimSpace(interp)
	optArg = strings.TrimSpace(optArg)
	if !strings.HasPrefix(interp, "/") {
		return "", nil, false
	}
	interpExe, ok := findPOSIXCommand(table, interp)
	if !ok {
		return "", nil, false
	}
	scriptPath := winToPOSIXPath(table, exe)
	newArgs := make([]string, 0, len(args)+2)
	if hasArg && optArg != "" {
		newArgs = append(newArgs, optArg)
	}
	newArgs = append(newArgs, scriptPath)
	newArgs = append(newArgs, args...)
	return interpExe, newArgs, true
}

func winToPOSIXPath(table *rootfs.MountTable, winPath string) string {
	clean := filepath.Clean(winPath)
	bestLen := -1
	bestPOSIX := ""
	for _, e := range table.Entries {
		src := filepath.Clean(e.Source)
		if strings.EqualFold(clean, src) {
			if len(src) > bestLen {
				bestLen = len(src)
				bestPOSIX = e.Target
			}
			continue
		}
		prefix := src + string(filepath.Separator)
		if len(clean) > len(prefix) && strings.EqualFold(clean[:len(prefix)], prefix) {
			if len(src) > bestLen {
				bestLen = len(src)
				rel := filepath.ToSlash(clean[len(prefix):])
				if e.Target == "/" {
					bestPOSIX = "/" + rel
				} else {
					bestPOSIX = path.Join(e.Target, rel)
				}
			}
		}
	}
	if bestPOSIX != "" {
		return bestPOSIX
	}
	return filepath.ToSlash(clean)
}

func removeExecUserRoots(containerDir string) {
	dir := filepath.Join(containerDir, "root-u")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			bin := filepath.Join(dir, entry.Name(), "usr", "bin")
			_ = acl.Unprotect(bin)
			_ = acl.AllowDeleteChildren(bin)
		}
	}
	_ = mounts.RemoveTree(dir)
}

func applyIdentityEnv(env *[]environment.Var, user rootfs.ResolvedUser, table *rootfs.MountTable, backend rootfs.IdentityBackend, clearUnnamed bool) {
	if backend == nil {
		backend = rootfs.DefaultIdentityBackend()
	}
	if clearUnnamed && user.Name == "" {
		kept := (*env)[:0]
		for _, kv := range *env {
			if strings.EqualFold(kv.Name, "USER") || strings.EqualFold(kv.Name, "LOGNAME") {
				continue
			}
			kept = append(kept, kv)
		}
		*env = kept
	}
	vars := backend.EnvVars(user, table)
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		environment.Set(env, k, vars[k])
	}
}

func rewriteEnvUsrBinPath(env *[]environment.Var, oldUsrBin, newUsrBin string) {
	cleanOld := filepath.Clean(oldUsrBin)
	cleanNew := filepath.Clean(newUsrBin)
	if strings.EqualFold(cleanOld, cleanNew) {
		return
	}
	for i := range *env {
		if !strings.EqualFold((*env)[i].Name, "PATH") {
			continue
		}
		parts := filepath.SplitList((*env)[i].Value)
		changed := false
		for j, p := range parts {
			if strings.EqualFold(filepath.Clean(p), cleanOld) {
				parts[j] = cleanNew
				changed = true
			}
		}
		if changed {
			(*env)[i].Value = strings.Join(parts, string(os.PathListSeparator))
		}
		return
	}
}
