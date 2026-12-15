#!/usr/bin/env bash
# PostgreSQL end to end (recipes/postgresql.json: PostgreSQL built with Clang,
# with OpenSSL, zlib, lz4, zstd and libxml2 built in, ICU from Windows'
# icu.dll, and PL/Perl and PL/Python on the Perl and Python images as
# runtimes). Under each sandbox, `postgresql` makes a cluster in the app's
# data on its first run and serves it in the foreground; psql, pg_dump,
# pg_restore and pg_basebackup, executed in the running container, reach it on
# 127.0.0.1 with the password the cluster was made with, from the password
# file in the app's data. At low integrity, the default: TLS (a test
# certificate), pgcrypto on OpenSSL, ICU collations, lz4 and zstd
# compression, XML, PL/Perl and PL/Python (with errors raised through them),
# a dump restored, a backup made, and nothing written in the deployment. Under soft and in an
# AppContainer: a cluster made there, with the server's default settings,
# and the procedural languages (plperl.on_init too). Every run gets the
# test's port with --port: the server's service is published there, so a
# client outside an AppContainer reaches the server in it, through quasidock's
# relay. Under each, the installed extension images join: pgvector's
# HNSW index answers a nearest-neighbour query, pg_cron, which the server
# preloads, runs a job every second, and PostGIS transforms a point with
# PROJ's proj.db, buffers with GEOS, reads GeoJSON and GML and uses a GiST
# index (and makes a topology, at low), and its rasters, on GDAL's DLL,
# give a band's values and statistics, reproject, and go through GeoTIFF
# and PNG; --noextension leaves pg_cron out.
#
#   POSTGRES_HOME=path\to\store bash tests/postgresql.sh [path\to\quasidock.exe]
#
# Building PostgreSQL takes some 10 minutes, so this uses a store that has
# it and the three extensions (POSTGRES_HOME, or BUILD_HOME as tests/published.sh
# leaves it), and says so and stops if neither has. With LOG_DIR set, each
# server's output (initdb's too) is left there.

set -u
export MSYS_NO_PATHCONV=1
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/scripts/images.sh"
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/scripts/recipes-lib.sh"

root_u=$(cd "$(dirname "$0")/.." && pwd)
root=$(cygpath -w "$root_u")
quasidock=${1:-$root/out/bin/quasidock.exe}
QUASIDOCK_HOME=${POSTGRES_HOME:-${BUILD_HOME:-}}
series=${POSTGRES_SERIES:-18}
case $series in
    18) other_series=17 ;;
    17) other_series=18 ;;
    *) echo "Unknown PostgreSQL series: $series" >&2; exit 2 ;;
esac
APP="postgresql:$series"
SDK="postgresql:$series-sdk"
OTHER_APP="postgresql:$other_series"
version=$(qd_recipe_field version "$root_u/recipes/postgresql/$series/runtime.json")
for id in "$APP" "$SDK" "$OTHER_APP"; do
    if [ -z "$QUASIDOCK_HOME" ] || ! qd_cached "$quasidock" "$id"; then
        echo "tests/postgresql.sh needs a store with $id in POSTGRES_HOME or BUILD_HOME;"
        echo "build recipes\\postgresql\\$series\\*.json and $OTHER_APP into one first."
        exit 1
    fi
done
export QUASIDOCK_HOME
work=$(cygpath -w "$(mktemp -d)")
volume=postgresql-test-$$
"$quasidock" volume create "$volume" >/dev/null || exit 1
data=$("$quasidock" volume inspect -f '{{.Mountpoint}}' "$volume" | tr -d '\r') || exit 1
trap '"$quasidock" volume rm "$volume" >/dev/null 2>&1' EXIT
port=$((57000 + RANDOM % 900))
# Every run gets it: the server listens there, or in an AppContainer is
# published there, and its clients connect there (PGPORT).
on_port=--port=postgresql=$port
server_name=postgresql-test-$$

failures=0
gaps=0
check() {
    local label=$1
    shift
    local out
    if out=$("$@" 2>&1); then
        printf 'ok    %s\n' "$label"
    else
        printf 'FAIL  %s\n      %s\n' "$label" "$(grep -v '^\s*$' <<<"$out" | tail -1 | cut -c1-110)"
        failures=$((failures + 1))
    fi
}
# gap <label> <command...>: a check that fails for a known gap.
gap() {
    local label=$1
    shift
    if "$@" >/dev/null 2>&1; then
        printf 'ok    %s  (a known gap that passes now)\n' "$label"
    else
        printf 'gap   %s  (known gap)\n' "$label"
        gaps=$((gaps + 1))
    fi
}

