#!/usr/bin/env bash
# Shared recipe discovery and tags.json metadata helpers for maintenance scripts.
# Pure Bash + POSIX/GNU awk: no jq, python, or Go dependency (runs on Linux CI and Windows Git Bash).

# qd_recipe_field <field> <recipe_file>: prints first JSON string field value.
qd_recipe_field() {
    grep -o "\"$1\": *\"[^\"]*\"" "$2" | head -1 | cut -d'"' -f4
}

# qd_parse_tags_json <tags.json>: emits one tab-separated line per stream:
#   <id>\t<stream_name>\t<recipe_rel>\t<default:0|1>\t<publish:0|1>\t<space-separated raw tags>
qd_parse_tags_json() {
    tr -d '\r' <"$1" | awk '
    BEGIN {
        buf = ""
    }
    { buf = buf "\n" $0 }
    END {
        n = length(buf)
        i = 1
        ntok = 0
        while (i <= n) {
            c = substr(buf, i, 1)
            if (c ~ /[ \t\r\n]/) { i++; continue }
            if (c == "{" || c == "}" || c == "[" || c == "]" || c == ":" || c == ",") {
                ntok++; ttype[ntok] = c; tval[ntok] = c; i++; continue
            }
            if (c == "\"") {
                i++; s = ""
                while (i <= n) {
                    c = substr(buf, i, 1)
                    if (c == "\\") {
                        i++
                        if (i <= n) { s = s substr(buf, i, 1); i++ }
                        continue
                    }
                    if (c == "\"") { i++; break }
                    s = s c; i++
                }
                ntok++; ttype[ntok] = "S"; tval[ntok] = s; continue
            }
            # bare literal (true, false, null, number)
            s = ""
            while (i <= n) {
                c = substr(buf, i, 1)
                if (c ~ /[ \t\r\n{}\[\]:,]/) break
                s = s c; i++
            }
            ntok++; ttype[ntok] = "L"; tval[ntok] = s
        }

        repo_id = ""
        nstreams = 0
        default_idx = 0
        latest_idx = 0
        depth = 0
        in_streams = 0
        in_stream_obj = 0
        in_tags = 0
        key = ""

        for (k = 1; k <= ntok; k++) {
            tt = ttype[k]; tv = tval[k]
            if (tt == "{") {
                depth++
                if (in_streams && depth == 2) {
                    in_stream_obj = 1
                    nstreams++
                    s_name[nstreams] = ""
                    s_recipe[nstreams] = ""
                    s_def[nstreams] = 0
                    s_pub[nstreams] = 1
                    s_tags[nstreams] = ""
                    key = ""
                }
            } else if (tt == "}") {
                if (in_stream_obj && depth == 2) {
                    in_stream_obj = 0
                }
                depth--
                key = ""
            } else if (tt == "[") {
                if (depth == 1 && key == "streams") {
                    in_streams = 1
                } else if (in_stream_obj && depth == 2 && key == "tags") {
                    in_tags = 1
                }
                key = ""
            } else if (tt == "]") {
                if (in_tags) {
                    in_tags = 0
                } else if (in_streams && !in_stream_obj) {
                    in_streams = 0
                }
                key = ""
            } else if (tt == ":") {
                continue
            } else if (tt == ",") {
                if (!in_tags) key = ""
            } else if (tt == "S") {
                if (in_tags) {
                    s_tags[nstreams] = (s_tags[nstreams] == "" ? tv : s_tags[nstreams] " " tv)
                    if (tv == "latest") latest_idx = nstreams
                } else if (k + 1 <= ntok && ttype[k + 1] == ":") {
                    key = tv
                } else if (depth == 1 && key == "id") {
                    repo_id = tv
                    key = ""
                } else if (in_stream_obj && depth == 2) {
                    if (key == "name") s_name[nstreams] = tv
                    else if (key == "recipe") s_recipe[nstreams] = tv
                    key = ""
                }
            } else if (tt == "L") {
                if (in_stream_obj && depth == 2) {
                    if (key == "default" && tv == "true") {
                        s_def[nstreams] = 1
                        default_idx = nstreams
                    } else if (key == "publish" && tv == "false") {
                        s_pub[nstreams] = 0
                    }
                    key = ""
                }
            }
        }

        if (default_idx == 0) {
            if (latest_idx > 0) default_idx = latest_idx
            else if (nstreams > 0) default_idx = 1
        }
        for (s = 1; s <= nstreams; s++) {
            d = (s == default_idx ? 1 : 0)
            printf "%s\t%s\t%s\t%d\t%d\t%s\n", repo_id, s_name[s], s_recipe[s], d, s_pub[s], s_tags[s]
        }
    }'
}

