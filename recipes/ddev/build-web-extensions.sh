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
    "php-${ver}/ext/pdo_mysql" "php-${ver}/ext/mysqli"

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
    cc -shared $objs "$libs" $lflags -o "${extdir}/${name}.dll"
    strip --strip-unneeded "${extdir}/${name}.dll"
}

build_ext xhprof /usr/src/xhprof/extension "-DHAVE_PCRE=1 -DCOMPILE_DL_XHPROF=1" \
    xhprof.c

build_ext pdo_mysql /usr/src/php/ext/pdo_mysql \
    "-DPDO_USE_MYSQLND=1 -DZEND_ENABLE_STATIC_TSRMLS_CACHE=1 -DCOMPILE_DL_PDO_MYSQL=1" \
    pdo_mysql.c mysql_driver.c mysql_statement.c mysql_sql_parser.c

build_ext mysqli /usr/src/php/ext/mysqli \
    "-DZEND_ENABLE_STATIC_TSRMLS_CACHE=1 -DCOMPILE_DL_MYSQLI=1" \
    mysqli_api.c mysqli_driver.c mysqli_exception.c mysqli_nonapi.c \
    mysqli_prop.c mysqli_report.c mysqli_result_iterator.c mysqli_warning.c mysqli.c

build_ext quasidock_ddev_mysql /opt/ddev/mysql "-DCOMPILE_DL_QUASIDOCK_DDEV_MYSQL=1" \
    quasidock_ddev_mysql.c

mkdir -p /usr/local/include/php/ext/mysqli
cp /usr/src/php/ext/mysqli/php_mysqli_structs.h /usr/src/php/ext/mysqli/mysqli_mysqlnd.h \
    /usr/local/include/php/ext/mysqli/

docker-php-ext-enable pdo_mysql mysqli quasidock_ddev_mysql
rm -rf /usr/src/php /usr/src/xhprof /usr/src/build-web-extensions.sh

php --ri pdo_mysql
php --ri mysqli
php --ri quasidock_ddev_mysql
php -d extension=xhprof --ri xhprof
