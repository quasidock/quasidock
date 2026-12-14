# Buildx (`quasidock buildx`)

Quasidock includes native Docker Buildx support through `quasidock buildx` (`build`, `bake`, and `version`) and unifies top-level `quasidock build` so both Dockerfiles and Quasidock recipes accept the same flags without requiring an external Docker daemon or builder VM.

All builds target `windows/amd64`.

## `quasidock buildx build` (and `quasidock build`)

`quasidock buildx build` (alias `b`) and `quasidock build` share the same implementation. Existing invocations such as `quasidock build`, `quasidock build .`, and `quasidock build recipes/nginx.json` remain unchanged.

```powershell
quasidock buildx build -t my-app:latest --build-arg APP_ENV=prod .
quasidock build -f docker/Dockerfile.custom -t my-app:v1 --iidfile image.id --metadata-file meta.json .
Get-Content Dockerfile | quasidock buildx build -f - -t from-stdin:latest .
```

### Supported Flags

- `-f, --file PATH`: Dockerfile or `quasidock.json` recipe path (`-` reads a Dockerfile from stdin). Dockerfiles outside the build context directory are supported.
- `-t, --tag NAME[:TAG]`: Attach local image tag references (repeatable).
- `--target STAGE`: Stop building at a specific Dockerfile stage.
- `--build-arg KEY[=VALUE]`: Pass build-time variables to Dockerfiles (repeatable). Omitting `=VALUE` inherits the value from the process environment if set.
- `--build-context NAME=VALUE`: Register an extra named build context for `FROM NAME` or `COPY --from=NAME`. `VALUE` can be a local directory path or `docker-image://IMAGE` (`target:NAME` is also supported inside Bake files).
- `--platform PLATFORM`: Validates the target platform. Accepts `""`, `local`, `windows/amd64`, and `windows/x86_64` (normalized to `windows/amd64`); other platforms fail fast.
- `-o, --output SPEC`: Exporter specification (repeatable):
  - `type=local,dest=DIR`: Write output files directly into a host directory.
  - `type=tar,dest=FILE` (or `-o -` / `dest=-`): Write output files as a tar archive.
  - `type=oci,dest=FILE` (or `dest=-`): Export an OCI image layout archive.
  - `type=docker` (or `type=docker,dest=FILE`): Install into the local Quasidock store (default when `dest` is empty) or write an OCI archive to `dest`.
  - `type=image[,name=TAG,...][,push=true]` / `type=registry`: Build (and optionally push) an OCI image.
  - `type=cacheonly`: Run the build and populate caches without exporting an image or files.
  When none of `-o/--output`, `--load`, or `--push` is set, Quasidock defaults to loading the built image into the local store.
  When exporting solely to `type=local` or `type=tar` (without `--load` or `--push`), `FROM scratch` artifact-only stages do not require an `ENTRYPOINT` or `CMD`.
- `--load`: Shorthand for loading into the local Quasidock store (`--output=type=docker`).
- `--push`: Shorthand for pushing tagged outputs to their registry (`--output=type=image,push=true`).
- `--no-cache`: Ignore cached build outputs and clean incremental work directories.
- `--pull`: Always check remote registries for base images instead of stopping at local cached matches.
- `--label KEY[=VALUE]`: Attach OCI image config labels (promotes image config to Quasidock v4 format when needed).
- `--annotation [TYPE:]KEY=VALUE`: Attach OCI manifest annotations (`manifest:` or `manifest-descriptor:`).
- `--secret id=ID[,src=PATH|env=VAR][,type=file|env]`: Expose build secrets to `RUN --mount=type=secret,...` instructions without storing secret contents in the build cache key, image layers, or final image.
- `--cache-from type=local,src=DIR` / `type=registry,ref=IMAGE`: Check external build caches before executing a local build.
- `--cache-to type=local,dest=DIR` / `type=registry,ref=IMAGE`: Export built manifests and blobs keyed by portable input hash to a local directory or registry tag.
- `--iidfile FILE`: Write the built manifest digest (`sha256:...`) atomically.
- `--metadata-file FILE`: Write Buildx-compatible build metadata JSON atomically.
- `--progress auto|plain|tty|quiet|rawjson`: Control build progress output (`rawjson` emits JSON status lines).
- `-q, --quiet`: Suppress build progress and print only the manifest digest on stdout.
- `--id ID`: Override the resulting Quasidock image ID.
- `--keep-build-dir`, `--rebuild`, `--clean`: Retained for recipe build compatibility.

