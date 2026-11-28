#!/usr/bin/env bash
# Run against locally available images. The publish workflow passes an exact staged ref.
set -euo pipefail
export MSYS_NO_PATHCONV=1
root=$(cd "$(dirname "$0")/.." && pwd)
cli=${QUASIDOCK:-$root/out/bin/quasidock.exe}
scratch=$(realpath "$(cygpath -u "${TMPDIR:-/tmp}")")
work=$(mktemp -d "$scratch/quasidock-search.XXXXXX")
containers=() volumes=()
cleanup() {
    local code=$? cid volume
    for cid in "${containers[@]}"; do
        if [ "$code" != 0 ]; then "$cli" logs "$cid" >&2 || true; fi
        "$cli" rm -f "$cid" >/dev/null 2>&1 || true
    done
    for volume in "${volumes[@]}"; do "$cli" volume rm "$volume" >/dev/null 2>&1 || true; done
    case "$work" in "$scratch"/quasidock-search.*) rm -rf -- "$work";; esac
    exit "$code"
}
trap cleanup EXIT
cd "$work"

start() {
    local image=$1
    shift
    cid=$("$cli" run --pull=never -d -p http "$@" "$image" | tr -d '\r')
    containers+=("$cid")
}

ready() {
    local cid=$1 image=$2 ports endpoint version
    ports=$("$cli" port "$cid" http | tr -d '\r')
    while IFS= read -r endpoint; do
        case "$endpoint" in 127.0.0.1:*|'[::1]:'*) ;; *) return 1 ;; esac
    done <<<"$ports"
    endpoint=${ports%%$'\n'*}
    url="http://$endpoint"
    version=$("$cli" image inspect -f '{{.Quasidock.Version}}' "$image" | tr -d '\r')
    for _ in $(seq 120); do
        if curl -fsS --max-time 3 "$url/" >root.json 2>/dev/null && grep -Fq "\"$version\"" root.json &&
            curl -fsS --max-time 3 "$url/_cluster/health?wait_for_status=yellow&timeout=1s" >health.json 2>/dev/null &&
            grep -Eq '"timed_out"[[:space:]]*:[[:space:]]*false' health.json; then
            return 0
        fi
        [ "$("$cli" inspect -f '{{.State.Running}}' "$cid" | tr -d '\r')" = true ] || break
        sleep 0.5
    done
    echo "$image did not become ready at $url" >&2
    return 1
}

request() { curl -fsS --max-time 60 "$@"; }

check_loopback() {
    request "$url/_nodes/_local/http,transport?filter_path=nodes.*.http.bound_address,nodes.*.transport.bound_address" >bound.json
    powershell.exe -NoProfile -NonInteractive -Command '
        $nodes = (Get-Content -LiteralPath bound.json -Raw | ConvertFrom-Json).nodes.PSObject.Properties.Value
        foreach ($node in $nodes) {
            foreach ($kind in "http", "transport") {
                $addresses = $node.$kind.bound_address
                if (!$addresses -or ($addresses -notmatch "^127\.0\.0\.1:[0-9]+$")) { exit 1 }
            }
        }
        if (!$nodes) { exit 1 }'
}

index() {
    request -X PUT "$url/qd-smoke/_doc/1?refresh=true" -H 'Content-Type: application/json' \
        --data-binary "{\"marker\":\"$1\"}" >index.json
    request -X POST "$url/qd-smoke/_flush" >flush.json
}

search() {
    request "$url/qd-smoke/_search" >search.json
    grep -Eq '"marker"[[:space:]]*:[[:space:]]*"'"$1"'"' search.json
}

stop() {
    local cid=$1 ids previous=$url
    ids=$("$cli" top --format '{{.PID}}' "$cid" | tr -d '\r' | paste -sd, -)
    [[ "$ids" =~ ^[0-9]+(,[0-9]+)*$ ]]
    "$cli" stop -t 5 "$cid" >/dev/null
    [ -z "$("$cli" port "$cid")" ]
    ! curl -fsS --max-time 2 "$previous/" >/dev/null 2>&1
    QD_SEARCH_PIDS="$ids" powershell.exe -NoProfile -NonInteractive -Command \
        'if (Get-Process -Id ($env:QD_SEARCH_PIDS.Split(",") -as [int[]]) -ErrorAction SilentlyContinue) { exit 1 }'
}

if [ "${1:-}" = smoke ]; then
    version=$("$cli" image inspect -f '{{.Quasidock.Version}}' "$3" | tr -d '\r')
    "$cli" run --rm --pull=never "$3" "$2" --version </dev/null | tee version.txt
    grep -Fq "$version" version.txt
    start "$3"
    ready "$cid" "$3"
    check_loopback
    index "$2"
    search "$2"
    stop "$cid"
    exit
fi

engines=("${ELASTICSEARCH_IMAGE:-elasticsearch}" "${OPENSEARCH_IMAGE:-opensearch}")
for image in "${engines[@]}"; do
    volume="qd-search-$$-${#volumes[@]}"
    "$cli" volume create "$volume" >/dev/null
    volumes+=("$volume")
    start "$image" -v "$volume:\${data}"
done
originals=("${containers[@]}")
for n in 0 1; do
    ready "${originals[n]}" "${engines[n]}"
    check_loopback
    index "node-$n"
done

for n in 0 1; do
    cid=${originals[n]} image=${engines[n]} volume=${volumes[n]}
    ready "$cid" "$image"
    search "node-$n"
    "$cli" restart -t 5 "$cid" >/dev/null
    ready "$cid" "$image"
    search "node-$n"
    stop "$cid"
    "$cli" rm "$cid" >/dev/null
    unset 'containers[n]'
    start "$image" -v "$volume:\${data}"
    ready "$cid" "$image"
    search "node-$n"
    stop "$cid"

    mkdir "engine $n data"
    bind=$(cygpath -w "$work/engine $n data")
    start "$image" -v "$bind:\${data}"
    ready "$cid" "$image"
    index "bind-$n"
    search "bind-$n"
    stop "$cid"
    test -f "engine $n data/config/jvm.options"
    test -d "engine $n data/index"
    echo "ok    $image on loopback, with restart, named volume reuse, and a path containing spaces"
done
