#!/bin/sh
# Writes a release's metadata into the working tree: the version in
# manifest.yaml and Makefile, and a CHANGELOG.md section listing the commits
# since the previous release tag. Run from the plugin root of a full clone.
set -eu

if [ "$#" -ne 2 ]; then
	printf 'usage: release-metadata.sh VERSION PREVIOUS_TAG\n' >&2
	exit 1
fi
version=$1
previous_tag=$2
printf '%s\n' "$version" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$' || {
	printf 'not a release version: %s\n' "$version" >&2
	exit 1
}

sed -i -E "s/^version: \"[0-9]+\.[0-9]+\.[0-9]+\"$/version: \"$version\"/" manifest.yaml
sed -i -E "s/^VERSION := [0-9]+\.[0-9]+\.[0-9]+$/VERSION := $version/" Makefile

if [ -n "$previous_tag" ]; then range="$previous_tag..HEAD"; else range=HEAD; fi
changes=$(git log --no-merges --format='- %s (%h)' "$range")
[ -n "$changes" ] || changes='- Initial release'
{
	echo '# Changelog'
	echo
	printf '## [%s] - %s\n\n' "$version" "$(date -u +%F)"
	echo '### Changed'
	echo
	printf '%s\n' "$changes"
	echo
	[ ! -f CHANGELOG.md ] || tail -n +2 CHANGELOG.md
} > CHANGELOG.md.next
mv CHANGELOG.md.next CHANGELOG.md
