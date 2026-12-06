#!/usr/bin/env bash
# Builds recipes and everything that pins them, in an order where a recipe follows
# what it pins, and points each one's pins at what was just built.
#
#   scripts/rebuild.sh --plan <recipe.json|id:stream>...     the order, building nothing
#   scripts/rebuild.sh <recipe.json|id:stream>...            build, and rewrite pins in recipes/
#   scripts/rebuild.sh --no-pin <recipe.json|id:stream>...   only build: a second store's run

set -u
export LC_ALL=C

mode=build
raw_names=()
for arg in "$@"; do
    case $arg in
    --plan) mode=plan ;;
    --no-pin) mode=no-pin ;;
    --* | -*)
        echo "unknown option $arg" >&2
        exit 2
        ;;
    *) raw_names+=("$arg") ;;
    esac
done
if [ "${#raw_names[@]}" -eq 0 ]; then
    echo "usage: rebuild.sh [--plan | --no-pin] <recipe.json|id:stream>..." >&2
    exit 2
fi

root=$(cd "$(dirname "$0")/.." && pwd)
source "$root/scripts/recipes-lib.sh"
recipes_dir=${REBUILD_RECIPES:-$root/recipes}
published=${REBUILD_PUBLISHED:-$root/scripts/published-recipes.txt}

die() {
    echo "$1" >&2
    exit 1
}

cd "$recipes_dir" || exit 2
recipes_dir=$(pwd)
mapfile -t recipe_files < <(qd_recipe_files "$recipes_dir" --include-no-publish)

declare -A id_of ver_of stream_of key_of tags_of id_count single_recipe_of tag_owner key_to_recipe
declare -A pins_of consumers pin_tags is_published rank
for file in "${recipe_files[@]}"; do
    recipe=${file%.json}
    IFS=$'\t' read -r id stream key _slug version _def all_tags <<<"$(qd_recipe_meta "$recipes_dir" "$file")"
    id_of[$recipe]=$id
    ver_of[$recipe]=$version
    stream_of[$recipe]=$stream
    key_of[$recipe]=$key
    tags_of[$recipe]=$all_tags
    key_to_recipe[$key]=$recipe
    id_count[$id]=$(( ${id_count[$id]:-0} + 1 ))
    single_recipe_of[$id]=$recipe
    for t in $all_tags; do
        tag_owner[$id:$t]=$recipe
    done
done

resolve_pin_producer() {
    local pid=$1 ptag=$2
    if [ "${id_count[$pid]:-0}" -eq 1 ]; then
        printf '%s\n' "${single_recipe_of[$pid]}"
    else
        printf '%s\n' "${tag_owner[$pid:$ptag]:-}"
    fi
}

is_alias_tag() {
    local producer=$1 ptag=$2
    local ver=${ver_of[$producer]}
    [ "$ptag" != "$ver" ] || return 1
    case " ${tags_of[$producer]} " in
    *" $ptag "*) return 0 ;;
    *) return 1 ;;
    esac
}

if [ "${#recipe_files[@]}" -gt 0 ]; then
    while IFS= read -r hit; do
        file=${hit%%:*}
        pin=${hit#*:}
        pin=${pin//\"/}
        ref=${pin%%@*}
        pid=${ref%%:*}
        ptag=${ref#*:}
        recipe=${file%.json}
        producer=$(resolve_pin_producer "$pid" "$ptag")
        [ -n "$producer" ] || continue
        case " ${consumers[$producer]:-} " in
        *" $recipe "*) ;;
        *)
            consumers[$producer]+=" $recipe"
            pins_of[$recipe]+=" $producer"
            ;;
        esac
        case " ${pin_tags[$recipe|$producer]:-} " in
        *" $ptag "*) ;;
        *) pin_tags[$recipe|$producer]+=" $ptag" ;;
        esac
    done < <(grep -oH '"[A-Za-z0-9_.-]*:[^"@ ]*@sha256:[0-9a-f]\{64\}"' "${recipe_files[@]}")
fi

n=0
if [ -f "$published" ]; then
    while IFS= read -r line; do
        line=${line%$'\r'}
        case $line in '' | '#'*) continue ;; esac
        is_published[${line%.json}]=1
        rank[${line%.json}]=$n
        n=$((n + 1))
    done <"$published"
fi

