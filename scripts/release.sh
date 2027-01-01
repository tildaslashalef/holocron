#!/bin/bash
# Releases holocron from this machine: checks, tags the commit, builds the static
# Linux binaries, pushes the tag, creates the release on the Forgejo repository
# and uploads the files, then downloads and compares them.
#
#   scripts/release.sh X.Y.Z        (make release V=X.Y.Z)
#
# The notes are the tag's message and the commit subjects since the previous tag.
# The server is this clone's own setting, never a tracked one:
#   git config --local forgejo.url https://git.example.com
#   git config --local forgejo.repo OWNER/REPO
# `forgejo-cli` holds the token and does everything that needs one.
#
# Safe to run again on the same commit after a failure: the tag, the release and
# files already there are kept. The same commit and Go toolchain build the same
# bytes, and what is already uploaded is compared before anything is added.
set -euo pipefail

fail() {
    echo "release: $*" >&2
    exit 1
}

[[ $# -eq 1 && "$1" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "usage: make release V=X.Y.Z (got '${1:-}')"
version="$1"
tag="v$version"
cd "$(dirname "$0")/.."

command -v forgejo-cli >/dev/null || fail "forgejo-cli is not on PATH"
url="$(git config forgejo.url)" || fail "git config forgejo.url is not set"
url="${url%/}"
slug="$(git config forgejo.repo)" || fail "git config forgejo.repo is not set"
export FORGEJO_URL="$url" # forgejo-cli prefers it to the git config

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# Reads an API path of the repository into $work/$2. False when there is no such
# thing; any other failure ends the script.
look() {
    if forgejo-cli api GET "/repos/$slug$1" >"$work/$2" 2>"$work/error"; then return 0; fi
    grep -q "HTTP 404" "$work/error" || fail "$(cat "$work/error")"
    return 1
}

[[ "$(git branch --show-current)" == main ]] || fail "not on main"
[[ -z "$(git status --porcelain)" ]] || fail "the tree is not clean"
# The tag goes to origin and the release to the server: the same repository.
look "" repo.json || fail "no repository $slug at $url"
grep -Fq "\"$(git remote get-url origin)\"" "$work/repo.json" ||
    fail "origin ($(git remote get-url origin)) is not $url/$slug"
curl -fsS -o /dev/null "$url/api/v1/repos/$slug" ||
    fail "$url/$slug cannot be read without signing in, so nobody could download the release"
git fetch --quiet origin main
[[ "$(git rev-parse HEAD)" == "$(git rev-parse origin/main)" ]] ||
    fail "main differs from origin/main; push or pull first"

pushed="$(git ls-remote origin "refs/tags/$tag" | cut -f1)"
if git rev-parse -q --verify "refs/tags/$tag" >/dev/null; then
    [[ "$(git cat-file -t "refs/tags/$tag")" == tag ]] || fail "$tag is not an annotated tag"
    [[ "$(git rev-parse "$tag^{commit}")" == "$(git rev-parse HEAD)" ]] || fail "$tag already exists, on another commit"
    [[ -z "$pushed" || "$pushed" == "$(git rev-parse "refs/tags/$tag")" ]] || fail "origin has another $tag"
    echo "release: $tag is already on this commit; continuing"
else
    [[ -z "$pushed" ]] || fail "origin already has $tag"
fi

make check
# Tagged before the build: Go records the tag in the binary. Pushed only after it.
git rev-parse -q --verify "refs/tags/$tag" >/dev/null || git tag -a "$tag" -m "holocron $tag"
make dist VERSION="$version"
files=(holocron-linux-amd64 holocron-linux-arm64 SHA256SUMS)
for file in "${files[@]}"; do [[ -s "dist/$file" ]] || fail "make dist made no $file"; done

previous="$(git describe --tags --abbrev=0 "$tag^" 2>/dev/null || true)"
{
    git tag -l --format='%(contents:subject)' "$tag"
    git tag -l --format='%(contents:body)' "$tag"
    printf '\n## Changes\n\n'
    git log --no-merges --pretty='- %s' "${previous:+$previous..}$tag"
} >"$work/notes.md"

[[ -n "$pushed" ]] || git push origin "refs/tags/$tag"
# Creating a release for a tag the server does not have would make one.
if ! look "/git/refs/tags/$tag" tag.json || ! grep -Fq "\"$(git rev-parse "refs/tags/$tag")\"" "$work/tag.json"; then
    fail "$tag at $url/$slug is not the tag here"
fi

# True when the release lists the file.
listed() {
    python3 -I -c 'import json, sys
sys.exit(sys.argv[2] not in [asset["name"] for asset in json.load(open(sys.argv[1]))["assets"]])' "$work/release.json" "$1"
}
# Fails unless a file of the release, read without signing in, is the one here.
same() {
    curl -fsSL -o "$work/$1" "$url/$slug/releases/download/$tag/$1" || fail "cannot download $1"
    cmp "dist/$1" "$work/$1" || fail "$1 at $url is not the file built here; release the next version"
}

if look "/releases/tags/$tag" release.json; then
    echo "release: $tag has a release already; adding what is missing"
    for file in "${files[@]}"; do
        if listed "$file"; then same "$file"; fi
    done
else
    forgejo-cli release create "$tag" --repo "$slug" --name "holocron $tag" --body-file "$work/notes.md"
    look "/releases/tags/$tag" release.json || fail "the release $tag was not created"
fi
for file in "${files[@]}"; do
    listed "$file" || forgejo-cli release upload "$tag" "dist/$file" --repo "$slug"
done
for file in "${files[@]}"; do same "$file"; done
echo "release: holocron $version is at $url/$slug/releases/tag/$tag"
