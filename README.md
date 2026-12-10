# Quasidock

Quasidock runs sandboxed Windows programs from OCI-distributed images using a
Docker-style CLI.

Currently it supports Docker-style container lifecycle management (`create`, `run`, `ps`,
`logs`, `stats`, `top`, `exec`, `attach`, `wait`, `start`, `restart`, `pause`, `unpause`, `kill`, `stop`, `rm`, `inspect`, `diff`, `commit`, `prune`),
native [Buildx / Bake builds](docs/buildx.md) (`build`, `buildx build`, `buildx bake`),
native [multi-container `compose` stacks](docs/compose.md), per-container isolated data, image
management, filesystem export, named volumes, local directory bind mounts, and Quasidock images for
`windows/amd64`.

Supported Node.js, Go, Python, PHP CLI/FPM, Composer, and Ubuntu/Debian Dockerfiles, including
multi-stage builds with `COPY --from`, can be
[converted to native recipes](docs/dockerfile-conversion.md). The Docker Engine
API and general Docker images are not supported.

## Build and try it

On Windows, select the Go toolchain specified by `go.mod` so image digests
match CI. Go versions can produce different compressed bytes for the same files.

```powershell
$env:GOTOOLCHAIN = "go$(go list -m -f '{{.GoVersion}}')"
go run ./scripts/build.go
.\out\bin\quasidock.exe pull node
.\out\bin\quasidock.exe run --rm node node.exe --version
.\out\bin\quasidock.exe images
.\out\bin\quasidock.exe ps -a
```

Builds produce `out/bin/quasidock.exe`, `quasidock-relay.exe`, and
`quasidock-host.exe`. Pass `--strip` to build with `-trimpath -ldflags="-s -w"`.

```powershell
go test -count=1 ./...
```

Tests run as the current Windows user; some create temporary AppContainer profiles
and HKCU keys. CLI integration tests use a loopback registry and locally built
executables, without downloaded applications.

