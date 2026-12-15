#!/bin/sh
# Runs the integration tests on throwaway pools tiertest-*.
# Builds as the current user, runs the test binary as root.
#   test/run-integration.sh [--quick] [-run 'Check|Config'] [-v] [-count N] [-parallel N]
# --quick skips the slow tests (slow() in test/helpers_test.go; same as
# -short): for iterating, the full run before a commit. Flags are passed
# to the test binary; go test style short names (-run, -v, -count,
# -failfast, -short, -parallel) are translated to their -test.* form.
set -eu
cd "$(dirname "$0")/.."
BUILD=$(mktemp -d)
# The binaries run from a directory only root can change: zfs-tierd warns
# about a binary others could replace.
OUT=$(sudo mktemp -d /var/tmp/zfs-tierd-it.XXXXXX)
trap 'rm -rf "$BUILD"; sudo rm -rf "$OUT"' EXIT
# Without cgo like a release: only then can zfs-tierd drop capabilities
# on all its threads.
CGO_ENABLED=0 go build -tags testhook -o "$BUILD/zfs-tierd" ./cmd/zfs-tierd
go test -c -tags integration -o "$BUILD/integration.test" ./test
sudo install -m 0755 -o root -g root "$BUILD/zfs-tierd" "$BUILD/integration.test" "$OUT/"
for a in "$@"; do
	shift
	case "$a" in
	--quick) a="-test.short" ;;
	-run | -v | -count | -failfast | -short | -parallel | -run=* | -v=* | -count=* | -failfast=* | -short=* | -parallel=*) a="-test.${a#-}" ;;
	esac
	set -- "$@" "$a"
done
sudo ZFS_TIERD_BIN="$OUT/zfs-tierd" "$OUT/integration.test" -test.timeout 20m "$@"
