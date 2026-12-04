#!/bin/sh
# Builds every model's EngineX OS upgrade image from one set of official images.
# Run from the repository root on the build host (never on the deck):
#   sh tools/az01-packer/build-release.sh <version> <fw-dir> <public-key> <fsck.hfsplus> <out-dir>
# Each official AZ01 group is patched once and copied under each model's name:
# Engine finds an image on USB by <PREFIX>-<digits and dots>-...Update.img.
set -eu
VERSION=${1:?version, e.g. 5.0.4.1}
FW=${2:?directory with the official <PREFIX>-<base>-Update.img files, one base version}
KEY=${3:?one SSH public key for a private build, or "none" for public releases (#46)}
FSCK=${4:?static ARMv7 fsck.hfsplus}
OUT=${5:?new output directory outside any git worktree}
case $VERSION in *[!0-9.]*|'') echo "version must be digits and dots" >&2; exit 2 ;; esac
ONLY_GROUP=${ONLY_GROUP:-}
case $ONLY_GROUP in
    ''|SC5000) ;;
    *) echo "ONLY_GROUP must be SC5000 when set" >&2; exit 2 ;;
esac
# The tag of the GitHub Release this build is for. A same-version re-release keeps <version>
# and sets RELEASE_TAG=v<version>-rN: decks compare the tag of a release with the one baked
# in here, so they are offered the re-release once and not again after installing it.
TAG=${RELEASE_TAG:-v$VERSION}
case $TAG in "v$VERSION"|"v$VERSION-r"[1-9]|"v$VERSION-r"[1-9][0-9]) ;; *) echo "RELEASE_TAG must be v$VERSION or v$VERSION-rN" >&2; exit 2 ;; esac
[ ! -e "$OUT" ] || { echo "$OUT exists; refusing to overwrite" >&2; exit 2; }
[ -z "${LKLFUSE:-}" ] || [ -x "$LKLFUSE" ] || { echo "missing executable LKLFUSE: $LKLFUSE" >&2; exit 2; }
[ -z "${APFS_FUSE:-}" ] || [ -x "$APFS_FUSE" ] || { echo "missing executable APFS_FUSE: $APFS_FUSE" >&2; exit 2; }
# A public release is signed (#239) and decks check the signature against the keys embedded in this
# build: without one, every deck would refuse the update. Stop before the long build, not after it.
if [ "$KEY" = none ]; then
    CGO_ENABLED=0 go run ./cmd/enginex-sign --list-keys >/dev/null ||
        { echo "no trusted release public key in internal/releasesig/keys.go; a public release would be refused by every deck (#239)" >&2; exit 2; }
fi
ROOT=$(pwd)
KEYARG=$KEY; [ "$KEY" != none ] || KEYARG=
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
# The official base, e.g. 5.3.0: every image in $FW must carry the same one.
BASE=$(cd "$FW" && ls *-Update.img | sed -n 's/^SC5000-\([0-9.]*\)-Update\.img$/\1/p')
[ -n "$BASE" ] && [ "$(echo "$BASE" | wc -l)" = 1 ] || { echo "need exactly one SC5000-<base>-Update.img in $FW" >&2; exit 2; }

# 1. One static ARMv7 binary for all five tools, and the UI packs.
GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X github.com/Cd1s/EngineX-OS/pkg/webui.ReleaseBuild=1" -o "$WORK/enginex-suite" ./cmd/enginex-suite
# QML comes straight from the base image's Engine, so a new base needs no hand-made qrc tree.
if [ -z "${QRC:-}" ]; then
    arm-linux-gnueabihf-gcc -O2 -shared -fPIC -o "$WORK/qrc_dump.so" tools/ui-mod/qrc_dump.c -ldl
    python3 -I tools/ui-mod/extract_qrc.py --image "$FW/SC5000-$BASE-Update.img" --preload "$WORK/qrc_dump.so" --out "$WORK/qrc" >/dev/null
    QRC=$WORK/qrc
