package rootfs

import (
	"fmt"
	"os"
	"path/filepath"
)

// ShimFile describes one POSIX account management helper script installed
// into MSYS2 images and container roots when not already provided by the image.
type ShimFile struct {
	RelPath string // Slash-separated path relative to root (e.g. "usr/bin/useradd")
	Name    string // File name inside usr/bin (empty if not in usr/bin)
	Content string
}

// AccountShims returns the deterministic POSIX account management shims
// (useradd, groupadd, usermod, userdel, groupdel, adduser, addgroup, nologin).
// They operate on /etc/passwd and /etc/group using only POSIX sh and awk
// (both present in msys2:minimal and msys2:base).
func AccountShims() []ShimFile {
	return []ShimFile{
		{RelPath: "usr/bin/groupadd", Name: "groupadd", Content: shimGroupadd},
		{RelPath: "usr/bin/addgroup", Name: "addgroup", Content: shimAddgroup},
		{RelPath: "usr/bin/useradd", Name: "useradd", Content: shimUseradd},
		{RelPath: "usr/bin/adduser", Name: "adduser", Content: shimAdduser},
		{RelPath: "usr/bin/usermod", Name: "usermod", Content: shimUsermod},
		{RelPath: "usr/bin/userdel", Name: "userdel", Content: shimUserdel},
		{RelPath: "usr/bin/groupdel", Name: "groupdel", Content: shimGroupdel},
		{RelPath: "usr/bin/nologin", Name: "nologin", Content: shimNologin},
		{RelPath: "usr/sbin/nologin", Name: "", Content: shimNologin},
	}
}

// EnsureShimsInUsrBin writes any missing usr/bin account shims into usrBinDir.
// Existing files (including hardlinks from the image) are never overwritten.
func EnsureShimsInUsrBin(usrBinDir string) error {
	for _, shim := range AccountShims() {
		if shim.Name == "" {
			continue
		}
		dst := filepath.Join(usrBinDir, shim.Name)
		if _, err := os.Stat(dst); err == nil {
			continue
		}
		if err := os.WriteFile(dst, []byte(shim.Content), 0o755); err != nil {
			return fmt.Errorf("installing account shim %s: %w", shim.Name, err)
		}
	}
	return nil
}

// EnsureShimsInPrefix writes any missing account shims into an MSYS2 build prefix.
func EnsureShimsInPrefix(prefixDir string) error {
	for _, shim := range AccountShims() {
		dst := filepath.Join(prefixDir, filepath.FromSlash(shim.RelPath))
		if _, err := os.Stat(dst); err == nil {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return fmt.Errorf("creating directory for shim %s: %w", shim.RelPath, err)
		}
		if err := os.WriteFile(dst, []byte(shim.Content), 0o755); err != nil {
			return fmt.Errorf("installing account shim %s: %w", shim.RelPath, err)
		}
	}
	return nil
}

const shimSeedSnippet = `
_qd_seed_accounts() {
	mkdir -p /etc
	if [ ! -f /etc/passwd ]; then
		cat <<'QD_EOF' > /etc/passwd
root:x:0:0:root:/root:/usr/bin/bash
daemon:x:1:1:daemon:/usr/sbin:/usr/sbin/nologin
bin:x:2:2:bin:/bin:/usr/sbin/nologin
sys:x:3:3:sys:/dev:/usr/sbin/nologin
www-data:x:33:33:www-data:/var/www:/usr/sbin/nologin
nobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin
QD_EOF
	fi
	if [ ! -f /etc/group ]; then
		cat <<'QD_EOF' > /etc/group
root:x:0:
daemon:x:1:
bin:x:2:
sys:x:3:
adm:x:4:
tty:x:5:
disk:x:6:
mail:x:8:
www-data:x:33:
staff:x:50:
users:x:100:
nogroup:x:65534:
QD_EOF
	fi
}

_qd_valid_name() {
	case "$1" in
		""|*:*|*" "*|*"	"*|*"/"*|*","*|-*) return 1 ;;
	esac
	printf '%s\n' "$1" | awk '/^[A-Za-z_][A-Za-z0-9_.-]*\$?$/ { ok=1 } END { exit !ok }'
}

_qd_valid_uint() {
	printf '%s\n' "$1" | awk '/^[0-9]+$/ && ($0 + 0) < 4294967295 { ok=1 } END { exit !ok }'
}

_qd_next_id() {
	file="$1"
	col="$2"
	sys="$3"
	awk -F: -v col="$col" -v sys="$sys" '
		$0 !~ /^[[:space:]]*#/ && NF >= col { used[$col + 0] = 1 }
		END {
			if (sys == 1) {
				for (i = 999; i >= 100; i--) {
					if (!used[i]) { print i; exit 0 }
				}
			}
			for (i = 1000; i < 65534; i++) {
				if (!used[i]) { print i; exit 0 }
			}
			exit 1
		}
	' "$file"
}
`

