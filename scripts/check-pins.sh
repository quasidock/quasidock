#!/usr/bin/env bash
# Checks that the registry has what the published recipes pin: each image a
# recipe names by digest ("gtk4:4.24.1@sha256:...", "php:8.5-cli@sha256:...",
# as a base image, an SDK or an image source), and each recipe's own version
# and alias tags. On the default registry, each recipe's own version must have
# its signature beside it too.
#
#   scripts/check-pins.sh [recipe.json...]   (default: those in published-recipes.txt)

set -eu
export MSYS_NO_PATHCONV=1

root=$(cd "$(dirname "$0")/.." && pwd)
source "$root/scripts/recipes-lib.sh"

registry=${QUASIDOCK_REGISTRY:-ghcr.io/quasidock/quasidock}
registry=${registry%/}
case $registry in
http://*) scheme=http; registry=${registry#http://} ;;
https://*) scheme=https; registry=${registry#https://} ;;
*) scheme=https ;;
esac
host=${registry%%/*}
namespace=
case $registry in */*) namespace=${registry#*/}/ ;; esac
case $host in localhost | localhost:* | 127.0.0.1 | 127.0.0.1:* | "[::1]" | "[::1]:"*) scheme=http ;; esac

if [ $# -eq 0 ]; then
    for name in $(grep -v -e '^#' -e '^\s*$' "$root/scripts/published-recipes.txt" | tr -d '\r'); do set -- "$@" "$root/recipes/$name"; done
fi

accept='application/vnd.oci.image.manifest.v1+json,application/vnd.oci.image.index.v1+json,application/vnd.docker.distribution.manifest.v2+json'
declare -A tokens

head_manifest() {
    found=
    local repo=$1 ref=$2 url headers status challenge realm service
    url="$scheme://$host/v2/$repo/manifests/$ref"
    local auth=()
    [ -n "${tokens[$repo]:-}" ] && auth=(-H "Authorization: Bearer ${tokens[$repo]}")
    headers=$(curl -sS -I -H "Accept: $accept" "${auth[@]}" "$url" | tr -d '\r')
    status=$(sed -n '1s/^HTTP[^ ]* \([0-9]*\).*/\1/p' <<<"$headers")
    if [ "$status" = 401 ] && [ -z "${tokens[$repo]:-}" ]; then
        challenge=$(grep -i '^www-authenticate:' <<<"$headers" || true)
        grep -qi '^www-authenticate: *bearer ' <<<"$challenge" || return 0
        realm=$(sed -n 's/.*realm="\([^"]*\)".*/\1/p' <<<"$challenge")
        service=$(sed -n 's/.*service="\([^"]*\)".*/\1/p' <<<"$challenge")
        [ -n "$realm" ] || { echo "error: $host refused $url without saying how to log in" >&2; exit 1; }
        tokens[$repo]=$(curl -sS -G "$realm" --data-urlencode "service=$service" --data-urlencode "scope=repository:$repo:pull" |
            sed -n 's/.*"\(token\|access_token\)": *"\([^"]*\)".*/\2/p')
        [ -n "${tokens[$repo]}" ] || tokens[$repo]=none
        head_manifest "$repo" "$ref"
        return
    fi
    case $status in
    200) found=$(grep -i '^docker-content-digest:' <<<"$headers" | sed 's/^[^:]*: *//') ;;
    401 | 403 | 404) ;;
    *)
        echo "error: $url: HTTP ${status:-no answer}" >&2
        exit 1
        ;;
    esac
}

layers_of() {
    head_manifest "$1" "$2"
    local auth=()
    [ -n "${tokens[$1]:-}" ] && auth=(-H "Authorization: Bearer ${tokens[$1]}")
    curl -sS -H "Accept: $accept" "${auth[@]}" "$scheme://$host/v2/$1/manifests/$2" |
        tr -d ' \r\n' | sed 's/.*"layers"://' | grep -o 'sha256:[0-9a-f]\{64\}'
}

repo_of() { echo "$namespace$1" | tr '[:upper:]' '[:lower:]'; }
short() { echo "${1#sha256:}" | cut -c1-8; }

declare -A tag_digest have_digest
tag() {
    local key="$1:$2"
    if [ -z "${tag_digest[$key]+x}" ]; then
        head_manifest "$(repo_of "$1")" "$2"
        tag_digest[$key]=$found
    fi
    now=${tag_digest[$key]}
}

if [ "${1:-}" = --tag ]; then
    head_manifest "$(repo_of "$2")" "$3"
    echo "$2 $3 $found"
    exit 0
fi

pin_re='"[A-Za-z0-9_.-]*:[^"@ ]*@sha256:[0-9a-f]\{64\}"'

declare -A meta_id meta_version meta_tags meta_rel
for recipe in "$@"; do
    IFS=$'\t' read -r rdir rrel <<<"$(qd_recipe_root_and_rel "$root/recipes" "$recipe")"
    IFS=$'\t' read -r id _stream _key _slug version _def all_tags <<<"$(qd_recipe_meta "$rdir" "$rrel")"
    meta_id[$recipe]=$id
    meta_version[$recipe]=$version
    meta_tags[$recipe]=$all_tags
    meta_rel[$recipe]=$rrel
