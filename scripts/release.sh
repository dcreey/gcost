#!/bin/sh
# Release gcost: checks everything locally, then pushes an annotated version tag. The tag starts
# .github/workflows/release.yml, which runs the unit and end-to-end tests (lab rule 26), builds the
# binaries and publishes the GitHub release, using the tag's message as the release notes.
#
# Usage: scripts/release.sh v1.2.3 [--yes]
#   --yes   don't ask before pushing the tag
#   RELEASE_NOTES=file   plain-words notes to put above the list of commits
# Needs: git, go. Optional: gh, or GH_TOKEN / GITHUB_TOKEN, to check CI passed on this commit first.
set -eu

die() { printf 'release: %s\n' "$*" >&2; exit 1; }

VERSION="${1:-}"
YES="${2:-}"
REPO="dcreey/gcost"
case "$VERSION" in
  v[0-9]*.[0-9]*.[0-9]*) ;;
  *) die "give the version as vMAJOR.MINOR.PATCH, e.g. scripts/release.sh v0.1.0" ;;
esac
printf '%s' "$VERSION" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$' ||
  die "$VERSION is not a semantic version (vMAJOR.MINOR.PATCH, optionally -rc.1)"

cd "$(git rev-parse --show-toplevel)"

# 1. A clean main that matches GitHub.
[ "$(git rev-parse --abbrev-ref HEAD)" = main ] || die "switch to main first"
[ -z "$(git status --porcelain)" ] || die "the working tree has uncommitted changes"
git fetch -q --tags origin main
[ "$(git rev-parse HEAD)" = "$(git rev-parse origin/main)" ] ||
  die "main differs from origin/main: push or pull first (the release is built from GitHub's copy)"
git rev-parse -q --verify "refs/tags/$VERSION" >/dev/null && die "$VERSION already exists"

# 2. Newer than the last release.
LAST="$(git tag -l 'v*' --sort=-v:refname | head -n 1)"
if [ -n "$LAST" ]; then
  NEWEST="$(printf '%s\n%s\n' "$LAST" "$VERSION" | sort -V | tail -n 1)"
  [ "$NEWEST" = "$VERSION" ] && [ "$LAST" != "$VERSION" ] || die "$VERSION is not newer than $LAST"
fi

# 3. The same checks CI runs.
echo "Checking formatting, vet and tests..."
[ -z "$(gofmt -l .)" ] || die "gofmt would change: $(gofmt -l . | tr '\n' ' ')"
go vet ./...
go test -count=1 ./... >/dev/null || die "tests fail (run: go test ./...)"
for target in linux/amd64 darwin/arm64 windows/amd64; do
  GOOS="${target%/*}" GOARCH="${target#*/}" CGO_ENABLED=0 go build -o /dev/null . || die "build fails for $target"
done

# 4. CI passed on this commit on GitHub (when we can ask).
SHA="$(git rev-parse HEAD)"
if command -v gh >/dev/null 2>&1; then
  RUNS="$(gh api "repos/$REPO/commits/$SHA/check-runs?per_page=100" --jq '.check_runs[] | "\(.name)\t\(.status)\t\(.conclusion)"')"
elif [ -n "${GH_TOKEN:-${GITHUB_TOKEN:-}}" ]; then
  RUNS="$(curl -fsS -H "Authorization: Bearer ${GH_TOKEN:-$GITHUB_TOKEN}" -H 'Accept: application/vnd.github+json' \
    "https://api.github.com/repos/$REPO/commits/$SHA/check-runs?per_page=100" |
    python3 -c 'import json,sys; [print(c["name"] + "\t" + c["status"] + "\t" + str(c["conclusion"])) for c in json.load(sys.stdin)["check_runs"]]')"
else
  RUNS=""
  echo "Note: no gh or GH_TOKEN, so CI on GitHub wasn't checked. The release workflow runs the tests again anyway."
fi
if [ -n "$RUNS" ]; then
  BAD="$(printf '%s\n' "$RUNS" | awk -F'\t' '$2 != "completed" || ($3 != "success" && $3 != "skipped" && $3 != "neutral")')"
  [ -z "$BAD" ] || die "CI hasn't passed on $SHA yet:
$BAD"
  echo "CI passed on $(printf '%s\n' "$RUNS" | wc -l | tr -d ' ') checks."
fi

# 5. Release notes: the commits since the last release.
NOTES="$(mktemp)"
trap 'rm -f "$NOTES"' EXIT
{
  echo "gcost $VERSION"
  echo
  if [ -n "${RELEASE_NOTES:-}" ]; then
    [ -r "$RELEASE_NOTES" ] || die "can't read RELEASE_NOTES file $RELEASE_NOTES"
    cat "$RELEASE_NOTES"
    echo
  fi
  if [ -n "$LAST" ]; then echo "Changes since $LAST:"; RANGE="$LAST..HEAD"; else echo "First release."; RANGE="HEAD"; fi
  echo
  git log --no-merges --format='- %s' "$RANGE" | grep -v -E '^- (Merge|Bump|build\(deps\))' | head -n 60
  echo
  echo "Binaries for Linux, macOS and Windows with SHA256SUMS. Verify a download with:"
  echo "  sha256sum -c SHA256SUMS --ignore-missing"
} >"$NOTES"

echo
cat "$NOTES"
echo
if [ "$YES" != "--yes" ]; then
  printf 'Push tag %s for %s? The release workflow then publishes it. [y/N] ' "$VERSION" "$(git rev-parse --short HEAD)"
  read -r answer
  case "$answer" in y | Y | yes) ;; *) die "not released" ;; esac
fi

git tag -a "$VERSION" -F "$NOTES"
git push origin "refs/tags/$VERSION"
echo "Pushed $VERSION. Watch it: https://github.com/$REPO/actions/workflows/release.yml"
echo "The release appears at https://github.com/$REPO/releases/tag/$VERSION once the tests pass."
