#!/bin/sh
# Run a command in the local build-host container (tools/buildhost/Dockerfile) with this checkout at /src.
#   sh tools/buildhost/run.sh 'go test ./...'
#   sh tools/buildhost/run.sh 'sh tools/az01-packer/build-release.sh ...'
# Privileged: the edisksd-hook --mounts tests, the release gate (unshare + chroot) and FUSE need it.
# /work is a named volume for firmware, build outputs and caches (never inside the git worktree);
# /tmp is a tmpfs so 32-bit programs see 32-bit directory offsets (tools/buildhost/README.md).
set -eu
cd "$(dirname "$0")/../.."
IMAGE=${ENGINEX_BUILDHOST_IMAGE:-enginex-buildhost}
VOLUME=${ENGINEX_BUILDHOST_VOLUME:-enginex-buildhost-work}
if [ -z "${ENGINEX_BUILDHOST_NOBUILD:-}" ]; then
    docker build -q -t "$IMAGE" tools/buildhost >/dev/null
fi
tty=; [ -t 0 ] && [ -t 1 ] && tty=-it
exec docker run --rm $tty --privileged \
    --tmpfs /tmp:exec,size=2g \
    -v "$PWD":/src -v "$VOLUME":/work \
    -e HOME=/work/home -e TMPDIR=/work/tmp -e HFSPLUSX_CACHE=/work/cache/hfsplusx -e APFS_FUSE_CACHE=/work/cache/apfs-fuse -e GOCACHE=/work/cache/go-build -e GOMODCACHE=/work/cache/go-mod \
    -w /src "$IMAGE" bash -lc "mkdir -p /work/home /work/tmp && $*"