const shimNologin = `#!/usr/bin/sh
echo "This account is currently not available." >&2
exit 1
`

const shimGroupadd = `#!/usr/bin/sh
set -e
` + shimSeedSnippet + `
gid=""
system=0
force=0
non_unique=0

while [ $# -gt 0 ]; do
	case "$1" in
		--) shift; break ;;
		-g|--gid)
			[ $# -ge 2 ] || { echo "groupadd: option '$1' requires an argument" >&2; exit 2; }
			gid="$2"; shift 2 ;;
		--gid=*) gid="${1#*=}"; shift ;;
		-g*) gid="${1#-g}"; shift ;;
		-r|--system) system=1; shift ;;
		-f|--force) force=1; shift ;;
		-o|--non-unique) non_unique=1; shift ;;
		-K|--key|-p|--password|-R|--root|-P|--prefix)
			[ $# -ge 2 ] || { echo "groupadd: option '$1' requires an argument" >&2; exit 2; }
			shift 2 ;;
		--key=*|--password=*|--root=*|--prefix=*) shift ;;
		-U|--users)
			[ $# -ge 2 ] || { echo "groupadd: option '$1' requires an argument" >&2; exit 2; }
			shift 2 ;;
		--users=*) shift ;;
		-*)
			# Handle bundled short flags like -rf or -rg 100
			opts="${1#-}"
			shift
			while [ -n "$opts" ]; do
				c="${opts%"${opts#?}"}"
				opts="${opts#?}"
				case "$c" in
					r) system=1 ;;
					f) force=1 ;;
					o) non_unique=1 ;;
					g)
						if [ -n "$opts" ]; then gid="$opts"; opts=""
						elif [ $# -ge 1 ]; then gid="$1"; shift
						else echo "groupadd: option '-g' requires an argument" >&2; exit 2; fi ;;
					K|p|R|P|U)
						if [ -n "$opts" ]; then opts=""
						elif [ $# -ge 1 ]; then shift
						else echo "groupadd: option '-$c' requires an argument" >&2; exit 2; fi ;;
					*) echo "groupadd: invalid option -- '$c'" >&2; exit 2 ;;
				esac
			done ;;
		*) break ;;
	esac
done

[ $# -eq 1 ] || { echo "usage: groupadd [options] GROUP" >&2; exit 2; }
group="$1"
_qd_valid_name "$group" || { echo "groupadd: '$group' is not a valid group name" >&2; exit 3; }

_qd_seed_accounts

if awk -F: -v g="$group" '$1 == g { found=1 } END { exit !found }' /etc/group; then
	if [ "$force" -eq 1 ]; then
		exit 0
	fi
	echo "groupadd: group '$group' already exists" >&2
	exit 9
fi

if [ -n "$gid" ]; then
	_qd_valid_uint "$gid" || { echo "groupadd: invalid group ID '$gid'" >&2; exit 3; }
	if [ "$non_unique" -eq 0 ] && awk -F: -v id="$gid" '$3 == id { found=1 } END { exit !found }' /etc/group; then
		if [ "$force" -eq 1 ]; then
			gid=""
		else
			echo "groupadd: GID '$gid' already exists" >&2
			exit 4
		fi
	fi
fi

if [ -z "$gid" ]; then
	gid="$(_qd_next_id /etc/group 3 "$system")" || { echo "groupadd: unable to allocate GID" >&2; exit 4; }
fi

tmp="/etc/.group.$$.tmp"
{ cat /etc/group; printf '%s:x:%s:\n' "$group" "$gid"; } > "$tmp"
mv -f "$tmp" /etc/group
`