## Platform Automatic ARGs and `RUN --mount=type=secret`

Dockerfiles automatically receive standard BuildKit platform arguments pre-seeded for `windows/amd64`:

- `TARGETPLATFORM=windows/amd64`, `TARGETOS=windows`, `TARGETARCH=amd64`, `TARGETVARIANT=""`
- `BUILDPLATFORM=windows/amd64`, `BUILDOS=windows`, `BUILDARCH=amd64`, `BUILDVARIANT=""`

`FROM --platform=$BUILDPLATFORM ...` is supported as long as the expanded platform resolves to `windows/amd64`.

`RUN --mount=type=secret,id=ID[,target=/run/secrets/ID][,env=VAR][,required=true|false]` mounts the named secret under `/run/secrets/...` (in MSYS2 `fstab` or stage temporary environment bindings) strictly during that stage's build commands and deletes all temporary secret files once the stage finishes.

## `quasidock buildx bake`

`quasidock buildx bake` (alias `f`) orchestrates multi-target builds from HCL (`docker-bake.hcl`, `docker-bake.override.hcl`), JSON (`docker-bake.json`, `docker-bake.override.json`), and Compose (`compose.yaml`, `compose.yml`, `docker-compose.yml`, `docker-compose.yaml`) files, as well as `-f -` stdin definitions.

```powershell
quasidock buildx bake
quasidock buildx bake -f docker-bake.hcl --print app
quasidock buildx bake --set app.tags=ghcr.io/example/app:v2 --push
```

### Supported Bake Features

- `variable` blocks with environment variable overrides and type coercion, plus `BAKE_CMD_CONTEXT` and `BAKE_LOCAL_PLATFORM`
- Built-in functions (`regex`, `replace`, `join`, `split`, `format`, `sanitize`, `upper`, `lower`, `md5`, `sha256`, `timestamp`, `equal`, `notequal`, `add`, `indexof`) and user-defined `function` blocks
- `group` and `target` blocks, `inherits` chains with cycle checking, and `matrix` expansion
- `contexts = { base = "target:dep" }` cross-target DAG topological ordering and cycle detection
- `x-quasidock-recipe` attribute in HCL/JSON/Compose targets to reference a native `quasidock.json` recipe
- `--set TARGET_GLOB.ATTR=VALUE` overrides, `--print` (offline JSON plan without opening the store), `--load`, `--push`, `--no-cache`, `--pull`, `--metadata-file`, and `--progress`

Independent Bake targets run concurrently (up to four at a time) respecting `target:` DAG edges, while recipe stages with build commands serialize around `B:` and release `B:` before layer packing and deployment.

The [DDEV image group](ddev.md) builds the web, database, utilities, SSH agent, Traefik router and XHGui images with pinned Windows dependencies. By default `web` and `ddev-xhgui` use the published pinned `php:8.4-fpm` and `xhgui:0.23.7` images; pass `--set web.contexts.php=target:php-fpm` or `--set ddev-xhgui.contexts.xhgui=target:xhgui` to build those base targets locally as well.

## Out of Scope

The following Buildx / BuildKit features are not implemented:

- Multi-builder management commands (`buildx ls`, `create`, `use`, `inspect`, `rm`, `stop`, `du`, `prune`) and `buildx imagetools` in the standalone `quasidock buildx` CLI (external `docker buildx` CLI commands can talk to `quasidock serve` over `/grpc` and `/session`)
- Non-secret `RUN --mount` types (`type=cache`, `type=bind`, `type=tmpfs`, `type=ssh`)
- Non-`windows/amd64` target platforms and multi-platform OCI image index manifests
- Raw arbitrary LLB `Definition` execution, custom `# syntax=` frontends, attestations (`SBOM` / `provenance`), and BuildKit build history (`ListenBuildHistory` / `UpdateBuildHistory`) over `/grpc`