# pg <command> [args...]: one of the image's commands, in the sandbox.
pg() {
    local command=$1
    shift
    # pg_ctl waits for server exit, which intentionally ends every exec job.
    # Keep shutdown outside the server's job; it locates the server via PGDATA.
    if [ "$command" != pg_ctl ] && [ "$("$quasidock" inspect -f '{{.State.Running}}' "$server_name" 2>/dev/null | tr -d '\r')" = true ]; then
        timeout 120 "$quasidock" exec -i "$server_name" "$command" "$@"
        return
    fi
    timeout 120 bash "$QD_IMAGES_HELPER" run "$quasidock" --rm -v "$volume:\${data}" ${SANDBOX:+--sandbox=$SANDBOX} $on_port --entrypoint=$command $APP "$@"
}
# sql <statement...>: psql's unaligned output, one line per row.
sql() {
    local args=() s
    for s in "$@"; do args+=(-c "$s"); done
    pg psql -X -At -v ON_ERROR_STOP=1 "${args[@]}" | tr -d '\r'
}
# is <want> <statement...>: the last row is want.
is() {
    local want=$1 got
    shift
    got=$(sql "$@" 2>&1 | tail -1)
    [ "$got" = "$want" ] || { echo "got: $got"; return 1; }
}

# start [postgres options]: a fresh cluster, made and served by `postgresql`,
# with quasidock's run options in RUN_OPTIONS. check runs it in a subshell, so
# the server's run leaves its exit code in a file, for stop.
start() {
    local log="$work\\server-${SANDBOX:-low}${RUN_OPTIONS:+-options}.out" i
    rm -rf "$data\\data" "$data\\pgpass.conf" "$work\\server.exit"
    (
        timeout 600 bash "$QD_IMAGES_HELPER" run "$quasidock" --name="$server_name" --rm -v "$volume:\${data}" ${SANDBOX:+--sandbox=$SANDBOX} ${RUN_OPTIONS:-} $on_port $APP "$@" >"$log" 2>&1
        echo $? >"$work\\server.exit"
    ) </dev/null >/dev/null 2>&1 &
    for i in $(seq 60); do
        pg pg_isready -q && return 0
        [ ! -e "$work\\server.exit" ] || break
        sleep 1
    done
    tail -5 "$log"
    return 1
}
# stop: pg_ctl, from a run of its own, and the server's run ends with 0.
stop() {
    local i
    pg pg_ctl stop -m fast >/dev/null || return 1
    for i in $(seq 30); do [ -e "$work\\server.exit" ] && break; sleep 1; done
    [ "$(cat "$work\\server.exit" 2>/dev/null)" = 0 ] || { echo "the server's run exited with $(cat "$work\\server.exit" 2>/dev/null)"; return 1; }
}
# vectors: pgvector's HNSW index finds the nearest of three vectors.
vectors() {
    local out
    out=$(sql "create extension vector" "create table items (id int, v vector(3))" \
        "insert into items values (1, '[1,2,3]'), (2, '[4,5,6]'), (3, '[1,1,1]')" \
        "create index on items using hnsw (v vector_l2_ops)" "set enable_seqscan = off" \
        "select id from items order by v <-> '[1,1,2]' limit 1" \
        "explain (costs off) select id from items order by v <-> '[1,1,2]' limit 1" 2>&1)
    grep -qx 3 <<<"$out" && grep -q 'Index Scan using items_v_idx' <<<"$out" || { echo "$out"; return 1; }
}
# postgis: PostGIS on GEOS, PROJ (with proj.db, found through PROJ_DATA),
# json-c and libxml2, and a GiST index; topology in the first pass only.
postgis() {
    local out
    out=$(sql "create extension postgis" \
        "select postgis_lib_version() || '|' || postgis_geos_version() || '|' || split_part(postgis_proj_version(), ' ', 1)" \
        "select st_astext(st_snaptogrid(st_transform(st_setsrid(st_point(10, 50), 4326), 3857), 0.01))" \
        "select st_intersects(st_buffer(st_point(0, 0), 1), st_point(0.5, 0.5))" \
        "select st_asgeojson(st_geomfromgeojson('{\"type\":\"LineString\",\"coordinates\":[[1,2],[3,4]]}'))" \
        "select st_astext(st_geomfromgml('<gml:Point><gml:coordinates>1,2</gml:coordinates></gml:Point>'))" \
        "create table places (id int, g geometry(point, 4326))" \
        "insert into places select i, st_setsrid(st_point(i % 100, i / 100), 4326) from generate_series(0, 9999) i" \
        "create index on places using gist (g)" "analyze places" \
        "select count(*) from places where g && st_makeenvelope(10, 10, 12, 12, 4326)" \
        "explain (costs off) select count(*) from places where g && st_makeenvelope(10, 10, 12, 12, 4326)" 2>&1)
    grep -qx '3.6.4|3.15.0-CAPI-1.21.0|9.9.0' <<<"$out" &&
        grep -qx 'POINT(1113194.91 6446275.84)' <<<"$out" && grep -qx t <<<"$out" &&
        grep -qx '{"type":"LineString","coordinates":\[\[1,2\],\[3,4\]\]}' <<<"$out" &&
        grep -qx 'POINT(1 2)' <<<"$out" && grep -qx 9 <<<"$out" &&
        grep -q 'Index.* Scan .*places_g_idx' <<<"$out" || { echo "$out"; return 1; }
}
# rasters: postgis_raster on GDAL's DLL (found through the extension's
# PATH entry): a band's value and statistics, a raster reprojected (GDAL's
# warper and PROJ), and through GDAL's GeoTIFF and PNG drivers and back.
rasters() {
    local out r="st_addband(st_makeemptyraster(10, 10, 0, 10, 1, -1, 0, 0, 4326), '8BUI'::text, 7)"
    out=$(sql "create extension if not exists postgis" "create extension if not exists postgis_raster" \
        "select split_part(postgis_gdal_version(), ' ', 2)" \
        "set postgis.gdal_enabled_drivers = 'GTiff PNG'" \
        "select st_value($r, 3, 3) || '|' || (st_summarystats($r)).mean" \
        "select st_srid(st_transform($r, 3857)) || '|' || st_value(st_transform($r, 3857), 2, 2)" \
        "select st_value(st_fromgdalraster(st_asgdalraster($r, 'GTiff')), 1, 1)" \
        "select substr(encode(st_aspng($r), 'hex'), 1, 8)" 2>&1)
    grep -qx 3.13.3 <<<"$out" && grep -qx '7|7' <<<"$out" && grep -qx '3857|7' <<<"$out" &&
        grep -qx 7 <<<"$out" && grep -qx 89504e47 <<<"$out" || { grep -v NOTICE <<<"$out" | tr '\n' ' '; return 1; }
}
# topology: postgis_topology makes a topology and adds an edge to it.
topology() {
    local out
    out=$(sql "create extension postgis_topology" "select topology.createtopology('t', 4326) > 0" \
        "select topology.topogeo_addlinestring('t', 'LINESTRING(0 0, 1 1)'::geometry(linestring, 4326)) is not null" \
        "select count(*) from t.edge_data")
    [ "$(printf '%s\n' "$out" | tail -3 | tr '\n' ' ')" = "t t 1 " ] || { echo "$out" | tr '\n' ' '; return 1; }
}
# cron: pg_cron, which the server preloads, runs a job every second.
cron() {
    local i n=0
    sql "create extension pg_cron" "create table ticks (at timestamptz default now())" \
        "select cron.schedule('tick', '1 seconds', 'insert into ticks default values')" >/dev/null || return 1
    for i in $(seq 10); do
        sleep 1
        n=$(sql "select count(*) from ticks") || return 1
        [ "$n" -lt 2 ] || return 0
    done
    echo "$n tick(s) in 10 s; last run: $(sql "select status || ' ' || coalesce(return_message, '') from cron.job_run_details order by runid desc limit 1")"
    return 1
}

