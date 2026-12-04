# Experimental MSYS2 Runtime (`"rootfs": "msys2"`) — Empirical Evaluation

> Evaluated on **Windows 11 (`Microsoft Windows NT 10.0.26300.0`, 16 logical CPUs, local NTFS)** on branch `experiment/msys2` using [`run-msys2/scripts/evaluate.ps1`](scripts/evaluate.ps1).

## Executive Summary

| Question | Answer |
|---|---|
| **1. How much larger do image sizes grow?** | Compared to native `busybox` (**0.43 MiB** compressed / **0.69 MiB** deployed), `msys2-minimal` adds **+14.96 MiB** compressed (**15.39 MiB** total, **36.79 MiB** deployed, 6,087 files) and `msys2-base` adds **+93.49 MiB** compressed (**93.92 MiB** total, **224.97 MiB** deployed, 13,517 files). Because Quasidock currently packs each derived image as a single app layer, every MSYS2-based app repeats that base footprint today (`+15.4 MiB` or `+93.9 MiB` per image), whereas multi-layer sharing would shrink derived app layers to their true delta (**~16–33 KiB** for scripts/config; **~2.90 MiB** for `pacman -S mingw-w64-ucrt-x86_64-jq`). Crucially, **multi-stage builds (`FROM msys2-base AS builder` -> `FROM scratch`)** eliminate runtime size overhead entirely: shipping native UCRT64 `jq` via `FROM scratch` is **0.56 MiB** (**5 files**) and runs under `AppContainer`. |
| **2. Does it introduce performance/latency regression?** | **Zero regression on non-`rootfs` native images** (`cfg.Rootfs == ""` executes no extra Win32/ACL/hardlink/fstab code). On MSYS2 images, **warm start (`136.8–140.1 ms`) and `exec` (`53.2–56.1 ms`) match native baselines** (`busybox` warm start `130.6 ms`, `exec` `58.2 ms`). **Cold container `run --rm`** grows by **+383 ms (3.2x)** on `msys2-minimal` (`557.3 ms` vs `174.4 ms`) and **+1,199 ms (7.9x)** on `msys2-base` (`1,373.7 ms`), driven linearly by per-container NTFS hardlinking (`209` vs `456` files in `usr\bin`), `DataLayer` seeding (`23` vs `317` files), and hardlink unlinking on `rm`. One-time per-deployment DACL pinning adds **~69 ms** (`msys2-minimal`) / **~169 ms** (`msys2-base`) on first start only. In-container `fork`+`exec` takes **~25 ms/spawn** (vs **~15.3 ms/spawn** for native Win32 `busybox`, **1.59x**), with **<2% difference** between `low` and `soft`. |
| **3. Can it make Dockerfile `RUN` working?** | **Yes — for POSIX shell & Windows/MSYS2 toolchains**, wired directly under `quasidock build` with **no new CLI flags** (`quasidock.json` retains precedence over `Dockerfile`). Verbatim `RUN` (shell form, exec form, `RUN <<EOF` and inline heredocs, functions, loops, pipes, `sed`/`awk`/`tar`/`chmod`/`ln -s`), `/etc` & `/var` mutations (including `/etc/passwd` + runtime `getent`), live `pacman -Sy` installs, `#!` shebang entrypoints, `FROM ubuntu:24.04` base mapping, and multi-stage `COPY --from` into `msys2-minimal` or `scratch` all work end-to-end under `low` sandbox. Remaining hard limits are Windows/MSYS2 platform boundaries: no Linux ELF binaries or `apt`/`apk`/`.deb` packages, no `AppContainer` for `msys-2.0.dll`, no live `msys-2.0.dll` overwrite during `RUN`, NTFS case-insensitivity (`posix=0`), and Windows reserved filenames (`CON`, `NUL`, etc.). |

---

## 1. Image Size & Disk Footprint

### 1.1 Built Image Comparison (gzip layers)