fi
# The EngineX start-up screen, drawn for THIS version from the official splash (stock icon, word
# and digits): Engine's own start screen in the UI packs (1) and each firmware group's splash
# partition (2, keeping that group's stock framebuffer orientation, #226).
# A committed picture kept showing "5.3.0.3" on 5.3.0.4. Digits it cannot draw stop the build.
extract_stock_splash() {
    python3 -I - "$1" "$2" <<'PY'
import sys
from pathlib import Path
sys.path.insert(0, 'tools/az01-packer')
import az01_packer
Path(sys.argv[2]).write_bytes(az01_packer.Image(Path(sys.argv[1]).read_bytes()).payload('splash'))
PY
}
extract_stock_splash "$FW/SC5000-$BASE-Update.img" "$WORK/stock-splash.bin"
python3 -I tools/splash/splash_tool.py render --preset enginex --stock "$WORK/stock-splash.bin" --version "$VERSION" \
    --png "$WORK/splash.png" >/dev/null
python3 tools/ui-mod/build_packs.py --release --qrc "$QRC" --splash "$WORK/splash.png" --out "$WORK/packs" >/dev/null
STAGE=$WORK/overlay
cp -a rootfs-overlay "$STAGE"
rm -f "$STAGE/README.md"
printf '%s\n' "$TAG" > "$STAGE/etc/enginex/release-tag"
mkdir -p "$STAGE/usr/share/enginex" "$STAGE/usr/sbin"
# BusyBox xzcat on the deck rejects BCJ filters; lc/lp/pb suit 32-bit ARM code.
# The 8 MiB dictionary keeps the deck's decoder memory as it was with -6.
xz -T0 --check=crc32 --lzma2=preset=9e,dict=8MiB,lc=0,lp=2,pb=2 -c "$WORK/enginex-suite" > "$STAGE/usr/share/enginex/enginex-suite.xz"
gzip -dc "$WORK/packs.tar.gz" | xz -T0 --check=crc32 --lzma2=preset=9e,dict=8MiB -c > "$STAGE/usr/share/enginex/ui-packs.tar.xz"
install -m 0755 "$FSCK" "$STAGE/usr/sbin/fsck.hfsplus"
# The live stream's SHOUTcast mode: a ~10 KB front end over the AAC encoder of the stock libavcodec
# (tools/aacenc). stream-sync looks for it next to itself, then here.
OUT=$WORK/enginex-aacenc sh tools/aacenc/build.sh
mkdir -p "$STAGE/usr/local/lib/enginex"
install -m 0755 "$WORK/enginex-aacenc" "$STAGE/usr/local/lib/enginex/enginex-aacenc"
# Gen-1 LoadPin loads modules only from the rootfs: without hfsplusx.ko every HFS+ stick stays read-only.
# Built here for the base image's own kernel (cached across builds) unless HFSPLUSX_KO names one.
HFSPLUSX=${HFSPLUSX_KO:-}
if [ -z "$HFSPLUSX" ]; then
    python3 tools/az01-packer/az01_packer.py unpack "$FW/SC5000-$BASE-Update.img" --output "$WORK/stock-SC5000" >/dev/null
    bash kernel-modules/build-release-module.sh "$WORK/stock-SC5000/rootfs.ext2" "$WORK/hfsplusx.ko"
    rm -rf "$WORK/stock-SC5000"
    HFSPLUSX=$WORK/hfsplusx.ko