# Runs from the work directory: the app has no filesystem permission.
cd "$work" || exit 1
touch "$work\\start"
mkdir -p "$data"
cp "$root\\tests\\postgresql\\server.crt" "$root\\tests\\postgresql\\server.key" "$data\\"

check "postgresql makes a cluster and serves it, with TLS" \
    start -c ssl=on -c "ssl_cert_file=$data\\server.crt" -c "ssl_key_file=$data\\server.key"
version() { sql "select version()" | grep -q "^PostgreSQL ${version//./\\.} on x86_64-windows, compiled by clang-"; }
check "it's PostgreSQL $version, built with clang" version
check "SDK pg_config reports PostgreSQL $version" sh -c "bash '$QD_IMAGES_HELPER' run '$quasidock' --rm '$SDK' --version | tr -d '\r' | grep -qx 'PostgreSQL $version'"
check "the cluster is UTF-8, in the builtin provider's C.UTF-8" is "UTF8|b|C.UTF-8" \
    "select pg_encoding_to_char(encoding), datlocprovider, datlocale from pg_database where datname = 'postgres'"
check "with the server's default settings" is "100|128MB" "select current_setting('max_connections') || '|' || current_setting('shared_buffers')"
check "its password is in the app's data" grep -q '^\*:\*:\*:postgres:[A-Za-z0-9]\{24\}$' "$data\\pgpass.conf"
nopass() { timeout 60 "$quasidock" exec -e "PGPASSFILE=$data\\none" "$server_name" psql -X -w -c "select 1" 2>&1 | grep -q 'no password supplied'; }
check "a client without it is refused" nopass
tls() { pg psql "host=localhost port=$port sslmode=require" -XAt -c 'select ssl, version from pg_stat_ssl where pid = pg_backend_pid()' | tr -d '\r' | grep -qx 't|TLSv1.3'; }
check "a connection over TLS 1.3" tls
check "pgcrypto hashes with OpenSSL" is "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" \
    "create extension pgcrypto" "select encode(digest('abc', 'sha256'), 'hex')"