const shimAddgroup = `#!/usr/bin/sh
set -e

gid=""
system=0
force_badname=0

while [ $# -gt 0 ]; do
	case "$1" in
		--) shift; break ;;
		-g|--gid)
			[ $# -ge 2 ] || { echo "addgroup: option '$1' requires an argument" >&2; exit 2; }
			gid="$2"; shift 2 ;;
		--gid=*) gid="${1#*=}"; shift ;;
		-g*) gid="${1#-g}"; shift ;;
		-S|--system) system=1; shift ;;
		--force-badname|--allow-bad-names|--allow-all-names|-q|--quiet|--debug) shift ;;
		-*)
			opts="${1#-}"
			shift
			while [ -n "$opts" ]; do
				c="${opts%"${opts#?}"}"
				opts="${opts#?}"
				case "$c" in
					S) system=1 ;;
					q) ;;
					g)
						if [ -n "$opts" ]; then gid="$opts"; opts=""
						elif [ $# -ge 1 ]; then gid="$1"; shift
						else echo "addgroup: option '-g' requires an argument" >&2; exit 2; fi ;;
					*) echo "addgroup: invalid option -- '$c'" >&2; exit 2 ;;
				esac
			done ;;
		*) break ;;
	esac
done

if [ $# -eq 2 ]; then
	exec usermod -aG "$2" "$1"
fi
[ $# -eq 1 ] || { echo "usage: addgroup [options] GROUP | addgroup USER GROUP" >&2; exit 2; }

set -- "$1"
if [ -n "$gid" ]; then set -- -g "$gid" "$@"; fi
if [ "$system" -eq 1 ]; then set -- -r "$@"; fi
exec groupadd "$@"
`

