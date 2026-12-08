package rootfs

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/quasidock/quasidock/internal/win32"
)

const (
	defaultPasswdText = "" +
		"root:x:0:0:root:/root:/usr/bin/bash\n" +
		"daemon:x:1:1:daemon:/usr/sbin:/usr/sbin/nologin\n" +
		"bin:x:2:2:bin:/bin:/usr/sbin/nologin\n" +
		"sys:x:3:3:sys:/dev:/usr/sbin/nologin\n" +
		"www-data:x:33:33:www-data:/var/www:/usr/sbin/nologin\n" +
		"nobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n"

	defaultGroupText = "" +
		"root:x:0:\n" +
		"daemon:x:1:\n" +
		"bin:x:2:\n" +
		"sys:x:3:\n" +
		"adm:x:4:\n" +
		"tty:x:5:\n" +
		"disk:x:6:\n" +
		"mail:x:8:\n" +
		"www-data:x:33:\n" +
		"staff:x:50:\n" +
		"users:x:100:\n" +
		"nogroup:x:65534:\n"
)

// DefaultPasswd returns the standard POSIX /etc/passwd baseline seeded into
// MSYS2 rootfs images and used as fallback for pre-existing images without one.
func DefaultPasswd() []byte {
	return []byte(defaultPasswdText)
}

// DefaultGroup returns the standard POSIX /etc/group baseline seeded into
// MSYS2 rootfs images and used as fallback for pre-existing images without one.
func DefaultGroup() []byte {
	return []byte(defaultGroupText)
}

// PasswdEntry represents one colon-delimited entry from /etc/passwd.
type PasswdEntry struct {
	Name     string
	Password string
	UID      uint32
	GID      uint32
	Gecos    string
	Home     string
	Shell    string
}

// GroupEntry represents one colon-delimited entry from /etc/group.
type GroupEntry struct {
	Name     string
	Password string
	GID      uint32
	Members  []string
}

// ResolvedUser describes the concrete logical POSIX identity for a container
// process, build step, or exec invocation.
type ResolvedUser struct {
	Name              string
	UID               uint32
	GID               uint32
	GroupName         string
	Home              string
	Shell             string
	SupplementaryGIDs []uint32
	KnownInPasswd     bool
	KnownInGroup      bool
}

// Equal reports whether two resolved POSIX identities are identical.
func (u ResolvedUser) Equal(other ResolvedUser) bool {
	return u.Name == other.Name &&
		u.UID == other.UID &&
		u.GID == other.GID &&
		u.GroupName == other.GroupName &&
		u.Home == other.Home &&
		u.Shell == other.Shell &&
		u.KnownInPasswd == other.KnownInPasswd &&
		u.KnownInGroup == other.KnownInGroup &&
		slices.Equal(u.SupplementaryGIDs, other.SupplementaryGIDs)
}

// RootKey returns a short, deterministic hex key identifying this logical user
// for caching isolated per-user MSYS2 roots (containers\<id>\root-u\<key>).
func (u ResolvedUser) RootKey() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s:%d:%d:%s:%s:%s:%t:%t:", u.Name, u.UID, u.GID, u.GroupName, u.Home, u.Shell, u.KnownInPasswd, u.KnownInGroup)
	for i, gid := range u.SupplementaryGIDs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatUint(uint64(gid), 10))
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:6])
}

// HostIdentity holds the Windows token SIDs used to map a logical POSIX user
// into stock MSYS2's /etc/passwd and /etc/group files.
type HostIdentity struct {
	UserSID                string
	PrimaryGroupSID        string
	SupplementaryGroupSIDs []string
}

// CurrentHostIdentity reads the Windows token SIDs from token (or from the
// current process token when token is 0).
func CurrentHostIdentity(token win32.HANDLE) (HostIdentity, error) {
	userSID, primarySID, suppSIDs, err := win32.GetTokenIdentitySIDs(token)
	if err != nil {
		return HostIdentity{}, err
	}
	return HostIdentity{
		UserSID:                userSID,
		PrimaryGroupSID:        primarySID,
		SupplementaryGroupSIDs: suppSIDs,
	}, nil
}

