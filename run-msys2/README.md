# run-msys2, a MSYS2-based container runtime for Windows

`run-msys2` is an experimental OCI runtime that uses a MSYS2 distribution as
"base distro" for OCI images, providing POSIX environment for build tools
and a more consistent runtime than Quasidock's default "userspace-only" approach.

Design notes:

- [Per-container root layout](root-layout.md): giving each container its own
  `/` with the MSYS2 runtime.

## PHP Family Images (`php-cli`, `php-fpm`, `composer`)

The `run-msys2/recipes/` directory provides pinned, offline-reproducible MSYS2
POSIX images for the PHP 8.5 family with `docker-library/php` ergonomics
(`docker-php-source`, `docker-php-ext-configure`, `docker-php-ext-install`,
`docker-php-ext-enable`, `docker-php-entrypoint`, `phpize`, `pear`/`pecl`, and
`/usr/src/php.tar.xz`), leaving the native Windows recipes under `recipes/`
untouched.

### Build Order

Build the dependency chain from the repository root:

```powershell
quasidock build .\run-msys2\recipes\msys2-base.json
quasidock build .\run-msys2\recipes\msys2-devel.json
quasidock build .\run-msys2\recipes\php-cli.json
quasidock build .\run-msys2\recipes\php-fpm.json
quasidock build .\run-msys2\recipes\composer.json
```

### Usage Examples

```powershell
# Run PHP CLI scripts or inspect loaded modules (includes OPcache, Argon2id, shared sodium, Fibers)
quasidock run --rm php-cli php -v
quasidock run --rm php-cli php -m

# Run PHP-FPM in the background and publish its FastCGI port (service "fpm" -> 9000)
quasidock run -d --name my-fpm -p 9000:fpm php-fpm
quasidock logs my-fpm
quasidock rm -f my-fpm

# Run Composer against the current project directory
quasidock run --rm composer composer --version
quasidock run --rm composer composer install
```

### Downstream Dockerfiles

Dockerfiles referencing `FROM php:8.5-cli`, `FROM php:8.5-fpm`, or
`FROM composer` automatically resolve to the locally installed MSYS2 images
(`php-cli`, `php-fpm`, `composer`) and inherit `php-fpm`'s `fpm:9000` service
declaration. See:

- [php-ext Dockerfile](testdata/dockerfiles/php-ext/Dockerfile) — compiles
  bundled extensions (`bcmath`, `exif`) via `docker-php-ext-install`.
- [php-fpm-app Dockerfile](testdata/dockerfiles/php-fpm-app/Dockerfile) —
  packages an app on top of `php:8.5-fpm`.

### Verification

Run the end-to-end verification suite:

```powershell
powershell -NoProfile -File .\run-msys2\scripts\test-php-family.ps1
```