fi
readelf -h "$HFSPLUSX" | grep -q 'Machine:.*ARM' || { echo "expected 32-bit ARM module: $HFSPLUSX" >&2; exit 2; }
PATH="$PATH:/usr/sbin:/sbin" modinfo -F name "$HFSPLUSX" | grep -qx hfsplusx || { echo "unexpected module name in $HFSPLUSX" >&2; exit 2; }
krel=$(PATH="$PATH:/usr/sbin:/sbin" modinfo -F vermagic "$HFSPLUSX" | awk '{print $1}')
[ -n "$krel" ] || { echo "missing vermagic in $HFSPLUSX" >&2; exit 2; }
mkdir -p "$STAGE/usr/lib/modules/$krel/extra"
install -m 0644 "$HFSPLUSX" "$STAGE/usr/lib/modules/$krel/extra/hfsplusx.ko"
# Read-only APFS sticks: the edisksd hook runs apfs-fuse (FUSE is built into the Gen-1 kernel, APFS is not).
# Static armhf, built from pinned sources plus tools/apfs-fuse/patches unless APFS_FUSE names one.
APFS_FUSE_PATH=${APFS_FUSE:-}
if [ -z "$APFS_FUSE_PATH" ]; then
    BUILD_ROOT="$WORK/apfs-fuse-build" OUTPUT_ROOT="$WORK/apfs-fuse-out" bash tools/apfs-fuse/build_apfs_fuse.sh >/dev/null
    APFS_FUSE_PATH=$WORK/apfs-fuse-out/bin/apfs-fuse
fi
readelf -h "$APFS_FUSE_PATH" | grep -Eq 'Class:[[:space:]]+ELF32' &&
readelf -h "$APFS_FUSE_PATH" | grep -q 'Machine:.*ARM' || { echo "expected 32-bit ARM apfs-fuse: $APFS_FUSE_PATH" >&2; exit 2; }
if readelf -l "$APFS_FUSE_PATH" | grep -q INTERP; then echo "apfs-fuse must be static: $APFS_FUSE_PATH" >&2; exit 2; fi
mkdir -p "$STAGE/usr/bin"
install -m 0755 "$APFS_FUSE_PATH" "$STAGE/usr/bin/apfs-fuse"
chmod 0644 "$STAGE/usr/share/enginex/"*

# 1b. Second generation: /data bundles. 6 armhf models share the 32-bit suite and hooks, AZ04 (PRIME 4 G2, SYSTEM ONE) needs arm64 ones.
# A SC5000-only test build stops before these artifacts, which keeps the deck-test loop fast.
if [ -z "$ONLY_GROUP" ]; then
mkdir -p "$WORK/hooks32" "$WORK/hooks64"
OUT=$WORK/hooks32/libengine-ui-hook.so sh tools/ui-mod/build.sh
OUT=$WORK/hooks32/libedisksd-hook.so sh tools/edisksd-hook/build.sh
LKLFUSE_PATH=${LKLFUSE:-}
if [ -n "$LKLFUSE_PATH" ]; then
    [ -x "$LKLFUSE_PATH" ] || { echo "missing executable LKLFUSE: $LKLFUSE_PATH" >&2; exit 2; }
else
    mkdir -p "$WORK/lklfuse-build"
    if [ -d prototypes/hfs-lkl/.build/src ]; then
        cp -a prototypes/hfs-lkl/.build/src "$WORK/lklfuse-build/src"
    fi
    BUILD_ROOT="$WORK/lklfuse-build" OUTPUT_ROOT="$WORK/lklfuse-out" bash prototypes/hfs-lkl/build_lklfuse.sh >/dev/null
    LKLFUSE_PATH=$WORK/lklfuse-out/bin/lklfuse
fi
[ -x "$LKLFUSE_PATH" ] || { echo "missing armhf lklfuse for Gen-2: $LKLFUSE_PATH" >&2; exit 2; }
readelf -h "$LKLFUSE_PATH" | grep -q 'Machine:.*ARM' || { echo "expected 32-bit ARM lklfuse: $LKLFUSE_PATH" >&2; exit 2; }
if readelf -d "$LKLFUSE_PATH" | grep -q 'libfuse3'; then
    echo "lklfuse must link libfuse3 statically: $LKLFUSE_PATH" >&2; exit 2
