#!/usr/bin/env bash
# Smoke-test an exact local XHGui image, including profile persistence.
set -euo pipefail
export MSYS_NO_PATHCONV=1
root=$(cd "$(dirname "$0")/.." && pwd)
cli=$(cygpath -au "${QUASIDOCK:-$root/out/bin/quasidock.exe}")
image=${1:-xhgui}
work=$(mktemp -d)
name="qd-xhgui-${work##*.}"
cleanup() {
    if [ "$?" -ne 0 ]; then "$cli" logs "$name" >&2 || true; fi
    "$cli" rm -f "$name" >/dev/null 2>&1 || true
    "$cli" volume rm "$name" >/dev/null 2>&1 || true
    rm -rf "$work"
}
trap cleanup EXIT
cd "$work"
request() { curl --noproxy '*' --max-time 10 -sS "$@"; }
start() {
    "$cli" run -d --name "$name" -p 127.0.0.1::http -v "$name:/var/lib/xhgui" \
        -e XHGUI_UPLOAD_TOKEN=smoke --entrypoint=xhgui "$image" --no-browser >/dev/null
    url="http://$("$cli" port "$name" http | tr -d '\r')"
    local deadline=$((SECONDS + 30))
    until request -f "$url/" >index.html 2>/dev/null && grep -q '<title>XHGui' index.html; do
        if [ "$SECONDS" -ge "$deadline" ]; then cat index.html; return 1; fi
        sleep 0.5
    done
}
"$cli" volume create "$name" >/dev/null
start
request -f "$url/css/xhgui.css" >style.css
test -s style.css
cat >profile.json <<'EOF'
{
  "meta": {
    "url": "/quasidock-smoke", "simple_url": "/quasidock-smoke",
    "SERVER": {"REQUEST_METHOD": "GET", "SERVER_NAME": "localhost"},
    "env": {}, "request_ts_micro": {"sec": 1780000000, "usec": 123456}
  },
  "profile": {
    "main()": {"ct": 1, "wt": 1000, "cpu": 400, "mu": 800, "pmu": 900},
    "main()==>quasidockSmoke": {"ct": 1, "wt": 500, "cpu": 200, "mu": 400, "pmu": 450}
  }
}
EOF
post=(-H 'Content-Type: application/json' --data-binary @profile.json)
test "$(request -o rejected.json -w '%{http_code}' "${post[@]}" "$url/run/import?token=wrong")" = 401
response=$(request -f "${post[@]}" "$url/run/import?token=smoke")
[[ $response == '{"ok":true,'* ]] || { echo "$response"; exit 1; }
id=$(sed -n 's/.*"id":"\([0-9a-f]\{24\}\)".*/\1/p' <<<"$response")
test -n "$id" || { echo "$response"; exit 1; }
"$cli" rm -f "$name" >/dev/null
start
grep -q 'quasidock-smoke' index.html
request -f "$url/run/view?id=$id" >detail.html
grep -q 'quasidockSmoke' detail.html
echo "PASS: XHGui static files, authenticated import, SQLite persistence and profile details"
