#!/usr/bin/env bash
# Smoke-test a Mailpit image already present in the selected store.
set -euo pipefail
export MSYS_NO_PATHCONV=1
root=$(cd "$(dirname "$0")/.." && pwd)
cli=$(cygpath -au "${QUASIDOCK:-$root/out/bin/quasidock.exe}")
image=${1:-mailpit}
work=$(mktemp -d "$(cygpath -u "${TMPDIR:-/tmp}")/qd-mailpit.XXXXXXXX")
container="qd-mailpit-${work##*.}"

cleanup() {
    local status=$?
    if [ "$status" -ne 0 ]; then
        "$cli" logs "$container" >&2 || true
    fi
    "$cli" rm -f "$container" >/dev/null 2>&1 || true
    rm -f -- "$work"/{version.txt,index.html,asset,message.eml,messages.json}
    rmdir "$work"
}
trap cleanup EXIT
cd "$work"

endpoint() {
    "$cli" port "$container" "$1" | tr -d '\r' | grep -E '^127\.0\.0\.1:[0-9]+$'
}

request() {
    curl -fsS --noproxy '*' --max-time 3 "$@"
}

ready() {
    local deadline=$((SECONDS + 30))
    url="http://$(endpoint http)"
    until request "$url/readyz" >/dev/null 2>&1; do
        if [ "$SECONDS" -ge "$deadline" ]; then
            echo "Mailpit did not become ready at $url" >&2
            return 1
        fi
        sleep 0.5
    done
}

check_message() {
    request "$url/api/v1/messages" >messages.json
    if ! grep -Eq "\"Subject\"[[:space:]]*:[[:space:]]*\"$subject\"" messages.json; then
        echo "Mailpit API did not list the message '$subject'" >&2
        return 1
    fi
}

version=$("$cli" image inspect -f '{{.Quasidock.Version}}' "$image" | tr -d '\r')
timeout 30 "$cli" run --pull=never --rm "$image" mailpit version --no-release-check </dev/null >version.txt
grep -F "v$version compiled with " version.txt | grep -F ' on windows/amd64'

"$cli" run --pull=never -d --name "$container" -p smtp -p http "$image" >/dev/null
ready
request "$url/" >index.html
grep -Fq '<title>Mailpit</title>' index.html
for asset in app.js app.css; do
    request "$url/dist/$asset" >asset
    test -s asset
done

subject="Mailpit smoke $container"
printf '%s\r\n' 'From: sender@example.test' 'To: receiver@example.test' \
    "Subject: $subject" "Message-ID: <$container@example.test>" '' 'SMTP capture works.' >message.eml
curl -fsS --noproxy '*' --max-time 10 "smtp://$(endpoint smtp)" \
    --mail-from sender@example.test --mail-rcpt receiver@example.test --upload-file message.eml
check_message

"$cli" restart -t 5 "$container" >/dev/null
ready
check_message
echo "ok    $image captured mail over SMTP, served its web UI, and retained the message after restart"