done

while read -r tid tversion tdigest; do tag_digest[$tid:$tversion]=$tdigest; done < <(
    for recipe in "$@"; do
        id=${meta_id[$recipe]}
        for t in ${meta_tags[$recipe]}; do
            echo "$id $t"
        done
        grep -o "$pin_re" "$recipe" | tr -d '"' | sed 's/@.*//; s/:/ /' || true
    done | sort -u | xargs -r -P 8 -n 2 bash "$0" --tag
)

tmp_pinned=$(mktemp) tmp_now=$(mktemp)
trap 'rm -f "$tmp_pinned" "$tmp_now"' EXIT
missing=0
older=0
pins=0
for recipe in "$@"; do
    name=${meta_rel[$recipe]}
    id=${meta_id[$recipe]}
    version=${meta_version[$recipe]}
    tag "$id" "$version"
    ver_digest=$now
    if [ -z "$ver_digest" ]; then
        echo "missing: $id:$version, which $name makes, isn't published (or not publicly)"
        missing=$((missing + 1))
    else
        # Verify every declared alias tag in tags.json resolves to the same digest.
        # Single-stream recipes without tags.json keep checking version only when standalone
        # fixtures don't populate latest, unless tags.json explicitly declares alias tags.
        IFS=$'\t' read -r rdir _rrel <<<"$(qd_recipe_root_and_rel "$root/recipes" "$recipe")"
        if [ -f "$rdir/$id/tags.json" ]; then
            for alias_tag in ${meta_tags[$recipe]}; do
                [ "$alias_tag" != "$version" ] || continue
                tag "$id" "$alias_tag"
                if [ -z "$now" ]; then
                    echo "missing: $id:$alias_tag, an alias tag for $name, isn't published (or not publicly)"
                    missing=$((missing + 1))
                elif [ "$now" != "$ver_digest" ]; then
                    echo "missing: $id:$alias_tag (@$(short "$now")) does not match $id:$version (@$(short "$ver_digest"))"
                    missing=$((missing + 1))
                fi
            done
        fi
    fi
    runtime_pins=$(awk '/"from": *\{/ { on = 1 } on { print } on && /\}/ { exit }' "$recipe" |
        grep -o "$pin_re" | tr -d '"' || true)
    for pin in $(grep -o "$pin_re" "$recipe" | tr -d '"' | sort -u); do
        pins=$((pins + 1))
        ref=${pin%%@*}
        digest=${pin#*@}
        pid=${ref%%:*}
        pversion=${ref#*:}
        tag "$pid" "$pversion"
        if [ "$now" != "$digest" ] && [ -z "${have_digest[$pid@$digest]+x}" ]; then
            head_manifest "$(repo_of "$pid")" "$digest"
            have_digest[$pid@$digest]=$found
        fi
        if [ "$now" != "$digest" ] && [ -z "${have_digest[$pid@$digest]}" ]; then
            echo "missing: $name pins $ref@$(short "$digest"), which $registry hasn't got (or not publicly)"
            missing=$((missing + 1))
            continue
        fi
        grep -qxF "$pin" <<<"$runtime_pins" || continue
        if [ -z "$now" ]; then
            echo "warning: $name's runtime $ref@$(short "$digest") is on $registry, but no tag $pversion is"
        elif [ "$now" != "$digest" ]; then
            layers_of "$(repo_of "$pid")" "$digest" >"$tmp_pinned"
            layers_of "$(repo_of "$pid")" "$now" >"$tmp_now"
            [ -s "$tmp_pinned" ] && cmp -s "$tmp_pinned" "$tmp_now" && continue
            echo "warning: $name pins an older runtime $ref (@$(short "$digest"); the tag is @$(short "$now"))"
            older=$((older + 1))
        fi
    done
done

unsigned=0
if [ "$registry" = ghcr.io/quasidock/quasidock ]; then
    while read -r tid ttag tdigest; do tag_digest[$tid:$ttag]=$tdigest; done < <(
        for recipe in "$@"; do
            id=${meta_id[$recipe]}
            digest=${tag_digest[$id:${meta_version[$recipe]}]:-}
            [ -z "$digest" ] || echo "$id sha256-${digest#sha256:}.sig"
        done | sort -u | xargs -r -P 8 -n 2 bash "$0" --tag
    )
    for recipe in "$@"; do
        id=${meta_id[$recipe]}
        version=${meta_version[$recipe]}
        digest=${tag_digest[$id:$version]:-}
        [ -n "$digest" ] || continue
        tag "$id" "sha256-${digest#sha256:}.sig"
        if [ -z "$now" ]; then
            echo "unsigned: $id:$version (@$(short "$digest")) has no signature"
            unsigned=$((unsigned + 1))
        fi
    done
fi

echo "$# recipe(s), $pins pin(s): $missing missing, $older older runtime(s), $unsigned unsigned"
[ "$missing" -eq 0 ] && [ "$unsigned" -eq 0 ]
