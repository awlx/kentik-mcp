#!/usr/bin/env bash
# Print the version tag to release HEAD as, or nothing if there is nothing to release.
#
# Usage: next-version.sh [auto|patch|minor|major]
#
# auto looks at the commits since the last release:
#   major  a "type!:" subject or a "BREAKING CHANGE:" footer
#   minor  a "feat:" or "Add ..." subject
#   patch  any other change to the Go code or its dependencies
#   none   nothing that ends up in the binary changed
set -euo pipefail

bump=${1:-auto}
case $bump in
  auto | patch | minor | major) ;;
  *) echo "unknown bump: $bump" >&2; exit 2 ;;
esac

tags=$(git tag --list 'v*' --sort=-v:refname)
last=$(grep -m1 -E '^v[0-9]+\.[0-9]+\.[0-9]+$' <<<"$tags" || true)
if [[ -z $last ]]; then
  echo v1.0.0
  exit
fi

# Already released, for example when an old workflow run is started again.
if git merge-base --is-ancestor HEAD "$last"; then
  exit
fi

if [[ $bump == auto ]]; then
  if git diff --quiet "$last" HEAD -- ':(glob)**/*.go' ':(exclude,glob)**/*_test.go' go.mod go.sum; then
    exit
  fi
  subjects=$(git log --no-merges --format=%s "$last..HEAD")
  messages=$(git log --no-merges --format=%B "$last..HEAD")
  if grep -qE '^[a-z]+(\([^)]*\))?!: ' <<<"$subjects" || grep -qE '^BREAKING[ -]CHANGE: ' <<<"$messages"; then
    bump=major
  elif grep -qE '^(feat(\([^)]*\))?: |Add )' <<<"$subjects"; then
    bump=minor
  else
    bump=patch
  fi
fi

IFS=. read -r major minor patch <<<"${last#v}"
case $bump in
  major) major=$((major + 1)) minor=0 patch=0 ;;
  minor) minor=$((minor + 1)) patch=0 ;;
  patch) patch=$((patch + 1)) ;;
esac

# Go refuses to install v2+ unless the module path ends in the major version.
if ((major >= 2)) && ! grep -qE "^module .*/v$major\$" go.mod; then
  echo "v$major needs the module path in go.mod to end in /v$major" >&2
  exit 1
fi

echo "v$major.$minor.$patch"
