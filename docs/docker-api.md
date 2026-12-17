# Docker Named Pipe & Engine API

`quasidock serve` exposes a Docker-compatible Engine HTTP API (v1.47, accepting
version prefixes from `v1.24` onward as well as unversioned paths) over a local
Windows named pipe. This lets tools such as Docker CLI, Docker Compose,
Testcontainers, Docker SDKs, and Traefik's native Docker provider talk directly
to Quasidock without elevation.

## Start the named pipe server

Run `quasidock serve` in a PowerShell terminal and leave it running. By default,
it prints the `npipe://` endpoint URL to stdout once the pipe is listening and
writes server diagnostics to stderr.

```powershell
# Default endpoint: \\.\pipe\docker_engine
quasidock serve

# Custom pipe (coexists with Docker Desktop)
quasidock serve --pipe \\.\pipe\quasidock_engine
quasidock serve -H npipe:////./pipe/quasidock_engine

# Run detached from the terminal (no console window); returns once listening
quasidock serve --background

# Write the endpoint and diagnostics to a file
quasidock serve --log-file .\quasidock-serve.log
```

`--log-file` creates or appends to the specified file. Its parent directory must
already exist, and relative paths are resolved from the current directory.
`--log-file` suppresses routine console output on its own. Add `--verbose` to
include detailed diagnostics. Fatal command errors still appear on stderr and
are also written to the log if it was opened.

`--background` starts the server as a detached process with no console, prints
the `npipe://` endpoint URL once the pipe is listening, and returns. The server
discards its console output, so combine it with `--log-file` to keep
diagnostics. Startup failures (for example, the pipe being in use) are reported
as a generic error; rerun without `--background` or with `--log-file` to see the
cause.

Press `Ctrl+C` to stop a foreground server cleanly, or stop any server (foreground
or `--background`) from another terminal:

```powershell
quasidock serve stop
quasidock serve stop --pipe \\.\pipe\quasidock_engine
quasidock serve stop -H npipe:////./pipe/quasidock_engine
```

`serve stop` takes the same `--pipe` / `-H` endpoint options as `serve`, waits for
the server to exit, and fails if no server is running on that pipe. It reaches
servers started from the same Windows logon session.

If another process (such as Docker Desktop) already owns `\\.\pipe\docker_engine`,
Quasidock refuses to attach to the existing pipe (`FILE_FLAG_FIRST_PIPE_INSTANCE`)
and prompts you to either stop the conflicting daemon or select another pipe name
with `--pipe` / `-H`.

## Using Docker clients

Point Docker CLI or any Docker SDK at the named pipe:

```powershell
docker -H npipe:////./pipe/docker_engine version
docker -H npipe:////./pipe/docker_engine info
docker -H npipe:////./pipe/docker_engine images
docker -H npipe:////./pipe/docker_engine run --rm busybox echo hello
docker -H npipe:////./pipe/docker_engine ps -a
docker -H npipe:////./pipe/docker_engine build -t my-app:latest .
docker -H npipe:////./pipe/docker_engine buildx build -t my-app:latest .
docker -H npipe:////./pipe/docker_engine buildx du
docker -H npipe:////./pipe/docker_engine buildx prune -f
```

Docker Hub pulls through `quasidock serve` (`docker.io/...`, `index.docker.io/...`,
`registry-1.docker.io/...`, `library/...`, and `org/repo`) redirect automatically
to the configured Quasidock registry (`QUASIDOCK_REGISTRY` or
`ghcr.io/quasidock/quasidock`), preserving the original Docker Hub name locally.
Use `quasidock mirror`, `QUASIDOCK_REGISTRY_MIRRORS`, `QUASIDOCK_DOCKERHUB_REDIRECT=false`,
or `quasidock serve --mirror FROM=TO` / `--dockerhub-redirect=false` to customize
or disable redirection.

## Accessing the named pipe from containers

### Default `--sandbox=low` containers

By default (`--low-integrity=true`), `quasidock serve` creates the pipe with a
current-user DACL and a Low Mandatory Integrity Label (`S:(ML;;NW;;;LW)`). Any
`--sandbox=low` container (such as `traefik`) running under your Windows account
can open `\\.\pipe\docker_engine` directly without extra flags.

> **Security note:** Just like mounting `/var/run/docker.sock` or
> `\\.\pipe\docker_engine` in Docker, access to the Engine API grants control
> over local Quasidock containers. Pass `--low-integrity=false` to block
> `--sandbox=low` containers while continuing to allow Medium-integrity host
> clients and explicitly mounted AppContainer containers.

### Opt-in `--sandbox=appcontainer` containers

AppContainer containers cannot open the named pipe by default. Grant access to a
specific pipe by mounting it with standard Docker named-pipe syntax:

```powershell
# Short syntax (-v)
quasidock run -d --sandbox=appcontainer --share=network `
  -v \\.\pipe\docker_engine:\\.\pipe\docker_engine `
  -e TRAEFIK_PROVIDERS_DOCKER=true `
  -e TRAEFIK_PROVIDERS_DOCKER_ENDPOINT=npipe:////./pipe/docker_engine `
  -e TRAEFIK_PROVIDERS_DOCKER_USEBINDPORTIP=true traefik

# Long syntax (--mount)
quasidock run -d --sandbox=appcontainer --share=network `
  --mount 'type=npipe,source=\\.\pipe\docker_engine,target=\\.\pipe\docker_engine' ...
```

Quasidock derives a deterministic per-pipe Windows capability SID via
`DeriveCapabilitySidsFromName`, grants that capability on the pipe DACL in
`quasidock serve`, and attaches it only to AppContainers that explicitly mount
that pipe. Because Windows does not virtualize `\Device\NamedPipe\` for
unelevated processes, named pipe mounts require matching source and target pipe
paths and reject `:ro`.

## Supported Docker Engine API endpoints

- **System**: `GET/HEAD /_ping`, `GET /version`, `GET /info`, `GET /events`
  (real-time NDJSON stream with container labels and `since`/`until`/`filters`),
  `GET /system/df`
- **Containers**: `GET /containers/json`, `POST /containers/create`,
  `GET /containers/{id}/json`, `POST /containers/{id}/start`, `stop`, `restart`,
  `kill`, `pause`, `unpause`, `DELETE /containers/{id}`, `rename`, `update`,
  `wait` (`not-running`, `next-exit`, `removed`), `top`, `stats` (one-shot and
  streaming), `changes`, `HEAD/GET/PUT /containers/{id}/archive`, `prune`
- **Streams & Exec**: `GET /containers/{id}/logs` (raw TTY and 8-byte
  multiplexed non-TTY, `follow`, `tail`, `timestamps`, `since`, `until`),
  `POST /containers/{id}/attach` (live and pre-start `create` -> `attach` ->
  `start` with `Upgrade: tcp` + `go-winio` `CloseWrite()` half-close),
  `POST /containers/{id}/resize`, `POST /containers/{id}/exec`,
  `POST /exec/{id}/start`, `GET /exec/{id}/json`, `POST /exec/{id}/resize`
- **Images**: `GET /images/json`, `GET /images/{name}/json`,
  `GET /images/{name}/history`, `POST /images/create` (registry pull with NDJSON
  progress), `POST /images/{name}/tag`, `DELETE /images/{name}`, `POST /images/prune`,
  `GET /images/search`
- **Volumes**: `GET /volumes`, `POST /volumes/create`, `GET /volumes/{name}`,
  `DELETE /volumes/{name}`, `POST /volumes/prune`
- **Networks**: `GET /networks`, `GET /networks/{id}`, `POST /networks/create`,
  `DELETE /networks/{id}`, `POST /networks/{id}/connect`, `disconnect`, `prune`
- **BuildKit RPC & Build Cache**: `POST /grpc` (`h2c` upgrade for BuildKit
  `Control` and `LLBBridge` gRPC services: `Info`, `ListWorkers`, `Solve`,
  `Status`, `Session`, `DiskUsage`, `Prune`), `POST /session` (`h2c` reverse-gRPC
  session for `FileSync`, `FileSend`, `Secrets`, `Upload`, and `Content`),
  `POST /build/prune` (and `BuildCache` reporting in `GET /system/df`).
  Builds over `/grpc` use the `dockerfile.v0` (or standard `docker/dockerfile`
  `gateway.v0`) frontend targeting `windows/amd64` with host Docker credentials.

Container creation accepts Docker `Healthcheck` probes and reports their current
result and recent output through `State.Health` on inspection. MSYS2 images accept
POSIX filesystem mount destinations in short binds and structured mounts.
Structured read-only regular-file binds on low-integrity MSYS2 images are
snapshotted at start under a dedicated subdirectory of `/tmp`, such as
`/tmp/sshtmp/key`. `HostConfig.VolumesFrom` inherits named volumes using the
source container name or ID with an optional `:rw` suffix.

Unelevated containers without a Windows HCN private network are presented under
a synthetic `"bridge"` network (`127.0.0.1`) with IPv4 loopback port bindings
ordered first in `NetworkSettings.Ports`, enabling Traefik (`useBindPortIP=true`)
and Testcontainers without requiring host elevation.

Network creation through the Engine API defaults to the `bridge` driver. Named
bridge networks use Quasidock's loopback networking and persist with their labels
and container memberships in the selected store. Inspection also reports aliases
supplied when a container joins a named bridge network. These networks share the default network's
loopback connectivity and use the same port publishing behavior. Use
`--driver private` to provision an HCN virtual network from an elevated Windows
process.
