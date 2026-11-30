#!/usr/bin/env bash
# Build both images and the imports helper before running this suite.
set -euo pipefail
export MSYS_NO_PATHCONV=1
export QUASIDOCK_LOOPBACK_EXEMPTION=0
root=$(cd "$(dirname "$0")/.." && pwd)
source "$root/scripts/images.sh"
cli=${1:-$root/out/bin/quasidock.exe}
scratch_root=$(realpath "${TMPDIR:-/tmp}")
work=$(mktemp -d "$scratch_root/quasidock-keyvalue.XXXXXX")
containers=() volumes=()
cleanup() {
    local rc=$? container volume
    if (( rc )); then
        for container in "${containers[@]}"; do "$cli" logs "$container" 2>&1 || true; done
    fi
    for container in "${containers[@]}"; do "$cli" rm -f "$container" >/dev/null 2>&1 || true; done
    for volume in "${volumes[@]}"; do "$cli" volume rm "$volume" >/dev/null 2>&1 || true; done
    if [[ $(dirname "$work") == "$scratch_root" && $(basename "$work") == quasidock-keyvalue.* ]]; then
        rm -rf -- "$work"
    fi
}
trap cleanup EXIT

new_volume() {
    volume="qd-test-$1-$$-$RANDOM"
    volumes+=("$volume")
}

start() {
    cid=$("$cli" run -d --pull=never -p "$engine" \
        -v "$volume:\${data}/db" -v "$(cygpath -m "$config_dir"):\${data}/config" \
        "$@" "$engine" | tr -d '\r')
    containers+=("$cid")
}

invoke() {
    "$cli" exec "$cid" "$engine-cli.exe" --raw -e "$@" | tr -d '\r'
}

ready() {
    for _ in $(seq 50); do
        if [[ $(invoke "$@" PING 2>/dev/null || true) == PONG ]]; then return; fi
        if [[ $("$cli" inspect -f '{{.State.Running}}' "$cid" | tr -d '\r') != true ]]; then break; fi
        sleep 0.2
    done
    echo "$engine did not become ready" >&2
    return 1
}

stop() {
    "$cli" stop -t 10 "$cid" >/dev/null
    [[ $("$cli" inspect -f '{{.State.ExitCode}}' "$cid" | tr -d '\r') == 0 ]]
}

remove() {
    "$cli" rm "$cid" >/dev/null
}

host_cli() {
    local manifest layer store
    manifest=$(qd_manifest "$cli" "$engine")
    store=$(cygpath -u "${QUASIDOCK_HOME:-$LOCALAPPDATA/quasidock}")
    layer=$(tr -d ' \r\n' <"$store/blobs/sha256/${manifest#sha256:}" |
        grep -o '"layers":.*' | grep -o 'sha256:[0-9a-f]*' | tail -1 | cut -d: -f2)
    native_dir=$store/deploy/$layer/bin
    "$root/out/test/quasidock-imports.exe" "$(cygpath -m "$native_dir/$engine-server.exe")" \
        "$(cygpath -m "$native_dir/$engine-cli.exe")"
    for executable in "$native_dir/$engine-server.exe" "$native_dir/$engine-cli.exe"; do
        if grep -aEiq '(cygwin1|msys-2\.0|libwinpthread-1|libssl-3|libcrypto-3)\.dll' "$executable"; then
            echo "Unexpected runtime dependency in $executable" >&2
            return 1
        fi
    done
    endpoints=$("$cli" port "$cid" "$engine" | tr -d '\r')
    published=$(awk -F: '/^127\.0\.0\.1:/ {print $2}' <<<"$endpoints")
    [[ $published =~ ^[0-9]+$ ]]
}