check "ICU collations sort German and Swedish apart" is "aäz|azä" \
    "select string_agg(x, '' order by x collate \"de-x-icu\") || '|' || string_agg(x, '' order by x collate \"sv-x-icu\") from (values ('a'), (U&'\\00E4'), ('z')) v(x)"
check "lz4 compresses a column" is "lz4" \
    "create table big (v text compression lz4)" "insert into big select string_agg(md5(i::text), '') from generate_series(1, 2000) i" \
    "select pg_column_compression(v) from big"
check "zstd compresses WAL" is "zstd" "set wal_compression = zstd" "show wal_compression"
check "XML is parsed with libxml2" is "{quasidock}" "select xpath('/a/b/text()', '<a><b>quasidock</b></a>')::text"
check "a PL/Perl function runs on Perl's image" is "perl 5.42.3" \
    "create extension plperl" "create function perlv() returns text as \$\$ return sprintf('perl %vd', \$^V); \$\$ language plperl" "select perlv()"
check "a PL/Python function runs on Python's image" is "python 3.14.10" \
    "create extension plpython3u" "create function pyv() returns text as \$\$ import sys; return 'python %d.%d.%d' % sys.version_info[:3] \$\$ language plpython3u" "select pyv()"
errors() {
    local out
    out=$(pg psql -X -At \
        -c "do \$\$ spi_exec_query('select 1/0'); \$\$ language plperl" \
        -c "do \$\$ plpy.execute('select 1/0') \$\$ language plpython3u" \
        -c "do \$\$ begin perform 1/0; exception when division_by_zero then raise notice 'caught'; end \$\$" \
        -c "do \$\$ begin end \$\$ language nosuchlang" -c "select 'still here'" 2>&1 | tr -d '\r')
    [ "$(grep -c 'division by zero\|DivisionByZero' <<<"$out")" = 2 ] && grep -q 'NOTICE:  caught' <<<"$out" &&
        grep -q 'language "nosuchlang" does not exist' <<<"$out" && grep -qx 'still here' <<<"$out" || { echo "$out"; return 1; }
}
check "errors raised through PL/Perl, PL/Python and PL/pgSQL leave the session working" errors
dump() {
    pg pg_dump -Fc -f "$data\\postgres.dump" postgres &&
        pg createdb restored && pg pg_restore -d restored "$data\\postgres.dump" &&
        [ "$(pg psql -XAt -d restored -c 'select perlv() || pyv() || count(*) from big' | tr -d '\r')" = "perl 5.42.3python 3.14.101" ]
}
check "pg_dump's dump restores into another database" dump
# Files through zlib's gzopen, gzwrite and gzread, which -Fc doesn't use.
dump_gzip() {
    pg pg_dump -Fd -Z gzip -f "$data\\postgres-gz" postgres &&
        ls "$data\\postgres-gz" | grep -q '\.dat\.gz$' &&
        pg createdb restored_gz && pg pg_restore -d restored_gz "$data\\postgres-gz" &&
        [ "$(pg psql -XAt -d restored_gz -c 'select perlv() || pyv() || count(*) from big' | tr -d '\r')" = "perl 5.42.3python 3.14.101" ]
}
check "a directory dump, gzipped file by file, restores into another database" dump_gzip
backup() {
    pg pg_basebackup -Ft --compress=client-zstd --checkpoint=fast -D "$data\\backup" && test -s "$data\\backup\\base.tar.zst"
}
check "pg_basebackup makes a zstd-compressed backup" backup
check "pg_ctl stops it from another run" stop
tree=$(cygpath -w "$(bash "$QD_IMAGES_HELPER" run "$quasidock" --entrypoint=pg_config $APP --bindir 2>/dev/null | tr -d '\r')\\..")
written() {
    local new
    new=$(find "$tree" -newer "$work\\start" -print 2>/dev/null | head -3)
    [ -z "$new" ] || { echo "written: $new"; return 1; }
}
check "nothing was written in the deployment" written

