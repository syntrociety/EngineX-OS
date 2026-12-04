#!/usr/bin/env bash
. "${ENGINEX_MIGRATION:-$(git rev-parse --show-toplevel)/rootfs-overlay/usr/libexec/enginex-migration}"
ENGINEX_LAB=${ENGINEX_LAB:-$legacy_lab}
legacy_data_name=${legacy_data##*/}
export legacy_data legacy_data_name
# End-to-end sandbox verification for SC LIVE 4 (inmusic,jp21) (#61).
# Verifies Method A (host-side ext4 debugfs injection), Method B (on-device install.sh),
# ALSA-to-LD_PRELOAD one-shot boot hook, and Engine 5.4.0-sclive4 full hook application.
set -euo pipefail

# AZ04=1: PRIME 4 G2 / SYSTEM ONE (#76), 64-bit Engine, /var/lib bound from /data/system/var-lib.
AZ04="${AZ04:-0}"
BOOTSTRAP_MODEL="${BOOTSTRAP_MODEL:-SCLIVE4}"
JC11S_ROOTFS="${JC11S_ROOTFS:-}"
if [ "$AZ04" != 1 ] && [ -n "$JC11S_ROOTFS" ] && [ ! -d "$JC11S_ROOTFS" ]; then
    echo "test_sclive4_bootstrap: explicit JC11S_ROOTFS not found: $JC11S_ROOTFS" >&2
    exit 1
fi
if [ "$BOOTSTRAP_MODEL" = PRIME4PLUS ]; then
    ROOTFS="${JC11S_ROOTFS:?set JC11S_ROOTFS to the unpacked official PRIME4PLUS rootfs}"
    # JC11S uses the same Engine/edit table as SC LIVE 4, including #166 SweepFX and #336 S17 InstantDouble (#381 Beat FX is NH08/NH08S/NH10-only).
    PREFIX=PRIME4PLUS VARLIB=data/system/var/overlay/lib PROFILE=5.4.0-sclive4 EDITS=31
elif [ "$AZ04" = 1 ]; then
    ROOTFS="${ROOTFS:-${ENGINEX_LAB}/systemone-analysis/rootfs}"
    PREFIX=PRIME4G2 VARLIB=data/system/var-lib PROFILE=5.4.0-az04 EDITS=28
else
    ROOTFS="${ROOTFS:-${ENGINEX_LAB}/sclive4-rea61-followup/rootfs}"  # or another unpacked gen2 rootfs
    PREFIX=SCLIVE4 VARLIB=data/system/var/overlay/lib PROFILE=5.4.0-sclive4 EDITS=31
fi
QRC="${QRC:-${ENGINEX_LAB}/5.4.0/qrc}"  # AZ04's QML is byte-identical to it
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$SCRIPT_DIR/../.." && pwd)"

if [ "$(id -u)" != 0 ]; then
    echo "test_sclive4_bootstrap: must run as root on the build host" >&2
    exit 1
fi

if [ ! -d "$ROOTFS" ]; then
    echo "test_sclive4_bootstrap: $PREFIX rootfs not found at $ROOTFS" >&2
    exit 1
fi

TMP=$(mktemp -d "${BOOTSTRAP_TMP_PARENT:-/tmp}/sclive4-sbx-XXXXXX")
cleanup() {
    umount -R "$TMP" 2>/dev/null || :
    if findmnt -rn -R "$TMP" | grep -q .; then echo "refusing mounted work directory: $TMP" >&2; return 1; fi
    rm -rf "$TMP"
}
trap cleanup EXIT

echo "=== $PREFIX Bootstrap & Installer Verification ==="
echo "Workdir: $TMP"

# 1. Build Suite, Hook and UI Packs
echo "[1/5] Building components and packaging data bundle..."
BUILD_TAG=$(python3 "$REPO/tools/ui-mod/build_packs.py" --print-build-tag)
if [ "$AZ04" = 1 ]; then
    HOOK="$REPO/out/aarch64/libengine-ui-hook.so"
    SUITE="$REPO/out/aarch64/enginex-suite"
    mkdir -p "$REPO/out/aarch64"
    (cd "$REPO/tools/ui-mod" && CROSS= OUT="$HOOK" sh build.sh)
    (cd "$REPO/tools/edisksd-hook" && CROSS= OUT="$REPO/out/aarch64/libedisksd-hook.so" sh build.sh)
    (cd "$REPO" && . /etc/profile.d/buildtools.sh && \
     GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X 'github.com/Cd1s/EngineX-OS/pkg/webui.BuildTag=$BUILD_TAG'" -o "$SUITE" ./cmd/enginex-suite)
    # Stage 1 stand-in for the stock Engine: loads alsa.conf (and so conf.d) and opens a PCM, as Engine does.
    PROBE="$TMP/alsa-probe"
    printf '%s\n' '#include <dlfcn.h>' \
        'int main(void) {' \
        '    void *h = dlopen("libasound.so.2", RTLD_NOW), *pcm = 0;' \
        '    if (!h) return 1;' \
        '    int (*update)(void) = (int (*)(void))dlsym(h, "snd_config_update");' \
        '    int (*open)(void **, const char *, int, int) = (int (*)(void **, const char *, int, int))dlsym(h, "snd_pcm_open");' \
        '    int (*close)(void *) = (int (*)(void *))dlsym(h, "snd_pcm_close");' \
        '    if (!update || !open || !close || update() < 0) return 1;' \
        '    if (open(&pcm, "null", 0, 0) == 0) close(pcm);' \
        '    return 0;' \
        '}' \
        > "$TMP/alsa-probe.c"
    gcc -O2 -o "$PROBE" "$TMP/alsa-probe.c" -ldl
else
    PROBE=${ENGINEX_LAB}/sclive4-rea61-followup/stock-alsa-probe
    (cd "$REPO/tools/ui-mod" && sh build.sh)
    (cd "$REPO/tools/edisksd-hook" && sh build.sh)
    HOOK="$REPO/rootfs-overlay/etc/enginex/libengine-ui-hook.so"
    SUITE="$REPO/out/enginex-suite"
fi

if [ ! -f "$SUITE" ]; then
    echo "Building enginex-suite..."
    (cd "$REPO" && . /etc/profile.d/buildtools.sh && \
     GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X 'github.com/Cd1s/EngineX-OS/pkg/webui.BuildTag=$BUILD_TAG'" -o "$SUITE" ./cmd/enginex-suite)
fi

mkdir -p "$TMP/packs_raw" "$TMP/ui_bundle/packs"
python3 "$REPO/tools/ui-mod/build_packs.py" --qrc "$QRC" --out "$TMP/packs_raw" >/dev/null
cp -a "$TMP/packs_raw/en" "$TMP/packs_raw/zh-Hans" "$TMP/packs_raw/zh-Hant" "$TMP/packs_raw/es" "$TMP/ui_bundle/packs/"
cp -a "$TMP/packs_raw/icons" "$TMP/ui_bundle/"
tar -C "$TMP/ui_bundle" -czf "$TMP/ui-packs.tar.gz" packs icons

python3 "$REPO/tools/az01-packer/build-data-bundle.py" 5.4.0.1 \
    --suite "$SUITE" \
    --hook "$HOOK" \
    --ui-packs "$TMP/ui-packs.tar.gz" \
    --prefix "$PREFIX" \
    --out "$TMP/bundle_out" >/dev/null

BUNDLE="$TMP/bundle_out/$PREFIX-5.4.0.1-EngineX-OS-Data-Bundle.tar.gz"
test -f "$BUNDLE"
echo "  Data bundle: $BUNDLE"

# 2. Method A: Host-side userdata ext4 injection
echo "[2/5] Testing Method A (host-install-userdata.py ext4 injection)..."
IMG="$TMP/userdata.img"
# install.sh stages the new bundle on /data next to the installed one before swapping them
# (steps 5 and 5b), so /data holds two copies for a moment. 64 MiB ran out when the suite
# grew from 17 MB to 23 MB; a real /data is far larger. Sparse, so the size costs no disk.
truncate -s 256M "$IMG"
mkfs.ext4 -F -q -O encrypt -L az01-data "$IMG"
debugfs -w -R "mkdir /Music" "$IMG" >/dev/null 2>&1
debugfs -w -R "write /etc/hosts /Music/user_track.flac" "$IMG" >/dev/null 2>&1

echo 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEngineXSandboxTestKeyOnlyNotARealKey00000 enginex-sandbox' > "$TMP/id_test.pub"
python3 "$REPO/tools/az01-packer/host-install-userdata.py" "$IMG" --bundle "$BUNDLE" --ssh-key "$TMP/id_test.pub"

# Verify filesystem integrity
e2fsck -f -y "$IMG" >/dev/null
debugfs -R "stat /Music/user_track.flac" "$IMG" 2>&1 | grep -q "regular"
debugfs -R "stat /${VARLIB#data/}/alsa/conf.d/99-enginex.conf" "$IMG" 2>&1 | grep -q "regular"
debugfs -R "stat /enginex/bundle/lib/libengine-ui-hook.so" "$IMG" 2>&1 | grep -q "regular"
debugfs -R "stat /enginex/bundle/lib/libedisksd-hook.so" "$IMG" 2>&1 | grep -q "regular"
debugfs -R "stat /enginex/bundle/boot-activate.sh" "$IMG" 2>&1 | grep -q "regular"
test "$(debugfs -R "cat /enginex/version.txt" "$IMG" 2>/dev/null | tr -d '\r\n')" = "5.4.0.1"
# The current bundle is reachable only by its current data path.
! debugfs -R "stat /$legacy_data_name" "$IMG" 2>&1 | grep -q 'Inode:'
debugfs -R "stat /enginex/authorized_keys" "$IMG" 2>&1 | grep -q "Mode:  0600"
echo "  Method A ext4 userdata injection: PASS"

if [ "$PREFIX" = PRIME4PLUS ]; then
    # Verify the actual JC11S unit chain, not SC LIVE 4's similar layout.
    grep -q 'What=PARTUUID=931ad49d-ad59-0849-833a-9bf00af5b60e' "$ROOTFS/lib/systemd/system/data.mount"
    grep -q 'Requires=az0x-data-mkfs.service' "$ROOTFS/lib/systemd/system/data.mount"
    grep -q 'What=/data/system/var/overlay/lib' "$ROOTFS/lib/systemd/system/var-lib.mount"
    test -L "$ROOTFS/etc/systemd/system/local-fs.target.wants/data.mount"
    test -L "$ROOTFS/etc/systemd/system/local-fs.target.wants/var-lib.mount"
    test -L "$ROOTFS/etc/systemd/system/multi-user.target.wants/engine.service"
    unshare -m -n -p -f bash "$SCRIPT_DIR/test_jc11s_firstboot.sh" "$ROOTFS" "$IMG" "$TMP"
fi

# 3. Stage 1: Cold Boot ALSA One-Shot Activation
echo "[3/5] Testing Stage 1 (Cold boot ALSA hook trigger & activation)..."
TARGET="$TMP/root"
mkdir -p "$TARGET"

unshare -m -n -p -f bash -c "
set -euo pipefail
mount --bind '$ROOTFS' '$TARGET'
mount -o remount,ro,bind '$TARGET'
mount -o loop '$IMG' '$TARGET/data'
mount --bind '$TARGET/$VARLIB' '$TARGET/var/lib'
mount -t tmpfs tmpfs '$TARGET/run'
mount -t tmpfs tmpfs '$TARGET/tmp'
mount --bind /dev '$TARGET/dev'
mount -t proc proc '$TARGET/proc'
mount -t sysfs sysfs '$TARGET/sys'

# Assert rootfs is read-only
if touch '$TARGET/etc/ro_test' 2>/dev/null; then
    echo 'FAIL: rootfs not read-only' >&2
    exit 1
fi

# Verify ALSA overlay conf exists
test -f '$TARGET/var/lib/alsa/conf.d/99-enginex.conf'

# Stage 1 trigger: run probe named Engine (simulating stock un-preloaded Engine audio open)
cp '$PROBE' '$TARGET/tmp/Engine'
chmod +x '$TARGET/tmp/Engine'

chroot '$TARGET' /tmp/Engine / > '$TMP/stage1.log' 2>&1 || true

# Allow up to 15 seconds for background boot-activate.sh under build-host load.
for i in \$(seq 1 150); do
    if [ -f '$TARGET/run/systemd/system/enginex-stream-sync.service' ]; then
        break
    fi
    sleep 0.1
done

test -f '$TARGET/run/enginex-alsa-reexec.once'
grep -q 'ENGINEX_UI_HOOK=/data/enginex/bundle/lib/libengine-ui-hook.so' \
    '$TARGET/run/systemd/system/engine.service.d/99-enginex.conf'
grep -q 'UnsetEnvironment=LD_PRELOAD' '$TARGET/run/systemd/system/engine.service.d/99-enginex.conf'
grep -q 'engine-ui-guard launch /usr/Engine/Engine' '$TARGET/usr/Engine/Scripts/engine'
grep -Fq 'UPDATE_FILE=\$(/data/enginex/bundle/bin/engine-ui-guard update-file >/dev/null 2>&1; cat /tmp/update-file-path)' '$TARGET/usr/Engine/Scripts/engine'
grep -Fq 'env LD_PRELOAD=\"/data/enginex/bundle/lib/libengine-ui-hook.so\" /usr/sbin/az01-update --file' '$TARGET/usr/Engine/Scripts/engine'
grep -Fq 'env LD_PRELOAD=\"/data/enginex/bundle/lib/libengine-ui-hook.so\" /usr/bin/planck-remote-screen --update' '$TARGET/usr/Engine/Scripts/engine'
grep -Fq 'env LD_PRELOAD=\"/data/enginex/bundle/lib/libengine-ui-hook.so\" /usr/sbin/az01-update --erase-data' '$TARGET/usr/Engine/Scripts/engine'
grep -q '/usr/bin/az01-ethernet-speed 1000' '$TARGET/usr/Engine/Scripts/engine'
! grep -E 'az01-ethernet-speed[[:space:]]+100([[:space:]]|$)' '$TARGET/usr/Engine/Scripts/engine'
grep -q 'engine-ui-guard service /usr/Engine/Scripts/runengine' '$TARGET/run/systemd/system/engine.service.d/99-enginex.conf'
# Repeated activation in one boot must not truncate its own bound input, and restores gen2-unlocked if absent.
rm -f '$TARGET/data/enginex/gen2-unlocked'
before=\$(sha256sum '$TARGET/usr/Engine/Scripts/engine' | cut -d' ' -f1)
chroot '$TARGET' /bin/sh /data/enginex/bundle/boot-activate.sh >/dev/null 2>&1
test -s '$TARGET/usr/Engine/Scripts/engine'
test \"\$before\" = \"\$(sha256sum '$TARGET/usr/Engine/Scripts/engine' | cut -d' ' -f1)\"
test \"\$(cat '$TARGET/data/enginex/gen2-unlocked' | tr -d '\r\n')\" = '1'
grep -q 'Environment=HOME=/tmp/enginex-engine-home MESA_SHADER_CACHE_MAX_SIZE=32M' \
    '$TARGET/run/systemd/system/engine.service.d/99-enginex.conf'
grep -q 'Environment=QML_DISABLE_DISK_CACHE=1' \
    '$TARGET/run/systemd/system/engine.service.d/99-enginex.conf'
grep -q 'ExecStartPre=/bin/mkdir -p -m 0700 /tmp/enginex-engine-home' \
    '$TARGET/run/systemd/system/engine.service.d/99-enginex.conf'
grep -q 'EnvironmentFile=-/data/enginex/ui-scale.env' \
    '$TARGET/run/systemd/system/engine.service.d/99-enginex.conf'
grep -q 'Wants=enginex-stream-sync.service engine-guardian.service' \
    '$TARGET/run/systemd/system/engine.service.d/99-enginex.conf'
test -f '$TARGET/run/systemd/system/enginex-stream-sync.service'
grep -q 'Environment=GOMEMLIMIT=48MiB' \
    '$TARGET/run/systemd/system/enginex-stream-sync.service'
grep -q 'Environment=GOGC=50' \
    '$TARGET/run/systemd/system/enginex-stream-sync.service'
grep -q 'ExecStart=/data/enginex/bundle/bin/stream-sync' \
    '$TARGET/run/systemd/system/enginex-stream-sync.service'
test ! -f '$TARGET/run/systemd/system/enginex-rb-bridge.service'
# rekordbox sticks are converted inside the mount, as on the 1st-gen images.
grep -q 'LD_PRELOAD=/data/enginex/bundle/lib/libedisksd-hook.so' '$TARGET/run/systemd/system/edisksd.service.d/99-enginex.conf'
test ! -f '$TARGET/run/systemd/system/enginex-deemixd.service'
test -x '$TARGET/data/enginex/bundle/bin/rb-bridge'
test -x '$TARGET/data/enginex/bundle/bin/enginex-deemixd'
# #116: KillMode=process left the hook-less Engine running after the restart.
if grep -q KillMode '$TARGET/run/systemd/system/engine.service.d/99-enginex.conf'; then exit 1; fi
# --ssh-key: the read-only stock authorized_keys is replaced by a bind mount, and sshd starts.
for i in \$(seq 1 50); do
    chroot '$TARGET' pgrep -x sshd >/dev/null 2>&1 && break
    sleep 0.1
done
cmp '$TMP/id_test.pub' '$TARGET/root/.ssh/authorized_keys'
chroot '$TARGET' pgrep -x sshd >/dev/null
if [ '$PREFIX' = SCLIVE4 ]; then
    bash '$SCRIPT_DIR/test_gen2_ssh_password.sh' '$TARGET' '$TMP'
fi
"
echo "  Stage 1 ALSA boot activation: PASS"

# 4. Stage 2: Second Boot with LD_PRELOAD
echo "[4/5] Testing Stage 2 ($PREFIX Engine running with LD_PRELOAD)..."
unshare -m -n -p -f bash -c "
set -euo pipefail
mount --bind '$ROOTFS' '$TARGET'
mount -o remount,ro,bind '$TARGET'
mount -o loop '$IMG' '$TARGET/data'
mount --bind '$TARGET/$VARLIB' '$TARGET/var/lib'
mount -t tmpfs tmpfs '$TARGET/run'
mount -t tmpfs tmpfs '$TARGET/tmp'
mount --bind /dev '$TARGET/dev'
mount -t proc proc '$TARGET/proc'
mount -t sysfs sysfs '$TARGET/sys'

mkdir -p -m 0700 '$TARGET/tmp/enginex-engine-home'

# Launch real SC LIVE 4 Engine with LD_PRELOAD
timeout 8 chroot '$TARGET' /usr/bin/env -i \
    HOME=/tmp/enginex-engine-home \
    LD_PRELOAD=/data/enginex/bundle/lib/libengine-ui-hook.so \
    QT_QPA_PLATFORM=offscreen \
    LD_LIBRARY_PATH=/usr/qt/lib \
    /usr/Engine/Engine -d0 > '$TMP/stage2.log' 2>&1 || true

grep -q 'engine-ui-hook: Engine $PROFILE' '$TMP/stage2.log'
test \$(grep -c 'engine-ui-hook: applied 0x' '$TMP/stage2.log') -eq $EDITS
grep -Eq 'engine-ui-hook: .*packs/en: [1-9][0-9]* files' '$TMP/stage2.log'
if [ '$AZ04' = 1 ]; then
    grep -q 'engine-ui-hook: 21 DSP guards/transitions installed' '$TMP/stage2.log'
    grep -q 'engine-ui-hook: SQLite open/open_v2 hooks installed' '$TMP/stage2.log'
    grep -q 'engine-ui-hook: Color FX channel knobs installed' '$TMP/stage2.log'
    test \"\$(cat '$TARGET/run/enginex-colorfx.ready')\" = 'armhf-cfx-v1'
else
    grep -q 'engine-ui-hook: 21 DSP guards/transitions installed' '$TMP/stage2.log'
    grep -q 'engine-ui-hook: SQLite open/open_v2 hooks installed' '$TMP/stage2.log'
    grep -q 'engine-ui-hook: Color FX channel knobs installed' '$TMP/stage2.log'
fi
"
echo "  Stage 2 $PREFIX Engine hook: PASS ($EDITS memory edits, UI pack loaded)"

# 5. Method B: On-Device install.sh / uninstall.sh
echo "[5/5] Testing Method B (on-device install.sh / uninstall.sh)..."
unshare -m -n -p -f bash -c "
set -euo pipefail
mount --bind '$ROOTFS' '$TARGET'
mount -o remount,ro,bind '$TARGET'
mount -o loop '$IMG' '$TARGET/data'
mount --bind '$TARGET/$VARLIB' '$TARGET/var/lib'
mount -t tmpfs tmpfs '$TARGET/run'
mount -t tmpfs tmpfs '$TARGET/tmp'
mount --bind /dev '$TARGET/dev'
mount -t proc proc '$TARGET/proc'
mount -t sysfs sysfs '$TARGET/sys'

mkdir -p '$TARGET/tmp/installer'
tar -xzf '$BUNDLE' -C '$TARGET/tmp/installer'
chroot '$TARGET' /bin/sh /tmp/installer/$PREFIX-5.4.0.1-EngineX-OS-Data-Bundle/install.sh >/dev/null

test -f '$TARGET/$VARLIB/alsa/conf.d/99-enginex.conf'
test -f '$TARGET/data/enginex/version.txt'
test ! -e '$TARGET$legacy_data'
test ! -L '$TARGET$legacy_data'

# Run boot-activate.sh to verify service unit creation and subsequent cleanup
chroot '$TARGET' /bin/sh /data/enginex/bundle/boot-activate.sh >/dev/null 2>&1 || true
test -f '$TARGET/run/systemd/system/enginex-stream-sync.service'
test -f '$TARGET/run/systemd/system/engine-guardian.service'
test ! -f '$TARGET/run/systemd/system/enginex-rb-bridge.service'
test ! -f '$TARGET/run/systemd/system/enginex-deemixd.service'
test -f '$TARGET/run/systemd/system/engine.service.d/99-enginex.conf'
for i in \$(seq 1 20); do
    chroot '$TARGET' pgrep -x enginex-suite >/dev/null 2>&1 && break
    sleep 0.1
done
chroot '$TARGET' pgrep -x enginex-suite >/dev/null 2>&1
test \$(chroot '$TARGET' pgrep -cx enginex-suite) -eq 1

chroot '$TARGET' /bin/sh /data/enginex/bundle/uninstall.sh >/dev/null

test ! -f '$TARGET/$VARLIB/alsa/conf.d/99-enginex.conf'
test ! -d '$TARGET/data/enginex/bundle'
test -f '$TARGET/data/Music/user_track.flac'
test ! -f '$TARGET/run/systemd/system/enginex-stream-sync.service'
test ! -f '$TARGET/run/systemd/system/enginex-rb-bridge.service'
test ! -f '$TARGET/run/systemd/system/enginex-deemixd.service'
test ! -f '$TARGET/run/systemd/system/engine.service.d/99-enginex.conf'
test ! -f '$TARGET/run/systemd/system/edisksd.service.d/99-enginex.conf'
for i in \$(seq 1 20); do
    chroot '$TARGET' pgrep -x enginex-suite >/dev/null 2>&1 || break
    sleep 0.1
done
if chroot '$TARGET' pgrep -x enginex-suite >/dev/null 2>&1; then exit 1; fi
"
echo "  Method B on-device install & uninstall: PASS"

# 5b. #103 upgrade: a deck still on the real $legacy_data keeps every file when install.sh runs
echo "[5b] Testing upgrade from the legacy $legacy_data directory..."
unshare -m -n -p -f bash -c "
set -euo pipefail
mount --bind '$ROOTFS' '$TARGET'
mount -o remount,ro,bind '$TARGET'
mount -o loop '$IMG' '$TARGET/data'
mount --bind '$TARGET/$VARLIB' '$TARGET/var/lib'
mount -t tmpfs tmpfs '$TARGET/run'
mount -t tmpfs tmpfs '$TARGET/tmp'
mount --bind /dev '$TARGET/dev'

rm -f '$TARGET$legacy_data'
rm -rf '$TARGET/data/enginex/bundle'
mv '$TARGET/data/enginex' '$TARGET$legacy_data'
mkdir -p '$TARGET$legacy_data/Stream'
echo keep > '$TARGET$legacy_data/Stream/song.flac'
echo ssh-key > '$TARGET$legacy_data/authorized_keys'
mkdir -p '$TARGET/tmp/installer'
tar -xzf '$BUNDLE' -C '$TARGET/tmp/installer'
chroot '$TARGET' /bin/sh /tmp/installer/$PREFIX-5.4.0.1-EngineX-OS-Data-Bundle/install.sh >/dev/null

test ! -e '$TARGET$legacy_data'
test ! -L '$TARGET$legacy_data'
test \"\$(cat '$TARGET/data/enginex/Stream/song.flac')\" = keep
test \"\$(cat '$TARGET/data/enginex/authorized_keys')\" = ssh-key
test -f '$TARGET/data/enginex/bundle/boot-activate.sh'
"
echo "  Legacy directory upgrade: PASS"

# 5c. #215: Gen-2 *-Update.img applied through real preloaded /usr/sbin/az01-update
UPDATE_PREFIX="$PREFIX"
if [ "$AZ04" = 1 ]; then
    UPDATE_PREFIX=SYSTEMONE
fi
echo "[5c] Testing Gen-2 *-Update.img via preloaded /usr/sbin/az01-update ($UPDATE_PREFIX)..."
python3 "$REPO/tools/az01-packer/build-data-bundle.py" 5.4.0.2 \
    --suite "$SUITE" \
    --hook "$HOOK" \
    --ui-packs "$TMP/ui-packs.tar.gz" \
    --prefix "$UPDATE_PREFIX" \
    --release-tag v5.4.0.2-r3 \
    --out "$TMP/bundle_out_5402" >/dev/null
NEXT_IMG=$(ls "$TMP/bundle_out_5402/$UPDATE_PREFIX-5.4.0.2-EngineX-OS-"*-Update.img)
BAD_IMG="$TMP/corrupt-$UPDATE_PREFIX-Update.img"
python3 -c '
import pathlib, sys
raw = bytearray(pathlib.Path(sys.argv[1]).read_bytes())
raw[-1] ^= 1
pathlib.Path(sys.argv[2]).write_bytes(raw)
' "$NEXT_IMG" "$BAD_IMG"

unshare -m -n -p -f bash -s -- "$ROOTFS" "$TARGET" "$IMG" "$VARLIB" "$TMP" "$BAD_IMG" "$NEXT_IMG" "$UPDATE_PREFIX" <<'EOF'
set -euo pipefail
ROOTFS=$1; TARGET=$2; IMG=$3; VARLIB=$4; TMP=$5; BAD_IMG=$6; NEXT_IMG=$7; UPDATE_PREFIX=$8
mount --bind "$ROOTFS" "$TARGET"
mount -o remount,ro,bind "$TARGET"
mount -o loop "$IMG" "$TARGET/data"
mount --bind "$TARGET/$VARLIB" "$TARGET/var/lib"
mount -t tmpfs tmpfs "$TARGET/run"
mount -t tmpfs tmpfs "$TARGET/tmp"
mount --bind /dev "$TARGET/dev"
mount -t proc proc "$TARGET/proc"
mount -t sysfs sysfs "$TARGET/sys"
# The hook installs an EngineX image only for the deck's own model (BH-G2-1): give
# the chroot that deck's device tree, not the build host's.
case $UPDATE_PREFIX in SCLIVE4) board=jp21 ;; PRIME4PLUS) board=jc11s ;; PRIME4G2) board=jp24 ;; SYSTEMONE) board=rmz2 ;; *) echo "no board for $UPDATE_PREFIX" >&2; exit 1 ;; esac
mount -t tmpfs tmpfs "$TARGET/sys/firmware"
mkdir -p "$TARGET/sys/firmware/devicetree/base"
printf 'inmusic,%s\0rockchip,rk3288\0' "$board" > "$TARGET/sys/firmware/devicetree/base/compatible"
printf '%s\n' "$(echo "$board" | tr a-z A-Z)" > "$TARGET/sys/firmware/devicetree/base/inmusic,product-code"

