#!/bin/sh
set -eux

variant="${1:?usage: build-php.sh <cli|fpm>}"
case "$variant" in
	cli|fpm) ;;
	*) echo "unknown variant: $variant" >&2; exit 2 ;;
esac

export PHP_INI_DIR="${PHP_INI_DIR:-/usr/local/etc/php}"
export PHP_CFLAGS="${PHP_CFLAGS:--O2 -fno-reorder-blocks-and-partition -D_LARGEFILE_SOURCE -D_FILE_OFFSET_BITS=64}"
export PHP_CPPFLAGS="${PHP_CPPFLAGS:-$PHP_CFLAGS}"
export PHP_LDFLAGS="${PHP_LDFLAGS:--Wl,-O1}"
export CFLAGS="$PHP_CFLAGS"
export CPPFLAGS="$PHP_CPPFLAGS"
export LDFLAGS="$PHP_LDFLAGS"
export PKG_CONFIG_PATH="/usr/local/lib/pkgconfig:/usr/lib/pkgconfig"
export PHP_BUILD_PROVIDER="https://github.com/quasidock/quasidock"
export PHP_UNAME="MSYS2 - Quasidock"

# 1. Install pinned runtime & temporary -devel MSYS2 packages offline.
printf '[options]\nArchitecture = auto\nSigLevel = Never\n' > /tmp/pacman-offline.conf
pacman --config /tmp/pacman-offline.conf -U --noconfirm /var/cache/quasidock-pkgs/runtime/*.pkg.tar.zst
# The ICU data DLL overlaps readline's preferred image address. Give it a
# fixed free range so MSYS2 can map both at the same addresses after fork().
rebase -b 0x600000000 /usr/bin/msys-icudata*.dll

devel_pkgs="$(pacman --config /tmp/pacman-offline.conf -Qqp /var/cache/quasidock-pkgs/devel/*.pkg.tar.zst)"
pacman --config /tmp/pacman-offline.conf -U --asdeps --noconfirm /var/cache/quasidock-pkgs/devel/*.pkg.tar.zst

# 2. Prepare PHP directories and helper scripts.
mkdir -p "$PHP_INI_DIR/conf.d" /var/www/html
chmod +x \
	/usr/local/bin/docker-php-source \
	/usr/local/bin/docker-php-ext-configure \
	/usr/local/bin/docker-php-ext-install \
	/usr/local/bin/docker-php-ext-enable \
	/usr/local/bin/docker-php-entrypoint

# Build the codecs for bundled GD and libzip for the zip extension.
cd /usr/src/libpng
cmake -S . -B build -G Ninja -DCMAKE_INSTALL_PREFIX=/usr/local -DCMAKE_BUILD_TYPE=Release -DPNG_TESTS=OFF -DPNG_TOOLS=OFF -DPNG_STATIC=OFF
cmake --build build -j"$(nproc)"
cmake --install build
cd /
rm -rf /usr/src/libpng

cd /usr/src/libjpeg-turbo
cmake -S . -B build -G Ninja \
	-DCMAKE_INSTALL_PREFIX=/usr/local -DCMAKE_INSTALL_LIBDIR=lib -DCMAKE_BUILD_TYPE=Release \
	-DENABLE_STATIC=OFF -DWITH_TURBOJPEG=OFF -DWITH_TOOLS=OFF -DWITH_TESTS=OFF
cmake --build build -j"$(nproc)"
cmake --install build
cd /
rm -rf /usr/src/libjpeg-turbo

cd /usr/src/libwebp
cmake -S . -B build -G Ninja \
	-DCMAKE_INSTALL_PREFIX=/usr/local -DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=ON \
	-DWEBP_BUILD_ANIM_UTILS=OFF -DWEBP_BUILD_CWEBP=OFF -DWEBP_BUILD_DWEBP=OFF \
	-DWEBP_BUILD_GIF2WEBP=OFF -DWEBP_BUILD_IMG2WEBP=OFF -DWEBP_BUILD_VWEBP=OFF \
	-DWEBP_BUILD_WEBPINFO=OFF -DWEBP_BUILD_WEBPMUX=OFF -DWEBP_BUILD_LIBWEBPMUX=OFF \
	-DWEBP_BUILD_EXTRAS=OFF
cmake --build build -j"$(nproc)"
cmake --install build
install -d /usr/local/share/licenses/libwebp
install -m 644 COPYING PATENTS /usr/local/share/licenses/libwebp/
cd /
rm -rf /usr/src/libwebp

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

# Extract the selected PHP source, refresh MSYS2 libtool/config aux files, apply patch, and rebuild configure.
docker-php-source extract
cd /usr/src/php
cat \
	/usr/share/aclocal/libtool.m4 \
	/usr/share/aclocal/ltoptions.m4 \
	/usr/share/aclocal/ltsugar.m4 \
	/usr/share/aclocal/ltversion.m4 \
	/usr/share/aclocal/lt~obsolete.m4 > build/libtool.m4
cp -f \
	/usr/share/libtool/build-aux/ltmain.sh \
	/usr/share/libtool/build-aux/config.guess \
	/usr/share/libtool/build-aux/config.sub \
	build/
# MSYS2's own gcc and libtool use x86_64-pc-cygwin (with soname_spec s/^lib/msys-/).
# Aligning config.guess keeps both PHP and installed phpize/pecl builds on that target.
sed -i 's/-pc-msys/-pc-cygwin/g' build/config.guess
patch -p1 < /usr/src/patches/msys2.patch
./buildconf --force

if [ "$variant" = "cli" ]; then
	variant_flags="--enable-phpdbg --enable-phpdbg-readline"
else
	variant_flags="--disable-phpdbg --disable-cgi --enable-fpm"
fi

# 5. Configure, compile, and install PHP.
./configure \
	--prefix=/usr/local \
	--sysconfdir="${PHP_INI_DIR%/php}" \
	--with-config-file-path="$PHP_INI_DIR" \
	--with-config-file-scan-dir="$PHP_INI_DIR/conf.d" \
	--enable-option-checking=fatal \
	--with-mhash \
	--enable-gd --with-jpeg --with-webp \
	--enable-intl --with-zip \
	--enable-mbstring \
	--enable-mysqlnd \
	--with-openssl \
	--with-openssl-argon2 \
	--with-sodium=shared \
	--with-pdo-sqlite=/usr \
	--with-sqlite3=/usr \
	--with-curl \
	--with-iconv \
	--with-readline \
	--with-zlib \
	--with-pear \
	--enable-embed=shared \
	--disable-opcache-jit \
	--without-pcre-jit \
	--disable-fiber-asm \
	$variant_flags

# PHP sets CFLAGS='$(CFLAGS_CLEAN) -prefer-pic' before AC_OUTPUT, which causes
# libtool 2.x to record literal '$(CFLAGS_CLEAN)' in LTCFLAGS when compiling
# Cygwin/MSYS2 executable wrapper binaries. Replace LTCFLAGS with real flags.
sed -i "s|^LTCFLAGS=.*|LTCFLAGS='$PHP_CFLAGS'|" libtool

export PATH="$PWD/.libs:$PWD/libs:/usr/local/sbin:/usr/local/bin:$PATH"
make -j"$(nproc)"
make install

# Strip executables and DLLs safely (never strip .a / .dll.a import libraries).
for d in /usr/local/bin /usr/local/sbin /usr/local/lib/php/extensions; do
	if [ -d "$d" ]; then
		find "$d" -type f \( -name '*.exe' -o -name '*.dll' \) \
			-exec sh -euxc 'strip --strip-unneeded "$@" || :' -- '{}' +
	fi
done

cp -v php.ini-development php.ini-production "$PHP_INI_DIR/"

cd /
docker-php-source delete
rm -rf /usr/src/patches

# 6. Enable shared sodium extension and configure CA roots.
docker-php-ext-enable sodium
if [ "${PHP_VERSION%.*}" = 8.4 ]; then docker-php-ext-enable opcache; fi
cat <<'EOF' > "$PHP_INI_DIR/conf.d/docker-php-ca.ini"
curl.cainfo = "${SSL_CERT_FILE:-/usr/ssl/certs/ca-bundle.crt}"
openssl.cafile = "${SSL_CERT_FILE:-/usr/ssl/certs/ca-bundle.crt}"
EOF

# 7. Configure PHP-FPM if building the fpm variant.
if [ "$variant" = "fpm" ]; then
	cd "${PHP_INI_DIR%/php}"
	cp -v php-fpm.conf.default php-fpm.conf
	cp -v php-fpm.d/www.conf.default php-fpm.d/www.conf
	grep -E '^listen = 127\.0\.0\.1:9000' php-fpm.d/www.conf
	sed -ri 's/^(listen = 127\.0\.0\.1:9000|user = |group = )/;\1/' php-fpm.d/www.conf
	grep -E '^;listen = 127\.0\.0\.1:9000' php-fpm.d/www.conf

	cat <<'EOF' > php-fpm.d/docker.conf
[global]
; MSYS2 cannot open /proc/self/fd/2 on Windows anonymous pipes; php-fpm -O
; routes master and captured worker logs directly to STDERR_FILENO.
error_log = /dev/null
log_limit = 8192

[www]
clear_env = no
catch_workers_output = yes
decorate_workers_output = no
listen = ${PHP_FPM_LISTEN}
EOF

	cat <<'EOF' > php-fpm.d/zz-docker.conf
[global]
daemonize = no

[www]
EOF

	cat <<'EOF' > "$PHP_INI_DIR/conf.d/docker-fpm.ini"
fastcgi.logging = Off
EOF

	PHP_FPM_LISTEN="127.0.0.1:9000" /usr/local/sbin/php-fpm -O -R -t
	cd /
fi

# 8. Purge temporary build-only -devel packages and caches, and normalize pacman timestamps.
if [ -n "$devel_pkgs" ]; then
	pacman --config /tmp/pacman-offline.conf -R --noconfirm $devel_pkgs
fi
rm -rf /var/cache/quasidock-pkgs /var/cache/pacman/pkg/* /var/log/pacman.log /tmp/pear /root/.pearrc "$HOME/.pearrc"
for desc in /var/lib/pacman/local/*/desc; do
	[ -f "$desc" ] && sed -i '/^%INSTALLDATE%$/{n;s/^[0-9][0-9]*$/315532800/;}' "$desc"
