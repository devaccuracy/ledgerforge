#!/usr/bin/env bash
# Builds the release archives and their SHA-256 checksums into dist/<version>. Publishes nothing.
#   scripts/release.sh v2.0.0
# Needs a clean checkout, Go, GNU tar and zip.
set -euo pipefail
cd "$(dirname "$0")/.."

version=${1:-}
if [[ ! $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "usage: scripts/release.sh v2.0.0" >&2
  exit 2
fi
if [[ -n $(git status --porcelain) ]]; then
  echo "release.sh: the checkout has uncommitted changes" >&2
  exit 1
fi

out=$PWD/dist/$version
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
rm -rf "$out"
mkdir -p "$out"
time=$(git log -1 --format=%cI) # one time for every file, so that the archives do not depend on when they are built

for platform in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
  export GOOS=${platform%/*} GOARCH=${platform#*/} CGO_ENABLED=0
  name=ledgerforge_${version}_${GOOS}_${GOARCH}
  dir=$work/$name
  binary=ledgerforge
  [[ $GOOS == windows ]] && binary=ledgerforge.exe
  mkdir -p "$dir/licenses/go"
  echo "building $name"
  go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$version" -o "$dir/$binary" ./cmd/ledgerforge
  cp LICENSE NOTICE README.md CHANGELOG.md "$dir/"

  # The binary contains the Go library and other modules, whose licences ask for their text to be included.
  cp "$(go env GOROOT)/LICENSE" "$dir/licenses/go/"
  modules=$(go list -buildvcs=false -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' ./cmd/ledgerforge | sort -u)
  while read -r path source; do
    [[ -n $path ]] || continue
    texts=$(find "$source" -maxdepth 1 -type f \( -iname 'licen[sc]e*' -o -iname 'notice*' -o -iname 'copying*' \))
    if [[ -z $texts ]]; then
      echo "release.sh: no licence found for $path" >&2
      exit 1
    fi
    mkdir -p "$dir/licenses/$path"
    while read -r text; do install -m 644 "$text" "$dir/licenses/$path/"; done <<<"$texts"
  done <<<"$modules"

  # The same rights whatever the umask of the person who builds.
  find "$dir" -type d -exec chmod 755 {} +
  find "$dir" -type f -exec chmod 644 {} +
  chmod 755 "$dir/$binary"
  find "$dir" -exec touch -d "$time" {} +
  if [[ $GOOS == windows ]]; then
    (cd "$work" && find "$name" -type f | LC_ALL=C sort | TZ=UTC zip -q -X "$out/$name.zip" -@)
  else
    tar -C "$work" --sort=name --owner=0 --group=0 --numeric-owner -cf - "$name" | gzip -n >"$out/$name.tar.gz"
  fi
done

(cd "$out" && sha256sum ledgerforge_* >checksums.txt && cat checksums.txt)