| Image | Rootfs | Total Image | App Layer (gzip) | DataLayer (gzip) | Deployed Size | Deployed Files | `usr/bin` Files (Bytes) | Growth vs `busybox` |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `busybox` (`recipes/busybox.json`) | *(native)* | **0.43 MiB** (446,706 B) | 0.43 MiB | — | 0.69 MiB | 1 | 0 (0 B) | baseline (1.0x) |
| `multistage-scratch` (`msys2-base` -> `scratch` `jq`) | *(native)* | **0.56 MiB** (583,678 B) | 0.56 MiB | — | 1.31 MiB | 5 | 0 (0 B) | +0.13 MiB (1.3x) |
| `msys2-minimal` (23 pinned `.pkg.tar.zst`) | `msys2` | **15.39 MiB** (16,136,213 B) | 15.38 MiB | 0.01 MiB (11.7 KiB) | 36.79 MiB | 6,087 | 209 (29.67 MiB) | **+14.96 MiB (36.1x)** |
| `posix-shell` (`FROM msys2-minimal` + shell `RUN`) | `msys2` | **15.40 MiB** (16,152,028 B) | 15.39 MiB | 0.01 MiB (12.1 KiB) | 36.79 MiB | 6,090 | 209 (29.67 MiB) | +15.8 KiB over minimal |
| `accounts` (`FROM msys2-minimal` + `/etc/passwd` `RUN`) | `msys2` | **15.42 MiB** (16,169,754 B) | 15.41 MiB | 0.01 MiB (11.8 KiB) | 36.79 MiB | 6,087 | 209 (29.67 MiB) | +33.5 KiB over minimal |
| `multistage-app` (`msys2-base` -> `msys2-minimal`) | `msys2` | **15.41 MiB** (16,163,192 B) | 15.40 MiB | 0.01 MiB (11.7 KiB) | 36.79 MiB | 6,089 | 209 (29.67 MiB) | -78.51 MiB vs `msys2-base` |
| `msys2-base` (official `20261120.tar.zst`) | `msys2` | **93.92 MiB** (98,483,203 B) | 90.47 MiB | 3.45 MiB | 224.97 MiB | 13,517 | 456 (112.38 MiB) | **+93.49 MiB (220.5x)** |
| `ubuntu-compat` (`FROM ubuntu:24.04` -> `msys2-base`) | `msys2` | **93.91 MiB** (98,470,143 B) | 90.46 MiB | 3.45 MiB | 224.97 MiB | 13,518 | 456 (112.38 MiB) | ~0 delta over base |
| `pacman-jq` (`FROM msys2-base` + `pacman -Sy jq`) | `msys2` | **96.82 MiB** (101,524,278 B) | 93.21 MiB | 3.61 MiB | 233.15 MiB | 15,350 | 456 (112.38 MiB) | +2.90 MiB over base |

**Key size findings:**
- **Compression codec impact**: The upstream `msys2-base-x86_64-20261120.tar.zst` archive is **41.75 MiB** (zstd), whereas re-packing the same tree into OCI `gzip` produces **90.47 MiB** (+2.17x larger than zstd) because gzip's 32 KiB sliding window cannot deduplicate shared ELF/PE boilerplate across 13,517 files. Adding OCI zstd layer support (`application/vnd.oci.image.layer.v1.tar+zstd`) would cut `msys2-base` transfer size by ~50% immediately.
- **Terminfo file-count inflation**: In `msys2-minimal`, `usr/share/terminfo` alone contributes **2,896 of 6,087 files (47.6% of all deployed files)** for only **3.21 MiB** uncompressed. Trimming `usr/share/terminfo` to common terminals (`xterm*`, `vt100`, `dumb`) would roughly halve both file count and deployment time.
- **eStargz overhead** (note: lazy serving is disabled for `rootfs: "msys2"` images since `usr\bin` must be locally pinned & hardlinked before start):
  - `msys2-minimal`: `15.38 MiB` gzip -> `18.57 MiB` eStargz (**+20.80%**, driven by per-file gzip streams on 6,087 small files)
  - `msys2-base`: `90.47 MiB` gzip -> `98.76 MiB` eStargz (**+9.16%**)
- **Single-layer duplication vs. multi-layer projection**: Because Quasidock's v1 single-layer model flattens each derived `rootfs` image into its own app layer, building 10 derived apps currently stores **154 MiB** (`msys2-minimal`) or **939 MiB** (`msys2-base`). With multi-layer OCI base-layer sharing (deploying base + delta layers), 10 derived apps would store **~15.6 MiB** (`msys2-minimal` + deltas) or **~97 MiB** (`msys2-base` + deltas) — an **~85–90% savings** across a multi-image store.

### 1.2 Per-Container Disk Footprint

Because `containers\<id>\root\usr\bin` uses **NTFS hardlinks** into the shared `deploy\<hex>\usr\bin`, each container allocates **zero extra data blocks** for binaries/DLLs:

| Image | `containers\<id>\data` (Unique Disk Bytes) | `containers\<id>\root\etc` | `root\usr\bin` Hardlinks | Extra NTFS Data Bytes for `root\usr\bin` | Apparent `root\usr\bin` Size (Excluded from `system df`) |
|---|---:|---:|---:|---:|---:|
| `busybox` | 0 B (0 files) | 0 B | 0 | 0 B | 0 B |
| `multistage-scratch` | 0 B (0 files) | 0 B | 0 | 0 B | 0 B |
| `msys2-minimal` | **32.0 KiB** (23 files) | 2,454 B (2 files) | 209 | **0 B** | 29.67 MiB |
| `msys2-base` | **4.22 MiB** (317 files) | 2,454 B (2 files) | 456 | **0 B** | 112.38 MiB |

---

## 2. Performance & Latency Regression

All latencies were measured over **N = 10** runs (with 1 warmup run) for lifecycle operations and **N = 5** runs for in-container workloads.

### 2.1 Zero Regression on Non-`rootfs` Images

- Code-path check: When `cfg.Rootfs == ""` (`FormatVersion <= 4`), `createContainer`, `launchContainer`, `prepareContainerMounts`, `execRuntime.command`, and `Store.Deploy` skip all `rootfs` mount-table construction, DACL pinning, hardlinking, `fstab` generation, and account syncing.
- Measured native baselines:
  - `multistage-scratch` (`jq.exe --version`, `low`): `run --rm` **159.8 ms** p50 (`create` 30.3 ms, `coldStart` 128.9 ms, `warmStart` 117.8 ms, `rm` 36.1 ms).
  - `multistage-scratch` (`appcontainer`): `run --rm` **179.5 ms** p50.
  - `busybox` (`sh -c "echo ok"`, `soft`): `run --rm` **174.4 ms** p50 (`create` 30.3 ms, `coldStart` 137.6 ms, `warmStart` 130.6 ms, `exec` 58.2 ms, `rm` 36.0 ms).
  - *(Note: `busybox-w64` statically imports `user32.dll`, which fails `DllMain` with `0xC0000142` under `low` in a headless non-interactive WindowStation; MSYS2 `bash.exe` and UCRT64 `jq.exe` do not import `user32.dll` and run cleanly under `low`.)*

### 2.2 One-Time Build/Deploy & First-Start DACL Pinning (Fresh Store, Cached Downloads)

| Image | Build + Deploy | First Start (includes `Protect` + `PinTree`) | Subsequent Cold Start (no pin) | One-Time Pin Cost | Warm Start |
|---|---:|---:|---:|---:|---:|
| `busybox` (`soft`) | 116.8 ms | 161.9 ms | 149.7 ms | — | 151.9 ms |
| `msys2-minimal` (`low`, 209 `usr\bin` files) | **7,008.7 ms** | 466.9 ms | 397.6 ms | **~69.3 ms** | 136.4 ms |
| `msys2-base` (`low`, 456 `usr\bin` files) | **21,457.0 ms** | 843.9 ms | 674.6 ms | **~169.3 ms** | 474.5 ms *(first warm)* |

### 2.3 Container Lifecycle Latency Breakdown (p50 / p95, N = 10)

| Image & Sandbox | `run --rm` p50 (p95) | `create` p50 | `coldStart` p50 | `warmStart` p50 | `exec` p50 | `rm` p50 |
|---|---:|---:|---:|---:|---:|---:|
| `scratch` (`jq`, `soft`) | **156.2 ms** (167.0) | — | — | — | — | — |
| `scratch` (`jq`, `low`) | **159.8 ms** (182.6) | 30.3 ms | 128.9 ms | 117.8 ms | n/a | 36.1 ms |
| `scratch` (`jq`, `appcontainer`) | **179.5 ms** (200.2) | — | — | — | — | — |
| `busybox` (`soft`) | **174.4 ms** (180.3) | 30.3 ms | 137.6 ms | 130.6 ms | 58.2 ms | 36.0 ms |
| `msys2-minimal` (`low`) | **557.3 ms** (642.7) | **60.7 ms** | **421.4 ms** | **140.1 ms** | **53.2 ms** | **118.3 ms** |
| `msys2-minimal` (`soft`) | **559.6 ms** (1,009.3) | 63.3 ms | 405.3 ms | 136.8 ms | 53.8 ms | 118.9 ms |
| `msys2-base` (`low`) | **1,373.7 ms** (1,427.9) | **361.2 ms** | **757.1 ms** | **140.1 ms** | **55.1 ms** | **282.9 ms** |
| `msys2-base` (`soft`) | **1,307.9 ms** (1,317.0) | 365.7 ms | 682.2 ms | 137.3 ms | 56.1 ms | 285.1 ms |

