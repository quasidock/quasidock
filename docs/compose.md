# Docker Compose (`quasidock compose`)

Quasidock includes a built-in `quasidock compose` subcommand powered by
`compose-spec/compose-go/v2` to define and orchestrate multi-container Windows
applications directly against Quasidock's runtime and store — without an
external Docker daemon or CLI.

## Supported commands

Project selection flags accepted before the subcommand (and as long flags after
non-colliding subcommands):

- `-f, --file FILE` — specify one or more Compose files (repeatable; supports `-f -` stdin and `COMPOSE_FILE`)
- `-p, --project-name NAME` — override the project name (`COMPOSE_PROJECT_NAME` or normalized directory name)
- `--project-directory DIR` — alternate base directory for relative paths and `.env`
- `--env-file FILE` — alternate `.env` file(s)
- `--profile NAME` — enable optional service profiles (`COMPOSE_PROFILES`)

Subcommands:

| Command | Purpose |
|---|---|
| `compose up [OPTIONS] [SERVICE...]` | Build/pull images, create volumes/networks, converge & start services in dependency order, and stream logs (or `-d`/`--wait`) |
| `compose down [OPTIONS]` | Stop & remove project containers, tracked private networks, optional `-v` project/anonymous volumes (preserving `external: true`), and `--rmi local\|all`; works store-only with `-p NAME` |
| `compose ps [OPTIONS] [SERVICE...]` | List project containers (`-a`, `-q`, `--status`, `--format table\|json`, `--services`) |
| `compose logs [OPTIONS] [SERVICE...]` | Fetch/follow multiplexed, prefix-aligned logs (`-f`, `-n`/`--tail`, `-t`/`--timestamps`, `--since`, `--until`, `--no-color`, `--no-log-prefix`) |
| `compose config [OPTIONS]` | Validate & render normalized YAML/JSON (`--format yaml\|json`, `-q`, `--services`, `--volumes`, `--profiles`, `--hash SERVICE\|*`, `--no-interpolate`, `--no-normalize`, `--no-path-resolution`, `-o FILE`) |
| `compose build [OPTIONS] [SERVICE...]` | Build service images sequentially (`--no-cache`, `--pull`, `-q`, `--build-arg K[=V]`) |
| `compose pull [OPTIONS] [SERVICE...]` | Fetch service images (`--policy always\|missing\|never`, `--ignore-pull-failures`, `-q`, `--lazy`) |
| `compose start [SERVICE...]` | Start existing project containers in dependency order |
| `compose stop [OPTIONS] [SERVICE...]` | Stop running project containers in reverse dependency order (`-t SECONDS`) |
| `compose restart [OPTIONS] [SERVICE...]` | Restart project containers (`-t SECONDS`, `--no-deps`) |
| `compose rm [OPTIONS] [SERVICE...]` | Remove stopped containers non-interactively (`-f`, `-s` stop first, `-v` anonymous volumes) |
| `compose exec [OPTIONS] SERVICE CMD [ARG...]` | Execute a command inside a running service container (`-d`, `-T`, `-u`, `-w`, `-e`, `--index N`) |
| `compose run [OPTIONS] SERVICE [CMD] [ARG...]` | Run a one-off container (`-d`, `--rm`, `--no-deps`, `--service-ports`, `-p`, `-v`, `-e`, `-l`, `--name`, `-w`, `-u`, `--entrypoint`, `-T`, `-i`, `--build`) |
| `compose ls [OPTIONS]` | List Compose projects in the local store (`-a`, `-q`, `--format table\|json`) |

Note on `compose rm`, `compose logs`, and `compose run`: pass `-f` (`--file`) and `-p` (`--project-name`) **before** the subcommand when combining with `logs -f` (`--follow`), `rm -f` (`--force`), or `run -p` (`--publish`).

## Networking

Quasidock separates unprivileged local workflows from elevated virtual networking:

1. **Default logical networks (unelevated)**: Top-level networks omitted or configured with `driver: bridge` / `default` use Windows host loopback without requiring administrator privileges or HCN calls.
   - Under `soft` and `low` sandboxes, services communicate directly over `127.0.0.1` (`localhost`) on their configured/published ports.
   - Under the `appcontainer` sandbox, explicit `links:` and `depends_on` targets on the default network whose images declare `permissions.services` are automatically wired with Quasidock `--link` relays, injecting `<ALIAS>_PORT_<PORT>_TCP_PORT` loopback relay ports.
   - Setting `network_mode: none` disables container networking (`--unshare=network`).
