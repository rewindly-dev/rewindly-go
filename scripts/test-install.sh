#!/bin/sh
# Exercise release selection, validation and replacement without network access.
set -eu

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/scripts"
cp scripts/install-rewindlyd.sh "$work/scripts/"
cd "$work"
export PATH="$work:$PATH"
cat > curl <<'CURL'
#!/bin/sh
set -eu
test "$9" = "https://github.com/rewindly-dev/rewindly-core/releases/download/v1.2.3/$EXPECTED_ASSET"
test "$7" = "--output"
printf '%s' "$PAYLOAD" > "$8"
CURL
chmod +x curl

digest=$(printf verified | shasum -a 512 | cut -d' ' -f1)
check_target() {
  export EXPECTED_ASSET="$2"
  printf '{"version":"1.2.3","sha512":{"%s":"%s"}}\n' "$2" "$digest" > rewindly-core.json
  PAYLOAD=verified sh scripts/install-rewindlyd.sh bin/rewindlyd "$1"
  test -x bin/rewindlyd
  if PAYLOAD=corrupt sh scripts/install-rewindlyd.sh bin/rewindlyd "$1" >/dev/null 2>&1; then
    echo "Accepted corrupt $2" >&2
    exit 1
  fi
  test "$(cat bin/rewindlyd)" = verified
}

check_target darwin/arm64 rewindlyd-darwin-aarch64
check_target linux/amd64 rewindlyd-linux-x86_64
check_target linux/arm64 rewindlyd-linux-aarch64
if sh scripts/install-rewindlyd.sh bin/unsupported windows/amd64 2>/dev/null; then
  exit 1
fi
