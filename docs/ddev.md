# DDEV on QuasiDock

The Windows recipes target stock DDEV v1.25.5 and its Drupal 11 profile with PHP 8.4 FPM, NGINX, Composer 2, and MariaDB 11.8. The project uses direct loopback HTTP. Use an NTFS workspace and an isolated QuasiDock store.

Build QuasiDock and the three images with `task ddev:images`. For an existing build, run this from the repository root.

```powershell
.\out\bin\quasidock.exe buildx bake -f recipes/ddev/docker-bake.hcl
```

Use the stock [DDEV v1.25.5 Windows ZIP](https://github.com/ddev/ddev/releases/tag/v1.25.5). Keep its companion executables in the same directory. The smoke test configures DDEV to install Buildx 0.38.1 in its isolated configuration.

## Run the test project

```powershell
.\tests\ddev\smoke.ps1 -Ddev C:\tools\ddev\ddev.exe
```

The test uses two clean stores to compare build digests. It then starts a dedicated named pipe, mounts a disposable Drupal-profile fixture, and checks HTTP, PHP, Composer, and SQL persistence. The fixture uses a small PHP page to exercise the stack, so it can run independently of a Drupal download.

## Use a local Drupal project

1. Copy [the Compose override](../tests/ddev/project/.ddev/docker-compose.quasidock.yaml) to the project's `.ddev` directory. Set `performance_mode: none`, `php_version: "8.4"`, `webserver_type: nginx-fpm`, and MariaDB version `"11.8"`. Choose free `host_db_port` and `host_webserver_port` values.
2. Load [the local database settings](../tests/ddev/project/web/sites/default/settings.local.php) after DDEV's generated settings. PHP connects over loopback using the published database port.
3. Start `quasidock serve -H npipe:////./pipe/quasidock_ddev` in its own terminal. In a second terminal using the same `QUASIDOCK_HOME`, set `DOCKER_HOST` to that pipe URL and use a separate `DDEV_XDG_CONFIG_HOME`.
4. Run `ddev config global --omit-containers=ddev-router,ddev-ssh-agent --xhprof-mode=prepend` in that isolated configuration. If Buildx is missing, run `ddev config global --docker-buildx-version=0.38.1` so DDEV can install it. Run `ddev start` in the project directory and open the reported localhost HTTP URL.

Give DDEV's build-log diagnostic a local image alias. Replace `my-project` with the configured project name.

```powershell
quasidock tag ddev/ddev-webserver:v1.25.5 ddev/ddev-webserver:v1.25.5-my-project-built
```

Use a fresh database volume and a logical SQL dump when moving data from a Linux DDEV project. Use QuasiDock's database image for the lifetime of that volume. The milestone covers local development and the direct HTTP workflow.

DDEV v1.25.5 can print a warning from its post-start transaction-isolation command. The image starts MariaDB in `READ COMMITTED` mode, and the smoke test verifies the effective mode over SQL.