**Key latency takeaways:**
1. **Warm container start (`137–140 ms`) and `exec` (`53–56 ms`) have essentially zero overhead** compared to native Quasidock containers (`118–131 ms` warm start, `58 ms` `exec`). Once `root\usr\bin` exists, `msys2-base` and `msys2-minimal` start at the exact same speed (`140.1 ms`).
2. **Cold `run --rm` overhead scales linearly with `usr\bin` file count and `DataLayer` file count**:
   - Hardlinking + protecting `root\usr\bin` adds **~285 ms** for 209 files (`msys2-minimal`) and **~550 ms** for 456 files (`msys2-base`) — roughly **~1.2–1.4 ms per hardlink** on NTFS.
   - Seeding `DataLayer` in `create` adds **+30 ms** for `msys2-minimal` (23 files) and **+331 ms** for `msys2-base` (317 files, mostly `/var/lib/pacman/local` database entries).
   - Unlinking hardlinks + deleting `data` in `rm` adds **+82 ms** (`msys2-minimal`) and **+247 ms** (`msys2-base`).
3. **`low` vs `soft` sandbox overhead is minimal**: only **+16 ms** on `msys2-minimal` cold start (`421.4` vs `405.3 ms`) and **+75 ms** on `msys2-base` cold start (`757.1` vs `682.2 ms`, from labeling 317 seeded files in `data\posix`).

### 2.4 In-Container POSIX Workloads (N = 5)

| Workload | `busybox` (`soft`) | `msys2-minimal` (`low`) | `msys2-minimal` (`soft`) | `msys2-base` (`low`) | Ratio vs Native |
|---|---:|---:|---:|---:|---:|
| **100x external `true` loop** (`bash`) | 1,661.8 ms (15.3 ms/spawn) | **2,645.6 ms** (25.0 ms/spawn) | 2,600.2 ms (24.6 ms/spawn) | 2,619.5 ms (24.8 ms/spawn) | **1.59x** (+9.5 ms/fork) |
| **100x external `true` loop** (`dash`) | — | **2,595.3 ms** (24.5 ms/spawn) | — | — | **1.56x** |
| **5,000-line pipeline** (`seq \| sed \| sort \| wc`) | 180.9 ms | **216.8 ms** | — | 217.1 ms | **1.20x** (+36 ms) |

### 2.5 Windows Process Mitigation Discovery (`HighEntropyASLR`)

During acceptance testing, MSYS2 containers exhibited an intermittent **~1–3% pre-`main()` crash (`0xC0000142` `STATUS_DLL_INIT_FAILED`)** even with `MitigationForceRelocate` already disabled. A 2,350-spawn mitigation matrix isolated the root cause to **`MitigationHighEntropyASLR`** colliding with `msys-2.0.dll`'s fixed 64-bit Cygwin heap/VA reservation:

| Mitigation Configuration | Crashes (`0xC0000142`) | Crash Rate |
|---|---:|---:|
| `ContainerMitigations(false, false)` — Medium (`soft`) | 4 / 150 | 2.67% |
| `ContainerMitigations(false, false)` — Low (`low`) | 1 / 150 | 0.67% |
| Same minus `CFGExportSuppression` — Low | 1 / 150 | 0.67% |
| Same minus `HeapTerminate` — Low | 2 / 150 | 1.33% |
| **Same minus `HighEntropyASLR`** — Low (keeps `DEP`, `HeapTerminate`, `BottomUpASLR`, `DisableExtensionPoints`, `NoRemoteImages`, `CFGExportSuppression`) | **0 / 650** (150 + 500 `fork`+`exec`) | **0.00%** |
| Same minus `BottomUpASLR + HighEntropyASLR` — Low | 0 / 650 | 0.00% |

Disabling `MitigationHighEntropyASLR` alongside `MitigationForceRelocate` for `rootfs: "msys2"` images eliminated the crash completely (0 failures across 500 `fork`+`exec` probes + 200+ acceptance & benchmark runs) while retaining all 6 other Windows process mitigations.

