#!/usr/bin/env bash
# Smoke-test an exact staged reference using the published-suite conventions.
set -euo pipefail
export MSYS_NO_PATHCONV=1
root=$(cd "$(dirname "$0")/.." && pwd)
source "$root/scripts/images.sh"
cli=${QUASIDOCK:-$root/out/bin/quasidock.exe}
key=$1 image=$2
id=${key%%:*}
"$cli" pull "$image"
case $id in
elasticsearch|opensearch) exec bash "$root/tests/search-engines.sh" smoke "$id" "$image" ;;
mailpit) exec bash "$root/tests/mailpit.sh" "$image" ;;
xhgui) exec bash "$root/tests/xhgui.sh" "$image" ;;
traefik) exec bash "$root/tests/traefik.sh" "$image" ;;
esac
# Always run away from the checkout: low-integrity cwd grants belong to scratch.
scratch=$(mktemp -d)
trap 'rmdir "$scratch" 2>/dev/null || true' EXIT
cd "$scratch"
# These are files in the SDK images, so using one tests what downstream recipe
# commands will find on PATH after deployment (including runtime paths).
sdk_commands=()
case $id in
zig) sdk_commands=(cc ar ranlib) ;;
llvm-mingw) sdk_commands=(cc ar ranlib windres) ;;
rust) sdk_commands=(dlltool) ;;
maven) sdk_commands=(mvn) ;;
gradle) sdk_commands=(gradle) ;;
meson) sdk_commands=(meson ninja pkg-config) ;;

make) sdk_commands=(gmake) ;;
esac
for command in "${sdk_commands[@]}"; do
    timeout 120 "$cli" run --rm --entrypoint="sdk-bin/$command.exe" "$image" --version </dev/null
done
case " vscodium notepad-plus-plus sumatrapdf gtk3demo scenebuilder qt6 notes " in
*" $id "*)
    cid=$("$cli" run -d --rm "$image")
    trap '"$cli" rm -f "$cid" >/dev/null 2>&1 || true; rmdir "$scratch" 2>/dev/null || true' EXIT
    sleep 10
    test "$("$cli" container inspect -f '{{.State.Running}}' "$cid" | tr -d '\r')" = true
    exit
    ;;
esac
case $id in
php|composer)
    "$cli" tag "$image" "$key"
    stream=${key#*:}
    if [ "$id" = composer ]; then stream=composer; fi
    powershell.exe -NoProfile -ExecutionPolicy Bypass -File "$(cygpath -w "$root/tests/php/test-family.ps1")" -QuasidockExe "$(cygpath -w "$cli")" -SkipBuild -SkipRebuildCheck -Stream "$stream"
    exit
    ;;
kanboard)
    KANBOARD_IMAGE="$image" bash "$root/tests/php.sh" "$cli" --kanboard-only
    exit
    ;;
esac
entrypoint=$id
case $key in
msys2 | msys2:*)
    entrypoint=/usr/bin/bash
    args=(--version)
    ;;
mariadb:*-sdk)
    entrypoint=bin/mariadb.exe
    args=(--version)
    ;;
mariadb:*)
    entrypoint=bin/mariadb-server.exe
    args=(--version)
    ;;
postgresql:*-sdk)
    entrypoint=bin/pg_config.exe
    args=(--version)
    ;;
postgresql:*)
    entrypoint=bin/pg-server.exe
    args=(--version)
    ;;
*)
    case $id in
    nginx) args=(-v) ;;
    apache) args=(-v) ;;
    erlang) args=(-noshell -eval 'halt().') ;;
    rabbitmq) args=(--version) ;;
    rnote) args=(--help) ;;
    busybox) args=(true) ;;
    node) args=(-e 0) ;;
    python|python-sdk) args=(-c pass) ;;
    zig|go|pdfbox|oras|cosign) args=(version) ;;
    7zip) args=(i) ;;
    vlc) args=(-I dummy vlc://quit) ;;
    *) args=(--version) ;;
    esac
    ;;
esac
timeout 120 "$cli" run --rm --entrypoint="$entrypoint" "$image" "${args[@]}" </dev/null
