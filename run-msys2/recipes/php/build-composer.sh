#!/bin/sh
set -eux

export PHP_INI_DIR="${PHP_INI_DIR:-/usr/local/etc/php}"
export PHP_CFLAGS="${PHP_CFLAGS:--O2 -fno-reorder-blocks-and-partition -D_LARGEFILE_SOURCE -D_FILE_OFFSET_BITS=64}"
export PHP_CPPFLAGS="${PHP_CPPFLAGS:-$PHP_CFLAGS}"
export PHP_LDFLAGS="${PHP_LDFLAGS:--Wl,-O1}"
export PKG_CONFIG_PATH="/usr/local/lib/pkgconfig:/usr/lib/pkgconfig"

# 1. Install pinned runtime packages (git, openssh, unzip, zip, p7zip) and
#    temporary build-only tools/headers (cmake, ninja, libbz2-devel, zlib-devel, openssl-devel).
printf '[options]\nArchitecture = auto\nSigLevel = Never\n' > /tmp/pacman-offline.conf
pacman --config /tmp/pacman-offline.conf -U --noconfirm /var/cache/quasidock-pkgs/runtime/*.pkg.tar.zst

# Deduplicate ~146 hardlinked copies of /usr/bin/git.exe (otherwise flat OCI
# layer tars materialize each hardlink as a 4 MB copy, inflating the image by ~600 MB).
for f in /usr/lib/git-core/git-*.exe /usr/lib/git-core/git.exe /usr/bin/git-*.exe; do
	[ -f "$f" ] || continue
	if [ "$f" -ef /usr/bin/git.exe ] || cmp -s "$f" /usr/bin/git.exe; then
		base="${f%.exe}"
		rm -f "$f"
		if [ "${base##*/}" = "git" ]; then
			printf '#!/bin/sh\nexec /usr/bin/git "$@"\n' > "$base"
		else
			sub="${base##*/git-}"
			printf '#!/bin/sh\nexec /usr/bin/git "%s" "$@"\n' "$sub" > "$base"
		fi
		chmod +x "$base"
	fi
done

devel_pkgs="$(pacman --config /tmp/pacman-offline.conf -Qqp /var/cache/quasidock-pkgs/devel/*.pkg.tar.zst)"
pacman --config /tmp/pacman-offline.conf -U --asdeps --noconfirm /var/cache/quasidock-pkgs/devel/*.pkg.tar.zst

# 2. Build and install shared libzip into /usr/local.
cd /usr/src/libzip
cmake -S . -B build -G Ninja \
	-DCMAKE_BUILD_TYPE=Release \
	-DCMAKE_INSTALL_PREFIX=/usr/local \
	-DCMAKE_C_FLAGS="$PHP_CFLAGS" \
	-DBUILD_SHARED_LIBS=ON \
	-DENABLE_COMMONCRYPTO=OFF \
	-DENABLE_GNUTLS=OFF \
	-DENABLE_MBEDTLS=OFF \
	-DENABLE_OPENSSL=ON \
	-DENABLE_BZIP2=ON \
	-DENABLE_LZMA=OFF \
	-DENABLE_ZSTD=OFF \
	-DBUILD_TOOLS=OFF \
	-DBUILD_REGRESS=OFF \
	-DBUILD_EXAMPLES=OFF \
	-DBUILD_DOC=OFF
cmake --build build -j"$(nproc)"
cmake --install build
strip --strip-unneeded /usr/local/bin/*zip*.dll || true
cd /
rm -rf /usr/src/libzip

# 3. Compile and enable bz2 + zip extensions via docker-php-ext-install.
docker-php-ext-install -j"$(nproc)" bz2 zip

# 4. Write Composer PHP CLI ini settings and mark binaries executable.
cat <<'EOF' > "$PHP_INI_DIR/php-cli.ini"
; composer php cli ini settings
date.timezone=UTC
memory_limit=-1
EOF

mkdir -p /app /tmp/composer
chmod +x /usr/local/bin/composer /usr/local/bin/docker-composer-entrypoint
cp -p /usr/local/bin/composer /usr/bin/composer

# 5. Purge temporary build-only packages (cmake, ninja, *-devel), caches, and pacman timestamps.
if [ -n "$devel_pkgs" ]; then
	pacman --config /tmp/pacman-offline.conf -R --noconfirm $devel_pkgs
fi
rm -rf /var/cache/quasidock-pkgs /var/cache/pacman/pkg/* /var/log/pacman.log /usr/src/patches
for desc in /var/lib/pacman/local/*/desc; do
	[ -f "$desc" ] && sed -i '/^%INSTALLDATE%$/{n;s/^[0-9][0-9]*$/315532800/;}' "$desc"
done

# 6. Smoke check.
git --version
COMPOSER_ALLOW_SUPERUSER=1 COMPOSER_HOME=/tmp/composer composer --no-ansi --version --no-interaction
smoke_out="$(php -r '
foreach (["bz2", "zip", "openssl", "curl", "Phar"] as $e) {
	if (!extension_loaded($e)) {
		fwrite(STDERR, "missing extension: $e\n");
		exit(1);
	}
}
if (bzdecompress(bzcompress("quasidock")) !== "quasidock") {
	fwrite(STDERR, "bz2 roundtrip failed\n");
	exit(1);
}
$z = new ZipArchive();
$tmp = "/tmp/quasidock-zip-smoke.zip";
if ($z->open($tmp, ZipArchive::CREATE | ZipArchive::OVERWRITE) !== true) {
	fwrite(STDERR, "zip open failed\n");
	exit(1);
}
$z->addFromString("hello.txt", "quasidock");
$z->close();
$z2 = new ZipArchive();
if ($z2->open($tmp) !== true || $z2->getFromName("hello.txt") !== "quasidock") {
	fwrite(STDERR, "zip read failed\n");
	exit(1);
}
$z2->close();
unlink($tmp);
echo "Composer PHP extensions OK";
')"
printf '%s\n' "$smoke_out"
test "$smoke_out" = "Composer PHP extensions OK"
