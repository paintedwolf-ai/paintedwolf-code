#!/usr/bin/env bash
set -euo pipefail; count=0; name="${1:-none}"
greet() { local who=$1; echo "hello ${who%%.*}"; }
for file in *.txt "$HOME"/*.md; do
  if [[ -f $file && ( $name == a* || $count -lt 3 ) ]] \
    && grep -q x "$file"; then
    while read -r line; do
      case $line in
        a|b) greet "$line" ;;
        [0-9]*) ((count += 1)) ;;
        *) echo "$((count > 2 ? 1 : 0))" ;;
      esac
    done < <(sort "$file")
  elif ! test -d "$file"; then continue; else break; fi
done
for ((i = 0; i < 3; i++)); do echo "$i"; done
list=(a b "c d"); echo "${list[@]:1}" "${#list[@]}"
until ((count > 9)); do count=$((count + 1)); done
cat <<EOF | tr a-z A-Z
$name has $(wc -l < "$0") lines
EOF
trap 'rm -f "$name"' EXIT
