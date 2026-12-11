# DDEV on QuasiDock

The Windows recipes target stock DDEV v1.25.5 and its Drupal 11 profile with PHP 8.4 FPM, NGINX, Composer 2, and MariaDB 11.8. Traefik serves project hostnames over HTTP and HTTPS on loopback. The DDEV SSH agent shares keys with the project's web container. Use an NTFS workspace and an isolated QuasiDock store.

Build QuasiDock and the five images with `task ddev:images`. For an existing build, run this from the repository root.

```powershell
.\out\bin\quasidock.exe buildx bake -f recipes/ddev/docker-bake.hcl
```

Use the stock [DDEV v1.25.5 Windows ZIP](https://github.com/ddev/ddev/releases/tag/v1.25.5). Keep its companion executables in the same directory. The smoke test configures DDEV to install Buildx 0.38.1 in its isolated configuration.

## Run the test project

```powershell
.\tests\ddev\smoke.ps1 -Ddev C:\tools\ddev\ddev.exe
```

The test uses two clean stores to compare build digests. It then starts a dedicated named pipe, mounts a disposable Drupal-profile fixture, and checks HTTP, HTTPS, SSH signing, PHP, Composer, and SQL persistence. It uses an isolated certificate authority and curl hostname resolution. The fixture uses a small PHP page to exercise the stack independently of a Drupal download. Pass `-DirectOnly` to test the direct loopback workflow.

## Use a local Drupal project

1. Copy the [project Compose override](../tests/ddev/project/.ddev/docker-compose.quasidock.yaml) and [SSH socket override](../tests/ddev/project/.ddev/docker-compose.ssh-agent.quasidock.yaml) to the project's `.ddev` directory. Set `performance_mode: none`, `php_version: "8.4"`, `webserver_type: nginx-fpm`, and MariaDB version `"11.8"`. Choose free `host_db_port` and `host_webserver_port` values.
2. Load [the local database settings](../tests/ddev/project/web/sites/default/settings.local.php) after DDEV's generated settings. PHP connects over loopback using the published database port.
3. Start `quasidock serve -H npipe:////./pipe/quasidock_ddev` in its own terminal. In a second terminal using the same `QUASIDOCK_HOME`, set `DOCKER_HOST` to that pipe URL and use a separate `DDEV_XDG_CONFIG_HOME`.
4. Copy the [router override](../recipes/ddev/router-compose.quasidock.yaml) and [agent override](../recipes/ddev/ssh-auth-compose.quasidock.yaml) to the global DDEV directory under `DDEV_XDG_CONFIG_HOME/ddev`. Run `ddev config --xhprof-mode=prepend`. If Buildx is missing, run `ddev config global --docker-buildx-version=0.38.1` so DDEV can install it.
5. Set up local CA trust with the bundled `mkcert -install`. Run `ddev start` and open the reported project URL. Run `ddev auth ssh -f <private-key-path>` to load a key and `ddev exec ssh-add -l` to list loaded identities. `ddev poweroff` stops the shared services and clears the agent's identities.

Give DDEV's build-log diagnostic a local image alias. Replace `my-project` with the configured project name.

```powershell
quasidock tag ddev/ddev-webserver:v1.25.5 ddev/ddev-webserver:v1.25.5-my-project-built
```

For direct loopback HTTP, leave out the project SSH socket override and configure `ddev config global --omit-containers=ddev-router,ddev-ssh-agent`. Open the reported localhost HTTP URL. The routed setup covers the Drupal web service and file-based SSH authentication.

Use a fresh database volume and a logical SQL dump when moving data from a Linux DDEV project. Use QuasiDock's database image for the lifetime of that volume.

DDEV v1.25.5 can print a warning from its post-start transaction-isolation command. The image starts MariaDB in `READ COMMITTED` mode, and the smoke test verifies the effective mode over SQL.