fi
install -m 0755 "$WORK/hooks32/libengine-ui-hook.so" "$STAGE/etc/enginex/libengine-ui-hook.so"
install -m 0755 "$WORK/hooks32/libengine-ui-hook.so" "$STAGE/usr/local/lib/enginex/libengine-ui-hook.so"
install -m 0755 "$WORK/hooks32/libedisksd-hook.so" "$STAGE/etc/enginex/libedisksd-hook.so"
cp "$WORK/enginex-aacenc" "$WORK/hooks32/enginex-aacenc"
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X github.com/Cd1s/EngineX-OS/pkg/webui.ReleaseBuild=1" -o "$WORK/enginex-suite-arm64" ./cmd/enginex-suite
CROSS64=aarch64-linux-gnu-; [ "$(uname -m)" != aarch64 ] || CROSS64=
CROSS=$CROSS64 OUT=$WORK/hooks64/libengine-ui-hook.so sh tools/ui-mod/build.sh
CROSS=$CROSS64 OUT=$WORK/hooks64/libedisksd-hook.so sh tools/edisksd-hook/build.sh
CROSS=$CROSS64 OUT=$WORK/hooks64/enginex-aacenc sh tools/aacenc/build.sh
FSCK64_PATH=${FSCK64:-}
if [ -z "$FSCK64_PATH" ]; then
    for candidate in "$(dirname "$FSCK")/fsck.hfsplus-arm64" kernel-modules/out-arm64/sbin/fsck.hfsplus; do
        [ -x "$candidate" ] || continue
        FSCK64_PATH=$candidate
        break
    done
fi
if [ -z "$FSCK64_PATH" ]; then
    mkdir -p "$WORK/hfs64-build"
    if [ -d kernel-modules/.build/hfsprogs ]; then
        cp -a kernel-modules/.build/hfsprogs "$WORK/hfs64-src"
        CROSS_COMPILE=$CROSS64 BUILD_ROOT=$WORK/hfs64-build OUTPUT_ROOT=$WORK/hfs64-out HFS_TOOLS_SRC=$WORK/hfs64-src bash kernel-modules/build_modules.sh tools >/dev/null
    else
        CROSS_COMPILE=$CROSS64 BUILD_ROOT=$WORK/hfs64-build OUTPUT_ROOT=$WORK/hfs64-out bash kernel-modules/build_modules.sh tools >/dev/null
    fi
    FSCK64_PATH=$WORK/hfs64-out/sbin/fsck.hfsplus
fi
install -m 0755 "$FSCK64_PATH" "$WORK/hooks64/fsck.hfsplus"
fi

# 1c. EngineX boot splash (#118, #226). The firmware splash partition shows before Linux starts,
# and every update rewrites it, so an image carrying the stock one puts the stock picture back on
# the deck. Each official group renders its own splash.bin from that group's stock splash so panels
# whose raw framebuffer is rotated 180 degrees (90 deg CW vs 90 deg CCW) stay right-side up.

# 2. One image per official group, copied to every model name of the group.
mkdir -p "$OUT"
build() { # <official image prefix> <model prefix> <release name>...
    base=$1; shift
    extract_stock_splash "$FW/$base-$BASE-Update.img" "$WORK/$base-stock-splash.bin"
    python3 -I tools/splash/splash_tool.py render --preset enginex --stock "$WORK/$base-stock-splash.bin" \
        --version "$VERSION" --bin "$WORK/$base-splash.bin" >/dev/null
    # --grow: the stock 5.3.0 file system had 4 MiB left once EngineX was in, under what the ext4
    # driver keeps back, so the rootfs grows to a size every 1st-gen partition holds, and the
    # build stops if it ever keeps less than its margin free (az01_packer.py GEN1_ROOTFS_KIB).
    python3 tools/az01-packer/az01_packer.py patch-rootfs "$FW/$base-$BASE-Update.img" \
        ${KEYARG:+--ssh-public-key "$KEYARG"} --overlay "$STAGE" --set-version "$VERSION" --grow --output "$WORK/$base.ext2" >/dev/null
    sh tools/az01-packer/check-hfsplusx.sh "$WORK/$base.ext2"
    python3 tools/az01-packer/az01_packer.py repack "$FW/$base-$BASE-Update.img" \
        --rootfs "$WORK/$base.ext2" --grow --splash "$WORK/$base-splash.bin" --output "$WORK/$base.img" >/dev/null
    rm -f "$WORK/$base.ext2" "$WORK/$base-stock-splash.bin" "$WORK/$base-splash.bin"
    while [ "$#" -ge 2 ]; do
        cmp -s "$FW/$base-$BASE-Update.img" "$FW/$1-$BASE-Update.img" ||
            { echo "$1 is not the same official image as $base" >&2; exit 1; }
        cp "$WORK/$base.img" "$OUT/$1-$VERSION-EngineX-OS-$2-Update.img"
        shift 2
    done
    rm -f "$WORK/$base.img"
}
if [ -z "$ONLY_GROUP" ]; then
    build SC5000 SC5000 Denon-SC5000-Prime-JP07 SC5000M Denon-SC5000M-Prime-JP08 PRIMEGO Denon-PRIME-GO-JP11 &
    p1=$!
    build SC6000 SC6000 Denon-SC6000-Prime-JP13 SC6000M Denon-SC6000M-Prime-JP14 &
    p2=$!
    build PRIME4 PRIME4 Denon-PRIME-4-JC11 PRIME2 Denon-PRIME-2-JC16 MIXSTREAMPRO Numark-Mixstream-Pro-NH08 &
    p3=$!
    # One wait per job: "wait a b c" only reports c, so set -e would miss a failed group.
    wait "$p1"
    wait "$p2"
    wait "$p3"
