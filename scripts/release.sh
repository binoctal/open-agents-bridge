#!/usr/bin/env bash
# Release open-agents-bridge.
#
# Usage: scripts/release.sh <vX.Y.Z> [--push] [--publish]
#
# Without flags this is a dry run: it prints the steps and changes nothing.
# --push authorizes the version commit, tag, and pushing main and the tag.
# --publish authorizes pushing plus the public release: GoReleaser, release
# signing, npm publish, and the local symlink switch. Both are explicit
# authorizations; the script never asks interactively.
#
# Note: pushing a tag also triggers .github/workflows/release.yml. At present
# the tag workflow and this script's local release steps coexist.
set -euo pipefail

if [ "$#" -lt 1 ]; then
  echo "usage: scripts/release.sh <vX.Y.Z> [--push] [--publish]" >&2
  exit 2
fi

version="$1"
shift
push=false
publish=false
while [ "$#" -gt 0 ]; do
  case "$1" in
    --push)
      push=true
      ;;
    --publish)
      publish=true
      ;;
    *)
      echo "release.sh: unknown flag: $1" >&2
      echo "usage: scripts/release.sh <vX.Y.Z> [--push] [--publish]" >&2
      exit 2
      ;;
  esac
  shift
done

version_pattern='^v[0-9]+\.[0-9]+\.[0-9]+$'
if [[ ! "$version" =~ $version_pattern ]]; then
  echo "release.sh: version must match vX.Y.Z, got: $version" >&2
  exit 1
fi

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
root="$(cd -- "$script_dir/.." && pwd -P)"
cd "$root" || exit 1

if [ -n "$(git status --porcelain)" ]; then
  echo "release.sh: git working tree is not clean" >&2
  exit 1
fi

branch="$(git rev-parse --abbrev-ref HEAD)"
if [ "$branch" != "main" ]; then
  echo "release.sh: current branch must be main, got: $branch" >&2
  exit 1
fi

if [ "$publish" = true ]; then
  if [ -z "${GITHUB_TOKEN:-}" ]; then
    echo "release.sh: GITHUB_TOKEN must be set for --publish" >&2
    exit 1
  fi
  if command -v goreleaser >/dev/null 2>&1; then
    goreleaser="$(command -v goreleaser)"
  elif [ -x /home/mason/go/bin/goreleaser ]; then
    goreleaser=/home/mason/go/bin/goreleaser
  else
    echo "release.sh: executable goreleaser not found on PATH or at /home/mason/go/bin/goreleaser" >&2
    exit 1
  fi
  if ! command -v npm >/dev/null 2>&1; then
    echo "release.sh: npm is not available on PATH" >&2
    exit 1
  fi
fi

version_number="${version#v}"
current_version="$(sed -n 's/^[[:space:]]*"version":[[:space:]]*"\([^"]*\)".*/\1/p' npm/package.json)"
if [ "$current_version" = "$version_number" ]; then
  echo "release.sh: npm/package.json is already at version $version_number" >&2
  exit 1
fi

if [ "$push" = false ] && [ "$publish" = false ]; then
  cat <<EOF
dry run for $version: no files changed and no git write commands run
would update npm/package.json to version $version_number
would commit the version change
would create tag $version
with --push: would push origin main and tag $version
with --publish: would push, run goreleaser, sign the release, publish npm, and switch the local symlink
EOF
  exit 0
fi

echo "release.sh: updating npm/package.json to $version_number"
sed -i "s/\"version\": \"[^\"]*\"/\"version\": \"$version_number\"/" npm/package.json

echo "release.sh: committing the version change"
git add npm/package.json
git commit -m "release $version"

echo "release.sh: tagging $version"
git tag "$version"

echo "release.sh: pushing main and $version"
git push origin main
git push origin "$version"

if [ "$publish" = true ]; then
  echo "release.sh: building and publishing the GitHub release"
  env -u GITLAB_TOKEN "$goreleaser" release --clean

  echo "release.sh: signing the release"
  make release-sign TAG="$version"

  echo "release.sh: publishing to npm"
  (
    cd npm || exit 1
    npm publish --registry https://registry.npmjs.org
  )

  echo "release.sh: switching the local binary symlink"
  target_dir="$HOME/.local/bin/open-agents-bridge-$version"
  mkdir -p "$target_dir"
  # Hard-coded for linux/amd64 because this machine is linux/amd64.
  cp dist/open-agents-bridge_linux_amd64_v1/open-agents-bridge "$target_dir/open-agents-bridge"
  ln -sfn "$target_dir/open-agents-bridge" "$HOME/.local/bin/open-agents-bridge"

  echo "release.sh: remember to bump and push the submodule pointer in the main repository"
  echo "release.sh: ask the user to restart bridge"
fi
