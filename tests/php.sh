#!/usr/bin/env bash
# Run against a store seeded with each published PHP stream, Composer, Kanboard and XHGui.
set -euo pipefail
export MSYS_NO_PATHCONV=1
root=$(cd "$(dirname "$0")/.." && pwd)
export QUASIDOCK_HOME=${PHP_HOME:-${QUASIDOCK_HOME:-${BUILD_HOME:?set PHP_HOME to a seeded store}}}
cli=${1:-${QUASIDOCK:-$root/out/bin/quasidock.exe}}
cli=$(cygpath -au "$cli")
work=$(mktemp -d)
volume="kanboard-php-test-$$"
first="kanboard-php-test-$$"
second="$first-restarted"
cleanup() {
    "$cli" rm -f "$first" "$second" >/dev/null 2>&1 || true
    "$cli" volume rm "$volume" >/dev/null 2>&1 || true
    rm -rf "$work"
}
trap cleanup EXIT
cd "$work"
if [ "${2:-}" != --kanboard-only ]; then
    QUASIDOCK="$cli" bash "$root/tests/xhgui.sh"
    powershell.exe -NoProfile -ExecutionPolicy Bypass -File "$(cygpath -w "$root/tests/php/test-family.ps1")" -QuasidockExe "$(cygpath -w "$cli")" -StoreDir "$QUASIDOCK_HOME" -SkipBuild -SkipRebuildCheck
fi
"$cli" volume create "$volume" >/dev/null
kanboard_port=$((20000 + RANDOM % 20000))
kb() { curl -sS --max-time 5 -b cookie.jar -c cookie.jar "$@"; }
kanboard_start() {
    local container=$1
    "$cli" run -d --name "$container" -p "$kanboard_port:http" -v "$volume:/var/lib/kanboard" --entrypoint=kanboard "${KANBOARD_IMAGE:-kanboard}" --no-browser >/dev/null
    for _ in $(seq 60); do
        if kb "http://127.0.0.1:$kanboard_port/?controller=AuthController&action=login" >/dev/null 2>&1; then return; fi
        sleep 0.5
    done
    "$cli" logs "$container"
    return 1
}
kanboard_serves() {
    local url="http://127.0.0.1:$kanboard_port" csrf out p
    out=$(kb "$url/?controller=AuthController&action=login")
    csrf=$(sed -n 's/.*name="csrf_token" value="\([^"]*\)".*/\1/p' <<<"$out" | head -1)
    [ -n "$csrf" ] || { echo "no login form"; return 1; }
    out=$(kb -o response -w '%{http_code} %{redirect_url}' --data-urlencode "csrf_token=$csrf" -d username=admin -d password=admin "$url/?controller=AuthController&action=check")
    [ "$out" = "302 $url/?controller=DashboardController&action=show" ] || { echo "logging in: $out"; return 1; }
    out=$(kb -u admin:admin -d '{"jsonrpc":"2.0","method":"createProject","id":1,"params":{"name":"quasidock"}}' "$url/jsonrpc.php")
    [ "$out" = '{"jsonrpc":"2.0","result":1,"id":1}' ] || { echo "createProject: $out"; return 1; }
    kb -u admin:admin -d '{"jsonrpc":"2.0","method":"getAllProjects","id":2}' "$url/jsonrpc.php" | grep -q '"name":"quasidock"' || { echo "no project"; return 1; }
    for p in /app/common.php /vendor/autoload.php /libs/picodb/lib/PicoDb/Database.php /cli; do
        out=$(kb -o response -w '%{http_code}' "$url$p")
        [ "$out" = 403 ] || { echo "$p: $out"; return 1; }
    done
    [ "$(kb -o response -w '%{http_code}' "$url/assets/js/app.min.js")" = 200 ] || { echo "no app.min.js"; return 1; }
}

kanboard_start "$first"
kanboard_serves
"$cli" stop "$first" >/dev/null
kanboard_start "$second"
kb -u admin:admin -d '{"jsonrpc":"2.0","method":"getAllProjects","id":3}' "http://127.0.0.1:$kanboard_port/jsonrpc.php" | grep -q '"name":"quasidock"'
echo "PASS: Kanboard login, JSON-RPC, router protections and persisted SQLite data"