else
    build SC5000 SC5000 Denon-SC5000-Prime-JP07 SC5000M Denon-SC5000M-Prime-JP08 PRIMEGO Denon-PRIME-GO-JP11
fi

# 3. Verify every 1st-gen AZ01 image as a container again, then copy 2nd-gen images and record checksums.
mkdir "$OUT/verify"
for f in "$OUT/"*-Update.img; do
    b=$(basename "$f")
    python3 "$ROOT/tools/az01-packer/az01_packer.py" info "$f" > "$OUT/verify/${b%.img}.info.json"
done

if [ -z "$ONLY_GROUP" ]; then
    # #215: legacy *-Data-Bundle.tar.gz artifacts are retired; ship only *-Update.img.
    for m in SCLIVE4 SCLIVE2 PRIME4PLUS PRIMEGOPLUS MIXSTREAMPROPLUS MIXSTREAMPROGO; do
        python3 tools/az01-packer/build-data-bundle.py "$VERSION" --release-tag "$TAG" --prefix "$m" --suite "$WORK/enginex-suite" \
            --hook "$WORK/hooks32/libengine-ui-hook.so" --fsck-hfsplus "$FSCK" --lklfuse "$LKLFUSE_PATH" --require-lklfuse --aacenc "$WORK/hooks32/enginex-aacenc" --ui-packs "$WORK/packs.tar.gz" --out "$WORK/bundle-$m" >/dev/null
        cp "$WORK/bundle-$m/$m-$VERSION-EngineX-OS-"*-Update.img "$OUT/"
    done
    for m in PRIME4G2 SYSTEMONE; do
        python3 tools/az01-packer/build-data-bundle.py "$VERSION" --release-tag "$TAG" --prefix "$m" --suite "$WORK/enginex-suite-arm64" \
            --hook "$WORK/hooks64/libengine-ui-hook.so" --fsck-hfsplus "$WORK/hooks64/fsck.hfsplus" --aacenc "$WORK/hooks64/enginex-aacenc" --ui-packs "$WORK/packs.tar.gz" --out "$WORK/bundle-$m" >/dev/null
        cp "$WORK/bundle-$m/$m-$VERSION-EngineX-OS-"*-Update.img "$OUT/"
    done
fi

cd "$OUT"
# RELEASE-TAG.txt is the release tag and a newline. Release file names carry the version but not the
# -rN revision, so the signed list names the tag through this file: a deck checks the hash of the tag
# it is offered against it and refuses a genuine older revision shown under a newer tag (#239).
printf '%s\n' "$TAG" > RELEASE-TAG.txt
sha256sum *-Update.img RELEASE-TAG.txt > SHA256SUMS.txt
# Not signed yet: build-installer.sh adds the installers to this list, then sign-release.sh signs it (#239).
ls -l
