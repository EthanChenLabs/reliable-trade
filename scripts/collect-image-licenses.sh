#!/bin/sh
# Collect notices for the Go packages linked into the release binaries.
set -eu

output=$1
shift
tab=$(printf '\t')
modules=$(go list -mod=readonly -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}{{"\t"}}{{.Version}}{{"\t"}}{{.Dir}}{{end}}{{end}}' "$@")

mkdir -p "$output/Go"
cp LICENSE "$output/LICENSE"
cp "$(go env GOROOT)/LICENSE" "$(go env GOROOT)/PATENTS" "$output/Go/"
printf '%s\n' "$modules" | sort -u | while IFS="$tab" read -r module version directory; do
    [ -n "$module" ] || continue
    target="$output/$module"
    mkdir -p "$target"
    find "$directory" -maxdepth 1 -type f \( -iname 'license*' -o -iname 'copying*' \) \
        -exec cp -t "$target" {} +
    if [ -z "$(ls -A "$target")" ]; then
        printf 'Missing license for %s %s\n' "$module" "$version" >&2
        exit 1
    fi
    find "$directory" -maxdepth 1 -type f \( -iname 'notice*' -o -iname 'copyright*' -o -iname 'patents*' \) \
        -exec cp -t "$target" {} +

    if [ "$module" = github.com/go-sql-driver/mysql ]; then
        printf 'Unmodified MySQL driver source under MPL-2.0:\nhttps://github.com/go-sql-driver/mysql/archive/refs/tags/%s.tar.gz\n' \
            "$version" > "$target/SOURCE.txt"
    fi
done