# qd_recipe_files <recipes_dir> [--include-no-publish]:
# Lists recipe .json paths relative to <recipes_dir>, sorted.
qd_recipe_files() {
    local dir=$1 include_np=false
    [ "${2:-}" = --include-no-publish ] && include_np=true
    (
        shopt -s nullglob
        cd "$dir" || exit 1
        for f in *.json; do
            printf '%s\n' "$f"
        done
        for t in */tags.json; do
            local repo=${t%/tags.json}
            case $repo in _* | no-publish) continue ;; esac
            while IFS=$'\t' read -r _id _stream rel _def _pub _tags; do
                [ -n "$rel" ] && [ -f "$repo/$rel" ] && printf '%s/%s\n' "$repo" "$rel"
            done < <(qd_parse_tags_json "$t")
        done
        if $include_np; then
            for f in no-publish/*.json; do
                printf '%s\n' "$f"
            done
        fi
    ) | sort -u
}

# qd_recipe_meta <recipes_dir> <rel_recipe>:
# Prints id|stream|key|slug|version|default|all_tags (space-separated tags).
# A non-whitespace delimiter lets Bash read an empty stream for flat recipes.
qd_recipe_meta() {
    local dir=$1 rel=${2#./}
    rel=${rel#recipes/}
    local file="$dir/$rel"
    local id version stream="" key slug is_def=1 all_tags=""
    id=$(qd_recipe_field id "$file")
    version=$(qd_recipe_field version "$file")
    local tags_file="$dir/$id/tags.json"
    if [ -f "$tags_file" ]; then
        local want_sub=${rel#"$id"/}
        while IFS=$'\t' read -r _tid sname srecipe sdef _spub stags; do
            if [ "$srecipe" = "$want_sub" ]; then
                stream=$sname
                is_def=$sdef
                all_tags=$version
                for raw_tag in $stags; do
                    local expanded=${raw_tag//\{version\}/$version}
                    all_tags+=" $expanded"
                done
                break
            fi
        done < <(qd_parse_tags_json "$tags_file")
    fi
    if [ -n "$stream" ]; then
        key="$id:$stream"
        slug="$id--$stream"
    else
        key=$id
        slug=$id
        all_tags="$version latest"
    fi
    printf '%s|%s|%s|%s|%s|%s|%s\n' "$id" "$stream" "$key" "$slug" "$version" "$is_def" "$all_tags"
}

# qd_recipe_root_and_rel <default_recipes_dir> <recipe_arg>:
# Resolves a recipe argument (absolute or relative) to "<recipes_dir>\t<rel_path>".
qd_recipe_root_and_rel() {
    local default_dir=$1 arg=$2
    local norm=${arg//\\//}
    case $norm in
    */recipes/*)
        printf '%s\t%s\n' "${norm%%/recipes/*}/recipes" "${norm#*/recipes/}"
        return 0
        ;;
    recipes/*)
        printf '%s\t%s\n' "$default_dir" "${norm#recipes/}"
        return 0
        ;;
    esac
    if [[ $norm == "$default_dir"/* ]]; then
        printf '%s\t%s\n' "$default_dir" "${norm#"$default_dir"/}"
        return 0
    fi
    if [ -f "$default_dir/$norm" ]; then
        printf '%s\t%s\n' "$default_dir" "$norm"
        return 0
    fi
    # Standalone fixture path outside recipes/: walk up <=2 dirs for tags.json.
    local d base
    d=$(cd "$(dirname "$norm")" && pwd)
    base=$(basename "$norm")
    if [ -f "$d/tags.json" ]; then
        printf '%s\t%s/%s\n' "$(dirname "$d")" "$(basename "$d")" "$base"
    elif [ -f "$(dirname "$d")/tags.json" ]; then
        local repo_dir
        repo_dir=$(dirname "$d")
        printf '%s\t%s/%s/%s\n' "$(dirname "$repo_dir")" "$(basename "$repo_dir")" "$(basename "$d")" "$base"
    else
        printf '%s\t%s\n' "$d" "$base"
    fi
}
