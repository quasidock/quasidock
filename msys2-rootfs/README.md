# MSYS2 rootfs

The experimental MSYS2 rootfs bundle a MSYS2 distribution as a
"base distro" for OCI images, providing POSIX environment for build tools
and a more consistent runtime than Quasidock's default "userspace-only" mode.

Design notes:

- [Per-container root layout](root-layout.md): giving each container its own
  `/` with the MSYS2 runtime.

## PHP images

The PHP CLI and FPM recipes live in [recipes/php](../recipes/php). PHP 8.4
and 8.5 include a compiler, headers, `phpize`, PEAR/PECL and the
`docker-php-ext-*` helpers. `php:latest` selects 8.5 CLI, which also backs
Composer 2. MSYS2 containers run from local NTFS under the `soft` or `low`
sandbox.

Beside compatibility fixes, the MSYS2 patch also prevents Symfony's local XML
schema references such as `file:////tmp/schema.xsd` from triggering network lookups.

From the repository root, build the toolchain and the streams you need.

```powershell
quasidock build recipes/msys2/base.json
quasidock build recipes/msys2/devel.json
quasidock build recipes/php/8.5/cli.json
quasidock build recipes/php/8.4/fpm.json
quasidock build recipes/composer/2.json
quasidock run --rm php:8.5-cli php -m
quasidock run -d --name my-fpm -p 9000:fpm php:8.4-fpm
quasidock rm -f my-fpm
quasidock run --rm -v "${PWD}:/app" -w /app composer:2 composer install
```

`quasidock build` and `quasidock convert` accept Dockerfiles using these
streams. The [extension build](testdata/dockerfiles/php-ext/Dockerfile) compiles
bundled extensions, and the [FPM app](testdata/dockerfiles/php-fpm-app/Dockerfile)
inherits the FastCGI service. Run the [PHP family tests](../tests/php/test-family.ps1)
from a PowerShell prompt.

```powershell
.\tests\php\test-family.ps1
```