// IdentityBackend projects a logical POSIX user onto the MSYS2 runtime.
// StockPasswdBackend implements this against unmodified msys-2.0.dll by binding
// host Windows token SIDs into root\etc\{passwd,group} and isolating exec -u
// sessions that run as a different user. A future patched msys-2.0.dll backend
// can implement the same interface using per-process virtual UID/GID env vars
// without SID rewriting or isolated exec roots.
type IdentityBackend interface {
	Name() string
	RenderAccountFiles(passwd, group, nsswitch []byte, user ResolvedUser, host HostIdentity) (outPasswd, outGroup, outNss []byte, err error)
	EnvVars(user ResolvedUser, table *MountTable) map[string]string
	NeedsIsolatedExecRoot() bool
}

// DefaultIdentityBackend returns the active MSYS2 identity backend.
func DefaultIdentityBackend() IdentityBackend {
	return StockPasswdBackend{}
}

// StockPasswdBackend projects logical POSIX users onto stock msys-2.0.dll via
// root\etc\passwd, root\etc\group, and root\etc\nsswitch.conf.
type StockPasswdBackend struct{}

func (StockPasswdBackend) Name() string { return "stock-passwd" }

func (StockPasswdBackend) NeedsIsolatedExecRoot() bool { return true }

func (StockPasswdBackend) EnvVars(user ResolvedUser, _ *MountTable) map[string]string {
	home := user.Home
	if home == "" {
		home = "/"
	}
	env := map[string]string{
		"HOME": home,
	}
	if user.Name != "" {
		env["USER"] = user.Name
		env["LOGNAME"] = user.Name
		env["USERNAME"] = user.Name
	} else {
		env["USERNAME"] = strconv.FormatUint(uint64(user.UID), 10)
	}
	if user.Shell != "" {
		env["SHELL"] = user.Shell
	}
	return env
}

func (StockPasswdBackend) RenderAccountFiles(passwd, group, nsswitch []byte, user ResolvedUser, host HostIdentity) ([]byte, []byte, []byte, error) {
	cleanPasswd := passwd
	if len(bytes.TrimSpace(cleanPasswd)) == 0 {
		cleanPasswd = DefaultPasswd()
	} else {
		cleanPasswd = StripHostSIDsFromPasswd(cleanPasswd)
	}
	cleanGroup := group
	if len(bytes.TrimSpace(cleanGroup)) == 0 {
		cleanGroup = DefaultGroup()
	} else {
		cleanGroup = StripHostSIDsFromGroup(cleanGroup)
	}

	outPasswd := projectPasswd(cleanPasswd, user, host.UserSID)
	outGroup := projectGroup(cleanGroup, user, host.PrimaryGroupSID, host.SupplementaryGroupSIDs)
	outNss := normalizeNsswitch(nsswitch)
	return outPasswd, outGroup, outNss, nil
}

// ValidateUserSpec checks Docker/POSIX [user|uid][:group|gid] syntax.
// Empty string is valid and selects the default user (root / 0:0).
func ValidateUserSpec(spec string) error {
	if spec == "" {
		return nil
	}
	if strings.ContainsAny(spec, "\x00\r\n") {
		return fmt.Errorf("invalid user specification %q: contains control characters", spec)
	}
	for _, r := range spec {
		if unicode.IsSpace(r) {
			return fmt.Errorf("invalid user specification %q: must not contain whitespace", spec)
		}
	}
	userPart, groupPart, hasGroup := strings.Cut(spec, ":")
	if userPart == "" {
		return fmt.Errorf("invalid user specification %q: missing user", spec)
	}
	if hasGroup && strings.Contains(groupPart, ":") {
		return fmt.Errorf("invalid user specification %q: expected user[:group]", spec)
	}
	return nil
}

