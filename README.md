# Quasidock

Quasidock runs sandboxed Windows programs from OCI-distributed images using a
Docker-style CLI.

Currently it supports Docker-style container lifecycle management (`create`, `run`, `ps`,
`logs`, `stats`, `top`, `exec`, `attach`, `wait`, `start`, `restart`, `pause`, `unpause`, `kill`, `stop`, `rm`, `inspect`, `diff`, `commit`, `prune`),
native [Buildx / Bake builds](docs/buildx.md) (`build`, `buildx build`, `buildx bake`),
native [multi-container `compose` stacks](docs/compose.md), per-container isolated data, image
management, filesystem export, named volumes, local directory bind mounts, and Quasidock images for
`windows/amd64`.

See [CLI reference](docs/commands.md) for details.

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