printf '#!/bin/sh\necho "$*" >> /tmp/systemctl-shim.log\nexit 0\n' > "$TARGET/tmp/systemctl-shim"
chmod 755 "$TARGET/tmp/systemctl-shim"
for sctl in /bin/systemctl /usr/bin/systemctl; do
    if [ -e "$TARGET$sctl" ]; then
        mount --bind "$TARGET/tmp/systemctl-shim" "$TARGET$sctl"
    fi
done

cp "$BAD_IMG" "$TARGET/tmp/bad-Update.img"
if chroot "$TARGET" /usr/bin/env LD_PRELOAD=/data/enginex/bundle/lib/libengine-ui-hook.so \
    /usr/sbin/az01-update --file /tmp/bad-Update.img > "$TMP/az01-bad.log" 2>&1; then
    echo 'FAIL: corrupted Gen-2 Update.img succeeded' >&2
    exit 1
fi
if grep -q 'intercepted az01_apply_image' "$TMP/az01-bad.log"; then
    echo 'FAIL: corrupted Gen-2 Update.img passed SHA-256 check' >&2
    exit 1
fi
test "$(tr -d '\r\n' < "$TARGET/data/enginex/version.txt")" = '5.4.0.1'
test ! -s "$TARGET/tmp/systemctl-shim.log"