// ResolveUser resolves a Docker/POSIX [user|uid][:group|gid] spec against
// /etc/passwd and /etc/group data (falling back to DefaultPasswd/DefaultGroup
// when empty), following Docker's GetExecUser semantics.
func ResolveUser(spec string, passwdData, groupData []byte) (ResolvedUser, error) {
	if err := ValidateUserSpec(spec); err != nil {
		return ResolvedUser{}, err
	}
	if len(bytes.TrimSpace(passwdData)) == 0 {
		passwdData = DefaultPasswd()
	}
	if len(bytes.TrimSpace(groupData)) == 0 {
		groupData = DefaultGroup()
	}
	passwdEntries := ParsePasswd(passwdData)
	groupEntries := ParseGroup(groupData)

	var resolved ResolvedUser
	userPart, groupPart, hasGroup := strings.Cut(spec, ":")
	explicitGroup := hasGroup && groupPart != ""

	if spec == "" {
		// Default Docker/POSIX user: UID 0 (preferring "root").
		if e, ok := findPasswdByName(passwdEntries, "root"); ok && e.UID == 0 {
			resolved = resolvedFromPasswd(e)
		} else if e, ok := findPasswdByUID(passwdEntries, 0); ok {
			resolved = resolvedFromPasswd(e)
		} else {
			resolved = ResolvedUser{
				Name:      "root",
				UID:       0,
				GID:       0,
				GroupName: "root",
				Home:      "/root",
				Shell:     "/usr/bin/bash",
			}
		}
	} else {
		// Match username first; fall back to numeric UID (matching Docker).
		if e, ok := findPasswdByName(passwdEntries, userPart); ok {
			resolved = resolvedFromPasswd(e)
		} else if uid, ok := parsePOSIXID(userPart); ok {
			if e, ok := findPasswdByUID(passwdEntries, uid); ok {
				resolved = resolvedFromPasswd(e)
			} else {
				resolved = ResolvedUser{
					UID:   uid,
					GID:   0,
					Home:  "/",
					Shell: "/usr/bin/sh",
				}
			}
		} else {
			return ResolvedUser{}, fmt.Errorf("unable to find user %s: no matching entries in passwd file", userPart)
		}
	}

	if explicitGroup {
		// Match group name first; fall back to numeric GID.
		if g, ok := findGroupByName(groupEntries, groupPart); ok {
			resolved.GID = g.GID
			resolved.GroupName = g.Name
			resolved.KnownInGroup = true
		} else if gid, ok := parsePOSIXID(groupPart); ok {
			resolved.GID = gid
			if g, ok := findGroupByGID(groupEntries, gid); ok {
				resolved.GroupName = g.Name
				resolved.KnownInGroup = true
			} else {
				resolved.GroupName = ""
				resolved.KnownInGroup = false
			}
		} else {
			return ResolvedUser{}, fmt.Errorf("unable to find group %s: no matching entries in group file", groupPart)
		}
	} else {
		if g, ok := findGroupByGID(groupEntries, resolved.GID); ok {
			resolved.GroupName = g.Name
			resolved.KnownInGroup = true
		} else if resolved.GID == 0 && resolved.GroupName == "" {
			resolved.GroupName = "root"
		}
		if resolved.Name != "" {
			seen := map[uint32]bool{resolved.GID: true}
			for _, g := range groupEntries {
				if seen[g.GID] {
					continue
				}
				if slices.Contains(g.Members, resolved.Name) {
					seen[g.GID] = true
					resolved.SupplementaryGIDs = append(resolved.SupplementaryGIDs, g.GID)
				}
			}
		}
	}

	if resolved.Home == "" {
		resolved.Home = "/"
	}
	if resolved.Shell == "" {
		resolved.Shell = "/usr/bin/sh"
	}
	return resolved, nil
}

func resolvedFromPasswd(e PasswdEntry) ResolvedUser {
	home := e.Home
	if home == "" {
		home = "/"
	}
	shell := e.Shell
	if shell == "" {
		shell = "/usr/bin/sh"
	}
	return ResolvedUser{
		Name:          e.Name,
		UID:           e.UID,
		GID:           e.GID,
		Home:          home,
		Shell:         shell,
		KnownInPasswd: true,
	}
}

func parsePOSIXID(s string) (uint32, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(s, 10, 32)
	if err != nil || v == 0xffffffff {
		return 0, false
	}
	return uint32(v), true
}

func findPasswdByName(entries []PasswdEntry, name string) (PasswdEntry, bool) {
	for _, e := range entries {
		if e.Name == name {
			return e, true
		}
	}
	return PasswdEntry{}, false
}

func findPasswdByUID(entries []PasswdEntry, uid uint32) (PasswdEntry, bool) {
	for _, e := range entries {
		if e.UID == uid {
			return e, true
		}
	}
	return PasswdEntry{}, false
}

