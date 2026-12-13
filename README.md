# Quasidock

Quasidock is a Docker-like container runtime and command-line interface for Windows. It uses sandboxing techniques to create and run isolated containers.

Quasidock runs native Windows binaries without any VM or emulation, but can also reuse existing Linux-based Dockerfiles by [converting them to its own format](docs/dockerfile-conversion.md).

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

## Sandbox levels

`--sandbox=soft|low|appcontainer` chooses environment shaping, low-integrity
execution, or AppContainer execution. The image chooses the default, falling
back to `low`. The Windows permission model retains `--high-entropy-aslr`,
`--filesystem`, `--nofilesystem`, `--share`, `--unshare`, and
service-name-based `--port` options.

See [sandboxes](docs/how-it-works.md#sandboxes---sandboxsoftlowappcontainer) for details.

Those sandboxes are *not* security boundaries. Quasidock is a developer tool, not a security-focused sandbox. Don't use it to run untrusted code.