IMG_BASE=$(basename "$NEXT_IMG")
cp "$NEXT_IMG" "$TARGET/tmp/$IMG_BASE"
chroot "$TARGET" /usr/bin/env LD_PRELOAD=/data/enginex/bundle/lib/libengine-ui-hook.so \
    /usr/sbin/az01-update --file "/tmp/$IMG_BASE" > "$TMP/az01-good.log" 2>&1 || true

grep -q 'engine-ui-hook: intercepted az01_apply_image with an EngineX data bundle image' "$TMP/az01-good.log"
test "$(tr -d '\r\n' < "$TARGET/data/enginex/version.txt")" = '5.4.0.2'
test "$(tr -d '\r\n' < "$TARGET/data/enginex/bundle/version.txt")" = '5.4.0.2'
test "$(tr -d '\r\n' < "$TARGET/data/enginex/bundle/release-tag")" = 'v5.4.0.2-r3'
test "$(tr -d '\r\n' < "$TARGET/data/enginex/gen2-unlocked")" = '1'
grep -q '^reboot$' "$TARGET/tmp/systemctl-shim.log"
EOF
echo "  Gen-2 *-Update.img preload apply ($UPDATE_PREFIX): PASS"

echo ""
echo "=== All $PREFIX verification checks PASSED ==="

# Include the separate official JC11S rootfs when its fixture is supplied. Set
# JC11S_ROOTFS to an unpacked PRIME4PLUS-5.4.0 image (never a live deck).
if [ "$AZ04" != 1 ] && [ "$BOOTSTRAP_MODEL" = SCLIVE4 ]; then
    if [ -n "$JC11S_ROOTFS" ]; then
        BOOTSTRAP_MODEL=PRIME4PLUS JC11S_ROOTFS="$JC11S_ROOTFS" bash "$0"
    else
        echo 'WARN: JC11S not tested; set JC11S_ROOTFS to include the official PRIME4PLUS first-boot case (required for release).'
    fi
fi