With [Task](https://taskfile.dev) installed, the root `Taskfile.yml` provides
shortcuts for common development commands:

```powershell
task                      # List available tasks
task build                # Build all three executables
task build:strip          # Build with trimming and stripped debug information
task run -- help          # Build and run Quasidock with the supplied arguments
task test                 # Run all Go tests without cached results
task fmt                  # Format Go source files
task vet                  # Run Go static analysis
task lint:build           # Build the golangci-lint image from source
task lint                 # Lint Go code and save out/golangci-lint.json
task check                # Run vet, then tests
```

Pass extra build options or test flags after `--`, for example
`task build -- --prefix out/custom` or `task test -- -run TestName`.

`task lint` builds the pinned golangci-lint image, then runs its bundled Go
toolchain against the root module, including tests. The first run downloads
dependencies; the `quasidock-lint-cache` named volume preserves module, build,
and analysis caches across runs. It enables the standard linters plus `gosec`,
`bodyclose`, and `errorlint`, prints findings,
and writes `out/golangci-lint.json`. Findings return a nonzero exit status for
review; lint is separate from `task check`. Pass linter options after `--`, for
example `task lint -- --verbose`.

Without Task, use:

```powershell
go run ./scripts/build.go
.\out\bin\quasidock.exe build recipes/golangci-lint.json
.\out\bin\quasidock.exe run --rm --pull=never --entrypoint=golangci-lint.exe -v 'quasidock-lint-cache:${data}/cache' golangci-lint run --config .golangci.yml ./...
```

## Images

| Command | Alias | Purpose |
|---|---|---|
| `image ls` | `images` | List images with optional `--filter` and `--format` |
| `image history` | `history` | Show local app, runtime, and committed data layers |
| `image inspect` | — | Local image JSON metadata, or `-f TEMPLATE` Go templates (`inspect` resolves containers first, then images) |
| `image pull` | `pull` | Download and cache an image without prompting |
| `image tag` | `tag` | Add or move a local name |
| `image push` | `push` | Publish the exact locally selected image |
| `image save` | `save` | Save local images and all their aliases to an OCI tar archive |
| `image load` | `load` | Load images from an OCI tar archive; `--force` replaces conflicting names |
| `image import` | `import` | Create an image from an export tar and app-config JSON; `--force` replaces a conflicting alias |
| `image rm` | `rmi` | Untag a reference or remove a cached manifest |
| `image prune` | — | Remove unused unnamed images; `--all` includes named images and app defaults |

`images` and `image ls` show images with a local name or an app default.
`-a` / `--all` includes every cached image in the local catalog. Unnamed
images display `<none>` for both repository and tag. `--digests` adds a
`DIGEST` column with full manifest digests, and `--no-trunc` expands the
12-character image IDs to full manifest digests.

`-q` / `--quiet` prints one full ID per selected image. Use `images -aq`
or `images --all -q` to enumerate the full catalog in scripts.

Use `-f KEY=VALUE` or `--filter KEY=VALUE` to narrow the list. Repeated values
for the same key use OR. Different keys use AND.

- `reference=GLOB` selects matching local aliases. A short pattern uses the
  default registry, and a repository-only pattern matches all its aliases.
- `dangling=true` selects images without a local name or app default, even
  without `--all`. `dangling=false` selects images with a name or app default.
- `label=KEY` checks for a label. `label=KEY=VALUE` checks its exact value.
- `before=IMAGE` and `since=IMAGE` compare timestamps strictly. Targets can be
  local references, app defaults, full digests, or unique 12-character IDs.
  The comparison uses the OCI creation timestamp when available and falls back
  to the first local cache time. Images without either timestamp are skipped,
  and using one as a comparison target returns an error.

`--format` accepts `table` (the default), `table TEMPLATE` with column headings,
`json` (one JSON object per row), or a Go template without headings. Fields are
`Repository`, `Tag`, `ID`, `Digest`, `Size`, `CreatedAt`, and `CreatedSince`.
`Digest` is always the full manifest digest and `--no-trunc` expands `ID`.
`CreatedAt` is a UTC timestamp and `CreatedSince` is the relative age. Both
use the same timestamp as the time filters and show `--` when it is unknown.
Templates support `{{json .}}`, and `--quiet` takes precedence over `--format`.

```powershell
quasidock images --filter 'reference=node:*' --format 'table {{.Tag}}\t{{.ID}}'
quasidock images --filter 'dangling=true' --format json
```

References are `registry/repository[:tag][@sha256:...]`, or
`app-id[:tag][@digest]` in the default registry. The default is
`ghcr.io/quasidock/quasidock`; `QUASIDOCK_REGISTRY` changes it. An omitted remote tag is
`latest`. Full `sha256:...` IDs select cached manifests locally.

Pulls targeting Docker Hub (`docker.io/...`, `index.docker.io/...`,
`registry-1.docker.io/...`, `library/...`, and `org/repo`) redirect automatically
to the configured Quasidock registry (stripping `library/` for official images)
and retain the original canonical Docker Hub reference as a local alias so
subsequent `run`, `create`, `inspect`, `images`, `compose`, and `rmi` commands
continue to resolve it. Custom remap rules and opt-out controls are available
via `quasidock mirror` (`ls`, `add FROM TO`, `rm FROM`, `dockerhub on|off`,
`resolve IMAGE`), `--mirror FROM=TO` / `--dockerhub-redirect=false`, and
`QUASIDOCK_REGISTRY_MIRRORS` / `QUASIDOCK_DOCKERHUB_REDIRECT=false`.

Multiple versions coexist. A bare cached app ID selects its last successful
build or pull. Explicit references select their own image. Moving a tag retains
the previous manifest and does not change the app's default.

```powershell
quasidock inspect -f '{{.Id}}' node
quasidock inspect -f '{{.Quasidock.Version}}' node
quasidock tag node ghcr.io/example/node:demo
quasidock push ghcr.io/example/node:demo
```

Image IDs are **manifest digests**. Inspect includes `Id`, `RepoTags`,
`RepoDigests`, `Os`, `Architecture`, `Size`, `Config`, and the original app
configuration under `Quasidock`. `Source`, `Default`, optional `CachedAt`, and optional `Lazy` describe
local provenance and state. Size counts stored layers and config bytes, counting
each shared layer once within an image.

`rmi repository:tag` untags that reference. `rmi sha256:...` removes the manifest
and all its local names; a bare app ID removes its current default image.
Images referenced by created, running, paused, or exited containers cannot be removed (untagging a
secondary alias succeeds; removing the final reference requires removing those
containers first). Shared layers remain while other images, containers, or
builds need them. `quasidock prune` collects stopped containers first, then
newly unpinned unnamed images and unused deployments; `prune --data` also
removes leftover legacy app data once unused.

`image prune` removes unnamed, nondefault images without removing containers.
`--all` (or `-a`) also selects named images and app defaults; it removes all names
of each selected image and does not choose replacement defaults. Created,
running, paused, and exited container records and active image leases protect
their images. Shared content and cached build dependency content remain while
needed. Top-level `prune --downloads` clears build dependency caches.

```powershell
quasidock image prune --dry-run
quasidock image prune --all --filter until=168h
quasidock image prune --all --filter label=temporary --filter 'label!=keep'
```

`--dry-run` previews selected names, full IDs, and reclaimable bytes without
changing images or containers. Image pruning never prompts; `-f`/`--force` is
accepted for compatibility. It reclaims only the selected images' unused
content. Previously orphaned content, downloads, project work directories,
volumes, and legacy app data are left to their existing cleanup commands.
Byte totals use logical file lengths, count shared content once, and count only
successful removals during actual cleanup.

Repeat `--filter` for `until=TIME`, `label=KEY`, `label=KEY=VALUE`,
`label!=KEY`, or `label!=KEY=VALUE`. Different keys use AND; repeated values
within a key use OR, with `label` and `label!` treated as separate keys. Labels
come from the app config. `until` tests the first successful registration in
this local cache, not the image's creation time, and selects dates strictly
before the cutoff. It accepts Unix seconds (with optional fractional seconds),
RFC3339, local dates/date-times, and Go durations such as `24h` or `1h30m`.
Positive durations count backward from command start; dates without an offset
use the local timezone.

`image inspect` exposes the UTC cache date as `CachedAt`. Repeat pulls, builds,
and loads preserve it; removing an image and caching it again starts a new date.
Images from older stores have unknown cache age until their next successful
pull, build, or load and are skipped by `until` filters. Tagging alone does not
assign a cache date. Archives do not transfer cache dates between stores.

### Image history

`history` (also `image history`) describes the selected local image's current
layers: its committed data snapshot, when present, then its app layer, then
runtime layers in reverse manifest order. It works offline, including with
incomplete lazy images, without reading layer contents or fetching parent images.

```powershell
quasidock history node
quasidock image history --no-trunc node
quasidock history --human=false --no-trunc --format=json node
quasidock history --format '{{.ID}} {{.LayerDigest}} {{.CreatedBy}}' node
```

Default columns are `IMAGE`, `CREATED`, `CREATED BY`, `SIZE`, and `COMMENT`.
`CREATED BY` contains synthesized `APP`, `FROM`, and `COMMIT` / `DATA`
descriptions; recipe stages and commands are not recorded in existing images.
`SIZE` is the stored descriptor byte count, including compression, excluding
config bytes. Repeated descriptors each get a row, so summing history sizes can
differ from inspect's deduplicated total.

The first row's image ID is the selected manifest digest. Runtime rows use their
pinned manifest digests, even if those manifests are not cached separately.
A committed image's reused app row shows `<missing>` because its original image
ID is unknown. Layer digests remain available through `.LayerDigest`.
Creation dates show `--` when unavailable or invalid. Commit timestamps,
messages, and authors belong to the data snapshot row; they are not assigned to
reused app or runtime layers. Only the current snapshot appears after recommits.

Options can appear before or after IMAGE. `-q` / `--quiet` prints only image IDs
and overrides `--format`. IDs default to 12 characters; `--no-trunc` preserves
full IDs and descriptions, which otherwise truncate to 45 characters. `-H` /
`--human` defaults to true; `--human=false` prints UTC RFC3339 timestamps and
decimal byte counts. These formatting options also apply to JSON and templates.

`--format` accepts `table`, `table TEMPLATE`, `json` (one JSON object per row),
or a Go template without headers. All fields are strings: `ID`, `CreatedAt`,
`CreatedSince`, `CreatedBy`, `Size`, `Comment`, `LayerDigest`, and `Author`.
`CreatedAt` is always a UTC timestamp or `--`; `CreatedSince` follows `--human`.
Templates also support the `json` function. Table output escapes control
characters in descriptions, messages, and authors; JSON and plain templates
preserve their values.

### Offline image transfer

`save` (also `image save`) writes selected local images and **all their local
aliases** to an OCI tar archive. It preserves image IDs and original compressed
layer bytes, sharing each blob once. A bare app ID selects its current default,
as with other local image commands; it does not select every cached version.

```powershell
quasidock save -o tools.tar node go
quasidock load -i tools.tar
quasidock run --rm --pull=never node node.exe --version
```

`load` (also `image load`) accepts plain tar or gzip-compressed tar, verifies
the complete archive, and restores images and names together. Conflicting names
fail the entire import unless `--force` is supplied. Existing app defaults and
container image selections are preserved, including with `--force`. For apps
without a default, load restores the archived default when included, otherwise
choosing the lexicographically smallest imported manifest digest. Repeated loads
are safe; `-q` / `--quiet` suppresses the loaded-image list.

Both commands work offline. Incomplete lazy images must be fully pulled by their
exact repository digest before saving. Save writes binary tar to stdout by
default, and load reads stdin; use `-o` / `--output` and `-i` / `--input` to avoid
shell text conversion. File saves replace existing output only after success.

Container records, live private data, and volumes are separate from images.
Capture private data and declared HKCU state with `commit` before transferring:

```powershell
quasidock commit worker example.test/worker:saved
quasidock save -o worker.tar example.test/worker:saved
quasidock load -i worker.tar
```

See [archive format and limits](docs/image-archives.md) for the OCI layout,
metadata, and compatibility details.

`import` (also `image import`) creates an image from a container-export tar and
separate app-config JSON. It accepts local tar/gzip files or stdin, applies ordered
`-c` / `--change` launch overrides, and prints the new manifest digest:

```powershell
quasidock image import --config worker-config.json worker.tar example.test/worker:restored
quasidock run --rm --pull=never example.test/worker:restored
```

The optional target is an alias; ID and version come from the JSON. Conflicting
aliases require `--force`, and existing app defaults remain selected. See
[image import](docs/image-import.md) for a complete export/config/import example.

## Containers and running images

| Command | Alias | Purpose |
|---|---|---|
| `container create` | `create` | Save a new container without starting it; print its full ID |
| `container ls` | `ps` | List containers (`-a`, `-q`, `--filter`, `--last`, `--size`, `--no-trunc`) |
| `container stats` | `stats` | Stream CPU, private committed memory, cumulative I/O, and process counts |
| `container top` | `top` | List processes once, with parent PIDs, cumulative CPU time, and full commands |
| `container port` | `port` | List active TCP mappings, or endpoints for a port number or service name |
| `container inspect` | `inspect` | Container JSON metadata or `-f TEMPLATE` (`inspect` falls back to images) |
| `container diff` | `diff` | Compare private `${data}` with image data; exclude mounted storage |
| `container cp` | `cp` | Copy files/folders between container data and the host; `-` streams tar |
| `container commit` | `commit` | Save private data and launch configuration as a new image |
| `container export` | `export` | Export app, runtimes, and current private data as filesystem tar |
| `container logs` | `logs` | Fetch captured output (`--follow`, `--tail`, `--since`, `--until`, `--timestamps`, `--details`) |
| `container exec` | `exec` | Run another command in a running container (`-d`, `-i`, `-t`, `-e`, `-w`) |
| `container attach` | `attach` | Attach to a background container's live output and optional stdin |
| `container wait` | `wait` | Wait for container exits; print exit codes in argument order |
| `container start` | `start` | Start existing containers; `-a` attaches output, `-i` also attaches saved stdin |
| `container restart` | `restart` | Stop and start containers using saved shutdown settings (`-t`/`--time SECONDS` overrides the timeout) |
| `container rename` | `rename` | Change a container's name while preserving its ID and data |
| `container update` | `update` | Change CPU, memory, process limits, and restart policy |
| `container pause` | `pause` | Freeze all processes in running containers |
| `container unpause` | `unpause` | Resume paused containers without restarting them |
| `container kill` | `kill` | Immediately terminate process trees; `-s`/`--signal TERM` requests graceful shutdown |
| `container stop` | `stop` | Stop containers using saved shutdown settings (`-t`/`--time SECONDS` overrides the timeout) |
| `container rm` | `rm` | Remove containers with optional force and [anonymous-volume cleanup](docs/persistent-storage.md#anonymous-volumes), or [remove a link](docs/networking.md#container-links) |
| `container prune` | — | Remove all stopped containers |
| `compose` | — | Define and run multi-container stacks (`up`, `down`, `ps`, `logs`, `config`, `build`, `pull`, `start`, `stop`, `restart`, `rm`, `exec`, `run`, `ls`) — see [Compose guide](docs/compose.md) |
| `system events` | `events` | Follow container events; replay retained history with time filters |

```text
quasidock ps [OPTIONS]
quasidock create [OPTIONS] IMAGE [COMMAND] [ARG...]
quasidock run [OPTIONS] IMAGE [COMMAND] [ARG...]
```

`export` (also `container export`) writes the pinned app, each runtime, and current
private data under separate `app/`, `runtimes/runtime-<alias>/`, and `data/` trees.
Mounts are excluded. Running apps pause during private-data and declared-HKCU
capture, then resume before output; `--pause=false` requests best-effort capture.
Export is offline and requires complete local app/runtime blobs.

```powershell
quasidock export -o worker.tar worker
```

Output defaults to binary stdout. File output replaces an existing archive only
after success. The filesystem tar supports manual extraction or `image import`
with a separate app-config JSON file. Use `commit` and `save` to transfer a
runnable Quasidock image with its configuration. See [export format and capture
limits](docs/container-export.md).

`ps` (also `container ls` and `container list`) shows running and paused
containers, newest first. `-a` / `--all` includes created and exited containers;
`-q` / `--quiet` prints IDs only. `--no-trunc` shows full IDs, including with
`-q`, and full recorded executable paths and arguments.

`stats` (also `container stats`) samples running and paused containers every
second. Supply names or ID prefixes to select containers; `-a` / `--all`
includes created and exited containers. Explicit stopped containers are also
shown, with zero metrics. `--no-stream` collects two samples one second apart,
prints one result, and exits. `--no-trunc` shows full IDs.

```powershell
quasidock stats
quasidock stats --no-stream worker
quasidock container stats --all --no-stream --format json
quasidock stats --format '{{.Name}}: {{.CPUPerc}} {{.MemUsage}}'
```

The columns are `CONTAINER ID`, `NAME`, `CPU %`, `PRIVATE MEMORY`, `I/O`, and
`PIDS`. CPU uses whole-host capacity: one busy logical processor on an
eight-processor host is about 12.5%. Memory counts private committed bytes,
including paged-out memory. I/O shows cumulative read/write bytes for the
current run, including exited child processes; it measures Windows process
I/O rather than physical block-device traffic. PIDS counts active processes,
including `exec` children and the container's relay. Shared host services and
the supervisor are excluded.

`--format` accepts `table` (the default), `table TEMPLATE`, `json` (JSON Lines),
or a Go template. Fields are `.Container`, `.ID`, `.Name`, `.CPUPerc`,
`.MemUsage`, `.IO`, and `.PIDs`; `{{json .}}` also emits JSON. Values are
formatted strings, using the same units as the table. `.Container` preserves
the supplied selector, or uses the displayed ID when no selectors were given.
Tables refresh in place on a console; redirected output and bare templates
append each sample without terminal escapes.

Stats follows restarts, resetting its counters and CPU baseline. Newly
discovered runs show `--` for CPU until a second sample is available. Without
selectors, stats keeps discovering new containers even when none are running;
with selectors, it finishes when all selected containers have been removed.
Ctrl+C exits with code 130 and leaves workloads running. Existing supervisors
without `State.StatsProtocol` must be stopped and started with the current
binary before stats is available. See [stats limits](docs/gaps.md#container-stats).

`top CONTAINER` (also `container top`) takes one process snapshot of a running
or paused container. It lists the main process, descendants, `exec` processes,
and any relay in the container's job; host services and the supervisor are excluded.
Rows are sorted by numeric host PID. The default columns are `PID`, `PPID`,
`TIME`, and `COMMAND`. PPID is the native parent PID, which can refer to a process
outside the container. TIME is cumulative user/kernel CPU time in
`HH:MM:SS.mmm`, with hours allowed to exceed 99. Commands are not truncated;
table output escapes control characters. If details are unavailable, COMMAND
falls back to the executable name and PPID/TIME display `--`.

```powershell
quasidock top worker
quasidock container top worker --format json
quasidock top --format '{{.PID}} {{.Command}}' worker
```

`--format` accepts `table` (the default), `table TEMPLATE`, `json` (JSON Lines),
or a Go template. String fields are `.PID`, `.PPID`, `.Time`, and `.Command`;
`{{json .}}` also emits JSON. JSON and plain templates preserve original command
text. Linux `ps` arguments, multiple container selectors, and stopped containers
are unsupported. Collection is best effort while applications run; processes
that exit during collection can be omitted. A container exit, removal, or restart
during the request fails without printing a partial snapshot. Top leaves paused
containers paused and does not follow replacement runs. Requests time out after
five seconds; Ctrl+C returns 130 without affecting the container. Existing
supervisors without `State.TopProtocol` must be stopped and started with the
current binary before top is available.

`logs` (also `container logs`) retrieves captured stdout and stderr, merged in
capture order. `-n` / `--tail LINES` selects the last lines (`all` by default);
`-f` / `--follow` then streams new output until the container exits. Logs append
across starts and automatic restarts. Ctrl+C returns 130 without stopping the
container.

```powershell
quasidock logs --since 1h --timestamps worker
quasidock container logs --tail 20 --since 30m --until 5m worker
quasidock logs --follow --tail 0 --until=-30s worker
```

`--since` is inclusive and `--until` is exclusive. Times accept Unix seconds
(optionally fractional), RFC3339 timestamps, local dates/date-times, and Go
durations. Offset-free dates use the client's local timezone. Positive durations
refer to the past and negative durations to the future, relative to command
startup. The tail limit selects initial history before time filtering. Without
`--follow`, a future `--until` returns the current snapshot immediately; with
follow, the deadline ends the stream even when the application is silent.

`-t` / `--timestamps` prefixes each line with its capture time in UTC, padded to
nine fractional digits. A line's first byte determines its time, including when
the application writes a line in several pieces. Partial lines appear promptly
and retain their original bytes. `--details` shows configured log attributes;
Quasidock currently has none, so it leaves output unchanged.

Timestamp and time-filter flags skip older output without recorded timestamps,
with one warning on stderr. Ordinary logs remain readable. Restart containers
with the current binary to begin timestamp capture; old history is not backfilled.

`events` (also `system events`) follows new container events. `--since` first
replays matching history, then follows; each store retains its latest **256**
events across CLI invocations. `--until` ends the stream at a deadline, or
queries history and exits when that deadline is in the past. Ctrl+C exits with
code 130. Use two terminals to watch events while running container commands:

```powershell
quasidock events
quasidock events --since 1h --until 0s --filter event=die --format json
quasidock events --since 10m --filter container=worker --format '{{.Action}} {{.Actor.ID}}'
```

Times accept Unix seconds (with optional fractional seconds), RFC3339 timestamps,
local dates or date-times, and Go durations such as `1h30m`. Positive durations
refer to the past, relative to command startup; offset-free dates use the local
timezone. `--since` is inclusive and `--until` is exclusive. Without `--since`,
only events after subscription are shown, including when `--until` is supplied.

Repeatable `-f` / `--filter KEY=VALUE` accepts `event` (exact action), `container`
(case-insensitive exact name, full ID, or hex prefix of at least two characters),
`image` (exact recorded reference or manifest digest), and `type=container`.
Same-key values use OR; different keys use AND. Filters also match removed
containers. Default output includes a UTC timestamp, full container ID, and
sorted attributes. `--format json` or `--format '{{json .}}'` prints JSON Lines;
other `--format` values are Go templates.

Recorded actions are `create`, `start`, `die`, `destroy`, `pause`, `unpause`,
`kill`, `stop`, `restart`, `exec_create`, `exec_start`, and `exec_die`. Exit events
include `exitCode`; kill events include signal `9` or `15`; exec events share an
`execID`. Idempotent start/stop commands add no events. See
[event recording limits](docs/gaps.md#container-events) for retention, crash
recovery, and compatibility details.

`-f` / `--filter KEY=VALUE` supports `id` (full ID or prefix), `name`
(case-sensitive regular expression, matching with or without the leading `/`),
`status` (`created`, `running`, `paused`, or `exited`), `exited` (integer exit
code), and `before` / `since` (a container name, full ID, or unique ID prefix).
Repeated values for the same key use OR; different keys use AND. Reference
containers are excluded from their own `before` / `since` range. A `status`
filter includes stopped containers without `-a`; `exited` alone requires `-a`
or a positive `--last` and matches only containers that actually started.

`-n` / `--last N` returns the newest N matches, including all states, after
filtering. Zero and negative values leave the results unlimited and retain the
normal visibility rules. `-s` / `--size` adds a `SIZE` column counting current
private-data file bytes, including copied image seed files. Mounted storage,
reparse points, logs, metadata, and shared image files are excluded. There is
no virtual image total. Quiet mode skips size scans. Live applications may
change files during a scan; a scan error fails the command before printing rows.

```text
quasidock ps --filter status=exited --last 5
quasidock ps -a --filter "name=^web-" --filter exited=0 --size
quasidock ps -aq --no-trunc
```

`create` saves the image digest and launch configuration, allocates private data,
and prints the full container ID without starting the program. It supports the
same configuration options as `run`, except `-d` / `--detach`. Created containers
appear as `Created` in `ps -a`; their logs are empty until the first start.
`-i` and `-t` save preferences. Plain `start` launches in the background;
`start -a` streams output and `start -ai` also forwards stdin if `-i` was saved.
`--rm` keeps an unstarted container and a failed-start record,
then removes it after a successful launch exits. `rm` and `container prune` can
remove created containers immediately.

`pause CONTAINER [CONTAINER...]` freezes the container's process tree, including
existing `exec` commands and its relay, for foreground or background runs.
`unpause` resumes the same processes, retaining their PIDs and startup timestamps.
Paused containers remain in `ps` as `Up ... (Paused)`; inspect reports
`State.Status="paused"`, `State.Running=true`, and `State.Paused=true`.
Logs and inspect remain available, and paused containers retain their data,
mounts, and image references. Prune skips them.

New `exec`, `attach`, and attached `start -a`/`-i` requests fail while paused;
existing sessions stay connected and continue after unpause. Plain `start`
leaves a paused container paused. `stop` and `restart` unpause when sending
`TERM` with a grace period. `kill --signal TERM` also unpauses before signaling.
KILL, zero-timeout stop/restart, and `rm -f` terminate frozen processes directly.
Repeated pause or unpause requests report a state error, and neither command
accepts stopped containers. Supervisors started by older binaries must be
stopped and started with the current binary before pause is available.

Creation validates options, image metadata, and mount sources. Executable lookup
and runtime-dependent checks happen at start. Named volumes are created or
referenced at creation, while mount attachment, sandbox setup, registry sessions,
and service allocation wait until start.

Without a command or `--entrypoint`, the container runs the image's `entrypoint`
followed by its default `cmd`. Passing a `COMMAND` after `IMAGE` resolves that
executable in the image and runs `COMMAND [ARG...]`, ignoring `entrypoint` and
`cmd` — unless `COMMAND` matches the image's `id` (or the entrypoint executable's
stem when `entrypoint` has leading arguments), in which case it keeps
`entrypoint` and replaces `cmd` with `[ARG...]`. `--entrypoint` overrides the
entrypoint (or keeps the configured `entrypoint` when set to the image's `id`),
clears default `cmd`, and passes the remaining arguments after `IMAGE`.

```powershell
quasidock run --rm node node.exe -e 'console.log(process.version)'
quasidock create --name node-later node node.exe -e 'console.log(process.version)'
quasidock start node-later
quasidock logs node-later
quasidock rm node-later
quasidock create -it --name node-repl node node.exe -i
quasidock start -ai node-repl
# Detach with Ctrl+P, Ctrl+Q, then reattach:
quasidock attach node-repl
quasidock run -d --name node-demo node node.exe -e 'setInterval(() => {}, 1000)'
quasidock logs node-demo
quasidock pause node-demo
quasidock inspect -f '{{.State.Paused}}' node-demo
quasidock unpause node-demo
quasidock exec node-demo node.exe --version
quasidock exec -i -e EXAMPLE=value -w '${data}' node-demo node.exe -e 'console.log(process.env.EXAMPLE)'
quasidock stop node-demo
quasidock start node-demo
quasidock restart -t 5 node-demo
quasidock kill node-demo
quasidock rm node-demo
quasidock run --entrypoint=node.exe node -e 'console.log(process.version)'
quasidock run --pull=never -e EXAMPLE=value node node.exe -e 'console.log(process.env.EXAMPLE)'
```

Run and create options stop at IMAGE; subsequent flags belong to the application.
Single-letter boolean flags before IMAGE can be combined (for example `-it`, or
`-dit` with `run`).

| Option | Behavior |
|---|---|
| `--name NAME` | Assign a unique container name (`[a-zA-Z0-9][a-zA-Z0-9_.-]*`) |
| `--cpus NUMBER` | Limit logical CPUs, including fractions; `0` removes the limit |
| `-m SIZE`, `--memory SIZE` | Limit job-wide committed memory; `0` removes the limit |
| `--pids-limit N` | Limit processes, including exec children and the relay; `0` or `-1` removes the limit |
| `--restart POLICY` | `no` (default), `on-failure[:N]`, `always`, or `unless-stopped`; incompatible with `--rm` |
| `--stop-signal SIGNAL` | Initial signal for `stop` and `restart`, either `TERM` (default) or `KILL` |
| `--stop-timeout SECONDS` | Grace period for `stop` and `restart` in whole seconds (default `10`). Use `0` to force termination immediately or `-1` to wait indefinitely after `TERM` |
| `--rm` | Delete the container, its private data, and eligible anonymous volumes on exit |
| `-d`, `--detach` | `run` only: supervise the container in the background and print its 64-hex container ID |
| `-i`, `--interactive` | Enable stdin forwarding in foreground runs and keep stdin available for later attachment in background runs |
| `-t`, `--tty` | Allocate a Windows pseudoconsole (ConPTY) at each launch, including after `create` and with `-d` |
| `--pull=missing` | Default: use the cached selection, or pull if missing |
| `--pull=always` | Pull before creating or running; a failed pull fails the command |
| `--pull=never` | Use only local images; a missing image is an error |
| `-w DIR`, `--workdir DIR` | Start in an existing directory |
| `-u ACCOUNT`, `--user ACCOUNT` | Require the current Windows account by name or SID |
| `-e NAME=VALUE`, `--env NAME=VALUE` | Set a variable; the last setting wins |
| `-e NAME`, `--env NAME` | Inherit a host variable, or unset it if absent |
| `--env-file FILE` | Load environment entries from a file; repeatable |
| `-l KEY[=VALUE]`, `--label KEY[=VALUE]` | Set a container label; a bare key has an empty value |
| `--label-file FILE` | Load container labels from a file; repeatable |
| `-p [IP:]HOST_PORT:PORT`, `--publish ...` | Publish TCP ports or named services; omit/zero HOST_PORT (or supply PORT alone) for an automatic port; repeatable; defaults to loopback |
| `-v [SOURCE:]TARGET[:rw]`, `--volume [SOURCE:]TARGET[:rw]` | Mount a volume or host directory at `${data}` or a data subpath. Omit the source to create an anonymous volume |
| `--mount type=volume\|bind,source=SOURCE,target=TARGET` | Explicitly select a writable directory mount |
| `--link TARGET[:ALIAS]` | Access a container's declared TCP services from a network-enabled AppContainer on the default network |
| `--verbose` | Print runtime diagnostics |

```powershell
quasidock create --name worker --workdir '${app}' --user (whoami) --env-file .\worker.env --label role=worker --label-file .\worker.labels node
quasidock start worker
```

`--workdir` accepts absolute Windows paths and placeholders such as `${app}`
and `${data}`. Relative paths use the normal startup directory, which is the
image workdir, the granted host working directory, or the container home, in
that order. The directory must exist when the container starts, after mounts
are attached. Select filesystem access through the usual grants and mounts.
An explicit relative command path is looked up from the selected directory.
`--user` checks the account used for launch and uses the selected sandbox's
normal token handling. `inspect` shows the requested account, the working
directory (resolved after launch), and the merged container labels.

Environment and label files use UTF-8, with one `KEY[=VALUE]` entry per line.
Blank lines and lines starting with `#` after indentation are ignored. Values
are literal, including quotes and inline `#`. Later files override earlier
files, and direct flags take precedence over files. Container labels start
with the image's labels. `create` and `run` read the files once and save the
options, including inherited environment values, for later starts and restarts.

Each `run` or `create` allocates an isolated container under `containers/<id>/`
with its own `state.json` and `data/` directory. Launch creates `container.log`
and prepares `${data}`, `HOME`, `APPDATA`, `LOCALAPPDATA`, `TEMP`, cache, and the
per-container HKCU hive. Multiple containers—
including different versions of the same app—can run concurrently without sharing
state unless mounted storage is explicitly shared. Containers persist after exit
unless `--rm` is set.

`port CONTAINER [PORT[/tcp]|SERVICE]` (also `container port`) lists active
mappings, for example `80/tcp -> 127.0.0.1:8080`. Selecting a port or service
prints only its host endpoints. Names, full IDs, and unique ID prefixes work.
Running and paused containers have mappings; created and stopped containers
print nothing. An unpublished selector is an error. Reporting reads local
metadata and does not check whether the application is ready to accept traffic.

```powershell
quasidock run -d --name web -p 8080:http nginx
quasidock port web
quasidock container port web http
quasidock create --name web-auto -p http nginx
quasidock start web-auto
quasidock port web-auto http
```

`-p` / `--publish` supports fixed mappings (`8080:80`), automatic host ports
(`80`, `:80`, or `0:80`), and explicit IP literals (`127.0.0.1:8080:80`,
`[::1]:8080:80`). Without an IP it binds both loopback addresses, or IPv4 only
when IPv6 is unavailable. An explicit wildcard such as `0.0.0.0:8080:80`
allows access through the host's network addresses, subject to Windows firewall
rules. Hostnames, UDP/SCTP, ranges, and `-P` are unsupported.

Numeric targets matching an image service use its declared port as a stable
identity. Such services must bind `${listen:SERVICE}`; Quasidock allocates a
backend port in every sandbox and sets `${port:SERVICE}` to the first requested
host binding. Multiple bindings share that backend. Explicit mappings replace
the targeted service's automatic publication; other services retain their
defaults. Combining `-p` and `--port` for the same service is an error.

Undeclared numeric targets keep the supplied backend port. The application
must listen there, and other processes or containers can conflict with it.
Overlapping host/backend endpoints are rejected; use different ports or a
declared service. Explicit binding or relay startup failures fail launch.

`inspect` saves requests in `HostConfig.PortBindings` and current endpoints in
`NetworkSettings.Ports`. Automatic host ports can change on each start. Relay
loss removes forwarded endpoints while leaving the application running.
Containers supervised by older binaries must be stopped and started with the
new binary before `port` can report their mappings.

`rename CONTAINER NEW_NAME` works in every container state and produces no output
on success. Names are unique case-insensitively; case-only changes are allowed.
The old name becomes available immediately. Existing attachments and commands
continue using the same container ID.

`update [OPTIONS] CONTAINER [CONTAINER...]` accepts the resource and restart-policy
flags above. Omitted settings stay as saved. Running and paused containers receive
limits immediately; created and exited containers use them on their next start.
Each successful selector is printed, and failures do not prevent later selectors
from being updated. Updating an exited container does not start it.

```powershell
quasidock run -d --name worker --cpus=1.5 --memory=512m --pids-limit=32 --restart=on-failure:3 my-app
quasidock rename worker processor
quasidock update --memory=1g --restart=unless-stopped processor
quasidock update --cpus=0 --memory=0 --pids-limit=-1 processor
```

Limits apply to the entire Windows Job Object, including descendants, exec jobs,
and the relay; the supervisor and shared host services are excluded. Memory is
committed memory, rather than resident RAM. Size suffixes such as `m`, `MB`, and
`MiB` use powers of 1024. Lowering a memory limit can make later allocations fail.
A process limit below the current process count is rejected. CPU limits are
rounded down to Windows' 1/10,000 host-capacity increments; positive values below
that resolution or above the host's logical processor count are rejected.

Restart policies retry application exits while their detached supervisor remains
alive. `on-failure:N` allows N automatic attempts per explicit start after nonzero
exits; an omitted or zero N allows unlimited attempts. `always` and
`unless-stopped` also restart successful exits. Both stop retrying after explicit
stop, kill, or forwarded termination. An explicit start or restart clears the
attempt count and suppression. Setup and process-creation failures are retained
for manual retry. Backoff starts at 100 ms, doubles to at most one minute, and
resets after a run lasts at least ten seconds.

`ps` includes restart backoff and accepts `--filter=status=restarting`; inspect
exposes `RestartCount` and `State.Restarting`. Updating the policy during backoff
reevaluates the pending retry without resetting its count or delay. Policies
cannot be combined with `--rm`. No Windows startup integration is installed:
after reboot or supervisor failure, use `start`. Within this recovery scope,
`always` and `unless-stopped` behave the same. Older live supervisors must be
stopped and started with the current binary before they accept `update`.

`diff CONTAINER` (also `container diff`) compares files and directories with the
image's initial data, sorted as `A /home/example.txt`, `C /changed.txt`, or
`D /deleted.txt`. Here `/` means `${data}`. Ordinary images have an empty baseline,
so every surviving entry is an addition. Committed images use their saved data
as the baseline; file content and type changes count, timestamps and ACLs do not.
Mounted storage, image files, host filesystem grants, and container metadata/logs
outside `${data}` are excluded. A mount covering `${data}` produces empty output.
Diff supports created, running, paused, and exited containers; a live scan is
best effort and does not pause the application. See
[persistent storage](docs/persistent-storage.md).

`cp SOURCE DESTINATION` (also `container cp`) copies regular files and directories
between the host and a container. Use `CONTAINER:PATH` for one endpoint; `/` means
`${data}`, and relative container paths use the same root. Declared volumes and
bind mounts are included even before the first start or after exit. Running
containers keep running; paused containers stay paused.

```powershell
quasidock cp .\settings.json node-demo:/home/settings.json
quasidock container cp node-demo:/home/settings.json .\settings-copy.json
quasidock cp '.\project\.' node-demo:/home
```

Directories copy recursively; a source ending in `/.` copies its contents into
the destination. Existing files are replaced and directories are merged without
deleting unrelated files. Destination parents must exist. `-` reads or writes a
plain tar stream; tar input requires an existing destination directory and is
fully validated before destination updates. For binary streams in Windows shells,
use a shell that preserves native binary pipelines, or `cmd /c` redirection:

```powershell
cmd /c "quasidock cp node-demo:/home - > home.tar"
cmd /c "quasidock cp - node-demo:/home < home.tar"
```

Copying preserves modification times and inherits destination security settings.
Links, ownership/ACL preservation, compressed tar input, and progress flags are
unsupported. See [copy behavior and limits](docs/persistent-storage.md#copy-files)
for Windows paths, failure handling, and mounted storage.

`commit [OPTIONS] CONTAINER [REPOSITORY[:TAG]]` saves a runnable image with an
independent copy of private data and declared HKCU state. Running containers
pause during capture and resume afterward; manually paused containers stay
paused. Use `--pause=false` for a best-effort live capture. Mounts and their
contents are excluded. Without a target, commit prints an unnamed image digest
that can be run or tagged. A target supplies the new app ID (final repository
component) and version (tag, default `latest`).

```powershell
quasidock commit -a 'Your Name' -m 'Configured environment' worker my-app:saved
quasidock run --rm my-app:saved
quasidock commit -c 'ENTRYPOINT ["cmd.exe"]' -c 'CMD ["/c","echo hello"]' worker demo
```

Repeatable `-c` / `--change` accepts `CMD` and `ENTRYPOINT` JSON arrays, `ENV`,
`WORKDIR`, and `LABEL`. New containers receive writable data copies at creation;
restarting a container preserves its existing data. See
[commit details and limits](docs/persistent-storage.md#commit-private-data).

`start` and `restart` reuse the same container ID, saved command, image digest,
working directory, private data, mounts, and registry state. They append to the
existing log and never pull a newer image. `start` succeeds without another launch
when a container is already running; `restart` also starts stopped containers.
`start` defaults to background; `start -a` or `-i` attaches to exactly one container,
including one already running. Either flag streams stdout/stderr, and `-i` forwards
stdin only if the container was created with `-i`. Attached start subscribes before
launch, captures initial output, and returns the application's exit code without
printing a container name. `restart` launches in the background. A failed start keeps
the existing record and data for retry. Restart preserves a running `--rm`
container through the stop/start cycle, then automatic removal resumes on its
next exit. It also retains the record if the replacement launch fails.

`kill` defaults to `KILL` and waits for process-tree and runtime cleanup. `TERM`
sends Ctrl+Break to the container's private pseudoconsole or console process group
and returns after Windows accepts the request. Applications may ignore it.
TERM has no grace period or automatic escalation. Signals also accept
`SIGKILL`/`9` and `SIGTERM`/`15`, case-insensitively. Killing a stopped container
is an error.

`stop` and `restart` use the `--stop-signal` and `--stop-timeout` saved by
`run` or `create`. Inspect shows explicitly saved values in `Config.StopSignal`
and `Config.StopTimeout`. The default is `TERM` with a 10-second grace period.
`-t` or `--time` overrides the saved timeout for that invocation, including when
it targets several containers. The stop signal accepts the same values as
`kill --signal`.

`KILL` or a timeout of `0` terminates the job immediately. With a positive
timeout, `stop` and `restart` send `TERM` and force termination if the container
outlasts its grace period. With `-1`, they wait for the container to exit after
delivering `TERM`. If Windows cannot deliver `TERM`, `-1` returns an error.
The signal sender checks for the primary process in the target console before sending `TERM`.
Containers running during an upgrade pick up this check on their next start.
Ctrl+C cancels the wait with status `130` and releases the container operation
lock. You can then use `stop -t 0` to terminate a container that ignored `TERM`.

`wait CONTAINER [CONTAINER...]` (also `container wait`) watches all supplied
containers concurrently and prints one decimal exit code per argument, in argument
order. Already stopped containers return their stored code immediately; a
never-started container returns `0`. A running or paused container returns its
current attempt's code on the first exit, even if an automatic or manual restart
follows. Waiting during restart backoff returns the completed attempt's code.

```powershell
quasidock wait worker
quasidock container wait first-worker second-worker
```

Successful waiting returns CLI status `0`, including when a container exits
nonzero. Invalid targets report errors while valid targets are still waited for;
the command then returns `1`. Ctrl+C disconnects with status `130` and leaves
containers running. Wait does not stream output, read stdin, or send signals.
An established subscription retains its result through `--rm`; a container
removed before subscription can fail resolution. Unexpected stream loss reports
an error unless the same attempt's completed state remains available. Live
supervisors without `State.WaitProtocol` must be stopped and started with the
current binary before wait is available. Existing stopped records work directly.

`attach [OPTIONS] CONTAINER` (also `container attach`) joins the primary process's
live streams for a container launched by `run` or `start` without replaying
historical logs. It forwards stdin when
the container has saved `-i` and stdin remains open; `--no-stdin` selects an output
viewer. Multiple viewers may connect, but only one session may own stdin. A second
writer is rejected with guidance to use `--no-stdin`.

With `-t`, ConPTY merges application stdout and stderr into a UTF-8 terminal
stream on the caller's stdout. Output redirection and `logs` can include
terminal escape sequences. The terminal uses the local console viewport when
available and otherwise starts at 80×25. The console stdin owner controls
resizing during attachment, with the earliest connected console viewer taking
over when the owner has no console or disconnects.

Ctrl+C goes to the application as terminal input with `-t`. In pipe mode,
foreground `run`, `attach`, and attached `start` forward it as Ctrl+Break.
`--sig-proxy=false` makes Ctrl+C disconnect with exit code 130 and leaves the
container running. Interactive terminal attachments with console stdin detach
with Ctrl+P then Ctrl+Q and return 0. Set `--detach-keys=ctrl-x,x` on `attach`
or attached `start` to change the sequence, or `--detach-keys=` to disable it.
The client restores its console modes on disconnect.

Terminal stdin EOF, keyboard detachment, and client loss release the terminal's
stdin for a later attachment. Use `-i` by itself for byte-preserving pipes,
separate stdout and stderr, and child stdin EOF when the caller's input ends.
Attach returns the primary process's exit
code after draining output, including for `--rm` containers. Stop, kill, and restart
end attachments to the old run; attach never follows a replacement run. A viewer
that exceeds its bounded output queue or stalls pipe writes for five seconds is
disconnected so other viewers and logging can continue. Foreground `run` returns
the first payload's exit code even if automatic restarts continue in the background.
Stop and start containers whose running supervisors predate attachment support.

`exec [OPTIONS] CONTAINER COMMAND [ARG...]` (also `container exec`) runs an
explicit command in a running container's existing sandbox, data, mounts, and
registry session. Options stop at CONTAINER; later flags belong to COMMAND.
Commands use the effective working directory, image deployment, and exec `PATH`
for executable lookup, without substituting the image's entrypoint or default
command. Shell expressions require an explicit shell such as `cmd.exe /c`.

Exec inherits the environment and working directory from container startup,
including saved `run -e` or `create -e` values. Repeatable `-e` / `--env NAME[=VALUE]` overrides
only this command; a bare name inherits the exec caller's value or removes the
variable if absent. `-w` / `--workdir DIR` selects an existing directory, supports
placeholders such as `${data}`, and resolves relative directories against the
container's initial working directory. It does not add filesystem permissions.

Foreground exec returns the command's exit code and streams its output.
`-t` allocates a separate ConPTY with merged output, live resize, and native
Ctrl+C. `-i` enables input forwarding. EOF ends forwarding in terminal mode
and closes child stdin in pipe mode. Pipe mode uses NUL stdin without `-i`.
`-d` returns silently after successful launch, discards output, and forwards
no input. Exec output does not appear in `logs`. Ctrl+C cancels pipe-mode exec
and returns 130. Foreground disconnect cancels the exec tree in either mode.
Finishing an exec command ends its remaining descendants. All exec processes
end when the main command exits or the container stops, restarts, or is removed.
Stop and start containers running older supervisors to enable ConPTY. ConPTY
requires Windows 10 version 1809 or Windows Server 2019 at minimum.

Values inherited with `run -e NAME` or `create -e NAME`, including absent variables, are saved when
the container is created and reused across starts. Existing stopped records from
older binaries capture missing snapshots on their first start.

## System diagnostics and cleanup

```powershell
quasidock system info
quasidock system info --format json
quasidock system info -f '{{.StoreRoot}}'
quasidock system df
quasidock system df -v
quasidock system df --format '{{.Type}}: {{.Reclaimable}}'
```

`system info` reports the Quasidock version, Windows build, architecture,
logical CPUs, physical memory, store root, and registry. It counts unique
local images, volumes, tracked private networks, and containers by
state. A stale supervisor is shown as exited while its saved container record
continues to pin its image and volumes. Both reports work offline and run
without elevation.

`system df` summarizes images, containers, local volumes, and build cache.
Use `-v` or `--verbose` for detailed tables. In summary mode, `--format json`
prints one JSON object per row. Go templates can use `Type`, `TotalCount`,
`Active`, `Size`, and `Reclaimable`. `--format 'table TEMPLATE'` includes a
header. Verbose mode uses table output.

Sizes use logical file lengths. Images include cached blobs, deployments, and
local lazy-cache files. Shared bytes count once in the summary and are assigned
to Images if build cache also needs them. Container sizes include private
data, logs, and record metadata. Mount targets are excluded and volume
files are counted in their own row. Scans skip reparse points and leave lazy
files unhydrated. Orphaned content, legacy app data, temporary files, and
store-wide metadata are outside the report.

Active images have a saved container reference or an image lease. Active
containers have a live supervisor, and active volumes have a saved container
reference or a live mount lease. Each reclaimable estimate uses the current
references and leases for that row.
The corresponding cleanup commands are `image prune --all`, `container prune`,
`volume prune --all`, and `prune --downloads`. The build-cache estimate preserves
all current image and container roots. Build-only streaming state can be collected
by a subsequent `prune` after `prune --downloads` clears the build markers.
`system df` waits for active builds before scanning, so the Build Cache row
shows zero active entries. Live containers can still write files during the
scan. First use can initialize the store or migrate legacy image references.

Use `system prune` to remove stopped containers, unused unnamed images with no
app default, and unused build cache in one run. Build cache includes cached
build results, downloaded sources, tool caches, incremental work directories,
and build-only image content. A volume or image can become eligible after the
same run removes its last container. `system df` estimates use the references
present when the report runs.

```powershell
quasidock system prune --dry-run
quasidock system prune --all --volumes --filter until=168h
quasidock system prune --networks --force
```

The command prompts once before deletion. Use `-f` or `--force` to skip the
prompt, or `--dry-run` to list candidates and estimated logical bytes. `-a` or
`--all` also selects unused named images and app defaults. `--volumes` includes
unused volumes. `--networks` includes tracked, unused private networks
and requires an elevated PowerShell session. Saved references, active leases,
and Windows endpoints protect resources that are still in use.

`--filter until=TIME` accepts Unix timestamps, RFC3339 or local dates and times,
and Go durations such as `168h`. Items must be strictly older than at least one
supplied cutoff. Containers and volumes use their creation time. Images use
their first local cache registration. Networks use the modification time of the
local ownership marker. Build-cache entries use their newest modification time,
including files and directories within a cache directory. Items with unknown
ages are kept when filtering.

## Windows sandbox and Quasidock extensions

`--sandbox=soft|low|appcontainer` chooses environment shaping, low-integrity
execution, or AppContainer execution. The image chooses the default, falling
back to `low`. The Windows permission model retains `--high-entropy-aslr`,
`--filesystem`, `--nofilesystem`, `--share`, `--unshare`, and
service-name-based `--port` options.

Use `image info IMAGE` for remote metadata, `image files IMAGE` for a remote
eStargz file listing, and `image cat IMAGE PATH` to read a file. Search, login,
trust, signatures, grants, repair, and maintenance pruning remain available.
Run `quasidock help` for supported commands.

From an elevated PowerShell session, use `quasidock network create NAME` to
provision a private Windows virtual network, `quasidock network ls` to list
the host's HNS networks, and `quasidock network inspect NAME` to view live
network properties as JSON. Use a full GUID or a name to select a network.
`quasidock network inspect -f '{{.Id}}' NAME` prints just the GUID.
Use `quasidock network connect NETWORK CONTAINER` to configure a stopped
container for a private network. Start it from a regular PowerShell session
and approve the Windows network helper when prompted. During that run,
`network connect` and `network disconnect NETWORK CONTAINER` take effect live.
Container inspection shows saved memberships and the running IPv4 addresses.
Use `quasidock network rm NAME` to remove an unused private network, or
`quasidock network prune --dry-run` to preview cleanup of unused private
networks created in the current store. Run `quasidock network prune` to remove
those networks. Run both commands from elevated PowerShell with the same
`QUASIDOCK_HOME` used for network setup.
[Host networking guide](docs/networking.md#host-network-management)

Pull reports signature status and permissions. With a matching trust key, missing
signatures warn and invalid signatures are rejected. Without a matching key,
images are reported as unchecked. Explicit and automatic pull use the same path.

### Recipes and Buildx

Recipe builds remain available through `build [recipe.json|directory]` (using
`quasidock.json` when given a directory or no arguments). Top-level `build` and
`quasidock buildx build` share unified Dockerfile and Buildx support (`--build-arg`,
`--build-context`, `--target`, `-o/--output`, `--load`, `--push`, `--secret`,
`--cache-from`/`--cache-to`, `--label`, `--annotation`, `--iidfile`, `--metadata-file`),
and `quasidock buildx bake` orchestrates multi-target HCL, JSON, and Compose builds.
See [docs/buildx.md](docs/buildx.md) for Buildx usage and [docs/recipes.md](docs/recipes.md)
for the Docker-style recipe schema, placeholders, vendoring, and pinned dependencies.

[NGINX](docs/nginx.md) can be built locally from pinned sources with
`quasidock build recipes/nginx.json`. The image serves a default page, supports
TLS and HTTP/2, and keeps configuration, logs, and temporary files in container
data. The recipe is registered for publication.

[Traefik](docs/traefik.md) builds a native Windows reverse proxy and discovers
HTTP and HTTPS routes from container labels with `quasidock traefik serve` or
directly over the [Docker Engine named pipe](docs/docker-api.md) served by
`quasidock serve`.

Convert a supported Linux Dockerfile before building:

```powershell
quasidock convert . --id my-app
quasidock build .
quasidock run --rm my-app
```

Conversion writes a reviewable `quasidock.json`, pins Windows tool images, and
keeps project sources live. Unsupported instructions produce file-and-line
diagnostics without writing a partial recipe. For multi-stage input, select a
named stage with `--target NAME` and replace individual native bases with
`--stage-base NAME_OR_INDEX=IMAGE`. See the
[conversion compatibility table](docs/dockerfile-conversion.md).

Ubuntu/Debian conversion maps a bounded apt package catalog to native Python,
Node.js, Go, PHP, Composer, Git, Make, CMake/Ninja, and Clang images. Use `--tool TOOL=IMAGE` or
`--stage-tool NAME_OR_INDEX:TOOL=IMAGE` to select native versions. Distro tags do
not select runtime versions; conversion reports substitutions and pins native
dependencies by digest.

### Recipe and image schema (Docker-style)

Quasidock uses Docker-style short image IDs (`node`, `busybox`, `gtk4`, etc.),
required `entrypoint` and optional default `cmd` fields (instead of `command`,
`args`, and `exports`), and `from` base-image aliases (instead of `runtimes`).
See [docs/recipes.md](docs/recipes.md) for the current schema.