2. **Opt-in Windows HCN private networks (elevated)**: Declaring `driver: private` (or referencing an existing `external: true` HCN network) provisions and tracks private Windows HCN networks, attaches containers to them on startup, and removes non-external project networks on `compose down`.

## Storage & mounts

- **Named and anonymous volumes**: Project volumes default to `<project>_<volume>` in Quasidock's volume store (labeled with `com.docker.compose.project` and `com.docker.compose.volume`). `compose down -v` deletes non-external project volumes and anonymous container volumes while preserving `external: true` volumes.
- **Mount target conventions**:
  - **Native Windows images** require `${data}` or `${data}/...` targets. Escape `$` in Compose YAML so Compose variable interpolation preserves it:
    ```yaml
    volumes:
      - dbdata:$${data}/db
      - ./config:$${data}/config
    ```
  - **MSYS2 rootfs images** (e.g., PHP CLI/FPM, Composer, Kanboard) accept standard POSIX paths such as `/var/www/html` or `/var/lib/data`.
- **Named pipes**: `\\.\pipe\NAME:\\.\pipe\NAME` (short syntax) and `type: npipe` map to Quasidock `npipe` mounts (matching source and target required).
- **Read-only mounts (`:ro` / `read_only: true`)** are not supported and fail fast during translation.

## Dependencies & Compose healthchecks

`depends_on` supports topological ordering and three conditions:

- `service_started` (default)
- `service_completed_successfully` (waits via `run.WaitContainer` for exit code `0`)
- `service_healthy` (runs Compose-level exec healthcheck probes via `run.StartExecStreamContext`)

`healthcheck` configuration (`CMD`, `CMD-SHELL`, `NONE`/`disable`, `interval`, `timeout`, `retries`, `start_period`, `start_interval`) is evaluated during `compose up` / `compose up --wait`:
- `CMD-SHELL` dispatches through `/usr/bin/sh -c` on MSYS2 rootfs images and `cmd.exe /C` on native Windows images.

## Quasidock extensions (`x-quasidock`)

Services can declare Quasidock sandbox, permission, and recipe overrides under `x-quasidock`:

```yaml
services:
  api:
    image: my-api:latest
    x-quasidock:
      sandbox: appcontainer # soft | low | appcontainer
      share:
        - network         # network | host
      unshare:
        - host            # network | host
      filesystem:
        - cwd:ro          # cwd or absolute path with optional :ro/:rw
      nofilesystem:
        - cwd
      high_entropy_aslr: true
      ports:
        - http=8080
      recipe: recipes/api.json
```

Docker-compatible fallbacks (`security_opt: ["sandbox=soft"]` and labels `io.quasidock.sandbox`, `io.quasidock.network`) are also recognized; `x-quasidock` takes precedence.

## Building services

`compose build` and `compose up --build` support:
- `build:` with `context`, `dockerfile`, `dockerfile_inline`, `args` (plus `--build-arg`), `target`, `no_cache`, and `tags` (both MSYS2 rootfs and native Windows Dockerfile conversion)
- `x-quasidock.recipe` pointing directly to a Quasidock recipe JSON file

Builds execute **sequentially** because `quasidock build` maps the `B:` build drive exclusively per build. If a buildable service omits `image:`, it defaults to `<project>-<service>:latest`.

## Unsupported fields & boundaries

- **Rejected (fail fast)**: `privileged`, `cap_add`, `devices`, `tmpfs`, `ipc`, `pid`, `uts`, `read_only`, `volumes_from`, `secrets`, `configs`, `network_mode: service:...` / `container:...`, `:ro` mounts, UDP/SCTP or ranged `ports`.
- **Best-effort warnings (ignored)**: `expose`, `logging`, `hostname`, `domainname`, `extra_hosts`, `dns`.
- Healthchecks run only during `compose up` dependency waits and `--wait`; there is no separate background health-monitoring daemon.
