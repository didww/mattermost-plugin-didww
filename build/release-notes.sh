#!/usr/bin/env bash
# Prints the CHANGELOG.md section for the given release tag (vX.Y.Z or vX.Y.Z-rcN).
# Fails if the tag doesn't match the version in plugin.json, or if the changelog
# has no section for that version or still marks it as not yet released.
set -euo pipefail

fail() {
	echo "Error: $*" >&2
	exit 1
}

tag=${1:-}
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-rc[0-9]+)?$ ]] || fail "'$tag' is not a release tag (vX.Y.Z or vX.Y.Z-rcN)"

version=${tag#v}
version=${version%-rc*}

cd "$(dirname "$0")/.."

manifest_version=$(jq -r .version plugin.json)
[[ $manifest_version == "$version" ]] || fail "tag $tag doesn't match version $manifest_version in plugin.json"

heading=$(grep -m1 -E "^## ${version//./\\.}( |\$)" CHANGELOG.md) || fail "CHANGELOG.md has no section for $version"
if [[ $tag != *-rc* && $heading == *"not yet released"* ]]; then
	fail "CHANGELOG.md still marks $version as not yet released; set its release date first"
fi

notes=$(awk -v v="$version" '
	$1 == "##" && $2 == v { on = 1; next }
	$1 == "##" && on { exit }
	on
' CHANGELOG.md)
[[ -n ${notes//[[:space:]]/} ]] || fail "the CHANGELOG.md section for $version is empty"

printf '%s\n' "$notes" | sed -e '/./,$!d'