const shimUseradd = `#!/usr/bin/sh
set -e
` + shimSeedSnippet + `
uid=""
gid_spec=""
groups_spec=""
home_dir=""
base_dir="/home"
shell_path="/usr/bin/sh"
comment=""
create_home=0
no_create_home=0
system=0
user_group=1
no_user_group=0
non_unique=0

while [ $# -gt 0 ]; do
	case "$1" in
		--) shift; break ;;
		-u|--uid)
			[ $# -ge 2 ] || { echo "useradd: option '$1' requires an argument" >&2; exit 2; }
			uid="$2"; shift 2 ;;
		--uid=*) uid="${1#*=}"; shift ;;
		-g|--gid)
			[ $# -ge 2 ] || { echo "useradd: option '$1' requires an argument" >&2; exit 2; }
			gid_spec="$2"; shift 2 ;;
		--gid=*) gid_spec="${1#*=}"; shift ;;
		-G|--groups)
			[ $# -ge 2 ] || { echo "useradd: option '$1' requires an argument" >&2; exit 2; }
			groups_spec="$2"; shift 2 ;;
		--groups=*) groups_spec="${1#*=}"; shift ;;
		-d|--home-dir|--home)
			[ $# -ge 2 ] || { echo "useradd: option '$1' requires an argument" >&2; exit 2; }
			home_dir="$2"; shift 2 ;;
		--home-dir=*|--home=*) home_dir="${1#*=}"; shift ;;
		-b|--base-dir)
			[ $# -ge 2 ] || { echo "useradd: option '$1' requires an argument" >&2; exit 2; }
			base_dir="$2"; shift 2 ;;
		--base-dir=*) base_dir="${1#*=}"; shift ;;
		-s|--shell)
			[ $# -ge 2 ] || { echo "useradd: option '$1' requires an argument" >&2; exit 2; }
			shell_path="$2"; shift 2 ;;
		--shell=*) shell_path="${1#*=}"; shift ;;
		-c|--comment)
			[ $# -ge 2 ] || { echo "useradd: option '$1' requires an argument" >&2; exit 2; }
			comment="$2"; shift 2 ;;
		--comment=*) comment="${1#*=}"; shift ;;
		-m|--create-home) create_home=1; no_create_home=0; shift ;;
		-M|--no-create-home) no_create_home=1; create_home=0; shift ;;
		-r|--system) system=1; shift ;;
		-U|--user-group) user_group=1; no_user_group=0; shift ;;
		-N|--no-user-group) no_user_group=1; user_group=0; shift ;;
		-o|--non-unique) non_unique=1; shift ;;
		-l|--no-log-init|-D|--defaults|--badname|--badnames) shift ;;
		-p|--password|-k|--skel|-K|--key|-e|--expiredate|-f|--inactive|-R|--root|-P|--prefix)
			[ $# -ge 2 ] || { echo "useradd: option '$1' requires an argument" >&2; exit 2; }
			shift 2 ;;
		--password=*|--skel=*|--key=*|--expiredate=*|--inactive=*|--root=*|--prefix=*) shift ;;
		-*)
			opts="${1#-}"
			shift
			while [ -n "$opts" ]; do
				c="${opts%"${opts#?}"}"
				opts="${opts#?}"
				case "$c" in
					m) create_home=1; no_create_home=0 ;;
					M) no_create_home=1; create_home=0 ;;
					r) system=1 ;;
					U) user_group=1; no_user_group=0 ;;
					N) no_user_group=1; user_group=0 ;;
					o) non_unique=1 ;;
					l) ;;
					u|g|G|d|b|s|c|p|k|K|e|f|R|P)
						if [ -n "$opts" ]; then val="$opts"; opts=""
						elif [ $# -ge 1 ]; then val="$1"; shift
						else echo "useradd: option '-$c' requires an argument" >&2; exit 2; fi
						case "$c" in
							u) uid="$val" ;;
							g) gid_spec="$val" ;;
							G) groups_spec="$val" ;;
							d) home_dir="$val" ;;
							b) base_dir="$val" ;;
							s) shell_path="$val" ;;
							c) comment="$val" ;;
						esac ;;
					*) echo "useradd: invalid option -- '$c'" >&2; exit 2 ;;
				esac
			done ;;
		*) break ;;
	esac
done

[ $# -eq 1 ] || { echo "usage: useradd [options] LOGIN" >&2; exit 2; }
login="$1"
_qd_valid_name "$login" || { echo "useradd: invalid user name '$login'" >&2; exit 3; }

case "$comment" in *:*|*"
"*) echo "useradd: invalid comment" >&2; exit 3 ;; esac
case "$home_dir" in *:*|*"
"*) echo "useradd: invalid home directory" >&2; exit 3 ;; esac
case "$shell_path" in *:*|*"
"*) echo "useradd: invalid shell" >&2; exit 3 ;; esac

_qd_seed_accounts

if awk -F: -v u="$login" '$1 == u { found=1 } END { exit !found }' /etc/passwd; then
	echo "useradd: user '$login' already exists" >&2
	exit 9
fi

if [ -n "$uid" ]; then
	_qd_valid_uint "$uid" || { echo "useradd: invalid user ID '$uid'" >&2; exit 3; }
	if [ "$non_unique" -eq 0 ] && awk -F: -v id="$uid" '$3 == id { found=1 } END { exit !found }' /etc/passwd; then
		echo "useradd: UID '$uid' already exists" >&2
		exit 4
	fi
else
	uid="$(_qd_next_id /etc/passwd 3 "$system")" || { echo "useradd: unable to allocate UID" >&2; exit 4; }
fi

gid=""
if [ -n "$gid_spec" ]; then
	gid="$(awk -F: -v g="$gid_spec" '$1 == g { print $3; found=1; exit } END { if (!found) exit 1 }' /etc/group)" || \
	gid="$(awk -F: -v g="$gid_spec" '$3 == g { print $3; found=1; exit } END { if (!found) exit 1 }' /etc/group)" || \
	{ echo "useradd: group '$gid_spec' does not exist" >&2; exit 6; }
elif [ "$no_user_group" -eq 1 ]; then
	gid=100
else
	existing_gid="$(awk -F: -v g="$login" '$1 == g { print $3; found=1; exit } END { if (!found) exit 1 }' /etc/group)" || existing_gid=""
	if [ -n "$existing_gid" ]; then
		gid="$existing_gid"
	else
		if ! awk -F: -v id="$uid" '$3 == id { found=1 } END { exit !found }' /etc/group; then
			groupadd -g "$uid" "$login"
			gid="$uid"
		elif [ "$system" -eq 1 ]; then
			groupadd -r "$login"
			gid="$(awk -F: -v g="$login" '$1 == g { print $3; exit }' /etc/group)"
		else
			groupadd "$login"
			gid="$(awk -F: -v g="$login" '$1 == g { print $3; exit }' /etc/group)"
		fi
	fi
fi

if [ -z "$home_dir" ]; then
	home_dir="${base_dir%/}/$login"
fi

if [ "$create_home" -eq 1 ] && [ "$no_create_home" -eq 0 ] && [ "$home_dir" != "/nonexistent" ]; then
	mkdir -p "$home_dir"
fi

tmp="/etc/.passwd.$$.tmp"
{ cat /etc/passwd; printf '%s:x:%s:%s:%s:%s:%s\n' "$login" "$uid" "$gid" "$comment" "$home_dir" "$shell_path"; } > "$tmp"
mv -f "$tmp" /etc/passwd

if [ -n "$groups_spec" ]; then
	usermod -aG "$groups_spec" "$login"
fi
`

