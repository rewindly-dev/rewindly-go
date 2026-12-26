#!/bin/sh
# Exercise the README from a separate module without publishing a tag.
set -eu

output=${1:-}
case "$output" in
  ""|/*) ;;
  *) output="$PWD/$output" ;;
esac

work=$(mktemp -d)
trap 'chmod -R u+w "$work"; rm -rf "$work"' EXIT
module=github.com/rewindly-dev/rewindly-go
version=v0.0.0-local
src="$work/$module@$version"
proxy="$work/proxy/$module/@v"
mkdir -p "$src" "$proxy" "$work/demo"
cp -R ./*.go go.mod go.sum LICENSE README.md docs rewindly-core.json scripts "$src/"
cp go.mod "$proxy/$version.mod"
printf '{"Version":"%s","Time":"1970-01-01T00:00:00Z"}\n' "$version" > "$proxy/$version.info"
(cd "$work" && zip -qr "$proxy/$version.zip" "$module@$version")

# Use the existing download cache for the example driver. Keep the synthetic
# version out of the user's module cache and the public checksum database.
driver=$(go list -m -f '{{.Path}}@{{.Version}}' github.com/mattn/go-sqlite3)
go mod download github.com/mattn/go-sqlite3
GOPROXY="file://$work/proxy,file://$(go env GOMODCACHE)/cache/download"
export GOPROXY GOMODCACHE="$work/cache" GONOPROXY=none GONOSUMDB="$module" GOWORK=off
grep '^github.com/mattn/go-sqlite3 ' go.sum > "$work/demo/go.sum"
cd "$work/demo"
go mod init example.com/demo
go get "$module@$version" "$driver"
dir=$(go list -m -f '{{.Dir}}' "$module")
test -s "$dir/rewindly-core.json"
test -s "$dir/scripts/install-rewindlyd.sh"
awk '/^```go$/ {code=1; next} /^```$/ {code=0} code' "$dir/README.md" > rewindly_test.go
go test -c -o "$work/demo.test" .
if [ "${REWINDLY_GO_TEST_QUICK_START:-}" = 1 ]; then
  # Exercise the packaged downloader independently of the developer's cache.
  mkdir -p "$work/home"
  (
    export HOME="$work/home" XDG_CACHE_HOME="$work/cache-home" PATH="$work/home"
    REWINDLYD_PATH="" "$work/demo.test" -test.v
    # The second process must be able to start without reaching GitHub.
    REWINDLYD_PATH="" HTTPS_PROXY=http://127.0.0.1:1 NO_PROXY=127.0.0.1 "$work/demo.test" -test.v
  )
elif [ -n "${REWINDLYD_PATH:-}" ]; then
  "$work/demo.test" -test.v
fi
if [ -n "$output" ]; then
  cp "$proxy/$version.zip" "$output"
fi
