# Per-container root layout

Status: implemented, 2026-12-04. Scope: `soft` and `low`
sandboxes with the stock MSYS2 runtime. AppContainer needs a patched runtime
and is covered only under [Later: a patched runtime](#later-a-patched-runtime).

## Problem

The MSYS2 runtime (`msys-2.0.dll`, a Cygwin fork) has no notion of a container.
It derives everything from where its DLL lives:

- **Root.** `init_installation_root` (`winsup/cygwin/mm/cygheap.cc`) takes the
  DLL path from `GetModuleFileNameW` and resolves it with
  `GetFinalPathNameByHandleW`. It then strips `\usr\bin`, and the result is the
  installation root. No setting or environment variable overrides it.
- **Mount table.** The runtime reads it from `<root>\etc\fstab` and
  `<root>\etc\fstab.d\<user>`.
- **Account configuration.** `passwd`, `group` and `nsswitch.conf` are also
  opened under `<root>\etc`, not through the mount table.
- **Installation key.** A hash of the root path. It names the runtime's shared
  objects (`\BaseNamedObjects\msys-2.0S5-<key>`) and scopes its process table,
  its signals and its `ps` and `/proc` views.

Every container of an image runs the same `deploy\<hex>` files. So today all of
those containers share one `/`, one `fstab`, one process table and one set of
shared objects. There is nowhere to put a per-container `/tmp`, `/home` or
volume, and `low` containers share runtime state with each other.

Goal: give each container its own installation root, put every writable POSIX
path in the container's `data` directory, keep image files shared and
read-only, and need no runtime patch.

## Approach

Two directories do two different jobs:

- **`containers\<id>\root`** is the installation root. It holds only what the
  runtime finds physically: the DLL's directory, `fstab` and the account files.
- **`/`** is the image. `fstab` remounts it onto `deploy\<hex>` with Cygwin's
  `override` flag, and mounts the writable paths over it from `data`.

There are no junctions in `root\`, and image directories need no stubs. The
number of fixed mounts does not depend on the image.

## Findings

Tested on 2026-12-01 and 2026-12-02 on Windows 11 build 26300 with MSYS2 runtime
3.6.12. The probes were throwaway scripts and Go programs on an NTFS volume.
Those that ran on 2026-12-02 used a 39-file subset of MSYS2's `usr\bin`. None of
them are committed.

### Runtime

| Question | Result |
| --- | --- |
| Under quasidock's mitigations, does `fork` work? | Only with `"force_relocate": false`. The fork child starts without the parent's forced relocation, so its DLLs land elsewhere. |
| Can a junction give each container its own root? | No. The runtime resolves the junction, so both roots reported the shared tree. |
| Can a real per-container `usr\bin` of hardlinks? | Yes. Each root has its own installation root and process table. A `sleep` in one root did not appear in another root's `ps`, even with `/` mounted on the same `deploy`. |
| Can `fstab` move `/`? | Yes, with `override`. `find`, `realpath` and `$0/../../etc` from `/usr/libexec` all stay inside the container's view. A native path to `deploy\...\usr\bin\x.exe` converts back to `/usr/bin/x.exe`. |
| Does the automatic `/bin` mount still work? | Not by itself. It follows the new `/` to `deploy\...\usr\bin`. An explicit `/bin` line fixes it. |
| What happens to a program started from the shared `usr\bin`? | If its parent is a POSIX process, it inherits the container's root. If its parent is a native process, it loads the shared DLL and uses `deploy` as its root. |
| Do POSIX programs outside `usr\bin` find the DLL? | Yes, through `PATH`, when it contains `root\usr\bin`. With an empty `PATH`, they fail to load. |
| Where does the runtime read accounts? | Physical `root\etc`. An entry in the mounted `/etc/passwd` was invisible to `getent` until the same file was in `root\etc`. A replaced `root\etc\passwd` is picked up by running processes. |
| What is the mount limit? | 64 entries, counting `/`, `/bin` and every `fstab` line except `cygdrive`. Extra lines are dropped silently with exit code 0. In a table without an explicit `/bin`, overflow also breaks `/bin`. |
| Do spaces in `fstab` work? | In the source, yes, as `\040`. `#`, commas and non-ASCII characters also worked. In the target, no: the six-field form registered `/home/First\040Last` as `/home/First Last nt`. |
| Do mount points need to exist? | Not the last component, if its parent exists: `readdir` lists it. With a missing parent, direct access works, but listing the parent and `mkdir -p` do not. |
| Does a junction under a mount point hurt? | Yes. `stat` reports a directory but `readdir` reports a link, so `find` does not descend. An empty real directory works, and so does no directory at all. |

The layout below then ran through `process.Output` with the `soft` and `low`
launch settings on a protected `deploy`. This run mounted `/home` from `root\`
instead of `data\posix`, and protected all of `root\`. In both sandboxes:

- Writes to `/`, `/usr/bin`, `/usr/lib` and `/usr/bin/ls.exe` were refused.
- Writes to `/etc`, `/var`, `/tmp`, `/home/user`, `/dev/shm` and a volume under
  `/var/lib` worked.
- `shm_open`, `sem_open` and `mq_open` worked, and 100 of 100 forks succeeded.

The only difference was `chmod -w /usr/bin/ls.exe`, which `soft` allowed. See
[Shared file protection](#shared-file-protection).

A second run, under `low` only, mounted `/home` from `data\posix` and added
volumes at `/var/lib/db` and at `/srv/app/data`, with no `/srv` in the image.
Writes, `find`, `mkdir -p` and `cygpath` worked in both volumes.

Under `appcontainer` the runtime dies at startup.
`NtCreateDirectoryObject(\BaseNamedObjects\msys-2.0S5-<key>)` returns
`0xC0000022`, because AppContainers may create named objects only in their own
namespace.

### Hardlinks and ACLs

| Question | Result |
| --- | --- |
| Can quasidock hardlink files in `deploy\<hex>` today? | No. Linking requires `FILE_WRITE_ATTRIBUTES` (`0x100`) on the source, which `acl.Protect` denies. |
| Does an ACL change on `root\` affect `deploy`? | **Yes.** Links share one security descriptor. A `SetNamedSecurityInfo` call on `root\` re-inherits into the linked files and removes the deny they inherited from `deploy`. Even a non-inheritable entry does this. The shared file then became writable. |
| Does a non-inheriting DACL on each linked file prevent that? | Yes. The files stayed write-protected through `acl.Protect` and `acl.Unprotect` on `root\` and an inheritable grant on a common parent. |
| Does removing a link touch the shared file? | With `os.Remove`, it can. If the file is read-only, Go clears the attribute and retries, which clears it for every link. Unlinking with `FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE` leaves it alone. |
| What does it cost? | For 900 small files: 0.11 s to set the DACLs, 0.92 s to link and 0.13 s to unlink. Linking all of `usr` (28,363 files) took 37 s serially and 23 s with 4 workers. |

## Design

### Layout

```text
containers\<id>\
  root\                      new; written by quasidock only
    usr\bin\                 hardlinks to every file in the image's usr\bin, recursively
    etc\fstab                regenerated on every start
    etc\passwd, group, nsswitch.conf
                             copied from data\posix\etc on every start
  data\                      labelled as today; every write lands here
    home\                    HOME and USERPROFILE (existing), mounted at /home/user
    posix\etc\               seeded from the image, mounted at /etc
    posix\var\               seeded from the image, mounted at /var
    posix\tmp\               TMP and TEMP, mounted at /tmp
    posix\home\user\         empty; gives /home/user a parent
    posix\dev\{shm,mqueue}\  mounted at /dev/shm and /dev/mqueue
    posix\<path>\            parents of POSIX-target volumes
    <subpath>\               ${data} volume junctions (existing)
```

`root\usr\bin` must be a real directory, because the runtime resolves the path
of the DLL it loaded, and Windows loads that DLL from the executable's own
directory. A hardlink has no other "final" path. Every file is linked, not just
`msys-2.0.dll`, so that native programs and quasidock itself can start any tool
from `root\usr\bin`. Subdirectories of `usr\bin`, such as perl's `core_perl`,
become real directories with linked files.

`root\etc` is on no POSIX path, so a container can't change its mount table
through `/etc`. Under `low`, all of `root\` keeps its default Medium label.

### Mount table

quasidock writes `root\etc\fstab` with absolute Windows paths:

```text
# generated by quasidock
none / cygdrive binary,posix=0,noacl 0 0
C:/.../deploy/<hex>                          /            ntfs override,binary,posix=0,noacl 0 0
C:/.../containers/<id>/root/usr/bin          /usr/bin     ntfs binary,posix=0,noacl 0 0
C:/.../containers/<id>/root/usr/bin          /bin         ntfs binary,posix=0,noacl 0 0
C:/.../containers/<id>/data/posix/etc        /etc         ntfs binary,posix=0,noacl 0 0
C:/.../containers/<id>/data/posix/var        /var         ntfs binary,posix=0,noacl 0 0
C:/.../containers/<id>/data/posix/root       /root        ntfs binary,posix=0,noacl 0 0
C:/.../containers/<id>/data/posix/tmp        /tmp         ntfs binary,posix=0,noacl 0 0
C:/.../containers/<id>/data/posix/home       /home        ntfs binary,posix=0,noacl 0 0
C:/.../containers/<id>/data/home             /home/user   ntfs binary,posix=0,noacl 0 0
C:/.../containers/<id>/data/posix/dev/shm    /dev/shm     ntfs binary,posix=0,noacl 0 0
C:/.../containers/<id>/data/posix/dev/mqueue /dev/mqueue  ntfs binary,posix=0,noacl 0 0
D:/pgdata                                    /var/lib/postgresql/data  ntfs binary,posix=0,noacl 0 0
```

- **`noacl` everywhere.** The runtime never writes POSIX-mode DACLs over
  quasidock's labels and protection.
- **Explicit `/bin`.** Without it, `/bin/sh` resolves to the shared tree.
- **Fixed home name.** Home is always `/home/user`, not `/home/<user>`. The
  path is then the same on every host, so images and commits can refer to it,
  and account names with spaces or a `DOMAIN+` prefix never reach `fstab`.
- **`/tmp` is outside home.** For `rootfs` images, `TMP` and `TEMP` move from
  `data\home\AppData\Local\Temp` to `data\posix\tmp`. Native and POSIX tools
  still agree, and `find ~` or `tar ~` no longer walks `/tmp`.
- **cygdrive stays `/`.** The runtime needs `/c/...` to convert paths for native
  programs. It exposes nothing new under `low`: reads were never confined, and
  writes are limited by the token.

**Encoding.** The file is UTF-8 without a BOM. In sources, spaces are written
as `\040`. Targets that contain whitespace are rejected. (MSYS2's two-field form
accepts them, but has no place for the mount options.)

**Budget.** The table holds 64 entries. The fixed lines above use 11, which
leaves 53 for volumes and the parents they need. `create` rejects a container
whose mounts exceed the budget. `start` checks again before it writes `fstab`,
because some parents depend on the deployed image. Nothing may rely on the
runtime to report overflow.

### Volumes

A `rootfs` image also accepts an absolute POSIX mount target, such as
`-v vol:/var/lib/postgresql/data`.

- **Normalized form.** `/<path>` is stored as `${data}/posix/<path>`, and
  `/home/user/<path>` as `${data}/home/<path>`. `DataExclusions`, `commit` and
  `diff` then work on it unchanged.
- **`fstab` line.** It names the volume's real directory (`m.Source`), not a
  path under `data`.
- **Under `data\posix`.** The target gets no junction, because one there breaks
  `find`, and needs no directory of its own. Native programs reach the volume
  through the Windows path that MSYS2 converts arguments and environment
  variables to.
- **Missing parents.** quasidock creates them in `data\posix`. They show up in
  `diff` and `commit`, as mount points do in Docker. If the image has no such
  top-level directory (`/srv/app/data` when there is no `/srv`), it also
  mounts `data\posix\srv` at `/srv`, which takes one more entry. If the image
  has the top-level directory but not a deeper parent (`/opt/app/data` with only
  `/opt`), it mounts the first missing directory instead.
- **Rejected targets.** `/`, `/usr/bin`, `/bin`, `/proc`, `/dev` and anything
  below them, and any target that collides with a fixed mount, except `/etc`,
  `/var`, `/root`, `/tmp` and `/home/user`, where the volume replaces the fixed line.
  `${data}` itself is also rejected, because it would hide `data\posix`.

Existing `${data}/<subpath>` mounts keep their junctions. One inside
`${data}/home` also gets an `fstab` line, but `find ~` does not descend into it.

### Account files and virtual users

The runtime ignores the mounted `/etc` for `passwd`, `group` and
`nsswitch.conf`. Built MSYS2 images seed standard POSIX `/etc/passwd` and
`/etc/group` defaults (`root`, `daemon`, `bin`, `sys`, `www-data`, `nobody`,
plus standard groups) alongside POSIX account management shims (`useradd`,
`adduser`, `groupadd`, `addgroup`, `usermod`, `userdel`, `groupdel`, `nologin`)
in `/usr/bin` (and `/usr/sbin/nologin`). Missing shims are also populated in
`root\usr\bin` for pre-existing images.

On start (and during MSYS2 `RUN` build stages), Quasidock resolves the active
Docker/POSIX user spec (`--user` / `USER` / default `root`) against
`data\posix\etc\{passwd,group}` and projects it through `rootfs.IdentityBackend`
(`StockPasswdBackend` today):

- `data\posix\etc\passwd` and `data\posix\etc\group` stay host-independent and
  never contain Windows SIDs (build cleanup strips any build-time SIDs before
  layer capture).
- `root\etc\passwd` and `root\etc\group` bind the current Windows token's user
  SID, primary group SID, and available enabled supplementary group SIDs onto
  the active POSIX user/group entries.
- `root\etc\nsswitch.conf` uses `passwd: files`, `group: files`, and
  `db_enum: files` so `id`, `whoami`, `getent`, and `chown` stay isolated from
  host Windows accounts and groups.
- `HOME`, `USER`, `LOGNAME`, `USERNAME`, and `SHELL` default to the resolved
  user's profile (overridable by image `ENV` and `-e`).
- An IOCP `AccountWatcher` monitors `/etc` (`data\posix\etc` or a replacement
  mount) so runtime `useradd`/`usermod`/`groupadd` edits re-sync immediately to
  `root\etc` and any active `exec -u` alt-roots.
- `exec -u` with a different user on stock MSYS2 prepares a cached isolated
  root under `containers\<id>\root-u\<key>` (excluded from `system df` and
  cleaned up on start/`rm`) so PID 1's identity never races with the exec user.
  A future patched `msys-2.0.dll` can replace `StockPasswdBackend` behind
  `IdentityBackend` with `NeedsIsolatedExecRoot() == false`.
- The sources are container-controlled, so they are opened without following
  reparse points and have a size limit.

Making `root\etc` a junction to `data\posix\etc` also works and needs no copy.
It was rejected because it makes `fstab` container-writable. A package script
that rewrites `/etc/fstab` would silently remove the mounts for the next POSIX
process tree. quasidock would also write `fstab` into a directory the container
controls.

### Seeding `/etc`, `/var`, `/root`, and `/home`

The image's `DataLayer` is the only seed. For a `rootfs` image, `build` moves
`etc/`, `var/`, `root/`, and `home/` out of the app layer into a data layer as
`posix/etc`, `posix/var`, `posix/root`, and `posix/home`. Nothing is copied from
`deploy` when a container is created.

- **Deletions stay deleted.** `commit` already replaces the whole data layer, so
  a file deleted from `/etc` and committed is absent from the next container.
  Filling in missing files from the app layer would bring it back.
- **No new seeding code.** `SeedContainerData`, `ContainerDiff` and
  `DataExclusions` already share that seed. A fresh container shows no
  differences, and mounts over `/etc`, `/var`, or `/root` are respected.
- **Runtime directories.** `build` adds empty `posix/root`, `posix/tmp`,
  `posix/home`, `posix/home/user`, `posix/dev/shm` and `posix/dev/mqueue`
  directories to the same seed. Start recreates any that are missing.

`build` also drops files that would mislead or fail in a container:
`etc/fstab`, `etc/fstab.d`, and `etc/post-install/*.post`. The last create
symlinks, write under `/dev`, or copy host files on the first `bash -l`.

Two existing checks assume that a data layer means a commit, and must tell the
two apart: recipe dependencies
([`internal/builder/deps.go`](../internal/builder/deps.go)) and `push --sources`
([`internal/remote/remote.go`](../internal/remote/remote.go)).

### Shared file protection

Only files that get hardlinked change. `acl.Protect` and its `FILE_MODIFY`
(`0x10156`) deny stay as they are, so other images and existing deployments need
no migration.

Before the first root is built from a deployment, quasidock *pins* each file in
its `usr\bin`. Pinning replaces the DACL with a protected (non-inheriting) one:

```text
D:P(D;;0x10056;;;<user>)(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;<user>)
```

The deny is `FILE_MODIFY` without `FILE_WRITE_ATTRIBUTES`, which is what linking
needs. Because it isn't inherited, no ACL change on `root\`, `containers\` or the
store can remove it.

**Protection is a precondition.** `Store.Deploy` ignores errors from
`acl.Protect`, which is acceptable only while nothing links to those files. For
a `rootfs` image:

1. `acl.Protect` on the deployment must succeed.
2. Every file in `usr\bin` must be pinned, and its DACL read back and checked.
3. Only then are links created. Any failure fails the start.
4. Each later start checks the pin on `msys-2.0.dll` and repeats steps 1 and 2
   if it is missing.

`root\usr\bin` itself gets `acl.Protect` after linking. This stops accidental
writes to `/usr/bin` under `soft`.

**What a `soft` container can still do:** change timestamps and attribute flags
on files in `usr\bin`, including `chmod -w`, and hardlink them. It can't write
or delete them by accident. It runs as you, so it could change the DACL on
purpose, as it can today. Under `low`, the Medium label blocks all of this.

**Unlinking.** Everything that removes links, including deployment deletion,
uses `FileDispositionInfoEx` with `FILE_DISPOSITION_POSIX_SEMANTICS` and
`FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE`. It must not use `os.Remove`, and it
must never clear `FILE_ATTRIBUTE_READONLY`. That rules out
[`mounts.RemoveTree`](../internal/mounts/mounts.go) as it is today.

### Launch

- **Commands.** quasidock resolves them as today. If the result is under
  `deploy\<hex>\usr\bin`, it substitutes `root\usr\bin`. This applies to
  `findCommand`, `Placeholders.CommandPath`, `execRuntime.command` and the
  image's `path` entries. `CommitConfiguration` maps it back to
  `${app}/usr/bin`.
- **POSIX paths.** An absolute POSIX path in `entrypoint`, `cmd[0]` or `workdir`
  is translated with the same table that generates `fstab`, longest prefix
  first. Other arguments are left to the runtime.
- **`PATH`.** The image's native entries, such as `clang64\bin`, come first,
  then `root\usr\bin`. This is MSYS2's own order, so native `python`, `cmake`
  and `curl` aren't shadowed. `deploy\<hex>\usr\bin` is never on `PATH`.
  `MSYS2_PATH_TYPE=inherit` keeps the order under `bash -l`.
- **`HOME` and `USERPROFILE`.** Unchanged. The runtime shows them as
  `/home/user`.
- **Mitigations.** Images with a root run without forced relocation.
- **`exec`.** It uses the same root and `fstab`, and rewrites neither.

No `${rootfs}` placeholder is needed: the Windows path of `/` is `${app}`.

### Lifecycle

| Event | Work |
| --- | --- |
| Create | Check the mount budget and targets. Seed `data` from `DataLayer`, as today. `root\` is not built here, because `Create` runs its callbacks under the global `containers/index.lock` and does not deploy the app layer. |
| Start | Deploy the app layer. Build `root\` if it is missing, or if its `msys-2.0.dll` is not the same file as the one in `deploy`. Build in a sibling directory and rename it into place. Then label `data` and attach mounts (as today), create missing parents, sync the account files, write `fstab` and launch. |
| `rm` | `acl.Unprotect` on `root\usr\bin`, then unlink as described above. |
| `commit`, `export` | Capture `data` as today. `root\` is never captured. |
| Image removal, `prune` | A stopped container's links keep the `usr\bin` files on disk until the container is removed. A redeployed image has new files, so the next start rebuilds `root\`. |
| `system df` | Leave `root\` out of `containerDiskUsage` and check `containerDirSize`. Otherwise every container counts all of `usr\bin` as its own. |

The first start of a container is about 1 ms per `usr\bin` file slower. A crash
during it leaves a container that `rm` can still find, because `state.json`
already exists.

### Recipe and image config

```json
"rootfs": "msys2"
```

A new top-level recipe field, copied into the app config.

- **Version gate.** It needs a v5 config media type. Older binaries would ignore
  the field in a v4 config and launch from `deploy` without a root.
- **Validation.** The image must contain `usr/bin/msys-2.0.dll`.
  `"force_relocate": true` is rejected, and `false` is implied.
  `ForcesRelocation` and `DescribeRelaxed` take it into account.
- **No AppContainer.** Running with `appcontainer` is an error. The runtime can't
  start there, and pinned files don't inherit package grants.
- **No lazy deployment.** `rootfs` layers are always downloaded whole. Links
  can't be made safely out of a Cloud Files sync root, and `Helper.finish()`
  ([`internal/lazy/helper.go`](../internal/lazy/helper.go)) replaces `deploy\<hex>`
  under stopped containers. The default threshold is 32 MiB, so most MSYS2
  images would otherwise be lazy.
- **Display.** `image info`, `pull` and `build` show it.

`"msys2"` is the only value at first. Cygwin would differ in DLL name and
layout: `bin\cygwin1.dll`, with one directory stripped instead of two.

### Symlinks and sockets

`format.Extract` rejects symlinks and skips hardlink entries. `CopyData` fails on
reparse points, and captures drop `FILE_ATTRIBUTE_SYSTEM`, which marks Cygwin's
`!<symlink>` and `!<socket >` files. Policy for the first version:

- **Image layers.** `build` replaces symlinks and hardlink entries in MSYS2
  packages with copies, and fails on a link it can't resolve inside the image.
- **`data`.** `commit` and `export` keep failing on reparse points. They also
  fail, with the path, on a system-attribute file that starts with one of those
  markers, instead of saving it as a plain file. MSYS2's `ln -s` copies by
  default, so this should be rare.

### Isolation

- Container writes still go only to `data` and its volumes, so the existing
  `low` guarantees are unchanged.
- Accidental POSIX writes outside the writable mounts are refused under both
  `soft` and `low`. Under `soft` this is not a security boundary, as today.
- Separate process tables and installation keys keep containers from seeing
  each other's runtime state by accident. They are not a security boundary.
  Windows tools still list every process. The shared objects sit in the global
  `\BaseNamedObjects` with a key derived from a predictable path, and any
  process running as the same user at Low integrity can open them.

## Limits

- **Native parents.** A native program that starts a POSIX tool by its
  `deploy\<hex>\usr\bin` path gets `deploy` as its root. `PATH`, `cygpath` and
  argument conversion all give the `root\usr\bin` path, so this takes an
  explicit `${app}/usr/bin/...` in a config file or variable.
- **Host paths.** `mount`, `cygpath -w` and native programs show store paths.
- **Containers per image.** NTFS allows 1,024 names per file. When linking fails
  with `ERROR_TOO_MANY_LINKS`, quasidock copies that file into `root\usr\bin`
  instead. The root works the same and only uses more disk.
- **Local NTFS on one volume.** Hardlinks require `deploy\` and `containers\` on
  the same NTFS volume. `win32.RequireLocalNTFS` covers the file system; the
  same-volume check is new.
- **Lower layers.** In the first version, `from` bases can't contribute POSIX
  files.

## Multi-layer images

Images that layer MSYS2 packages, such as an `msys2-base` image under a
toolchain image under an app, need a merged view. Package layers overlap in the
same directories (`usr\bin`, `clang64\bin`, `clang64\lib`), and mounts can't
merge two directories.

The proposed answer is a merged tree per image, `unions\<image>\`, built of
hardlinks to each layer's files, with later layers winning. `/` is then mounted
on the union instead of `deploy\<hex>`. Nothing else in the layout changes.
`build` merges the layers' `etc` and `var` into the app's one data layer.

Constraints to settle before building it:

- **Every linked file must be pinned**, not just `usr\bin`. Otherwise any ACL
  change on `unions\` removes protection from the layers below. At the measured
  rate, pinning 70,000 files takes about 9 s, once per layer.
- **AppContainer images can't share pinned layers**, because pinned files don't
  inherit package grants. A base layer used by both kinds of image needs
  explicit grants or a separate deployment.
- **Link names are shared.** Every union and every container root uses names of
  the same base-layer files, so the 1,024 limit applies to the base layer, not
  to one image.
- **First use is slow.** About a minute for 70,000 links, which is half of
  `supervisorStartupTimeout`. The union should be built at pull time or
  reported as progress. Subtrees that come from a single layer can be mounted
  from that layer instead, at one `fstab` entry each.
- **Bookkeeping.** `unions\<image>` needs a lock against `rmi` and `prune`, and
  `system df` must not count it twice.

## Alternatives considered

- **Junction-only root.** Fails, because the runtime resolves its DLL through
  the junction.
- **Hardlinked `usr\bin` plus junctions for everything else.** This was the
  previous version of this design. MSYS2 reports junctions as symlinks, so
  `find`, `du` and `os.walk` stop at them, and scripts that resolve `$0` escape
  to the shared tree. It also needs stubs for each mounted directory, and lets
  `soft` containers write into `root\`.
- **Hardlinked `usr\bin` plus one `fstab` mount per image directory.** Fixes the
  junction problems, but uses up to 20 or so of the 64 entries and still needs
  stubs. Remounting `/` does the same job with one entry.
- **Narrowing `acl.Protect` for all images.** Exposes attributes of every shared
  file, needs an upgrade path for existing ACLs, and still loses its protection
  when ACLs propagate from `root\`.
- **Hardlink the whole tree per container.** Docker-like semantics, but tens of
  seconds per container (37 s for `usr` alone).
- **Strip `msys-2.0.dll` from the image and load a per-container copy from
  `PATH`.** Fragile. Windows searches the working directory before `PATH`, so a
  stray `msys-2.0.dll` there would win. The runtime also rebuilds child
  processes' `PATH` from the POSIX `PATH`, which can drop the directory.
- **One shared root per image.** Gives no per-container `/tmp`, `/home`,
  volumes or runtime state.
- **Patched runtime with a root override.** Simplest at run time. It is
  deferred, not rejected; see below.

## Later: a patched runtime

AppContainer needs a patched runtime regardless: it must create its object
directories in the AppContainer's own namespace
(`GetAppContainerNamedObjectPath`).

The same patch set can let `init_installation_root` take the root from an
environment variable set by quasidock. Then:

- `root\usr\bin`, the hardlinks and the pinned DACLs go away. Deployments that
  were pinned need inheritance restored on those files.
- `root\` shrinks to `etc\`, and the `/usr/bin` and `/bin` lines are dropped.
- The first start costs almost nothing.

The POSIX view, the `fstab` and the `data` layout stay the same, so images built
for the first version keep working. The cost is building and rebasing
`msys2-runtime` with MSYS2's own toolchain.

## Decisions

| Decision | Position | Status |
| --- | --- | --- |
| Ship hardlinks now, or patch the runtime first | Hardlinks now; patch together with AppContainer support | Decided |
| Writable `/etc` and `/var`, or read-only from the image | Writable copies in `data` | Decided |
| How `/` reaches the image | One `override` mount onto `deploy\<hex>`, no junctions | Proposed |
| How linked files are protected | Pinned DACL on `usr\bin` files only; `acl.Protect` unchanged | Proposed; replaces "narrowed deny for all images" |
| Seed for `/etc` and `/var` | `DataLayer` only, written by `build` | Proposed |
| `passwd`, `group` and `nsswitch.conf` | Copied to `root\etc` on every start | Proposed |
| Home directory name | Fixed `/home/user` | Proposed |
| `TMP` and `TEMP` for `rootfs` images | `data\posix\tmp` | Proposed |
| POSIX paths in `entrypoint`, `cmd[0]` and `workdir` | Translated in the first version | Proposed |
| POSIX files from lower layers in the first version | Single layer only; add per-image unions after | Open |

## Still to verify

Acceptance tests, through quasidock itself:

- Delete an image-provided `/etc` file, `commit`, and create a container from
  the result. The file must stay absent, and `diff` must be empty.
- `create`, `run`, `exec`, `rm`, `diff`, `system df` and `prune` with a real
  MSYS2 image, including perl's subdirectories in `usr\bin`.
- A failed `acl.Protect` or pin must fail the start and leave no `root\`.
- `rm` of one container after `chmod -w` under `soft` must leave the attribute
  and the DACL of the shared files unchanged.
- 54 volumes under `/var` work, and 55 are rejected at `create`.
- An account added to `/etc/passwd` at build time resolves with `getent` and
  `chown`, and one replaced at run time resolves after a restart.

Open questions about the runtime and Windows:

- `override` on `/` in newer MSYS2 runtimes. The probe should become a test that
  runs against each pinned runtime version.
- `db_home` for domain and Microsoft accounts, and account names with spaces.
- Native build tools (`cmake`, `ninja`, `make`) that start POSIX shells, with
  paths from `cygpath` and from their own caches.
- The copy fallback at the NTFS link limit.
- Whether MSYS2's default `ln -s` behavior holds for the packages that images
  will use.