const shimAdduser = `#!/usr/bin/sh
set -e

uid=""
gid_spec=""
home_dir=""
shell_path="/usr/bin/sh"
comment=""
system=0
no_create_home=0
create_group=0

while [ $# -gt 0 ]; do
	case "$1" in
		--) shift; break ;;
		-u|--uid)
			[ $# -ge 2 ] || { echo "adduser: option '$1' requires an argument" >&2; exit 2; }
			uid="$2"; shift 2 ;;
		--uid=*) uid="${1#*=}"; shift ;;
		-G|--ingroup|--gid)
			[ $# -ge 2 ] || { echo "adduser: option '$1' requires an argument" >&2; exit 2; }
			gid_spec="$2"; shift 2 ;;
		--ingroup=*|--gid=*) gid_spec="${1#*=}"; shift ;;
		-h|--home)
			[ $# -ge 2 ] || { echo "adduser: option '$1' requires an argument" >&2; exit 2; }
			home_dir="$2"; shift 2 ;;
		--home=*) home_dir="${1#*=}"; shift ;;
		-s|--shell)
			[ $# -ge 2 ] || { echo "adduser: option '$1' requires an argument" >&2; exit 2; }
			shell_path="$2"; shift 2 ;;
		--shell=*) shell_path="${1#*=}"; shift ;;
		-g|--gecos|--comment)
			[ $# -ge 2 ] || { echo "adduser: option '$1' requires an argument" >&2; exit 2; }
			comment="$2"; shift 2 ;;
		--gecos=*|--comment=*) comment="${1#*=}"; shift ;;
		-S|--system) system=1; shift ;;
		-H|--no-create-home) no_create_home=1; shift ;;
		--group) create_group=1; shift ;;
		-D|--disabled-password|--disabled-login|--quiet|-q|--debug|--force-badname|--allow-bad-names|--allow-all-names) shift ;;
		-k)
			[ $# -ge 2 ] || { echo "adduser: option '-k' requires an argument" >&2; exit 2; }
			shift 2 ;;
		-*)
			opts="${1#-}"
			shift
			while [ -n "$opts" ]; do
				c="${opts%"${opts#?}"}"
				opts="${opts#?}"
				case "$c" in
					S) system=1 ;;
					H) no_create_home=1 ;;
					D|q) ;;
					u|G|h|s|g|k)
						if [ -n "$opts" ]; then val="$opts"; opts=""
						elif [ $# -ge 1 ]; then val="$1"; shift
						else echo "adduser: option '-$c' requires an argument" >&2; exit 2; fi
						case "$c" in
							u) uid="$val" ;;
							G) gid_spec="$val" ;;
							h) home_dir="$val" ;;
							s) shell_path="$val" ;;
							g) comment="$val" ;;
						esac ;;
					*) echo "adduser: invalid option -- '$c'" >&2; exit 2 ;;
				esac
			done ;;
		*) break ;;
	esac
done

if [ $# -eq 2 ]; then
	exec usermod -aG "$2" "$1"
fi
[ $# -eq 1 ] || { echo "usage: adduser [options] USER | adduser USER GROUP" >&2; exit 2; }
user="$1"

set -- "$user"
if [ -n "$uid" ]; then set -- -u "$uid" "$@"; fi
if [ -n "$gid_spec" ]; then set -- -g "$gid_spec" "$@"; fi
if [ -n "$home_dir" ]; then set -- -d "$home_dir" "$@"; fi
if [ -n "$shell_path" ]; then set -- -s "$shell_path" "$@"; fi
if [ -n "$comment" ]; then set -- -c "$comment" "$@"; fi
if [ "$system" -eq 1 ]; then
	set -- -r "$@"
	if [ "$no_create_home" -eq 0 ]; then set -- -m "$@"; fi
	if [ "$create_group" -eq 1 ] && [ -z "$gid_spec" ]; then set -- -U "$@"; fi
else
	if [ "$no_create_home" -eq 0 ]; then set -- -m "$@"; else set -- -M "$@"; fi
fi
exec useradd "$@"
`

