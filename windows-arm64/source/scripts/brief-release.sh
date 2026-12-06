#!/usr/bin/env bash
# Builds the universal darwin slacrawl Brief pins. Usage: scripts/brief-release.sh brief-vX.Y.Z
set -euo pipefail
tag="${1:?tag required}"
version="${tag#brief-v}"
out=dist/brief
rm -rf "$out" && mkdir -p "$out/pkg"
for arch in arm64 amd64; do
  CGO_ENABLED=0 GOOS=darwin GOARCH="$arch" GOWORK=off go build -trimpath \
    -ldflags "-s -w -X github.com/openclaw/slacrawl/internal/cli.version=${version}-brief" \
    -o "$out/slacrawl-$arch" ./cmd/slacrawl
done
lipo -create -output "$out/pkg/slacrawl" "$out/slacrawl-arm64" "$out/slacrawl-amd64"
codesign --force --sign - "$out/pkg/slacrawl"
cp LICENSE "$out/pkg/"
archive="slacrawl_${version}-brief_universal_darwin_all.tar.gz"
tar -C "$out/pkg" -czf "$out/$archive" slacrawl LICENSE
(cd "$out" && shasum -a 256 "$archive" > checksums.txt)
cat "$out/checksums.txt"