func findGroupByName(entries []GroupEntry, name string) (GroupEntry, bool) {
	for _, g := range entries {
		if g.Name == name {
			return g, true
		}
	}
	return GroupEntry{}, false
}

func findGroupByGID(entries []GroupEntry, gid uint32) (GroupEntry, bool) {
	for _, g := range entries {
		if g.GID == gid {
			return g, true
		}
	}
	return GroupEntry{}, false
}

// ParsePasswd parses standard 7-field colon-separated /etc/passwd lines,
// ignoring blank lines, comments, and malformed entries.
func ParsePasswd(data []byte) []PasswdEntry {
	var out []PasswdEntry
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) != 7 || fields[0] == "" {
			continue
		}
		uid, ok1 := parsePOSIXID(fields[2])
		gid, ok2 := parsePOSIXID(fields[3])
		if !ok1 || !ok2 {
			continue
		}
		out = append(out, PasswdEntry{
			Name:     fields[0],
			Password: fields[1],
			UID:      uid,
			GID:      gid,
			Gecos:    stripSIDFromGecos(fields[4]),
			Home:     fields[5],
			Shell:    fields[6],
		})
	}
	return out
}

// ParseGroup parses standard 4-field colon-separated /etc/group lines,
// ignoring blank lines, comments, and malformed entries.
func ParseGroup(data []byte) []GroupEntry {
	var out []GroupEntry
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) != 4 || fields[0] == "" {
			continue
		}
		gid, ok := parsePOSIXID(fields[2])
		if !ok {
			continue
		}
		var members []string
		for _, m := range strings.Split(fields[3], ",") {
			m = strings.TrimSpace(m)
			if m != "" {
				members = append(members, m)
			}
		}
		pw := fields[1]
		if isWindowsSID(pw) {
			pw = "x"
		}
		out = append(out, GroupEntry{
			Name:     fields[0],
			Password: pw,
			GID:      gid,
			Members:  members,
		})
	}
	return out
}

func isWindowsSID(s string) bool {
	if !strings.HasPrefix(s, "S-1-") || len(s) < 5 {
		return false
	}
	parts := strings.Split(s[4:], "-")
	for _, p := range parts {
		if p == "" {
			return false
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return false
			}
		}
	}
	return true
}

func stripSIDFromGecos(gecos string) string {
	if gecos == "" {
		return ""
	}
	parts := strings.Split(gecos, ",")
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if isWindowsSID(strings.TrimSpace(p)) {
			continue
		}
		kept = append(kept, p)
	}
	return strings.Join(kept, ",")
}

func appendSIDToGecos(gecos, sid string) string {
	clean := stripSIDFromGecos(gecos)
	if sid == "" {
		return clean
	}
	if clean == "" {
		return sid
	}
	return clean + "," + sid
}

// StripHostSIDsFromPasswd removes any injected Windows SIDs from /etc/passwd
// GECOS fields so built images and snapshots remain host-independent.
func StripHostSIDsFromPasswd(data []byte) []byte {
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) != 7 {
			continue
		}
		fields[4] = stripSIDFromGecos(fields[4])
		lines[i] = strings.Join(fields, ":")
	}
	out := strings.Join(lines, "\n")
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return []byte(out)
}

// StripHostSIDsFromGroup resets any injected Windows SIDs in /etc/group field 2
// back to "x" so built images and snapshots remain host-independent.
func StripHostSIDsFromGroup(data []byte) []byte {
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) != 4 {
			continue
		}
		if isWindowsSID(strings.TrimSpace(fields[1])) {
			fields[1] = "x"
			lines[i] = strings.Join(fields, ":")
		}
	}
	out := strings.Join(lines, "\n")
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return []byte(out)
}

