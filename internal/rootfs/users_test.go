package rootfs

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/quasidock/quasidock/internal/process"
)

func TestResolveUser(t *testing.T) {
	passwd := []byte("" +
		"root:x:0:0:root:/root:/usr/bin/bash\n" +
		"www-data:x:33:33:www-data:/var/www:/usr/sbin/nologin\n" +
		"appuser:x:1001:1001:App User:/home/appuser:/usr/bin/bash\n",
	)
	group := []byte("" +
		"root:x:0:\n" +
		"www-data:x:33:appuser\n" +
		"staff:x:50:appuser,www-data\n" +
		"appuser:x:1001:\n",
	)

	t.Run("default root", func(t *testing.T) {
		u, err := ResolveUser("", passwd, group)
		if err != nil {
			t.Fatal(err)
		}
		if u.Name != "root" || u.UID != 0 || u.GID != 0 || u.GroupName != "root" || u.Home != "/root" || !u.KnownInPasswd || !u.KnownInGroup {
			t.Fatalf("unexpected default user: %+v", u)
		}
	})

	t.Run("named user with supplementary groups", func(t *testing.T) {
		u, err := ResolveUser("appuser", passwd, group)
		if err != nil {
			t.Fatal(err)
		}
		if u.Name != "appuser" || u.UID != 1001 || u.GID != 1001 || u.GroupName != "appuser" || u.Home != "/home/appuser" {
			t.Fatalf("unexpected appuser: %+v", u)
		}
		if !slices.Equal(u.SupplementaryGIDs, []uint32{33, 50}) {
			t.Fatalf("SupplementaryGIDs = %v, want [33 50]", u.SupplementaryGIDs)
		}
	})

	t.Run("numeric uid matches passwd", func(t *testing.T) {
		u, err := ResolveUser("33", passwd, group)
		if err != nil {
			t.Fatal(err)
		}
		if u.Name != "www-data" || u.UID != 33 || u.GID != 33 || u.Home != "/var/www" || !u.KnownInPasswd {
			t.Fatalf("unexpected uid 33: %+v", u)
		}
		if !slices.Equal(u.SupplementaryGIDs, []uint32{50}) {
			t.Fatalf("SupplementaryGIDs = %v, want [50]", u.SupplementaryGIDs)
		}
	})

	t.Run("explicit group override clears supplementary groups", func(t *testing.T) {
		u, err := ResolveUser("appuser:staff", passwd, group)
		if err != nil {
			t.Fatal(err)
		}
		if u.Name != "appuser" || u.UID != 1001 || u.GID != 50 || u.GroupName != "staff" || len(u.SupplementaryGIDs) != 0 {
			t.Fatalf("unexpected appuser:staff: %+v", u)
		}
	})

	t.Run("arbitrary numeric uid and gid", func(t *testing.T) {
		u, err := ResolveUser("1234:5678", passwd, group)
		if err != nil {
			t.Fatal(err)
		}
		if u.Name != "" || u.UID != 1234 || u.GID != 5678 || u.GroupName != "" || u.Home != "/" || u.KnownInPasswd || u.KnownInGroup {
			t.Fatalf("unexpected 1234:5678: %+v", u)
		}
		u2, err := ResolveUser("1234", passwd, group)
		if err != nil {
			t.Fatal(err)
		}
		if u2.UID != 1234 || u2.GID != 0 || u2.GroupName != "root" {
			t.Fatalf("unexpected 1234: %+v", u2)
		}
	})

	t.Run("fallback to defaults when empty", func(t *testing.T) {
		u, err := ResolveUser("www-data", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if u.Name != "www-data" || u.UID != 33 || u.GID != 33 || u.Home != "/var/www" {
			t.Fatalf("unexpected default www-data: %+v", u)
		}
	})

	t.Run("invalid and missing users", func(t *testing.T) {
		for _, bad := range []string{":1000", "a:b:c", "bad name", "ghost", "appuser:nogrp", "root\x00"} {
			if _, err := ResolveUser(bad, passwd, group); err == nil {
				t.Errorf("ResolveUser(%q) unexpectedly succeeded", bad)
			}
		}
	})
}

func TestStripHostSIDsAndProjection(t *testing.T) {
	pw := []byte("root:x:0:0:root,S-1-5-21-1-2-3-1002:/root:/usr/bin/bash\napp:x:1000:1000:S-1-5-21-1-2-3-1002:/home/app:/usr/bin/sh\n")
	strippedPw := string(StripHostSIDsFromPasswd(pw))
	if strings.Contains(strippedPw, "S-1-5-") {
		t.Fatalf("SID leaked after StripHostSIDsFromPasswd:\n%s", strippedPw)
	}
	if !strings.Contains(strippedPw, "root:x:0:0:root:/root:/usr/bin/bash") || !strings.Contains(strippedPw, "app:x:1000:1000::/home/app:/usr/bin/sh") {
		t.Fatalf("unexpected stripped passwd:\n%s", strippedPw)
	}

	gr := []byte("root:S-1-5-21-1-2-3-513:0:\nstaff:S-1-5-32-545:50:app\n")
	strippedGr := string(StripHostSIDsFromGroup(gr))
	if strings.Contains(strippedGr, "S-1-5-") {
		t.Fatalf("SID leaked after StripHostSIDsFromGroup:\n%s", strippedGr)
	}
	if !strings.Contains(strippedGr, "root:x:0:") || !strings.Contains(strippedGr, "staff:x:50:app") {
		t.Fatalf("unexpected stripped group:\n%s", strippedGr)
	}

	// Project app with supplementary group staff using StockPasswdBackend.
	backend := DefaultIdentityBackend()
	user, err := ResolveUser("app", []byte(strippedPw), []byte(strippedGr))
	if err != nil {
		t.Fatal(err)
	}
	host := HostIdentity{
		UserSID:                "S-1-5-21-9-9-9-1002",
		PrimaryGroupSID:        "S-1-5-21-9-9-9-513",
		SupplementaryGroupSIDs: []string{"S-1-5-32-545"},
	}
	outPw, outGr, outNss, err := backend.RenderAccountFiles([]byte(strippedPw), []byte(strippedGr), nil, user, host)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(outPw), "app:x:1000:1000:S-1-5-21-9-9-9-1002:/home/app:/usr/bin/sh") {
		t.Fatalf("projected passwd missing active user SID:\n%s", string(outPw))
	}
	if strings.Contains(strings.Split(string(outPw), "\n")[0], "S-1-5-") {
		t.Fatalf("inactive root entry should not carry host SID:\n%s", string(outPw))
	}
	if !strings.Contains(string(outGr), "1000:S-1-5-21-9-9-9-513:1000:") {
		t.Fatalf("projected group missing synthesized primary group SID:\n%s", string(outGr))
	}
	if !strings.Contains(string(outGr), "staff:S-1-5-32-545:50:app") {
		t.Fatalf("projected group missing supplementary group SID:\n%s", string(outGr))
	}
	for _, want := range []string{"passwd: files", "group: files", "db_enum: files", "db_home: /home/user"} {
		if !strings.Contains(string(outNss), want) {
			t.Fatalf("nsswitch missing %q:\n%s", want, string(outNss))
		}
	}

	env := backend.EnvVars(user, nil)
	if env["HOME"] != "/home/app" || env["USER"] != "app" || env["LOGNAME"] != "app" || env["USERNAME"] != "app" || env["SHELL"] != "/usr/bin/sh" {
		t.Fatalf("unexpected EnvVars: %+v", env)
	}
	numUser, err := ResolveUser("2345:6789", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	numEnv := backend.EnvVars(numUser, nil)
	if numEnv["HOME"] != "/" || numEnv["USERNAME"] != "2345" || numEnv["USER"] != "" || numEnv["LOGNAME"] != "" {
		t.Fatalf("unexpected numeric EnvVars: %+v", numEnv)
	}
}

func TestAccountWatcherLiveSync(t *testing.T) {
	base := t.TempDir()
	etcSrc := filepath.Join(base, "data", "posix", "etc")
	root1Etc := filepath.Join(base, "root", "etc")
	root2Etc := filepath.Join(base, "root-u", "www", "etc")
	if err := os.MkdirAll(etcSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDefaultAccountFiles(etcSrc); err != nil {
		t.Fatal(err)
	}
	host := HostIdentity{
		UserSID:         "S-1-5-21-7-7-7-1002",
		PrimaryGroupSID: "S-1-5-21-7-7-7-513",
	}
	rootUser, _ := ResolveUserFromEtc(etcSrc, "")
	wwwUser, _ := ResolveUserFromEtc(etcSrc, "www-data")

	w, err := StartAccountWatcher(etcSrc)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.Register(root1Etc, "", rootUser, host, nil)
	w.Register(root2Etc, "www-data", wwwUser, host, nil)
	w.SyncAll()

	// Append a brand new user to data\posix\etc\passwd and wait for watcher sync.
	pwFile := filepath.Join(etcSrc, "passwd")
	orig, err := os.ReadFile(pwFile)
	if err != nil {
		t.Fatal(err)
	}
	updated := append(orig, []byte("alice:x:1005:1005:Alice:/home/alice:/usr/bin/bash\n")...)
	if err := writeAtomic(pwFile, updated); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		p1, _ := os.ReadFile(filepath.Join(root1Etc, "passwd"))
		p2, _ := os.ReadFile(filepath.Join(root2Etc, "passwd"))
		if strings.Contains(string(p1), "alice:x:1005:") && strings.Contains(string(p2), "alice:x:1005:") {
			if !strings.Contains(string(p1), "root:x:0:0:root,"+host.UserSID) {
				t.Fatalf("root1 lost root SID binding:\n%s", string(p1))
			}
			if !strings.Contains(string(p2), "www-data:x:33:33:www-data,"+host.UserSID) {
				t.Fatalf("root2 lost www-data SID binding:\n%s", string(p2))
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("AccountWatcher did not propagate passwd update to both roots within timeout")
}

// TestLiveMSYS2FakeUsersAndShims verifies real stock msys-2.0.dll behavior with
// our account shims and SID-based identity projection when MSYS2 is installed locally.
func TestLiveMSYS2FakeUsersAndShims(t *testing.T) {
	msysUsrBin := `C:\msys64\usr\bin`
	if _, err := os.Stat(filepath.Join(msysUsrBin, "msys-2.0.dll")); err != nil {
		t.Skip("C:\\msys64 not installed; skipping live MSYS2 fake-user probe")
	}

	root := t.TempDir()
	binDir := filepath.Join(root, "usr", "bin")
	etcDir := filepath.Join(root, "etc")
	tmpDir := filepath.Join(root, "tmp")
	rootHome := filepath.Join(root, "root")
	homeDir := filepath.Join(root, "home")
	for _, d := range []string{binDir, etcDir, tmpDir, rootHome, homeDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Copy the minimal tool subset required to run shims and check POSIX identity.
	tools := []string{
		"msys-2.0.dll", "msys-intl-8.dll", "msys-iconv-2.dll", "msys-gcc_s-seh-1.dll",
		"msys-readline8.dll", "msys-ncursesw6.dll", "msys-gmp-10.dll", "msys-mpfr-6.dll",
		"msys-argp-0.dll", "msys-pcre2-8-0.dll",
		"bash.exe", "sh.exe", "awk.exe", "gawk.exe", "id.exe", "whoami.exe",
		"getent.exe", "chown.exe", "stat.exe", "cat.exe", "cut.exe", "mkdir.exe", "mv.exe",
		"rm.exe", "touch.exe", "dirname.exe", "grep.exe",
	}
	for _, f := range tools {
		src := filepath.Join(msysUsrBin, f)
		if _, err := os.Stat(src); err == nil {
			if err := copyFile(src, filepath.Join(binDir, f)); err != nil {
				t.Fatalf("copying %s: %v", f, err)
			}
		}
	}

	if err := EnsureShimsInPrefix(root); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDefaultAccountFiles(etcDir); err != nil {
		t.Fatal(err)
	}
	rootSlash := escapeFstabSource(root)
	fstab := "# test fstab\n" +
		"none / cygdrive binary,posix=0,noacl 0 0\n" +
		rootSlash + " / ntfs override,binary,posix=0,noacl 0 0\n" +
		rootSlash + "/usr/bin /usr/bin ntfs binary,posix=0,noacl 0 0\n" +
		rootSlash + "/usr/bin /bin ntfs binary,posix=0,noacl 0 0\n"
	if err := os.WriteFile(filepath.Join(etcDir, "fstab"), []byte(fstab), 0o644); err != nil {
		t.Fatal(err)
	}

	host, err := CurrentHostIdentity(0)
	if err != nil {
		t.Fatal(err)
	}
	backend := DefaultIdentityBackend()
	bashExe := filepath.Join(binDir, "bash.exe")

	runAs := func(userSpec, script string) string {
		t.Helper()
		u, err := ResolveUserFromEtc(etcDir, userSpec)
		if err != nil {
			t.Fatalf("ResolveUserFromEtc(%q): %v", userSpec, err)
		}
		if err := SyncAccountFilesWithIdentity(etcDir, etcDir, u, host, backend); err != nil {
			t.Fatalf("SyncAccountFilesWithIdentity(%q): %v", userSpec, err)
		}
		scriptPath := filepath.Join(tmpDir, "run.sh")
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		envMap := backend.EnvVars(u, nil)
		envList := []string{
			"PATH=" + binDir + ";" + os.Getenv("SystemRoot") + `\System32`,
			"MSYS2_PATH_TYPE=inherit",
			"SystemRoot=" + os.Getenv("SystemRoot"),
		}
		for k, v := range envMap {
			envList = append(envList, k+"="+v)
		}
		// Build null-terminated UTF-16 env block using process.Output.
		var block []uint16
		for _, entry := range envList {
			for _, r := range entry {
				block = append(block, uint16(r))
			}
			block = append(block, 0)
		}
		block = append(block, 0)

		res, err := process.Output(process.SpawnSpec{
			Exe:         bashExe,
			CommandLine: process.BuildCommandLine(bashExe, []string{"/tmp/run.sh"}),
			Cwd:         root,
			EnvBlock:    block,
		}, nil, 30000)
		if err != nil || res.Code != 0 {
			var out []byte
			if res != nil {
				out = res.Stdout
			}
			code := uint32(0)
			if res != nil {
				code = res.Code
			}
			t.Fatalf("runAs(%q) failed: code=%d err=%v\noutput:\n%s", userSpec, code, err, string(out))
		}
		return strings.TrimSpace(string(res.Stdout))
	}

	// 1. Default root runs shims (groupadd, addgroup, useradd, adduser, usermod, chown, userdel, groupdel).
	out1 := runAs("", `
set -eu
echo "root_id=$(whoami):$(id -u):$(id -g):$HOME:$USER"
groupadd -g 2001 appgrp
addgroup -S sysgrp
useradd -m -u 2001 -g appgrp -G staff,sysgrp -c "App User" -s /usr/bin/bash appuser
adduser --disabled-password --gecos "Web User" --home /home/webu --uid 2002 webu
adduser webu staff
usermod -aG www-data appuser
test -d /home/appuser
test -d /home/webu
touch /tmp/owned
chown appuser:appgrp /tmp/owned
chown www-data:www-data /tmp/owned
echo "getent_app=$(getent passwd appuser | cut -d: -f1,3,4,6)"
echo "getent_web=$(getent passwd webu | cut -d: -f1,3,6)"
userdel -r webu
test ! -d /home/webu
groupdel sysgrp
`)
	if !strings.Contains(out1, "root_id=root:0:0:/root:root") {
		t.Fatalf("expected root identity, got:\n%s", out1)
	}
	if !strings.Contains(out1, "getent_app=appuser:2001:2001:/home/appuser") {
		t.Fatalf("expected appuser in getent, got:\n%s", out1)
	}
	if !strings.Contains(out1, "getent_web=webu:2002:/home/webu") {
		t.Fatalf("expected webu in getent, got:\n%s", out1)
	}

	// 2. Run as newly created appuser: verify UID, GID, supplementary groups (staff=50, www-data=33), HOME, USER.
	out2 := runAs("appuser", `
echo "app=$(whoami):$(id -u):$(id -g):$(id -gn):$HOME:$USER:$(eval echo ~)"
echo "groups=$(id -G)"
`)
	if !strings.Contains(out2, "app=appuser:2001:2001:appgrp:/home/appuser:appuser:/home/appuser") {
		t.Fatalf("unexpected appuser identity:\n%s", out2)
	}
	if len(host.SupplementaryGroupSIDs) >= 2 {
		if !strings.Contains(out2, "33") || !strings.Contains(out2, "50") {
			t.Fatalf("expected supplementary GIDs 33 and 50 in id -G:\n%s", out2)
		}
	}

	// 3. Run with explicit group override appuser:root.
	out3 := runAs("appuser:root", `echo "ov=$(whoami):$(id -u):$(id -g):$(id -gn):$(id -G)"`)
	if out3 != "ov=appuser:2001:0:root:0" {
		t.Fatalf("unexpected appuser:root identity: %q", out3)
	}

	// 4. Run with arbitrary numeric 3456:7890.
	out4 := runAs("3456:7890", `echo "num=$(id -u):$(id -g):$HOME:${USER:-unset}"`)
	if out4 != "num=3456:7890:/:unset" {
		t.Fatalf("unexpected numeric identity: %q", out4)
	}

	// 5. Verify StripHostSIDs leaves clean host-independent files.
	rawPw, _ := os.ReadFile(filepath.Join(etcDir, "passwd"))
	rawGr, _ := os.ReadFile(filepath.Join(etcDir, "group"))
	if strings.Contains(string(StripHostSIDsFromPasswd(rawPw)), "S-1-5-") {
		t.Fatal("StripHostSIDsFromPasswd left a host SID")
	}
	if strings.Contains(string(StripHostSIDsFromGroup(rawGr)), "S-1-5-") {
		t.Fatal("StripHostSIDsFromGroup left a host SID")
	}
}

func TestAccountWatcherSkipsUnchangedSync(t *testing.T) {
	base := t.TempDir()
	etcSrc := filepath.Join(base, "data", "posix", "etc")
	root1Etc := filepath.Join(base, "root", "etc")
	if err := os.MkdirAll(etcSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDefaultAccountFiles(etcSrc); err != nil {
		t.Fatal(err)
	}
	host := HostIdentity{
		UserSID:         "S-1-5-21-7-7-7-1002",
		PrimaryGroupSID: "S-1-5-21-7-7-7-513",
	}
	rootUser, _ := ResolveUserFromEtc(etcSrc, "")

	w, err := StartAccountWatcher(etcSrc)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.Register(root1Etc, "", rootUser, host, nil)
	w.SyncAll()

	names := []string{"passwd", "group", "nsswitch.conf"}
	modTimes := make(map[string]time.Time, len(names))
	for _, name := range names {
		info, err := os.Stat(filepath.Join(root1Etc, name))
		if err != nil {
			t.Fatal(err)
		}
		modTimes[name] = info.ModTime()
	}

	// Ensure filesystem mtime resolution would visibly advance if a rewrite happened.
	time.Sleep(25 * time.Millisecond)
	for range 5 {
		w.SyncAll()
		if err := SyncAccountFilesWithIdentity(etcSrc, root1Etc, rootUser, host, nil); err != nil {
			t.Fatal(err)
		}
	}

	for _, name := range names {
		info, err := os.Stat(filepath.Join(root1Etc, name))
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(modTimes[name]) {
			t.Fatalf("%s was rewritten when unchanged: before=%v after=%v", name, modTimes[name], info.ModTime())
		}
	}
	entries, err := os.ReadDir(root1Etc)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Fatalf("unexpected temp file left behind: %s", entry.Name())
		}
	}

	// Editing source passwd still propagates immediately on SyncAll.
	pwFile := filepath.Join(etcSrc, "passwd")
	orig, err := os.ReadFile(pwFile)
	if err != nil {
		t.Fatal(err)
	}
	updated := append(orig, []byte("bob:x:1006:1006:Bob:/home/bob:/usr/bin/bash\n")...)
	if err := writeAtomic(pwFile, updated); err != nil {
		t.Fatal(err)
	}
	w.SyncAll()
	got, err := os.ReadFile(filepath.Join(root1Etc, "passwd"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "bob:x:1006:") {
		t.Fatalf("expected updated passwd after source edit, got:\n%s", string(got))
	}
}
