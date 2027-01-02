#!/bin/sh
# release-notes.sh <version>: the version's section of CHANGELOG.md, as the text of its GitHub release. Fails
# if there is none. In a release, line breaks are shown as they are, so wrapped lines are joined; and links to
# files of this repository need its address.
set -eu
repository=${GITHUB_SERVER_URL:-https://github.com}/${GITHUB_REPOSITORY:-3apa3a-b-ta3e/matrix-sip-bridge}
notes=$(awk -v heading="## $1" '
	/^## / { on = ($0 == heading || index($0, heading " ") == 1); next }
	!on { next }
	/^$/ || /^- / || /^#/ { if (line != "") print line; line = $0; if ($0 == "") print ""; next }
	{ sub(/^ +/, ""); line = (line == "" ? "" : line " ") $0 }
	END { if (line != "") print line }
' "$(dirname "$0")/../CHANGELOG.md" | sed '/./,$!d')
[ -n "$notes" ] || { echo "CHANGELOG.md has no section \"## $1\"" >&2; exit 1; }
printf '%s\n' "$notes" |
	sed -E "s|\]\(([A-Za-z][A-Za-z0-9_/.-]*(#[^)]*)?)\)|](${repository}/blob/v$1/\1)|g"