test_persistence() {
    config_dir="$work/config $engine"
    mkdir "$config_dir"
    new_volume "$engine-aof"
    start
    ready
    host_cli
    [[ $("$native_dir/$engine-cli.exe" -p "$published" --raw -e PING | tr -d '\r') == PONG ]]
    if [[ $endpoints == *"[::1]:"* ]]; then
        [[ $("$native_dir/$engine-cli.exe" -h ::1 -p "$published" --raw -e PING | tr -d '\r') == PONG ]]
    fi
    [[ $(invoke SET persisted aof) == OK ]]
    [[ $(invoke INCRBY wide-counter 4294967296) == 4294967296 ]]
    [[ $(invoke EVAL 'return redis.call("GET", KEYS[1])' 1 persisted) == aof ]]
    [[ $(invoke WAITAOF 1 0 5000) == $'1\n0' ]]
    if invoke BGREWRITEAOF >"$work/rewrite" 2>&1; then exit 1; fi
    grep -q 'unavailable on Windows' "$work/rewrite"
    if invoke CONFIG SET appendonly no >"$work/appendonly" 2>&1; then exit 1; fi
    "$cli" kill "$cid" >/dev/null
    timeout 10 "$cli" wait "$cid" >/dev/null
    remove
    start
    ready
    [[ $(invoke GET persisted) == aof ]]
    first_cid=$cid
    start
    timeout 10 "$cli" wait "$cid" >/dev/null
    [[ $("$cli" logs "$cid" 2>&1) == *"database directory is in use"* ]]
    remove
    cid=$first_cid
    stop
    remove

    new_volume "$engine-rdb"
    printf 'appendonly no\n' >"$config_dir/$engine.conf"
    start
    ready
    [[ $(invoke SET persisted rdb) == OK ]]
    if [[ $engine == valkey ]]; then
        invoke BGSAVE >/dev/null
        for _ in $(seq 50); do
            [[ $(invoke INFO persistence) != *"rdb_bgsave_in_progress:1"* ]] && break
            sleep 0.2
        done
        invoke INFO persistence | grep -q 'rdb_last_bgsave_status:ok'
        "$cli" logs "$cid" 2>&1 | grep -q 'forkless save complete'
    else
        if invoke BGSAVE >"$work/bgsave" 2>&1; then exit 1; fi
        grep -q 'unavailable on Windows' "$work/bgsave"
        [[ $(invoke SAVE) == OK ]]
    fi
    stop
    remove
    start
    ready
    [[ $(invoke GET persisted) == rdb ]]
    stop
    remove
}

test_tls() {
    config_dir="$work/config $engine"
    new_volume "$engine-tls"
    (
        cd "$config_dir"
        openssl req -x509 -newkey rsa:2048 -nodes -days 2 \
            -subj /CN=quasidock-test-ca -addext 'basicConstraints=critical,CA:TRUE' \
            -keyout ca.key -out ca.crt
        printf 'subjectAltName=DNS:localhost,IP:127.0.0.1\nextendedKeyUsage=serverAuth\n' >server.ext
        printf 'extendedKeyUsage=clientAuth\n' >client.ext
        for identity in server client; do
            openssl req -new -newkey rsa:2048 -nodes -subj "/CN=$identity" \
                -keyout "$identity.key" -out "$identity.csr"
            openssl x509 -req -days 2 -in "$identity.csr" -CA ca.crt -CAkey ca.key \
                -CAcreateserial -extfile "$identity.ext" -out "$identity.crt"
        done
        rm ca.key
    ) >"$work/certificates" 2>&1
    printf 'user default off\nuser tester on >test-secret ~* &* +@all\n' >"$config_dir/users.acl"
    cat >"$config_dir/$engine.conf" <<'CONF'
aclfile ../config/users.acl
tls-cert-file ../config/server.crt
tls-key-file ../config/server.key
tls-ca-cert-file ../config/ca.crt
tls-auth-clients yes
CONF
    start -e "${engine^^}_TLS=1"
    host_cli
    tls=(--tls --cacert "$(cygpath -m "$config_dir/ca.crt")" \
        --cert "$(cygpath -m "$config_dir/client.crt")" --key "$(cygpath -m "$config_dir/client.key")")
    host_ping() { timeout 5 "$native_dir/$engine-cli.exe" -p "$published" --raw -e "$@" PING | tr -d '\r'; }
    for _ in $(seq 50); do
        if [[ $(host_ping "${tls[@]}" --user tester --pass test-secret 2>/dev/null || true) == PONG ]]; then break; fi
        sleep 0.2
    done
    [[ $(host_ping "${tls[@]}" --user tester --pass test-secret) == PONG ]]
    if host_ping "${tls[@]}" --user tester --pass wrong >"$work/auth" 2>&1; then exit 1; fi
    grep -Eq 'WRONGPASS|NOAUTH' "$work/auth"
    if host_ping >"$work/plaintext" 2>&1; then exit 1; fi
    if host_ping "${tls[@]:0:3}" --user tester --pass test-secret >"$work/mutual-tls" 2>&1; then exit 1; fi
    stop
    remove
}

for engine in redis valkey; do
    test_persistence
    test_tls
done

# The last TLS test released this port. Reuse it for a named service override.
valkey_host_port=$published
valkey_cid=$("$cli" run -d --pull=never --port="valkey=$valkey_host_port" valkey | tr -d '\r')
containers+=("$valkey_cid")
redis_cid=$("$cli" run -d --pull=never -p redis redis | tr -d '\r')
containers+=("$redis_cid")
engine=redis cid=$redis_cid ready
engine=valkey cid=$valkey_cid ready
redis_endpoint=$("$cli" port "$redis_cid" redis | tr -d '\r')
valkey_endpoint=$("$cli" port "$valkey_cid" valkey | tr -d '\r')
[[ $valkey_endpoint == *"127.0.0.1:$valkey_host_port"* && $redis_endpoint != "$valkey_endpoint" ]]
cid=$redis_cid stop
cid=$valkey_cid stop

echo 'Redis and Valkey standalone, persistence, and TLS checks passed'
