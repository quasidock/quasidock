#!/usr/bin/env bash
# Smoke-test the selected native Traefik image and Quasidock discovery together.
set -euo pipefail
export MSYS_NO_PATHCONV=1
root=$(cd "$(dirname "$0")/.." && pwd)
cli=$(cygpath -au "${QUASIDOCK:-$root/out/bin/quasidock.exe}")
image=${1:-traefik}
work=$(mktemp -d "$(cygpath -u "${TMPDIR:-/tmp}")/qd-traefik.XXXXXXXX")
proxy="qd-traefik-proxy-${work##*.}"
backend="qd-traefik-backend-${work##*.}"
provider_pid=

cleanup() {
    local status=$? log
    if [ "$status" -ne 0 ]; then
        for log in provider.err version.txt body.txt; do
            if [ -s "$log" ]; then cat "$log" >&2; fi
        done
        "$cli" logs "$proxy" >&2 2>/dev/null || true
        "$cli" logs "$backend" >&2 2>/dev/null || true
    fi
    if [ -n "$provider_pid" ]; then
        kill "$provider_pid" 2>/dev/null || true
        wait "$provider_pid" 2>/dev/null || true
    fi
    "$cli" rm -f "$proxy" "$backend" >/dev/null 2>&1 || true
    rm -f -- provider.out provider.err cert.log version.txt body.txt tls/{server.crt,server.key,traefik.yml}
    rmdir tls "$work"
}

cd "$work"
mkdir tls
trap cleanup EXIT

endpoint() {
    "$cli" port "$1" "$2" | tr -d '\r' | sed -n 's/^127\.0\.0\.1://p'
}

await_status() {
    local want=$1 status deadline=$((SECONDS + 30))
    shift
    until status=$(curl -sS --noproxy '*' --max-time 2 -o body.txt -w '%{http_code}' "$@" 2>/dev/null) && [ "$status" = "$want" ]; do
        if [ "$SECONDS" -ge "$deadline" ]; then
            echo "expected HTTP $want, got ${status:-no response} from $*" >&2
            return 1
        fi
        sleep 0.25
    done
}

version=$("$cli" image inspect -f '{{.Quasidock.Version}}' "$image" | tr -d '\r')
timeout 30 "$cli" run --pull=never --rm "$image" traefik version </dev/null >version.txt
[ "$(awk '$1 == "Version:" {print $2}' version.txt | tr -d '\r')" = "$version" ]
grep -Eq '^OS/Arch:[[:space:]]+windows/amd64[[:space:]]*$' version.txt

tls_path=$(cygpath -am "$work/tls")
openssl req -x509 -newkey rsa:2048 -nodes -days 2 \
    -subj '/CN=traefik.test' -addext 'subjectAltName=DNS:traefik.test' \
    -keyout "$tls_path/server.key" -out "$tls_path/server.crt" >cert.log 2>&1 || { cat cert.log >&2; exit 1; }
cat >tls/traefik.yml <<EOF
tls:
  certificates:
    - certFile: '$tls_path/server.crt'
      keyFile: '$tls_path/server.key'
EOF

"$cli" traefik serve --port 0 >provider.out 2>provider.err &
provider_pid=$!
deadline=$((SECONDS + 15))
until [ -s provider.out ]; do
    if [ "$SECONDS" -ge "$deadline" ]; then
        echo 'Traefik discovery did not print its endpoint' >&2
        exit 1
    fi
    sleep 0.25
done
provider=$(tr -d '\r' <provider.out)
await_status 200 "$provider"

"$cli" run --pull=never -d --name "$proxy" -p http -p https \
    --mount "type=bind,source=$tls_path,target=\${data}/tls" \
    -e "TRAEFIK_PROVIDERS_HTTP_ENDPOINT=$provider" \
    -e "TRAEFIK_PROVIDERS_FILE_FILENAME=$tls_path/traefik.yml" "$image" >/dev/null
http_port=$(endpoint "$proxy" http)
https_port=$(endpoint "$proxy" https)
plain=(-H 'Host: traefik.test' "http://127.0.0.1:$http_port/ping")
secure=(--cacert "$tls_path/server.crt" --resolve "traefik.test:$https_port:127.0.0.1" "https://traefik.test:$https_port/ping")
await_status 404 "${plain[@]}"

"$cli" run --pull=never -d --name "$backend" -p http -p https \
    -e TRAEFIK_PING=true -e TRAEFIK_PING_ENTRYPOINT=web \
    --label traefik.enable=true \
    --label 'traefik.http.routers.plain.rule=Host(`traefik.test`) && Path(`/ping`)' \
    --label 'traefik.http.routers.secure.rule=Host(`traefik.test`) && Path(`/ping`)' \
    --label traefik.http.routers.secure.tls=true \
    --label traefik.http.services.backend.loadbalancer.server.port=8080 "$image" >/dev/null
await_status 200 "${plain[@]}"
grep -Fxq OK body.txt
await_status 200 "${secure[@]}"
grep -Fxq OK body.txt
await_status 404 -H 'Host: unknown.test' "http://127.0.0.1:$http_port/ping"

"$cli" stop -t 5 "$backend" >/dev/null
await_status 404 "${plain[@]}"
await_status 404 "${secure[@]}"
"$cli" start "$backend" >/dev/null
await_status 200 "${plain[@]}"
await_status 200 "${secure[@]}"
echo "ok    $image routed HTTP and HTTPS and rediscovered the backend after restart"
