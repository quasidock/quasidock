#!/usr/bin/env bash
# Builds recipes and publishes them as images, each tagged with its canonical
# version and alias tags (defaulting to "latest" when no tags.json is present),
# to the default registry (ghcr.io/quasidock/quasidock) or QUASIDOCK_REGISTRY;
# then the registry's catalog of the apps, which `quasidock search` reads.
#
#   scripts/publish.sh [--skip-unchanged[=REV]] [recipe.json...]
#                                  (default: those in published-recipes.txt)
#   scripts/publish.sh --stage ci-RUN_ID[-STREAM] APP-ID[:VERSION]   stage an already-built image

set -eu
export MSYS_NO_PATHCONV=1
script_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
source "$script_root/scripts/images.sh"
source "$script_root/scripts/recipes-lib.sh"

root=$(cygpath -w "$script_root" 2>/dev/null || printf '%s' "$script_root")
quasidock=${QUASIDOCK:-$root/out/bin/quasidock.exe}
registry=${QUASIDOCK_REGISTRY:-ghcr.io/quasidock/quasidock}

# CI workers stage already-built allowlisted images. Signing and promotion are
# separate steps; a worker must never move version, latest, or catalog tags.
if [ "${1:-}" = --stage ]; then
    [ $# -eq 3 ] || { echo 'usage: publish.sh --stage TAG APP-ID[:VERSION]' >&2; exit 2; }
    stage=$2 app_ref=$3 found=false
    [[ $stage =~ ^ci-[0-9]+(-[A-Za-z0-9._-]+)?$ ]] || { echo 'error: staging tags must be ci-RUN_ID or ci-RUN_ID-STREAM' >&2; exit 2; }
    id=${app_ref%%:*}
    want_version=
    if [[ $app_ref == *:* ]]; then
        want_version=${app_ref#*:}
    fi
    while IFS= read -r file; do
        file=${file%$'\r'}
        case $file in ''|'#'*) continue ;; esac
        candidate=$(qd_recipe_field id "$script_root/recipes/$file")
        [ "$candidate" = "$id" ] || continue
        if [ -n "$want_version" ]; then
            cver=$(qd_recipe_field version "$script_root/recipes/$file")
            [ "$cver" = "$want_version" ] || continue
        fi
        found=true
        break
    done <"$script_root/scripts/published-recipes.txt"
    $found || { echo "error: $app_ref is not in the publish allowlist" >&2; exit 1; }
    target="$registry/$id:$stage"
    "$quasidock" tag "$app_ref" "$target"
    "$quasidock" push --sources "$target"
    exit
fi

changed=
skipped=()
case ${1:-} in
--skip-unchanged | --skip-unchanged=*)
    since=${1#--skip-unchanged}
    since=${since#=}
    since=${since:-HEAD}
    shift
    changed=$({
        git -C "$script_root" diff --name-only "$since" -- recipes
        git -C "$script_root" ls-files --others --exclude-standard -- recipes
    } | tr -d '\r')
    changed=${changed:-/nothing}
    ;;
esac

if [ $# -eq 0 ]; then
    for name in $(grep -v -e '^#' -e '^\s*$' "$script_root/scripts/published-recipes.txt" | tr -d '\r'); do set -- "$@" "$script_root/recipes/$name"; done
fi

sign=false
if [ "$registry" = ghcr.io/quasidock/quasidock ]; then
    sign=true
    [ -n "${COSIGN_KEY:-}" ] && [ -f "$COSIGN_KEY" ] ||
        { echo "error: COSIGN_KEY must name the key that signs what's published here: see scripts/signing-key.sh" >&2; exit 1; }
fi

own_store=false
if [ -z "${QUASIDOCK_HOME:-}" ]; then
    QUASIDOCK_HOME=$(cygpath -w "$(mktemp -d)" 2>/dev/null || mktemp -d)
    own_store=true
fi
export QUASIDOCK_HOME

norm_rel_path() {
    local base=$1 target=$2 combined part
    target=${target//\\//}
    combined="$base/$target"
    local -a stack=()
    local IFS=/
    for part in $combined; do
        case $part in
        '' | '.') continue ;;
        '..') [ ${#stack[@]} -gt 0 ] && unset 'stack[${#stack[@]}-1]' ;;
        *) stack+=("$part") ;;
        esac
    done
    local out=
    for part in "${stack[@]}"; do out="${out:+$out/}$part"; done
    printf '%s' "$out"
}

todo=("$@")
if [ -n "$changed" ]; then
    declare -A keys pick
    for recipe in "$@"; do
        IFS=$'\t' read -r rdir rrel <<<"$(qd_recipe_root_and_rel "$script_root/recipes" "$recipe")"
        IFS=$'\t' read -r rid _rstream rkey _rslug _rver _rdef _rtags <<<"$(qd_recipe_meta "$rdir" "$rrel")"
        keys[$recipe]=$rkey
        rel="recipes/$rrel"
        stem=${rel%.json}
        if grep -qxE "$rel|$stem/.*|recipes/$rid/tags\.json" <<<"$changed"; then pick[$recipe]=git; fi
        rel_dir=$(dirname "$rel")
        for p in $(grep -o '"path": *"[^"]*"' "$recipe" | cut -d'"' -f4); do
            resolved=$(norm_rel_path "$rel_dir" "$p")
            if grep -qxF -e "$resolved" <<<"$changed" || grep -q "^$resolved/" <<<"$changed"; then pick[$recipe]=git; fi
        done
    done
    todo=()
    for recipe in "$@"; do
        if [ -n "${pick[$recipe]:-}" ]; then todo+=("$recipe"); else skipped+=("${keys[$recipe]}"); fi
    done
fi

published=()
for recipe in "${todo[@]}"; do
    IFS=$'\t' read -r rdir rrel <<<"$(qd_recipe_root_and_rel "$script_root/recipes" "$recipe")"
    IFS=$'\t' read -r id _stream key _slug rver _def all_tags <<<"$(qd_recipe_meta "$rdir" "$rrel")"
    echo "== $key"
    recipe_arg=$recipe
    if command -v cygpath >/dev/null; then recipe_arg=$(cygpath -w "$recipe"); fi
    "$quasidock" build "$recipe_arg"
    "$quasidock" push --sources "$id:$rver"
    for tag in $all_tags; do
        [ "$tag" != "$rver" ] || continue
        qd_push "$quasidock" "$id:$rver" "$id:$tag"
    done
    version=$(qd_version "$quasidock" "$id:$rver")
    digest=$(qd_manifest "$quasidock" "$id:$rver")
    published+=("$key $id $version $digest")
done

if [ "$sign" = true ] && [ ${#todo[@]} -gt 0 ]; then
    echo "== signatures"
    QUASIDOCK="$quasidock" bash "$script_root/scripts/sign-images.sh" "${todo[@]}"
fi

declare -A seen_cat
catalog_ids=()
for name in $(grep -v -e '^#' -e '^\s*$' "$script_root/scripts/published-recipes.txt" | tr -d '\r'); do
    cid=$(qd_recipe_field id "$script_root/recipes/$name")
    if [ -z "${seen_cat[$cid]:-}" ]; then
        seen_cat[$cid]=1
        catalog_ids+=("$cid")
    fi
done
echo "== catalog"
"$quasidock" push --catalog "${catalog_ids[@]}"

if $own_store; then
    for line in "${published[@]}"; do
        read -r _key pid _ver _dig <<<"$line"
        qd_remove_app "$quasidock" "$pid" >/dev/null 2>&1 || true
    done
    "$quasidock" prune --downloads >/dev/null 2>&1 || true
    rm -rf "$QUASIDOCK_HOME"
fi

echo
echo "Published to $registry:"
printf '  %-32s %-22s %s\n' TARGET VERSION MANIFEST
for line in "${published[@]}"; do
    read -r key _id version digest <<<"$line"
    printf '  %-32s %-22s %s\n' "$key" "$version" "$digest"
done
if [ ${#skipped[@]} -gt 0 ]; then
    echo "Unchanged since $since, not built: ${skipped[*]}"
fi
case $registry in
ghcr.io/*)
    echo
    echo "New packages on ghcr.io are private, the catalog's too (\"catalog\"). Make each one public under"
    owner=${registry#ghcr.io/}
    echo "https://github.com/orgs/${owner%%/*}/packages -> the package -> Package settings."
    ;;
esac

echo
echo "== pins"
bash "$script_root/scripts/check-pins.sh" || echo "Publish what's missing above, or make it public, before pushing the recipes that pin it."
