package rootfs

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/quasidock/quasidock/internal/mounts"
)

// CygdrivePath expresses a host path under the "/" cygdrive prefix used in
// both build and container mount tables. POSIX programs can open this path
// without interpreting a Windows drive letter as a URI scheme.
func CygdrivePath(hostPath string) string {
	p := filepath.ToSlash(hostPath)
	if strings.HasPrefix(p, "//?/UNC/") {
		return "//" + strings.TrimPrefix(p, "//?/UNC/")
	}
	p = strings.TrimPrefix(p, "//?/")
	if len(p) >= 3 && p[1:3] == ":/" {
		return "/" + strings.ToLower(p[:1]) + p[2:]
	}
	return p
}

// MaxMounts is Cygwin/MSYS2's hard mount table limit (excluding cygdrive).
// Entries past 64 are silently dropped by the runtime, so quasidock enforces
// the limit at both create and start time.
const MaxMounts = 64

// FixedMountCount is the number of non-cygdrive fixed mount lines in fstab:
// /, /usr/bin, /bin, /etc, /var, /root, /tmp, /home, /home/user, /dev/shm, /dev/mqueue.
const FixedMountCount = 11

// MountEntry represents one non-cygdrive line in root/etc/fstab.
type MountEntry struct {
	Source   string // Windows absolute path
	Target   string // Clean POSIX path (e.g. "/", "/var/lib/db")
	Override bool
}

// VolumeMount describes a container volume/bind mount participating in the POSIX mount table.
type VolumeMount struct {
	Source      string // Host/volume Windows directory
	POSIXTarget string // Clean POSIX mount point (e.g. "/var/lib/db" or "/home/user/sub")
}

// MountTable holds the ordered fstab entries and helper metadata for one container start.
type MountTable struct {
	DeployDir         string
	RootDir           string
	DataDir           string
	Entries           []MountEntry
	MissingParentDirs []string // Windows directories under data\posix to create before start
}

var replaceableFixedTargets = map[string]bool{
	"/etc":       true,
	"/var":       true,
	"/root":      true,
	"/tmp":       true,
	"/home/user": true,
}

var forbiddenExactTargets = map[string]bool{
	"/":     true,
	"/home": true,
}

var forbiddenPrefixTargets = []string{
	"/usr/bin",
	"/bin",
	"/proc",
	"/dev",
}

// NormalizePOSIXTarget validates an absolute POSIX volume target and maps it to
// its normalized ${data}-relative representation so DataExclusions, commit, and
// diff work unchanged.
func NormalizePOSIXTarget(target string) (posixPath, dataTarget string, err error) {
	if target == "" || target[0] != '/' {
		return "", "", fmt.Errorf("POSIX mount target must start with '/': %q", target)
	}
	if strings.ContainsAny(target, "\\\x00") {
		return "", "", fmt.Errorf("invalid POSIX mount target %q", target)
	}
	for _, r := range target {
		if unicode.IsSpace(r) {
			return "", "", fmt.Errorf("POSIX mount target must not contain whitespace: %q", target)
		}
	}
	for _, seg := range strings.Split(target, "/") {
		if seg == ".." {
			return "", "", fmt.Errorf("POSIX mount target must not contain '..': %q", target)
		}
		if seg != "" && seg != "." {
			if err := mounts.ValidateComponent(seg); err != nil {
				return "", "", fmt.Errorf("invalid POSIX mount target %q: %w", target, err)
			}
		}
	}
	clean := path.Clean(target)
	if forbiddenExactTargets[clean] {
		return "", "", fmt.Errorf("cannot mount over %s in a rootfs container", clean)
	}
	for _, prefix := range forbiddenPrefixTargets {
		if clean == prefix || strings.HasPrefix(clean, prefix+"/") {
			return "", "", fmt.Errorf("cannot mount under %s in a rootfs container", prefix)
		}
	}
	if clean == "/home/user" {
		return clean, "${data}/home", nil
	}
	if strings.HasPrefix(clean, "/home/user/") {
		return clean, "${data}/home/" + strings.TrimPrefix(clean, "/home/user/"), nil
	}
	return clean, "${data}/posix/" + strings.TrimPrefix(clean, "/"), nil
}

