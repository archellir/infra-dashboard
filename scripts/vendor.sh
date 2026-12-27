#!/bin/sh
# Gets the scripts and the font that are part of the program again, or with --check says
# whether the files here are those. For a new version change it and its checksum, which the
# registry says in "dist.integrity", and the table in internal/web/static/licenses/README.md.
set -eu
cd "$(dirname "$0")/../internal/web/static"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# get <address> <sha512 in base64> <name>
get() {
	curl -fsSL -m 120 -o "$work/$3.tgz" "https://registry.npmjs.org/$1"
	if [ "$(openssl dgst -sha512 -binary "$work/$3.tgz" | base64 | tr -d '\n')" != "$2" ]; then
		echo "$1 is not what it was" >&2
		exit 1
	fi
	mkdir "$work/$3"
	tar -xzf "$work/$3.tgz" -C "$work/$3" --strip-components=1
}
get htmx.org/-/htmx.org-4.0.2.tgz "rt+yUQwgQXLhpMZQZmT97vP9wiThqfTyxsPy60WntlQHKyS0o4uBCbcdNWOTh6n5LCCPuI8WYSQedP1K7xaQlQ==" htmx
get echarts/-/echarts-6.1.0.tgz "q0yaFPggC9FUdsWH4blavRWFmxdrIodbkoKNAjJudAI6CA9gNPxHtV2RcZNEepZVlk4yvBYkOkbk6HIVpIyHZA==" echarts
get @fontsource/ibm-plex-mono/-/ibm-plex-mono-6.0.1.tgz "toZqdB27XPNgxVFgI9Tb+plJW+bYpppIKFObbFZCG31Vf5RC3e5xvRK1n7vxTTVGf3Z7qfHvFmTZ/GaawWpY5w==" plex

bad=0
while read -r from to; do
	if [ "${1:-}" != --check ]; then
		cp "$work/$from" "$to"
	elif ! cmp "$work/$from" "$to"; then
		bad=1
	fi
done <<LIST
htmx/dist/htmx.min.js htmx.js
htmx/dist/ext/hx-sse.min.js htmx-sse.js
echarts/dist/echarts.simple.min.js echarts.js
plex/files/ibm-plex-mono-latin-400-normal.woff2 plex-mono-400.woff2
plex/files/ibm-plex-mono-latin-600-normal.woff2 plex-mono-600.woff2
LIST
[ "$bad" = 0 ] && echo "the bundled files are right"
exit "$bad"