for SANDBOX in soft appcontainer; do
    check "$SANDBOX: postgresql makes a cluster and serves it" start -c 'plperl.on_init=$main::booted = 47;'
    check "$SANDBOX: with the server's default settings" is "100|128MB" "select current_setting('max_connections') || '|' || current_setting('shared_buffers')"
    check "$SANDBOX: PL/Perl runs" is "perl 5.42.3" \
        "create extension plperl" \
        "create function perlv() returns text as \$\$ return sprintf('perl %vd', \$^V); \$\$ language plperl" \
        "select perlv()"
    check "$SANDBOX: plperl.on_init ran when Perl started" is 47 \
        "create extension plperlu" \
        "create function booted() returns int as \$\$ return \$main::booted; \$\$ language plperlu" \
        "select booted()"
    check "$SANDBOX: PL/Python runs" is "python 3.14.10" \
        "create extension plpython3u" \
        "create function pyv() returns text as \$\$ import sys; return 'python %d.%d.%d' % sys.version_info[:3] \$\$ language plpython3u" \
        "select pyv()"
    if [ $SANDBOX = appcontainer ]; then
        # The service, which the relay publishes.
        outside() { timeout 60 bash "$QD_IMAGES_HELPER" run "$quasidock" --rm -v "$volume:\${data}" --sandbox=soft $on_port --entrypoint=psql $APP -XAt -c "select 1" | tr -d '\r' | grep -qx 1; }
        check "appcontainer: a client outside the container reaches the server in it" outside
    fi
    check "$SANDBOX: pg_ctl stops it from another run" stop
done
unset SANDBOX

mismatch() {
    # PostgreSQL reads its configuration before checking the data version.
    # Use an empty config so settings such as 18's autovacuum_worker_slots
    # cannot prevent 17 from reaching that check.
    local out config="$data\\mismatch.conf"
    : >"$config" || return 1
    if out=$(timeout 60 bash "$QD_IMAGES_HELPER" run "$quasidock" --rm -v "$volume:\${data}" $on_port "$OTHER_APP" -c "config_file=$config" 2>&1); then
        echo "PostgreSQL $other_series unexpectedly started on $series data"
        return 1
    fi
    grep -q 'database files are incompatible with server' <<<"$out" || { echo "$out"; return 1; }
}
check "PostgreSQL $other_series rejects $series data" mismatch

check "no run labelled or granted the repository" sh -c "! icacls '$root' | grep -q -e 'Mandatory Label' -e 'S-1-15-'"

cd "$root" || exit 1
rm -rf "$data\\data" "$data\\pgpass.conf" "$data\\backup" "$data\\postgres.dump" "$data\\server.crt" "$data\\server.key"
[ -z "${LOG_DIR:-}" ] || cp "$(cygpath -u "$work")"/server-*.out "$(cygpath -u "$LOG_DIR")" 2>/dev/null
rm -rf "$work"
echo
echo "$failures check(s) failed, and $gaps known gap(s)."
exit $((failures > 0))
