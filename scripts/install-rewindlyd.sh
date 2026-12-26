#!/bin/sh
# Install a pinned release without changing the Go module or its cache.
set -eu

manifest=$(dirname "$0")/../rewindly-core.json
dest=${1:?usage: install-rewindlyd.sh DESTINATION [GOOS/GOARCH]}
target=${2:-$(go env GOOS)/$(go env GOARCH)}
case "$target" in
  darwin/arm64) asset=rewindlyd-darwin-aarch64 ;;
  linux/amd64) asset=rewindlyd-linux-x86_64 ;;
  linux/arm64) asset=rewindlyd-linux-aarch64 ;;
  *) echo "Unsupported rewindlyd target: $target" >&2; exit 1 ;;
esac

version=$(jq -er '.version | select(type == "string" and test("^[0-9]+[.][0-9]+[.][0-9]+$"))' "$manifest")
digest=$(jq -er --arg asset "$asset" '.sha512[$asset] | select(type == "string" and test("^[a-f0-9]{128}$"))' "$manifest")

if [ -d "$dest" ]; then
  echo "Expected a file path: $dest" >&2
  exit 1
fi
mkdir -p "$(dirname "$dest")"
tmp=$(mktemp -d "$dest.tmp.XXXXXXXX")
trap 'rm -rf "$tmp"' EXIT
url="https://github.com/rewindly-dev/rewindly-core/releases/download/v$version/$asset"
curl --fail --silent --show-error --location --proto '=https' --output "$tmp/$asset" "$url"
(
  cd "$tmp"
  printf '%s  %s\n' "$digest" "$asset" | shasum -a 512 -c -
)
chmod 755 "$tmp/$asset"
mv -f "$tmp/$asset" "$dest"
