#!/usr/bin/env bash
# Print the version tag to release HEAD as, or nothing if there is nothing to release.
#
# Each commit since the last release asks for a version bump, and the biggest one wins:
#   label  release:major, release:minor or release:patch on the commit's merged PR
# or, without a label:
#   major  a "type!:" subject or a "BREAKING CHANGE:" footer
#   minor  a "feat:" or "Add ..." subject
#   patch  anything else
#
# Without any label, nothing is released unless the Go code or its dependencies changed.
#
# Needs gh, with GH_TOKEN and GITHUB_REPOSITORY set, to read the labels.
set -euo pipefail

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

release=false
if ! git diff --quiet "$last" HEAD -- ':(glob)**/*.go' ':(exclude,glob)**/*_test.go' go.mod go.sum; then
  release=true
fi

level=1
for sha in $(git rev-list "$last..HEAD"); do
  labels=$(gh api "repos/$GITHUB_REPOSITORY/commits/$sha/pulls" --jq \
    '.[] | select(.merged_at != null and .base.ref == "main") | .labels[].name')
  subject=$(git log -1 --format=%s "$sha")
  message=$(git log -1 --format=%B "$sha")

  want=1
  if label=$(grep -xE 'release:(patch|minor|major)' <<<"$labels"); then
    release=true
    case $label in
      *release:major*) want=3 ;;
      *release:minor*) want=2 ;;
    esac
  elif grep -qE '^[a-z]+(\([^)]*\))?!: ' <<<"$subject" || grep -qE '^BREAKING[ -]CHANGE: ' <<<"$message"; then
    want=3
  elif grep -qE '^(feat(\([^)]*\))?: |Add )' <<<"$subject"; then
    want=2
  fi
  if ((want > level)); then level=$want; fi
done

if [[ $release == false ]]; then
  exit
fi

IFS=. read -r major minor patch <<<"${last#v}"
case $level in
  3) major=$((major + 1)) minor=0 patch=0 ;;
  2) minor=$((minor + 1)) patch=0 ;;
  1) patch=$((patch + 1)) ;;
esac

# Go refuses to install v2+ unless the module path ends in the major version.
if ((major >= 2)) && ! grep -qE "^module .*/v$major\$" go.mod; then
  echo "v$major needs the module path in go.mod to end in /v$major" >&2
  echo "If this is not meant to be a major release, label its pull request release:minor or release:patch and re-run." >&2
  echo "For a commit without a pull request, push the next v$((major - 1)) tag on main to skip past it." >&2
  exit 1
fi

echo "v$major.$minor.$patch"
