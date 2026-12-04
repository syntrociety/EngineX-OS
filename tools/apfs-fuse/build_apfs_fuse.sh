#!/bin/bash
# Cross-build a static, stripped armhf apfs-fuse (read-only APFS through FUSE) for Gen-1 rootfs.
# Pinned sources: sgan81/apfs-fuse (+ patches/), lzfse/lzfse (its submodule) and libfuse 3.17.2 (static).
# Writes only under BUILD_ROOT and OUTPUT_ROOT. zlib and bzip2 come from the armhf sysroot
# (multiarch zlib1g-dev:armhf libbz2-dev:armhf; needs cmake, meson, ninja: tools/buildhost/Dockerfile).
# build-release.sh runs it for every Gen-1 image unless APFS_FUSE names a built binary.
set -euo pipefail

HERE=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
BUILD=${BUILD_ROOT:-$HERE/.build}
OUT=${OUTPUT_ROOT:-$HERE/out}
SRC=$BUILD/src
SYS=$BUILD/sysroot-armhf
CROSS_COMPILE=${CROSS_COMPILE:-arm-linux-gnueabihf-}
JOBS=${JOBS:-$(getconf _NPROCESSORS_ONLN)}

APFS_URL=${APFS_URL:-https://github.com/sgan81/apfs-fuse.git}
APFS_REF=${APFS_REF:-66b86bd525e8cb90f9012543be89b1f092b75cf3}
LZFSE_URL=${LZFSE_URL:-https://github.com/lzfse/lzfse.git}
LZFSE_REF=${LZFSE_REF:-e634ca58b4821d9f3d560cdc6df5dec02ffc93fd}
LIBFUSE_URL=${LIBFUSE_URL:-https://github.com/libfuse/libfuse.git}
# fuse-3.17.2
LIBFUSE_REF=${LIBFUSE_REF:-db2a1652f0351162a4f39d9f15f1e8ff036f7a6a}
CACHE=${APFS_FUSE_CACHE:-$HOME/.cache/enginex-apfs-fuse}

die() { printf 'build_apfs_fuse: %s\n' "$*" >&2; exit 1; }

verify_apfs_binary() {
    local bin=$1
    [[ -x $bin ]] &&
        "${CROSS_COMPILE}readelf" -h "$bin" 2>/dev/null | grep -Eq 'Class:[[:space:]]+ELF32' &&
        "${CROSS_COMPILE}readelf" -h "$bin" 2>/dev/null | grep -q 'Machine:.*ARM' &&
        ! "${CROSS_COMPILE}readelf" -l "$bin" 2>/dev/null | grep -q INTERP
}

cache_key() {
    {
        echo "apfs-fuse $APFS_REF"
        echo "lzfse $LZFSE_REF"
        echo "libfuse $LIBFUSE_REF"
        echo "cross $CROSS_COMPILE"
        "${CROSS_COMPILE}g++" --version | head -n 1
        (cd "$HERE" && sha256sum build_apfs_fuse.sh patches/*.patch)
    } | sha256sum | cut -c1-16
}

fetch_repo() { # url ref dir
    local url=$1 ref=$2 dir=$3
    if [[ ! -d $dir/.git ]]; then
        rm -rf "$dir"; git init -q "$dir"; git -C "$dir" remote add origin "$url"
    fi
    git -C "$dir" fetch -q --depth 1 origin "$ref"
    git -C "$dir" checkout -q --force FETCH_HEAD
    git -C "$dir" clean -qfdx
}

do_fetch() {
    mkdir -p "$SRC"
    fetch_repo "$APFS_URL" "$APFS_REF" "$SRC/apfs-fuse"
    fetch_repo "$LZFSE_URL" "$LZFSE_REF" "$SRC/apfs-fuse/3rdparty/lzfse"
    fetch_repo "$LIBFUSE_URL" "$LIBFUSE_REF" "$SRC/libfuse"
    local p
    for p in "$HERE"/patches/*.patch; do git -C "$SRC/apfs-fuse" apply --verbose "$p"; done
}

do_libfuse() {
    local cross=$BUILD/armhf-cross.ini bld=$BUILD/build-libfuse3
    cat > "$cross" <<EOF
[binaries]
c = '${CROSS_COMPILE}gcc'
ar = '${CROSS_COMPILE}ar'
strip = '${CROSS_COMPILE}strip'
pkg-config = 'false'

[host_machine]
system = 'linux'
cpu_family = 'arm'
cpu = 'armv7l'
endian = 'little'

[built-in options]
c_args = ['-Os', '-D_FILE_OFFSET_BITS=64']
EOF
    rm -rf "$bld" "$SYS"
    meson setup "$bld" "$SRC/libfuse" --cross-file "$cross" --prefix="$SYS" --libdir=lib \
        -Ddefault_library=static -Dutils=false -Dtests=false -Dexamples=false -Duseroot=false
    ninja -C "$bld" -j"$JOBS"
    ninja -C "$bld" install
    [[ -f $SYS/lib/libfuse3.a && -f $SYS/include/fuse3/fuse.h ]] || die "static libfuse3 install failed"
}

do_apfs() {
    local bld=$BUILD/build-apfs tc=$BUILD/armhf-toolchain.cmake
    cat > "$tc" <<EOF
set(CMAKE_SYSTEM_NAME Linux)
set(CMAKE_SYSTEM_PROCESSOR arm)
set(CMAKE_C_COMPILER ${CROSS_COMPILE}gcc)
set(CMAKE_CXX_COMPILER ${CROSS_COMPILE}g++)
set(CMAKE_FIND_ROOT_PATH $SYS /usr/arm-linux-gnueabihf)
set(CMAKE_FIND_ROOT_PATH_MODE_PROGRAM NEVER)
set(CMAKE_FIND_ROOT_PATH_MODE_LIBRARY ONLY)
set(CMAKE_FIND_ROOT_PATH_MODE_INCLUDE ONLY)
EOF
    rm -rf "$bld"
    # -static: the binary does not depend on the deck's libstdc++ or glibc version.
    # Only the apfs-fuse target is built: no apfsutil / apfs-dump in the rootfs.
    cmake -S "$SRC/apfs-fuse" -B "$bld" -DCMAKE_TOOLCHAIN_FILE="$tc" -DUSE_FUSE3=ON \
        -DCMAKE_C_FLAGS="-Os -I$SYS/include" -DCMAKE_CXX_FLAGS="-Os -I$SYS/include" \
        -DCMAKE_EXE_LINKER_FLAGS="-static -L$SYS/lib -Wl,-z,max-page-size=4096"
    cmake --build "$bld" --target apfs-fuse -j"$JOBS"
    mkdir -p "$OUT/bin"
    cp -f "$bld/apfs-fuse" "$OUT/bin/apfs-fuse"
    "${CROSS_COMPILE}strip" "$OUT/bin/apfs-fuse"
    verify_apfs_binary "$OUT/bin/apfs-fuse" || die "expected static 32-bit ARM apfs-fuse"
    {
        echo "apfs-fuse $APFS_REF"; echo "lzfse $LZFSE_REF"; echo "libfuse $LIBFUSE_REF"
        (cd "$HERE" && sha256sum patches/*.patch)
        echo "compiler $(${CROSS_COMPILE}g++ --version | head -1)"
        (cd "$OUT" && sha256sum bin/apfs-fuse)
    } > "$OUT/apfs-fuse-build-manifest.txt"
    cat "$OUT/apfs-fuse-build-manifest.txt"
}

run_all_cached() {
    local key cdir bin_sha tmp_cache
    key=$(cache_key)
    cdir=$CACHE/$key
    if [[ -s $cdir/apfs-fuse && -s $cdir/apfs-fuse-build-manifest.txt ]] && verify_apfs_binary "$cdir/apfs-fuse"; then
        bin_sha=$(sha256sum "$cdir/apfs-fuse" | awk '{print $1}')
        if grep -Eq "^${bin_sha}  " "$cdir/apfs-fuse-build-manifest.txt"; then
            mkdir -p "$OUT/bin"
            install -m 0755 "$cdir/apfs-fuse" "$OUT/bin/apfs-fuse"
            cp -f "$cdir/apfs-fuse-build-manifest.txt" "$OUT/apfs-fuse-build-manifest.txt"
            cat "$OUT/apfs-fuse-build-manifest.txt"
            echo "build_apfs_fuse: cache hit ($cdir)" >&2
            return 0
        fi
    fi
    do_fetch
    do_libfuse
    do_apfs
    mkdir -p "$CACHE"
    cleanup_cache_tmp() { [[ -z ${tmp_cache:-} ]] || rm -rf "$tmp_cache"; }
    trap cleanup_cache_tmp EXIT
    tmp_cache=$(mktemp -d "$CACHE/.${key}.XXXXXX")
    cp -f "$OUT/bin/apfs-fuse" "$tmp_cache/apfs-fuse"
    cp -f "$OUT/apfs-fuse-build-manifest.txt" "$tmp_cache/apfs-fuse-build-manifest.txt"
    chmod 0755 "$tmp_cache/apfs-fuse"
    (
        flock 9
        rm -rf "$cdir"
        mv "$tmp_cache" "$cdir"
    ) 9>"$CACHE/.publish.lock"
    tmp_cache=
    trap - EXIT
}

case ${1:-all} in
    fetch) do_fetch ;;
    libfuse) do_libfuse ;;
    apfs) do_apfs ;;
    all) run_all_cached ;;
    -h|--help) echo "Usage: build_apfs_fuse.sh [all|fetch|libfuse|apfs]" ;;
    *) die "unknown step: $1" ;;
esac