const shimUsermod = `#!/usr/bin/sh
set -e
` + shimSeedSnippet + `
new_uid=""
new_gid_spec=""
groups_spec=""
has_groups=0
append_groups=0
new_home=""
move_home=0
new_shell=""
new_comment=""
has_comment=0
new_login=""
non_unique=0

while [ $# -gt 0 ]; do
	case "$1" in
		--) shift; break ;;
		-u|--uid)
			[ $# -ge 2 ] || { echo "usermod: option '$1' requires an argument" >&2; exit 2; }
			new_uid="$2"; shift 2 ;;
		--uid=*) new_uid="${1#*=}"; shift ;;
		-g|--gid)
			[ $# -ge 2 ] || { echo "usermod: option '$1' requires an argument" >&2; exit 2; }
			new_gid_spec="$2"; shift 2 ;;
		--gid=*) new_gid_spec="${1#*=}"; shift ;;
		-G|--groups)
			[ $# -ge 2 ] || { echo "usermod: option '$1' requires an argument" >&2; exit 2; }
			groups_spec="$2"; has_groups=1; shift 2 ;;
		--groups=*) groups_spec="${1#*=}"; has_groups=1; shift ;;
		-a|--append) append_groups=1; shift ;;
		-d|--home)
			[ $# -ge 2 ] || { echo "usermod: option '$1' requires an argument" >&2; exit 2; }
			new_home="$2"; shift 2 ;;
		--home=*) new_home="${1#*=}"; shift ;;
		-m|--move-home) move_home=1; shift ;;
		-s|--shell)
			[ $# -ge 2 ] || { echo "usermod: option '$1' requires an argument" >&2; exit 2; }
			new_shell="$2"; shift 2 ;;
		--shell=*) new_shell="${1#*=}"; shift ;;
		-c|--comment)
			[ $# -ge 2 ] || { echo "usermod: option '$1' requires an argument" >&2; exit 2; }
			new_comment="$2"; has_comment=1; shift 2 ;;
		--comment=*) new_comment="${1#*=}"; has_comment=1; shift ;;
		-l|--login)
			[ $# -ge 2 ] || { echo "usermod: option '$1' requires an argument" >&2; exit 2; }
			new_login="$2"; shift 2 ;;
		--login=*) new_login="${1#*=}"; shift ;;
		-o|--non-unique) non_unique=1; shift ;;
		-L|--lock|-U|--unlock) shift ;;
		-p|--password|-e|--expiredate|-f|--inactive|-R|--root|-P|--prefix)
			[ $# -ge 2 ] || { echo "usermod: option '$1' requires an argument" >&2; exit 2; }
			shift 2 ;;
		--password=*|--expiredate=*|--inactive=*|--root=*|--prefix=*) shift ;;
		-*)
			opts="${1#-}"
			shift
			while [ -n "$opts" ]; do
				c="${opts%"${opts#?}"}"
				opts="${opts#?}"
				case "$c" in
					a) append_groups=1 ;;
					m) move_home=1 ;;
					o) non_unique=1 ;;
					L|U) ;;
					u|g|G|d|s|c|l|p|e|f|R|P)
						if [ -n "$opts" ]; then val="$opts"; opts=""
						elif [ $# -ge 1 ]; then val="$1"; shift
						else echo "usermod: option '-$c' requires an argument" >&2; exit 2; fi
						case "$c" in
							u) new_uid="$val" ;;
							g) new_gid_spec="$val" ;;
							G) groups_spec="$val"; has_groups=1 ;;
							d) new_home="$val" ;;
							s) new_shell="$val" ;;
							c) new_comment="$val"; has_comment=1 ;;
							l) new_login="$val" ;;
						esac ;;
					*) echo "usermod: invalid option -- '$c'" >&2; exit 2 ;;
				esac
			done ;;
		*) break ;;
	esac
done

[ $# -eq 1 ] || { echo "usage: usermod [options] LOGIN" >&2; exit 2; }
login="$1"

_qd_seed_accounts

old_home="$(awk -F: -v u="$login" '$1 == u { print $6; found=1; exit } END { if (!found) exit 1 }' /etc/passwd)" || {
	echo "usermod: user '$login' does not exist" >&2
	exit 6
}

if [ -n "$new_login" ]; then
	_qd_valid_name "$new_login" || { echo "usermod: invalid user name '$new_login'" >&2; exit 3; }
	if [ "$new_login" != "$login" ] && awk -F: -v u="$new_login" '$1 == u { found=1 } END { exit !found }' /etc/passwd; then
		echo "usermod: user '$new_login' already exists" >&2
		exit 9
	fi
fi

if [ -n "$new_uid" ]; then
	_qd_valid_uint "$new_uid" || { echo "usermod: invalid user ID '$new_uid'" >&2; exit 3; }
	if [ "$non_unique" -eq 0 ] && awk -F: -v u="$login" -v id="$new_uid" '$1 != u && $3 == id { found=1 } END { exit !found }' /etc/passwd; then
		echo "usermod: UID '$new_uid' already exists" >&2
		exit 4
	fi
fi

new_gid=""
if [ -n "$new_gid_spec" ]; then
	new_gid="$(awk -F: -v g="$new_gid_spec" '$1 == g { print $3; found=1; exit } END { if (!found) exit 1 }' /etc/group)" || \
	new_gid="$(awk -F: -v g="$new_gid_spec" '$3 == g { print $3; found=1; exit } END { if (!found) exit 1 }' /etc/group)" || \
	{ echo "usermod: group '$new_gid_spec' does not exist" >&2; exit 6; }
fi

target_user="$login"
if [ -n "$new_login" ]; then target_user="$new_login"; fi

# Update /etc/passwd if any passwd field changed.
if [ -n "$new_uid" ] || [ -n "$new_gid" ] || [ -n "$new_home" ] || [ -n "$new_shell" ] || [ "$has_comment" -eq 1 ] || [ -n "$new_login" ]; then
	tmp="/etc/.passwd.$$.tmp"
	awk -F: -v OFS=: \
		-v login="$login" \
		-v new_login="$new_login" \
		-v new_uid="$new_uid" \
		-v new_gid="$new_gid" \
		-v new_home="$new_home" \
		-v new_shell="$new_shell" \
		-v has_comment="$has_comment" \
		-v new_comment="$new_comment" '
		$1 == login && NF == 7 {
			if (new_login != "") $1 = new_login
			if (new_uid != "") $3 = new_uid
			if (new_gid != "") $4 = new_gid
			if (has_comment == 1) {
				# Preserve any build-time injected Windows SID suffix in GECOS.
				sid = ""
				n = split($5, parts, ",")
				for (i = 1; i <= n; i++) {
					if (parts[i] ~ /^S-1-[0-9-]+$/) {
						sid = parts[i]
						break
					}
				}
				if (sid != "") {
					$5 = (new_comment == "" ? sid : new_comment "," sid)
				} else {
					$5 = new_comment
				}
			}
			if (new_home != "") $6 = new_home
			if (new_shell != "") $7 = new_shell
		}
		{ print }
	' /etc/passwd > "$tmp"
	mv -f "$tmp" /etc/passwd
fi

if [ "$move_home" -eq 1 ] && [ -n "$new_home" ] && [ "$new_home" != "$old_home" ] && [ -d "$old_home" ] && [ ! -e "$new_home" ]; then
	mkdir -p "$(dirname "$new_home")"
	mv "$old_home" "$new_home"
fi

# Update /etc/group for login rename and/or -G supplementary groups.
if [ -n "$new_login" ] || [ "$has_groups" -eq 1 ]; then
	# Validate every requested group exists.
	if [ "$has_groups" -eq 1 ] && [ -n "$groups_spec" ]; then
		old_ifs="$IFS"
		IFS=','
		for grp in $groups_spec; do
			[ -n "$grp" ] || continue
			if ! awk -F: -v g="$grp" '$1 == g || $3 == g { found=1; exit } END { exit !found }' /etc/group; then
				IFS="$old_ifs"
				echo "usermod: group '$grp' does not exist" >&2
				exit 6
			fi
		done
		IFS="$old_ifs"
	fi

	tmp="/etc/.group.$$.tmp"
	awk -F: -v OFS=: \
		-v old_user="$login" \
		-v new_user="$target_user" \
		-v has_groups="$has_groups" \
		-v append_groups="$append_groups" \
		-v groups_spec="$groups_spec" '
		BEGIN {
			if (has_groups == 1 && groups_spec != "") {
				ng = split(groups_spec, gl, ",")
				for (i = 1; i <= ng; i++) {
					if (gl[i] != "") want[gl[i]] = 1
				}
			}
		}
		NF == 4 {
			n = split($4, m, ",")
			out = ""
			present = 0
			for (i = 1; i <= n; i++) {
				u = m[i]
				if (u == "") continue
				if (u == old_user) u = new_user
				if (u == new_user) {
					if (has_groups == 1 && append_groups == 0 && !want[$1] && !want[$3]) {
						continue
					}
					if (present) continue
					present = 1
				}
				out = (out == "" ? u : out "," u)
			}
			if (has_groups == 1 && (want[$1] || want[$3]) && !present) {
				out = (out == "" ? new_user : out "," new_user)
			}
			$4 = out
		}
		{ print }
	' /etc/group > "$tmp"
	mv -f "$tmp" /etc/group
fi
`

