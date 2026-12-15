#!/bin/sh
# Builds zfs-tierd as a static binary into ./build.
#   ./build.sh
set -eu
cd "$(dirname "$0")"
mkdir -p build
CGO_ENABLED=0 go build -trimpath -o build/zfs-tierd ./cmd/zfs-tierd
echo "built build/zfs-tierd"