names=()
for raw in "${raw_names[@]}"; do
    cand=${raw%.json}
    cand=${cand#recipes/}
    if [ -n "${id_of[$cand]:-}" ]; then
        names+=("$cand")
    elif [ -n "${key_to_recipe[$raw]:-}" ]; then
        names+=("${key_to_recipe[$raw]}")
    else
        die "no recipe $cand.json in $recipes_dir"
    fi
done

# The named recipes and all that pin them, and so on.
declare -A wanted
left_out=
todo=("${names[@]}")
while [ "${#todo[@]}" -gt 0 ]; do
    recipe=${todo[0]}
    todo=("${todo[@]:1}")
    [ -z "${wanted[$recipe]:-}" ] || continue
    wanted[$recipe]=1
    for next in ${consumers[$recipe]:-}; do
        if [ -z "${wanted[$next]:-}" ]; then todo+=("$next"); fi
    done
done
for recipe in "${!wanted[@]}"; do
    if [ -z "${is_published[$recipe]:-}" ]; then
        unset "wanted[$recipe]"
        left_out+=" $recipe"
    fi
done

# Each round takes those whose pins among the wanted are done, by rank.
order=()
declare -A done_yet
remaining=${#wanted[@]}
while [ "$remaining" -gt 0 ]; do
    ready=
    for recipe in "${!wanted[@]}"; do
        [ -z "${done_yet[$recipe]:-}" ] || continue
        blocked=
        for other in ${pins_of[$recipe]:-}; do
            # An image pinning its own older build isn't waiting for itself.
            if [ -n "$other" ] && [ "$other" != "$recipe" ] && [ -n "${wanted[$other]:-}" ] && [ -z "${done_yet[$other]:-}" ]; then
                blocked=1
            fi
        done
        [ -n "$blocked" ] || ready+="${rank[$recipe]:-999999} $recipe"$'\n'
    done
    [ -n "$ready" ] || die "the pins go in a circle among:$(for r in "${!wanted[@]}"; do [ -n "${done_yet[$r]:-}" ] || printf ' %s' "$r"; done)"
    next=$(printf '%s' "$ready" | sort -n -k1,1 -k2,2 | head -1 | cut -d' ' -f2)
    order+=("$next")
    done_yet[$next]=1
    remaining=$((remaining - 1))
done

note_left_out() {
    [ -n "$left_out" ] || return 0
    echo "not published, so not rebuilt, and still on the old pins:$(printf ' %s' $(printf '%s\n' $left_out | sort | sed 's|^no-publish/||'))"
}

if [ "$mode" = plan ]; then
    printf '%s\n' "${order[@]}"
    note_left_out
    exit 0
fi

[ -n "${QUASIDOCK_HOME:-}" ] || die "set QUASIDOCK_HOME to the store to build in"
quasidock=${QUASIDOCK:-$root/out/bin/quasidock.exe}
logs=${REBUILD_LOGS:-$(mktemp -d)}
mkdir -p "$logs"

# <recipe>: query the built image by exact id:version (falling back to bare id for legacy mocks).
built_digest() {
    local out
    out=$("$quasidock" inspect -f '{{.Id}}' "${id_of[$1]}:${ver_of[$1]}" 2>/dev/null || "$quasidock" inspect -f '{{.Id}}' "${id_of[$1]}")
    printf '%s' "$out" | tr -d '\r' | sed 's/^sha256://'
}

for recipe in "${order[@]}"; do
    start=$SECONDS
    log="$logs/${recipe//\//-}.log"
    file=$recipes_dir/$recipe.json
    if command -v cygpath >/dev/null; then file=$(cygpath -w "$file"); fi
    if ! (cd "$logs" && "$quasidock" build "$file") >"$log" 2>&1; then
        echo "$recipe FAILED after $((SECONDS - start))s, in $log:"
        tail -15 "$log"
        exit 1
    fi
    hex=$(built_digest "$recipe")
    [ "${#hex}" = 64 ] || die "$recipe built, but inspect ${id_of[$recipe]}:${ver_of[$recipe]} returned no digest"
    echo "$recipe ${hex:0:12} $((SECONDS - start))s"
    if [ "$mode" = build ]; then
        version=$(qd_recipe_field version "$recipe.json")
        id_re=${id_of[$recipe]//./\\.}
        for next in ${consumers[$recipe]:-}; do
            [ "$next" != "$recipe" ] || continue
            [ -n "${is_published[$next]:-}" ] || continue
            for ptag in ${pin_tags[$next|$recipe]:-}; do
                ptag_re=${ptag//./\\.}
                if is_alias_tag "$recipe" "$ptag"; then
                    new_tag=$ptag
                else
                    new_tag=$version
                fi
                sed -i "s|\"$id_re:$ptag_re@sha256:[0-9a-f]\{64\}\"|\"${id_of[$recipe]}:$new_tag@sha256:$hex\"|g" "$next.json"
                # Sync sibling or parent matrix.json if present.
                mdir=$(dirname "$next.json")
                for _d in 0 1; do
                    if [ -f "$mdir/matrix.json" ]; then
                        sed -i "s|\"$id_re:$ptag_re@sha256:[0-9a-f]\{64\}\"|\"${id_of[$recipe]}:$new_tag@sha256:$hex\"|g" "$mdir/matrix.json"
                        break
                    fi
                    mdir=$(dirname "$mdir")
                done
            done
        done
    fi
done

note_left_out
if [ "$mode" = build ]; then
    list=
    for recipe in "${order[@]}"; do list+=" $recipe.json"; done
    echo "to publish, in this order, before pushing:"
    echo "  QUASIDOCK_HOME='$QUASIDOCK_HOME' QUASIDOCK='$quasidock' scripts/publish.sh$list"
fi
