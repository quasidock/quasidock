# DDEV on QuasiDock

The Windows recipes target stock DDEV v1.25.5 and its Drupal 11 profile with PHP 8.4 FPM, NGINX, Composer 2, MariaDB 11.8, and PostgreSQL 18 / 17. Traefik serves project hostnames over HTTP and HTTPS on loopback. The DDEV SSH agent shares keys with the project's web container. Use an NTFS workspace and an isolated QuasiDock store.

Build QuasiDock and the eight DDEV images (`ddev-utilities`, `ddev-dbserver-mariadb-11.8`, `postgres:18`, `postgres:17`, `ddev-webserver`, `ddev-ssh-agent`, `ddev-traefik-router`, and `ddev-xhgui`) with `task ddev:images`. Bake uses the pinned published `php:8.4-fpm`, `traefik:3.8`, `mailpit:1.34.0`, `node:24.22.2`, `sqlite:3.53.4`, `python:3.14.10`, `ghostscript:10.08.0`, and `go:1.27.3` images by default, builds `yq:4.55.1`, `mkcert:1.4.4`, `postgresql:18`, `postgresql:17`, and `xhgui:0.23.7-1` via local targets by default in Bake, and still defines optional `php-fpm` and `mailpit` targets for local overrides. For an existing QuasiDock executable, run this from the repository root.

```powershell
.\out\bin\quasidock.exe buildx bake -f recipes/ddev/docker-bake.hcl
```

