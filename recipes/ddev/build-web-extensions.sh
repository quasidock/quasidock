#!/usr/bin/sh
set -eu

ver=$(php -n -r 'echo PHP_VERSION;')
inc=$(php-config --includes)
extdir=$(php-config --extension-dir)
cflags="$PHP_CFLAGS -D_GNU_SOURCE -DZEND_COMPILE_DL_EXT=1 -DDLL_EXPORT -DPIC"
lflags="$PHP_LDFLAGS -Wl,--enable-auto-image-base"
libs="/usr/local/lib/libphp.dll.a"

mkdir -p /usr/src/php/ext "$extdir"
tar -xJf /usr/src/php.tar.xz -C /usr/src/php --strip-components=1 \
    "php-${ver}/ext/exif" "php-${ver}/ext/pdo_mysql" "php-${ver}/ext/mysqli" \
    "php-${ver}/ext/pdo_pgsql" "php-${ver}/ext/pgsql"

build_ext() {
    name=$1
    dir=$2
    extra_flags=$3
    shift 3
    objdir="/tmp/ext-obj/${name}"
    mkdir -p "$objdir"
    objs=""
    for src in "$@"; do
        obj="${objdir}/${src%.c}.o"
        # shellcheck disable=SC2086
        cc $inc -I"$dir" $cflags $extra_flags -c "${dir}/${src}" -o "$obj"
        objs="$objs $obj"
    done
    # shellcheck disable=SC2086
    cc -shared $objs "$libs" $lflags ${EXT_LIBS:-} -o "${extdir}/${name}.dll"
    strip --strip-unneeded "${extdir}/${name}.dll"
}

build_ext xhprof /usr/src/xhprof/extension "-DHAVE_PCRE=1 -DCOMPILE_DL_XHPROF=1" \
    xhprof.c

build_ext exif /usr/src/php/ext/exif \
    "-DHAVE_EXIF=1 -DZEND_ENABLE_STATIC_TSRMLS_CACHE=1 -DCOMPILE_DL_EXIF=1" exif.c

build_ext pdo_mysql /usr/src/php/ext/pdo_mysql \
    "-DPDO_USE_MYSQLND=1 -DZEND_ENABLE_STATIC_TSRMLS_CACHE=1 -DCOMPILE_DL_PDO_MYSQL=1" \
    pdo_mysql.c mysql_driver.c mysql_statement.c mysql_sql_parser.c

build_ext mysqli /usr/src/php/ext/mysqli \
    "-DZEND_ENABLE_STATIC_TSRMLS_CACHE=1 -DCOMPILE_DL_MYSQLI=1" \
    mysqli_api.c mysqli_driver.c mysqli_exception.c mysqli_nonapi.c \
    mysqli_prop.c mysqli_report.c mysqli_result_iterator.c mysqli_warning.c mysqli.c

build_ext quasidock_ddev_mysql /opt/ddev/mysql "-DCOMPILE_DL_QUASIDOCK_DDEV_MYSQL=1" \
    quasidock_ddev_mysql.c
build_ext quasidock_ddev_mailpit /usr/src "" quasidock_ddev_mailpit.c

EXT_LIBS="-L/opt/libpq/lib -lpq -lpgcommon -lpgport -lssl -lcrypto -lz" \
    build_ext pdo_pgsql /usr/src/php/ext/pdo_pgsql \
    "-I/opt/libpq/include -DHAVE_PDO_PGSQL=1 -DHAVE_PG_RESULT_MEMORY_SIZE=1 -DHAVE_PQCLOSEPREPARED=1 -DHAVE_PQCLOSEPORTAL=1 -DZEND_ENABLE_STATIC_TSRMLS_CACHE=1 -DCOMPILE_DL_PDO_PGSQL=1" \
    pdo_pgsql.c pgsql_driver.c pgsql_statement.c pgsql_sql_parser.c

EXT_LIBS="-L/opt/libpq/lib -lpq -lpgcommon -lpgport -lssl -lcrypto -lz" \
    build_ext pgsql /usr/src/php/ext/pgsql \
    "-I/opt/libpq/include -DHAVE_PGSQL=1 -DHAVE_PG_RESULT_MEMORY_SIZE=1 -DHAVE_PG_CHANGE_PASSWORD=1 -DHAVE_PG_SOCKET_POLL=1 -DHAVE_PG_SET_CHUNKED_ROWS_SIZE=1 -DHAVE_PQERRORS_SQLSTATE=1 -DZEND_ENABLE_STATIC_TSRMLS_CACHE=1 -DCOMPILE_DL_PGSQL=1" \
    pgsql.c

mkdir -p /usr/local/include/php/ext/mysqli
cp /usr/src/php/ext/mysqli/php_mysqli_structs.h /usr/src/php/ext/mysqli/mysqli_mysqlnd.h \
    /usr/local/include/php/ext/mysqli/

docker-php-ext-enable exif pdo_mysql mysqli pdo_pgsql pgsql quasidock_ddev_mysql quasidock_ddev_mailpit

printf '[options]\nArchitecture = auto\nSigLevel = Never\n' > /tmp/pacman-offline.conf
pacman --config /tmp/pacman-offline.conf -U -dd --noconfirm /var/cache/quasidock-pkgs/git-*.pkg.tar.zst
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
rm -rf /var/cache/quasidock-pkgs /var/cache/pacman/pkg/* /var/log/pacman.log /tmp/pacman-offline.conf
for desc in /var/lib/pacman/local/*/desc; do
    [ -f "$desc" ] && sed -i '/^%INSTALLDATE%$/{n;s/^[0-9][0-9]*$/315532800/;}' "$desc"
done

chmod +x /usr/local/bin/composer /usr/local/bin/phive /usr/local/bin/mailpit

rm -rf /opt/libpq /usr/src/php /usr/src/xhprof /usr/src/build-web-extensions.sh /usr/src/quasidock_ddev_mailpit.c

php --ri exif
php --ri pdo_mysql
php --ri mysqli
php --ri pdo_pgsql
php --ri pgsql
php --ri quasidock_ddev_mysql
php --ri quasidock_ddev_mailpit
php -d extension=xhprof --ri xhprof
git --version
PHIVE_HOME=/tmp/phive phive --version
jq --version
zip -v >/dev/null
yq --version
mailpit version --no-release-check
sqlite3 --version