// POSIXTargetForDataTarget derives the POSIX mount path for an existing ${data}/...
// mount target if it maps into the container's POSIX view.
func POSIXTargetForDataTarget(dataTarget string) (string, bool) {
	t := strings.ReplaceAll(dataTarget, `\`, "/")
	if t == "${data}/home" {
		return "/home/user", true
	}
	if strings.HasPrefix(t, "${data}/home/") {
		return "/home/user/" + strings.TrimPrefix(t, "${data}/home/"), true
	}
	if strings.HasPrefix(t, "${data}/posix/") {
		return "/" + strings.TrimPrefix(t, "${data}/posix/"), true
	}
	return "", false
}

// NormalizeCreateMounts validates and normalizes mount specs at container creation time
// for a rootfs container, checking rejected targets and the static 64-entry budget.
func NormalizeCreateMounts(specs []mounts.Spec) ([]mounts.Spec, error) {
	out := make([]mounts.Spec, len(specs))
	copy(out, specs)

	entries := FixedMountCount
	seenPOSIX := map[string]bool{}
	fileParents := map[string]bool{}
	for i := range out {
		s := &out[i]
		if s.Type == "npipe" {
			continue
		}
		if s.ReadOnly && strings.HasPrefix(s.Target, "/") {
			parent, name := path.Split(s.Target)
			if err := mounts.ValidateComponent(name); err != nil {
				return nil, err
			}
			posixParent, dataParent, err := NormalizePOSIXTarget(parent)
			if err != nil {
				return nil, err
			}
			s.POSIXTarget = path.Join(posixParent, name)
			s.Target = dataParent + "/" + name
		} else if strings.HasPrefix(s.Target, "/") {
			posixPath, dataTarget, err := NormalizePOSIXTarget(s.Target)
			if err != nil {
				return nil, err
			}
			s.POSIXTarget = posixPath
			s.Target = dataTarget
		} else {
			norm, err := mounts.NormalizeTarget(s.Target)
			if err != nil {
				return nil, err
			}
			if norm == "${data}" {
				return nil, errors.New("cannot mount over ${data} in a rootfs container (it would hide data/posix)")
			}
			if norm == "${data}/posix" || strings.HasPrefix(norm, "${data}/posix/") {
				posixPath, _, err := NormalizePOSIXTarget("/" + strings.TrimPrefix(norm, "${data}/posix/"))
				if norm == "${data}/posix" {
					return nil, errors.New("cannot mount over ${data}/posix in a rootfs container")
				}
				if err != nil {
					return nil, err
				}
				s.POSIXTarget = posixPath
			}
			s.Target = norm
		}

		posixTarget := s.POSIXTarget
		if posixTarget == "" {
			if derived, ok := POSIXTargetForDataTarget(s.Target); ok {
				posixTarget = derived
			}
		}
		if posixTarget != "" {
			lower := strings.ToLower(posixTarget)
			if seenPOSIX[lower] {
				return nil, fmt.Errorf("duplicate mount target %q", posixTarget)
			}
			seenPOSIX[lower] = true
			if s.ReadOnly {
				parent := path.Dir(lower)
				if !fileParents[parent] {
					entries++
					fileParents[parent] = true
				}
			} else if !replaceableFixedTargets[lower] {
				entries++
			}
		}
	}
	if entries > MaxMounts {
		return nil, fmt.Errorf("too many mounts for MSYS2 rootfs: %d exceeds the 64-entry fstab limit (max %d extra volumes)", entries, MaxMounts-FixedMountCount)
	}
	if err := mounts.ValidateTargets(out); err != nil {
		return nil, err
	}
	return out, nil
}

// BuildMountTable constructs the complete fstab mount table for a container start,
// including missing-parent mounts for POSIX targets absent from the deployed image.
func BuildMountTable(deployDir, rootDir, dataDir string, volumeMounts []VolumeMount) (*MountTable, error) {
	deployDir = filepath.Clean(deployDir)
	rootDir = filepath.Clean(rootDir)
	dataDir = filepath.Clean(dataDir)
	posixData := filepath.Join(dataDir, "posix")
	rootUsrBin := filepath.Join(rootDir, "usr", "bin")

	fixed := []MountEntry{
		{Source: deployDir, Target: "/", Override: true},
		{Source: rootUsrBin, Target: "/usr/bin"},
		{Source: rootUsrBin, Target: "/bin"},
		{Source: filepath.Join(posixData, "etc"), Target: "/etc"},
		{Source: filepath.Join(posixData, "var"), Target: "/var"},
		{Source: filepath.Join(posixData, "root"), Target: "/root"},
		{Source: filepath.Join(posixData, "tmp"), Target: "/tmp"},
		{Source: filepath.Join(posixData, "home"), Target: "/home"},
		{Source: filepath.Join(dataDir, "home"), Target: "/home/user"},
		{Source: filepath.Join(posixData, "dev", "shm"), Target: "/dev/shm"},
		{Source: filepath.Join(posixData, "dev", "mqueue"), Target: "/dev/mqueue"},
	}

	sorted := append([]VolumeMount(nil), volumeMounts...)
	sort.Slice(sorted, func(i, j int) bool {
		return strings.ToLower(sorted[i].POSIXTarget) < strings.ToLower(sorted[j].POSIXTarget)
	})

	// Replace fixed writable targets if explicitly mounted over.
	var extraVolumes []VolumeMount
	for _, vm := range sorted {
		clean := path.Clean(vm.POSIXTarget)
		if clean == "" || clean[0] != '/' {
			continue
		}
		replaced := false
		for i := range fixed {
			if strings.EqualFold(fixed[i].Target, clean) && replaceableFixedTargets[strings.ToLower(clean)] {
				fixed[i].Source = filepath.Clean(vm.Source)
				replaced = true
				break
			}
		}
		if !replaced {
			extraVolumes = append(extraVolumes, VolumeMount{Source: filepath.Clean(vm.Source), POSIXTarget: clean})
		}
	}

	entries := make([]MountEntry, 0, len(fixed)+len(extraVolumes))
	entries = append(entries, fixed...)

	mountedTargets := map[string]bool{}
	for _, e := range entries {
		mountedTargets[strings.ToLower(e.Target)] = true
	}

	var missingParents []string
	seenParentDirs := map[string]bool{}
	addParentDir := func(p string) {
		key := strings.ToLower(p)
		if !seenParentDirs[key] {
			seenParentDirs[key] = true
			missingParents = append(missingParents, p)
		}
	}

	// For each extra POSIX volume mount, ensure parents exist in data\posix.
	// If the volume lives outside the already-mounted writable subtrees
	// (/etc, /var, /tmp, /home) and an ancestor directory is absent from the
	// deployed image, add one mount for the shallowest missing ancestor so
	// readdir, find, and mkdir -p work across it.
	for _, vm := range extraVolumes {
		parent := path.Dir(vm.POSIXTarget)
		if parent == "/" || parent == "." {
			entries = append(entries, MountEntry{Source: vm.Source, Target: vm.POSIXTarget})
			mountedTargets[strings.ToLower(vm.POSIXTarget)] = true
			continue
		}

		// Collect ancestors top-down: e.g. for /srv/app/data -> ["/srv", "/srv/app"].
		var ancestors []string
		for cur := parent; cur != "/" && cur != "."; cur = path.Dir(cur) {
			ancestors = append(ancestors, cur)
		}
		for i, j := 0, len(ancestors)-1; i < j; i, j = i+1, j-1 {
			ancestors[i], ancestors[j] = ancestors[j], ancestors[i]
		}

		underWritableFixed := strings.HasPrefix(vm.POSIXTarget, "/etc/") ||
			strings.HasPrefix(vm.POSIXTarget, "/var/") ||
			strings.HasPrefix(vm.POSIXTarget, "/root/") ||
			strings.HasPrefix(vm.POSIXTarget, "/tmp/") ||
			strings.HasPrefix(vm.POSIXTarget, "/home/user/")

		if strings.HasPrefix(vm.POSIXTarget, "/home/user/") {
			relParent := strings.TrimPrefix(parent, "/home/user")
			relParent = strings.TrimPrefix(relParent, "/")
			if relParent != "" {
				addParentDir(filepath.Join(dataDir, "home", filepath.FromSlash(relParent)))
			}
		} else {
			addParentDir(filepath.Join(posixData, filepath.FromSlash(strings.TrimPrefix(parent, "/"))))
		}

		if !underWritableFixed {
			// Find the shallowest ancestor not already mounted and not present in deployDir.
			for _, anc := range ancestors {
				if mountedTargets[strings.ToLower(anc)] {
					break
				}
				imgPath := filepath.Join(deployDir, filepath.FromSlash(strings.TrimPrefix(anc, "/")))
				if info, err := os.Stat(imgPath); err == nil && info.IsDir() {
					continue
				}
				ancWin := filepath.Join(posixData, filepath.FromSlash(strings.TrimPrefix(anc, "/")))
				addParentDir(ancWin)
				entries = append(entries, MountEntry{Source: ancWin, Target: anc})
				mountedTargets[strings.ToLower(anc)] = true
				break
			}
		}

		entries = append(entries, MountEntry{Source: vm.Source, Target: vm.POSIXTarget})
		mountedTargets[strings.ToLower(vm.POSIXTarget)] = true
	}

	if len(entries) > MaxMounts {
		return nil, fmt.Errorf("MSYS2 mount table requires %d entries (including missing volume parents), exceeding the 64-entry limit", len(entries))
	}

	return &MountTable{
		DeployDir:         deployDir,
		RootDir:           rootDir,
		DataDir:           dataDir,
		Entries:           entries,
		MissingParentDirs: missingParents,
	}, nil
}

// RenderFstab serializes the mount table into UTF-8 (no BOM) MSYS2 fstab format.
func (t *MountTable) RenderFstab() string {
	var b strings.Builder
	b.WriteString("# generated by quasidock\n")
	b.WriteString("none / cygdrive binary,posix=0,noacl 0 0\n")
	for _, e := range t.Entries {
		opts := "binary,posix=0,noacl"
		if e.Override {
			opts = "override," + opts
		}
		fmt.Fprintf(&b, "%s %s ntfs %s 0 0\n", escapeFstabSource(e.Source), e.Target, opts)
	}
	return b.String()
}

func escapeFstabSource(winPath string) string {
	slash := filepath.ToSlash(filepath.Clean(winPath))
	return strings.ReplaceAll(slash, " ", `\040`)
}

// TranslatePOSIX resolves an absolute POSIX path to its Windows path using the
// mount table, longest prefix first.
func (t *MountTable) TranslatePOSIX(posixPath string) (string, bool) {
	if posixPath == "" || posixPath[0] != '/' {
		return "", false
	}
	clean := path.Clean(posixPath)
	bestIdx := -1
	bestLen := -1
	for i, e := range t.Entries {
		target := e.Target
		if target == "/" {
			if bestLen < 1 {
				bestIdx = i
				bestLen = 1
			}
			continue
		}
		if clean == target || strings.HasPrefix(clean, target+"/") {
			if len(target) > bestLen {
				bestIdx = i
				bestLen = len(target)
			}
		}
	}
	if bestIdx < 0 {
		return "", false
	}
	entry := t.Entries[bestIdx]
	var rel string
	if entry.Target == "/" {
		rel = strings.TrimPrefix(clean, "/")
	} else {
		rel = strings.TrimPrefix(strings.TrimPrefix(clean, entry.Target), "/")
	}
	if rel == "" {
		return entry.Source, true
	}
	return filepath.Join(entry.Source, filepath.FromSlash(rel)), true
}

// EtcSource returns the Windows directory mounted at /etc (normally
// containers\<id>\data\posix\etc, or a mounted volume replacing /etc).
func (t *MountTable) EtcSource() string {
	for _, e := range t.Entries {
		if e.Target == "/etc" {
			return e.Source
		}
	}
	return filepath.Join(t.DataDir, "posix", "etc")
}

// RootUsrBin returns the container's hardlinked usr\bin directory.
func (t *MountTable) RootUsrBin() string {
	return filepath.Join(t.RootDir, "usr", "bin")
}

// DeployUsrBin returns the shared deployment's usr\bin directory.
func (t *MountTable) DeployUsrBin() string {
	return filepath.Join(t.DeployDir, "usr", "bin")
}

// RewriteUsrBin substitutes deploy\<hex>\usr\bin with containers\<id>\root\usr\bin.
func (t *MountTable) RewriteUsrBin(winPath string) string {
	return substitutePrefix(winPath, t.DeployUsrBin(), t.RootUsrBin())
}

// UnrewriteUsrBin maps containers\<id>\root\usr\bin back to deploy\<hex>\usr\bin.
func (t *MountTable) UnrewriteUsrBin(winPath string) string {
	return substitutePrefix(winPath, t.RootUsrBin(), t.DeployUsrBin())
}

func substitutePrefix(p, from, to string) string {
	cleanP := filepath.Clean(p)
	cleanFrom := filepath.Clean(from)
	if strings.EqualFold(cleanP, cleanFrom) {
		return filepath.Clean(to)
	}
	prefix := cleanFrom + string(filepath.Separator)
	if len(cleanP) > len(prefix) && strings.EqualFold(cleanP[:len(prefix)], prefix) {
		return filepath.Join(to, cleanP[len(prefix):])
	}
	return p
}