const shimUserdel = `#!/usr/bin/sh
set -e
` + shimSeedSnippet + `
remove_home=0
force=0

while [ $# -gt 0 ]; do
	case "$1" in
		--) shift; break ;;
		-r|--remove) remove_home=1; shift ;;
		-f|--force) force=1; shift ;;
		-R|--root|-P|--prefix)
			[ $# -ge 2 ] || { echo "userdel: option '$1' requires an argument" >&2; exit 2; }
			shift 2 ;;
		--root=*|--prefix=*) shift ;;
		-*)
			opts="${1#-}"
			shift
			while [ -n "$opts" ]; do
				c="${opts%"${opts#?}"}"
				opts="${opts#?}"
				case "$c" in
					r) remove_home=1 ;;
					f) force=1 ;;
					*) echo "userdel: invalid option -- '$c'" >&2; exit 2 ;;
				esac
			done ;;
		*) break ;;
	esac
done

[ $# -eq 1 ] || { echo "usage: userdel [options] LOGIN" >&2; exit 2; }
login="$1"

_qd_seed_accounts

home_dir="$(awk -F: -v u="$login" '$1 == u { print $6; found=1; exit } END { if (!found) exit 1 }' /etc/passwd)" || {
	echo "userdel: user '$login' does not exist" >&2
	exit 6
}

tmp="/etc/.passwd.$$.tmp"
awk -F: -v u="$login" '$1 != u { print }' /etc/passwd > "$tmp"
mv -f "$tmp" /etc/passwd

tmp="/etc/.group.$$.tmp"
awk -F: -v OFS=: -v u="$login" '
	NF == 4 {
		n = split($4, m, ",")
		out = ""
		for (i = 1; i <= n; i++) {
			if (m[i] != "" && m[i] != u) {
				out = (out == "" ? m[i] : out "," m[i])
			}
		}
		$4 = out
	}
	{ print }
' /etc/group > "$tmp"
mv -f "$tmp" /etc/group

if [ "$remove_home" -eq 1 ] && [ -n "$home_dir" ] && [ "$home_dir" != "/" ] && [ "$home_dir" != "/nonexistent" ] && [ -d "$home_dir" ]; then
	rm -rf "$home_dir"
fi
`

const shimGroupdel = `#!/usr/bin/sh
set -e
` + shimSeedSnippet + `
force=0

while [ $# -gt 0 ]; do
	case "$1" in
		--) shift; break ;;
		-f|--force) force=1; shift ;;
		-R|--root|-P|--prefix)
			[ $# -ge 2 ] || { echo "groupdel: option '$1' requires an argument" >&2; exit 2; }
			shift 2 ;;
		--root=*|--prefix=*) shift ;;
		*) break ;;
	esac
done

[ $# -eq 1 ] || { echo "usage: groupdel [options] GROUP" >&2; exit 2; }
group="$1"

_qd_seed_accounts

if ! awk -F: -v g="$group" '$1 == g { found=1 } END { exit !found }' /etc/group; then
	echo "groupdel: group '$group' does not exist" >&2
	exit 6
fi

tmp="/etc/.group.$$.tmp"
awk -F: -v g="$group" '$1 != g { print }' /etc/group > "$tmp"
mv -f "$tmp" /etc/group
`