func projectPasswd(clean []byte, user ResolvedUser, userSID string) []byte {
	text := strings.ReplaceAll(string(clean), "\r\n", "\n")
	rawLines := strings.Split(text, "\n")
	if len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}

	matched := false
	for i, line := range rawLines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) != 7 {
			continue
		}
		uid, ok := parsePOSIXID(fields[2])
		if !ok {
			continue
		}
		isTarget := false
		if user.KnownInPasswd {
			isTarget = fields[0] == user.Name && uid == user.UID
		}
		if isTarget && !matched {
			matched = true
			fields[3] = strconv.FormatUint(uint64(user.GID), 10)
			if userSID != "" {
				fields[4] = appendSIDToGecos(fields[4], userSID)
			}
			if fields[5] == "" {
				fields[5] = user.Home
			}
			if fields[6] == "" {
				fields[6] = user.Shell
			}
			rawLines[i] = strings.Join(fields, ":")
		}
	}

	if !matched {
		label := user.Name
		if label == "" {
			label = strconv.FormatUint(uint64(user.UID), 10)
		}
		home := user.Home
		if home == "" {
			home = "/"
		}
		shell := user.Shell
		if shell == "" {
			shell = "/usr/bin/sh"
		}
		gecos := appendSIDToGecos(label, userSID)
		if user.Name == "" {
			gecos = userSID
		}
		rawLines = append(rawLines, fmt.Sprintf("%s:x:%d:%d:%s:%s:%s", label, user.UID, user.GID, gecos, home, shell))
	}

	return []byte(strings.Join(rawLines, "\n") + "\n")
}

func projectGroup(clean []byte, user ResolvedUser, primaryGroupSID string, suppSIDs []string) []byte {
	text := strings.ReplaceAll(string(clean), "\r\n", "\n")
	rawLines := strings.Split(text, "\n")
	if len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}

	suppSIDByGID := map[uint32]string{}
	for i, gid := range user.SupplementaryGIDs {
		if i >= len(suppSIDs) {
			break
		}
		if gid != user.GID {
			suppSIDByGID[gid] = suppSIDs[i]
		}
	}

	primaryMatched := false
	assignedSupp := map[uint32]bool{}
	for i, line := range rawLines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) != 4 {
			continue
		}
		gid, ok := parsePOSIXID(fields[2])
		if !ok {
			continue
		}
		isPrimary := false
		if user.KnownInGroup && user.GroupName != "" {
			isPrimary = fields[0] == user.GroupName && gid == user.GID
		} else {
			isPrimary = gid == user.GID
		}
		if isPrimary && !primaryMatched {
			primaryMatched = true
			if primaryGroupSID != "" {
				fields[1] = primaryGroupSID
			}
			rawLines[i] = strings.Join(fields, ":")
			continue
		}
		if sid, want := suppSIDByGID[gid]; want && !assignedSupp[gid] {
			assignedSupp[gid] = true
			fields[1] = sid
			rawLines[i] = strings.Join(fields, ":")
		}
	}

	if !primaryMatched {
		label := user.GroupName
		if label == "" {
			label = strconv.FormatUint(uint64(user.GID), 10)
		}
		pw := "x"
		if primaryGroupSID != "" {
			pw = primaryGroupSID
		}
		rawLines = append(rawLines, fmt.Sprintf("%s:%s:%d:", label, pw, user.GID))
	}

	return []byte(strings.Join(rawLines, "\n") + "\n")
}

// ResolveUserFromEtc reads etc/passwd and etc/group safely from etcDir (falling
// back to defaults when missing) and resolves spec against them.
func ResolveUserFromEtc(etcDir, spec string) (ResolvedUser, error) {
	if err := ValidateUserSpec(spec); err != nil {
		return ResolvedUser{}, err
	}
	passwdData, _, err := readAccountFileSafe(etcDir + `\passwd`)
	if err != nil {
		return ResolvedUser{}, err
	}
	groupData, _, err := readAccountFileSafe(etcDir + `\group`)
	if err != nil {
		return ResolvedUser{}, err
	}
	return ResolveUser(spec, passwdData, groupData)
}

// EnsureDefaultAccountFiles writes DefaultPasswd / DefaultGroup into etcDir
// if passwd / group do not yet exist.
func EnsureDefaultAccountFiles(etcDir string) error {
	if etcDir == "" {
		return errors.New("empty etc directory")
	}
	for name, content := range map[string][]byte{
		"passwd": DefaultPasswd(),
		"group":  DefaultGroup(),
	} {
		path := etcDir + `\` + name
		_, exists, err := readAccountFileSafe(path)
		if err != nil {
			return err
		}
		if !exists {
			if err := writeAtomic(path, content); err != nil {
				return fmt.Errorf("seeding %s: %w", name, err)
			}
		}
	}
	return nil
}