Use the stock [DDEV v1.25.5 Windows ZIP](https://github.com/ddev/ddev/releases/tag/v1.25.5). Keep its companion executables in the same directory. The smoke test configures DDEV to install Buildx 0.38.1 in its isolated configuration.

## Run the test project

```powershell
.\tests\ddev\smoke.ps1 -Ddev C:\tools\ddev\ddev.exe
```

The test compares the eight DDEV image digests from two clean stores. It starts disposable Drupal-profile projects for MariaDB 11.8, PostgreSQL 18, and PostgreSQL 17 with automatically assigned host ports and verifies that each project reaches its own database through DDEV's generated `db:3306` or `db:5432` settings. It also checks HTTP, HTTPS, SSH signing, Composer, SQL persistence across restarts, database export/import, and database snapshot creation. Pass `-Database postgres:18`, `-Database postgres:17`, or `-Database mariadb:11.8` to test a single database backend, or `-DirectOnly` to test over direct loopback HTTP.

## Use a local Drupal project

1. Copy the [project Compose override](../tests/ddev/project/.ddev/docker-compose.quasidock.yaml) and [SSH socket override](../tests/ddev/project/.ddev/docker-compose.ssh-agent.quasidock.yaml) to the project's `.ddev` directory, and create `.ddev/db_snapshots` before starting (`mkdir .ddev\db_snapshots`). Set `performance_mode: none`, `php_version: "8.4"`, `webserver_type: nginx-fpm`, and either `database: { type: mariadb, version: "11.8" }` or `database: { type: postgres, version: "18" }` (or `"17"`). DDEV can assign the host web and database ports automatically.
2. Start `quasidock serve -H npipe:////./pipe/quasidock_ddev` in its own terminal. In a second terminal using the same `QUASIDOCK_HOME`, set `DOCKER_HOST` to that pipe URL and use a separate `DDEV_XDG_CONFIG_HOME`.
3. Copy the [router override](../recipes/ddev/router-compose.quasidock.yaml) and [agent override](../recipes/ddev/ssh-auth-compose.quasidock.yaml) to the global DDEV directory under `DDEV_XDG_CONFIG_HOME/ddev`. If Buildx is missing, run `ddev config global --docker-buildx-version=0.38.1` so DDEV can install it.
4. Set up local CA trust with the bundled `mkcert -install`. Run `ddev start` and open the reported project URL. Run `ddev auth ssh -f <private-key-path>` to load a key and `ddev exec ssh-add -l` to list loaded identities. `ddev poweroff` stops the shared services and clears the agent's identities.

The Compose override links each web container to its project's database container (`db:3306` for MariaDB or `db:5432` for PostgreSQL). The web image routes PDO MySQL, mysqli, and the `mysql`, `mariadb`, `mysqldump`, and `mariadb-dump` commands to `db:3306`, and routes `pdo_pgsql`, `pgsql`, and the `psql`, `pg_dump`, `pg_dumpall`, `pg_restore`, and `pg_isready` commands to `db:5432`. Drupal and Drush can both use DDEV's generated database settings for either database family.

Give DDEV's build-log diagnostic a local image alias. Replace `my-project` with the configured project name.

```powershell
quasidock tag ddev/ddev-webserver:v1.25.5 ddev/ddev-webserver:v1.25.5-my-project-built
```

For a newly configured DDEV project, run the scaffold command before adding project files. Request Drupal 11 explicitly because an unversioned install can select Drupal 12, which requires PHP 8.5 or newer. Run `ddev restart` to generate Drupal's settings before opening the installer.

```powershell
ddev composer create-project drupal/recommended-project:^11
```

To install the Umami demo into a fresh project database, add Drush to the project and run the installer from the project root. The QuasiDock DDEV web image gives PHP a 1 GiB memory limit for the demo content import.

```powershell
ddev composer require drush/drush
ddev drush --version
ddev drush site:install demo_umami --account-name=admin --account-pass=admin -y
```

If an older web image reports a 128 MiB limit, rebuild the DDEV images and run `ddev restart`. To install before rebuilding, set the limit for this invocation.

```powershell
ddev exec php -d memory_limit=1024M vendor/bin/drush.php site:install demo_umami --account-name=admin --account-pass=admin -y
```

For direct loopback HTTP, leave out the project SSH socket override and configure `ddev config global --omit-containers=ddev-router,ddev-ssh-agent`. Open the reported localhost HTTP URL. The routed setup covers the Drupal web service and file-based SSH authentication.

Use a fresh database volume and a logical SQL dump when moving data from a Linux DDEV project. Use QuasiDock's database image for the lifetime of that volume.

The project override mounts `.ddev` at `/mnt/ddev_config` in the database container so `ddev snapshot` and the automatic snapshot from `ddev delete` can write to `.ddev/db_snapshots`. For an existing project, update its override and run `ddev restart` to apply the mount.

DDEV v1.25.5 can print a warning from its post-start transaction-isolation command. The image starts MariaDB in `READ COMMITTED` mode, and the smoke test verifies the effective mode over SQL.

## Profile PHP with XHGui

DDEV v1.25.5 includes the XHGui service. For an existing project, rebuild the images, refresh the project Compose override and run `ddev config --xhprof-mode=xhgui` followed by `ddev restart` to replace the previous prepend configuration. For direct access without the router, set `host_xhgui_port` in `.ddev/config.yaml` to a free port unique to the project before starting it.

```powershell
ddev xhgui on
ddev xhgui status
ddev launch
ddev xhgui
ddev xhgui off
```

Visit the pages you want to measure after enabling profiling. The `ddev xhgui` command opens the dashboard. Turning profiling off stops collection and leaves saved profiles available. DDEV stores the profiles in the project's `xhgui` database (MariaDB or PostgreSQL). A project-specific volume shares the current loopback upload port and token with the web container. Keep the dashboard local because profiles can include URLs and query parameters.

The smoke test checks the on/off commands, a real PHP-FPM profile with timing and memory data, the run detail page, persistence after restart and isolation between projects.

## Capture email with Mailpit and bundled web tools

`ddev/ddev-webserver:v1.25.5` runs Mailpit alongside PHP-FPM and NGINX and configures PHP `sendmail_path` through `/opt/ddev/bin/sendmail`. Each web container binds Mailpit's SMTP listener to a container-private loopback port (`io.quasidock.private-listener.smtp`) and publishes Mailpit's web inbox on container port `8025` so multiple projects can run concurrently without SMTP port collisions.

PHP CLI and PHP-FPM map TCP connections to `localhost:1025`, `127.0.0.1:1025`, and `[::1]:1025` to the project's Mailpit listener. Drupal's generated Symfony Mailer settings work unchanged. Other clients inside the web container can read the actual host and port from `MP_SMTP_BIND_ADDR`. The port can change when the container is recreated.

Ensure your project's Compose override publishes container port `8025` and includes `${DDEV_MAILPIT_PORT}:8025` / `${DDEV_MAILPIT_HTTPS_PORT}:8025` in `HTTP_EXPOSE` / `HTTPS_EXPOSE` (as in [the test Compose override](../tests/ddev/project/.ddev/docker-compose.quasidock.yaml)), then open the inbox with `ddev mailpit` or `ddev launch -m`.

The web container also bundles `phive`, `yq`, `jq`, `mkcert`, `git`, `zip`, `node`/`npm`/`npx`/`yarn`/`gulp`, `sqlite3`, PostgreSQL clients (`psql`, `pg_dump`, `pg_dumpall`, `pg_restore`, `pg_isready`), `python`/`python3`, and Ghostscript (`gs`).