done

# 9. Build-time smoke verification.
php --version
php -m
phpize --version
pear version
pecl version
if [ "$variant" = "cli" ]; then
	phpdbg --version
	php-cgi --version
	test -x /usr/local/bin/phar.phar
else
	/usr/local/sbin/php-fpm --version
fi
smoke_out="$(php -r '
foreach (["curl", "fileinfo", "gd", "intl", "zip", "iconv", "mbstring", "mysqlnd", "openssl", "pdo_sqlite", "Phar", "sodium", "sqlite3", "Zend OPcache"] as $e) {
	if (!extension_loaded($e)) {
		fwrite(STDERR, "missing extension: $e\n");
		exit(1);
	}
}
if ((imagetypes() & (IMG_JPG | IMG_WEBP)) !== (IMG_JPG | IMG_WEBP)) {
	fwrite(STDERR, "GD must support JPEG and WebP\n");
	exit(1);
}
if (preg_match("/^[0-7]*$/", "013060") !== 1) {
	fwrite(STDERR, "pcre preg_match test failed\n");
	exit(1);
}
if (strlen(sodium_crypto_generichash("quasidock")) !== 32) {
	fwrite(STDERR, "sodium hash test failed\n");
	exit(1);
}
$hash = password_hash("quasidock", PASSWORD_ARGON2ID);
if (!password_verify("quasidock", $hash)) {
	fwrite(STDERR, "argon2id verify failed\n");
	exit(1);
}
$f = new Fiber(function () { return Fiber::suspend("hi") . " world"; });
$v = $f->start();
$f->resume($v);
if ($f->getReturn() !== "hi world") {
	fwrite(STDERR, "fiber test failed\n");
	exit(1);
}
echo "PHP MSYS2 smoke OK: ", PHP_VERSION, " shlib=", PHP_SHLIB_SUFFIX;
')"
printf '%s\n' "$smoke_out"
test "$smoke_out" = "PHP MSYS2 smoke OK: ${PHP_VERSION} shlib=dll"
