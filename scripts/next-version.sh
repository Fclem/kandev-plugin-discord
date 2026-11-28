#!/bin/sh
# Prints the next release as GitHub output lines (version=, tag=,
# previous_tag=) for a bump of patch, minor, or major. The baseline is the
# higher of the manifest version and the latest v* release tag. Run from the
# plugin root of a full clone (tags fetched).
set -eu

fail() {
	printf '%s\n' "$1" >&2
	exit 1
}

[ "$#" -eq 1 ] || fail 'usage: next-version.sh patch|minor|major'
bump=$1

current=$(sed -nE 's/^version: "([0-9]+\.[0-9]+\.[0-9]+)"$/\1/p' manifest.yaml)
make_version=$(sed -nE 's/^VERSION := ([0-9]+\.[0-9]+\.[0-9]+)$/\1/p' Makefile)
[ -n "$current" ] || fail 'manifest.yaml has no SemVer version.'
[ "$current" = "$make_version" ] || fail "manifest.yaml ($current) and Makefile ($make_version) disagree."

latest_tag=$(git tag --list 'v*' | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | sort -V | tail -n 1 || true)
baseline=$(printf '%s\n%s\n' "$current" "${latest_tag#v}" | grep -v '^$' | sort -V | tail -n 1)

IFS=. read -r major minor patch <<EOF
$baseline
EOF
case "$bump" in
patch) next="$major.$minor.$((patch + 1))" ;;
minor) next="$major.$((minor + 1)).0" ;;
major) next="$((major + 1)).0.0" ;;
*) fail "Unsupported version bump: $bump" ;;
esac

if git rev-parse --verify --quiet "refs/tags/v$next" >/dev/null; then
	fail "Tag already exists: v$next"
fi

printf 'version=%s\ntag=v%s\nprevious_tag=%s\n' "$next" "$next" "$latest_tag"