---

## 3. Can It Make Dockerfile `RUN` Work?

### 3.1 Direct `quasidock build` Integration (Zero New CLI Flags)

`quasidock build <dir>` checks for `quasidock.json` first (preserving existing precedence) and falls back to `Dockerfile`; `quasidock build <path/to/Dockerfile>` builds a Dockerfile directly. No new CLI flags were added.

### 3.2 Tested Dockerfile Compatibility Matrix

| Fixture | What It Tests | Build Result | Runtime (`low`) Result |
|---|---|---|---|
| [`posix-shell`](testdata/dockerfiles/posix-shell/Dockerfile) | `ARG`, `ENV`, `ENV PATH=/opt/mytool/bin:$PATH`, `WORKDIR /app`, `COPY`, shell functions, `for` loops, `$(...)`, `sed \| awk`, writes to `/etc` & `/var`, `tar -czf`/`-xzf`, `ln -s`, nested `RUN <<'EOF'` heredoc, `chmod +x`, `#!` shebang entrypoint | **PASS** (10.7 s, 15.40 MiB) | **PASS** — runs `/opt/mytool/bin/greet` via `#!/usr/bin/env bash` |
| [`accounts`](testdata/dockerfiles/accounts/Dockerfile) | Appending custom user/group to `/etc/passwd` & `/etc/group` in `RUN`, synced through `DataLayer` -> `root\etc` | **PASS** (10.0 s, 15.42 MiB) | **PASS** — `getent passwd appuser` & `getent group appgroup` resolve |
| [`ubuntu-compat`](testdata/dockerfiles/ubuntu-compat/Dockerfile) | Unmodified `FROM ubuntu:24.04` header mapped automatically to local `msys2-base`, shell-form `CMD cat /etc/words.out` | **PASS** (32.5 s, 93.91 MiB) | **PASS** — outputs `1:ALPHA`, `2:BETA`, `3:GAMMA` |
| [`multistage-app`](testdata/dockerfiles/multistage-app/Dockerfile) | Multi-stage `FROM msys2-base AS builder` -> `FROM msys2-minimal` + `COPY --from=builder` | **PASS** (52.3 s, 15.41 MiB) | **PASS** — drops image from 93.9 MiB to 15.4 MiB |
| [`pacman-jq`](testdata/dockerfiles/pacman-jq/Dockerfile) | Live `pacman-key --init && pacman-key --populate msys2 && pacman -Sy --noconfirm mingw-w64-ucrt-x86_64-jq && pacman -Scc --noconfirm` + `ENV PATH=/ucrt64/bin:$PATH` + `gpg-agent` cleanup | **PASS** (50.7 s, 96.82 MiB) | **PASS** — runs native UCRT64 `jq.exe` (`jq=true`) |
| [`multistage-scratch`](testdata/dockerfiles/multistage-scratch/Dockerfile) | `FROM msys2-base AS builder` installing UCRT64 `jq` via `pacman`, `COPY --from=builder` into `FROM scratch` | **PASS** (0.56 MiB!) | **PASS** under **both `low` AND `appcontainer`** (`jq-1.8.2`) |

### 3.3 Root-Layout Acceptance Verification

All items from [`run-msys2/root-layout.md#still-to-verify`](root-layout.md) were verified against live `msys2-minimal` and `msys2-base` containers:

- **Delete `/etc/profile` -> `commit` -> fresh container**: keeps deletion and starts with an empty `quasidock diff`.
- **Full container lifecycle (`msys2-base`)**: `create`, detached `start`, `exec` (including `exec -w /etc`), `diff`, `system df`, `stop`, `rm` all pass.
- **Process isolation**: Two concurrent `msys2-minimal` containers each see only their own processes in `ps -ef` (distinct hardlinked `root\usr\bin\msys-2.0.dll` paths isolate Cygwin shared memory).
- **Shared-file protection & safe unlinking**: `chmod -w /usr/bin/ls.exe` under `soft` succeeds, pinned deny DACL (`0x10056`) blocks writing to `/usr/bin/ls.exe` under `soft`, `rm` unlinks cleanly via `FileDispositionInfoEx` without stripping `FILE_ATTRIBUTE_READONLY` on the shared deployment file, and new containers continue to execute `/usr/bin/ls.exe`.
- **Volume limits & missing parents**: Missing-parent bind mount (`-v hostdir:/srv/app/data`) works with `find /srv`; 54 volumes under `/var` succeed and start cleanly; 55th volume is rejected at `create` (`65 exceeds the 64-entry fstab limit`).
- **Account file sync**: Build-time `/etc/passwd` resolves immediately at runtime; runtime `/etc/passwd` additions resolve after restart.
- **Cygwin special files**: `FILE_ATTRIBUTE_SYSTEM` `!<symlink>` and `!<socket >` files in container data are rejected by both `commit` and `export`.
- **Failure preconditions & sandbox enforcement**: Failed `acl.Protect`/`PinTree` aborts start leaving no `root\` (unit tested in `internal/rootfs`); `--sandbox=appcontainer` is rejected at `create` and `run`; `quasidock.json` takes precedence over `Dockerfile`.

### 3.4 Documented Remaining Limits (Verified via Limit Probes)

| Limit | Observed Probe Behavior | Why |
|---|---|---|
| **Linux distro packages / ELF binaries** (`apt-get`, `apk`, `.deb`, Linux `curl` downloads) | `probe-apt-get`: exits 127 (`apt-get: command not found`) | Windows kernel executes PE binaries only; use MSYS2 `pacman` or Windows binaries instead of Linux `.deb`/ELF artifacts. |
| **Live `msys-2.0.dll` upgrade inside `RUN`** (`pacman -Syu` upgrading `msys2-runtime`) | `probe-live-dll-replace`: exits 1 (`/usr/bin/msys-2.0.dll: Device or resource busy`) | Windows locks loaded executables/DLLs; base runtime updates must rebuild `msys2-base`/`msys2-minimal` from upstream archives. |
| **Case-sensitive filenames** (`/app/File.txt` vs `/app/file.txt`) | `probe-case-collision`: silently overwrites `File.txt` (exits 0) | Mounts use `posix=0` on case-insensitive NTFS; case-colliding POSIX files cannot coexist in one directory. |
| **Windows reserved device names** (`CON`, `PRN`, `AUX`, `NUL`, `COM1`–`COM9`, `LPT1`–`LPT9`) | `probe-reserved-name`: fails at output capture (`build output path "app/CON" is not a valid Windows filename`) | Quasidock enforces valid cross-Windows filenames on image trees. |
| **`AppContainer` sandbox** | Rejected cleanly at `create`/`run` | `msys-2.0.dll` fails to initialize inside AppContainer; use `low` (default) or `soft`, or use multi-stage `FROM scratch` for native outputs that require `AppContainer`. |
| **Pacman keyring cold start** | `pacman-key --init && pacman-key --populate msys2` adds ~10–15 s inside `RUN` | `etc/post-install/07-pacman-key.post` is stripped for build determinism, so fresh `msys2-base` requires initializing the keyring before signed `pacman -Sy`. |
| **64-entry Cygwin mount limit** | Enforced at `create` and `start` | 10 fixed mounts leave room for at most 54 extra volumes (minus any synthesized missing-parent mounts). |
| **Symlinks & `USER` / UID switching** | MSYS2 `ln -s` defaults to deep-copy regular files; `USER` is noted and ignored | Quasidock runs as the current Windows user and does not store NTFS/Cygwin symlinks in container data layers. |

---

## 4. Recommendations If Moving Past Experimental

1. **Multi-layer OCI base-layer sharing for `rootfs` images** (highest size ROI): Eliminates the `15.4 MiB` / `93.9 MiB` duplication per derived Dockerfile app.
2. **OCI zstd layer compression**: Cuts `msys2-base` transfer size roughly in half (`~90.5 MiB` gzip -> `~42 MiB` zstd).
3. **Trim `usr/share/terminfo` in `msys2-minimal`**: Removes ~2,850 rarely used terminfo files, cutting `msys2-minimal` file count by ~47% and nearly halving deploy time.
4. **Parallelize `root\usr\bin` hardlinking/unlinking** (optional): Splitting `CreateHardLink` / `UnlinkFile` across 4–8 worker goroutines could reduce cold-start and `rm` latency on `msys2-base` (456 files).
5. **Promote multi-stage `FROM msys2-base AS builder` -> `FROM scratch` as a first-class workflow**: Gives full POSIX `RUN` + `pacman` build ergonomics while preserving Quasidock's signature sub-megabyte, `AppContainer`-isolated native Windows runtime images.
