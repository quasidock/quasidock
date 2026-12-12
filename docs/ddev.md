# DDEV on QuasiDock

The Windows recipes target stock DDEV v1.25.5 and its Drupal 11 profile with PHP 8.4 FPM, NGINX, Composer 2, and MariaDB 11.8. Traefik serves project hostnames over HTTP and HTTPS on loopback. The DDEV SSH agent shares keys with the project's web container. Use an NTFS workspace and an isolated QuasiDock store.

Build QuasiDock and the five DDEV images with `task ddev:images`. The web target builds the pinned PHP base with JPEG and WebP support for Drupal image styles. For an existing build, run this from the repository root.

```powershell
.\out\bin\quasidock.exe buildx bake -f recipes/ddev/docker-bake.hcl
```

Use the stock [DDEV v1.25.5 Windows ZIP](https://github.com/ddev/ddev/releases/tag/v1.25.5). Keep its companion executables in the same directory. The smoke test configures DDEV to install Buildx 0.38.1 in its isolated configuration.

## Run the test project

```powershell
.\tests\ddev\smoke.ps1 -Ddev C:\tools\ddev\ddev.exe
```

The test compares DDEV image digests from two clean stores that use the same pinned PHP base. It starts two disposable Drupal-profile projects with automatically assigned host ports and verifies that each project reaches its own database through DDEV's generated `db:3306` settings. It also checks HTTP, HTTPS, SSH signing, Composer, SQL persistence across restarts, and database snapshot creation. The PHP-FPM test generates and serves a WebP derivative from a JPEG. The Composer checks cover the writable cache, `unzip`, and the `rsync` transfer from `/tmp` to the project mount. The test uses an isolated certificate authority and curl hostname resolution. Pass `-DirectOnly` to test a single project over direct loopback HTTP.

## Use a local Drupal project

1. Copy the [project Compose override](../tests/ddev/project/.ddev/docker-compose.quasidock.yaml) and [SSH socket override](../tests/ddev/project/.ddev/docker-compose.ssh-agent.quasidock.yaml) to the project's `.ddev` directory. Set `performance_mode: none`, `php_version: "8.4"`, `webserver_type: nginx-fpm`, and MariaDB version `"11.8"`. DDEV can assign the host web and database ports automatically.
2. Start `quasidock serve -H npipe:////./pipe/quasidock_ddev` in its own terminal. In a second terminal using the same `QUASIDOCK_HOME`, set `DOCKER_HOST` to that pipe URL and use a separate `DDEV_XDG_CONFIG_HOME`.
3. Copy the [router override](../recipes/ddev/router-compose.quasidock.yaml) and [agent override](../recipes/ddev/ssh-auth-compose.quasidock.yaml) to the global DDEV directory under `DDEV_XDG_CONFIG_HOME/ddev`. Run `ddev config --xhprof-mode=prepend`. If Buildx is missing, run `ddev config global --docker-buildx-version=0.38.1` so DDEV can install it.
4. Set up local CA trust with the bundled `mkcert -install`. Run `ddev start` and open the reported project URL. Run `ddev auth ssh -f <private-key-path>` to load a key and `ddev exec ssh-add -l` to list loaded identities. `ddev poweroff` stops the shared services and clears the agent's identities.

The Compose override links each web container to its project's MariaDB container. The web image routes PDO MySQL and mysqli connections to `db:3306` through that link, so Drupal can use DDEV's generated database settings in PHP-FPM and CLI.

To upgrade an existing QuasiDock project, rebuild QuasiDock and the web image, update the project Compose override, and run `ddev restart` against the rebuilt engine. Remove the older database host and port overrides from `settings.local.php` to use the generated settings.

Give DDEV's build-log diagnostic a local image alias. Replace `my-project` with the configured project name.

```powershell
quasidock tag ddev/ddev-webserver:v1.25.5 ddev/ddev-webserver:v1.25.5-my-project-built
```

For a newly configured DDEV project, run the scaffold command before adding project files. Request Drupal 11 explicitly because an unversioned install can select Drupal 12, which requires PHP 8.5 or newer. Run `ddev restart` to generate Drupal's settings before opening the installer.

```powershell
ddev composer create-project drupal/recommended-project:^11
```

To install the Umami demo into a fresh project database, add Drush to the project and run the installer from the project root. Give the install command a higher PHP memory limit for importing the demo content.

```powershell
ddev composer require drush/drush
ddev drush --version
ddev exec php -d memory_limit=1024M vendor/bin/drush.php site:install demo_umami --account-name=admin --account-pass=admin -y
```

For direct loopback HTTP, leave out the project SSH socket override and configure `ddev config global --omit-containers=ddev-router,ddev-ssh-agent`. Open the reported localhost HTTP URL. The routed setup covers the Drupal web service and file-based SSH authentication.

Use a fresh database volume and a logical SQL dump when moving data from a Linux DDEV project. Use QuasiDock's database image for the lifetime of that volume.

The project override mounts `.ddev` at `/mnt/ddev_config` in the database container so `ddev snapshot` and the automatic snapshot from `ddev delete` can write to `.ddev/db_snapshots`. For an existing project, update its override and run `ddev restart` to apply the mount.

DDEV v1.25.5 can print a warning from its post-start transaction-isolation command. The image starts MariaDB in `READ COMMITTED` mode, and the smoke test verifies the effective mode over SQL.
