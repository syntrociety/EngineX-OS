#!/bin/bash
# EngineX OS release gate. Build host only, as root, never on a deck:
#   bash tools/az01-packer/release-gate.sh <previous release .img> <new .img> <new version> [work dir]
# e.g. SC5000-5.0.4.2-...-JP07-Update.img SC5000-5.3.0.1-...-JP07-Update.img 5.3.0.1
#
# On the real unpacked rootfs.ext2 of both images (unshare -m -n -p + chroot; armhf runs
# natively on an ARM host with 32-bit EL0, elsewhere through qemu-arm binfmt):
#  1. static audit of the new rootfs: unit dependencies, Exec* commands, tool
#     paths, shared libraries of every shipped ELF (rootfs_audit.py, ld.so --list, and
#     each program's own interpreter), the Shoutcast encoder front end, and the copies of
#     it in the second-generation images of the same build on their stock rootfs;
#  2. the previous release boots (prepare, stream-sync, Engine) with a populated
#     internal Engine library (/media/az01-internal), finds the new release on a
#     local TLS GitHub mock and runs the deck's online update:
#     r5: ${legacy_api}/update?apply=1 (/v1/enginex since 5.3.0.5) -> Engine quits with UpdateFromUrl -> the stock
#     engine script -> az01-update downloads and verifies the new image. A previous
#     signed release instead verifies and applies the file through its own updater;
#  3. the new rootfs boots on the same /data (boot 1): etc-reset, prepare, debloat,
#     perf-tune, sshd -t, a stock Engine run that leaves a stale QML cache, then
#     stream-sync, deemixd, rb-bridge, guardian, storage, edisksd + hook, Engine +
#     UI hook (patch/DSP/QML counts, splash unlock/dismissal, and gate-ui-probe.qml
#     reading Settings -> Services -> Streaming rows, About and Control Center),
#     streaming gateway, Stems handshake, Rekordbox conversion, fsck.hfsplus, and
#     an abrupt hard power cut (SIGKILL of the running namespace, no clean stop);
#  3b. signed releases (#239): the image's suite carries the release public key; a
#     throwaway key replaces it in the sandbox copy (same length, every other byte of
#     the shipped binary untouched) and signs the mock releases. The previous release
#     (no verification) still installs a release that carries the signature files; the
#     new image installs a correctly signed one (download, verify, az01-update --file)
#     and refuses (in boot2, the phase that runs the new image's online update) an unsigned one, one signed by another key, one whose list was edited
#     after signing, one whose image differs from the signed SHA-256, and a genuine signed
#     list of one revision shown under the tag of another (the list names its release tag);
#  4. second boot after power cut on the same /data and internal Engine library
#     (boot 2, #140): verifies running-sentinel dirty QML cache purge without false
#     safe-mode, persisted settings/SSH key/library, full boot splash dismissal +
#     UI-ready render + hooks + daemons, and the next online update + clean stop.
# Exit 0 only when every check passed. Evidence: <work dir>/results.txt and logs.
# Destructive deck paths are shimmed and logged, never run: kexec, systemctl,
# reboot, encrypt-fs.sh (fscrypt on /data), az01-update --erase-data. CAP_SYS_TIME
# is dropped before entering the sandbox so nothing inside can touch the host clock.
# The GUI updater planck-remote-screen has no display here; its shim runs
# az01-update --net, which links the same libaz01-prog download/verify code.
set -euo pipefail
export LC_ALL=C
SELF=$(realpath "$0")
REPO=$(cd "$(dirname "$SELF")/../.." && pwd)
. "$REPO/rootfs-overlay/usr/libexec/enginex-migration"
. "$REPO/tools/az01-packer/elf-loader-audit.sh"
PATH_DECK=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

pass() { echo "PASS $*" | tee -a "$W/results.txt"; }
note() { echo "INFO $*" | tee -a "$W/results.txt"; }
fail() { echo "FAIL $*" | tee -a "$W/results.txt"; }
check() { # <name> <command...>: PASS when the command succeeds
    local name=$1; shift
    if "$@" >> "$W/checks.log" 2>&1; then pass "$name"; else fail "$name"; fi
}
json() { # <file> <python expression over j>: e.g. j["currentVersion"] == "5.3.0.1"
    python3 -I -c 'import json,sys; j=json.load(open(sys.argv[1])); sys.exit(0 if eval(sys.argv[2]) else 1)' "$1" "$2"
}
check_single_resident_suite() {
    python3 -I - "$1/proc" "${QEMU_INTERP:-}" <<'PY'
import glob, os, sys
proc, qemu = sys.argv[1], sys.argv[2]
ss, extra = 0, []
for p in glob.glob(os.path.join(proc, '[0-9]*/cmdline')):
    try:
        args = [a for a in open(p, 'rb').read().split(b'\0') if a]
    except OSError:
        continue
    vals = [a.decode('utf-8', 'replace') for a in args]
    if qemu and vals and vals[0] == qemu:
        vals = vals[1:]
    head = [os.path.basename(v) for v in vals[:2]]
    if 'stream-sync' in head:
        ss += 1
    for leg in ('rb-bridge', 'enginex-deemixd'):
        if leg in head:
            extra.append(f'{p}:{vals[:3]}')
sys.exit(0 if ss == 1 and not extra else 1)
PY
}
prolink_udp_ports() {
    awk 'NR > 1 { n = split($2, a, ":"); p = toupper(a[n]); if (p == "C350" || p == "C351" || p == "C352") print p }' \
        "$1/proc/net/udp" "$1/proc/net/udp6" 2>/dev/null | sort -u | tr '\n' ' '
}
prolink_udp_50000_50002() {
    local p; p=$(prolink_udp_ports "$1")
    grep -qw C350 <<< "$p" && grep -qw C352 <<< "$p"
}
prolink_udp_closed_and_clean() {
    [ -z "$(prolink_udp_ports "$1")" ] && [ ! -e "$1/tmp/enginex-prolink.json" ]
}
wait_for() { # <seconds> <command...>
    local end=$((SECONDS + $1)); shift
    until "$@" 2>/dev/null; do [ "$SECONDS" -lt "$end" ] || return 1; sleep 2; done
}
in_root() { chroot "$R" /usr/bin/env -i PATH=$PATH_DECK "$@"; }
unit_exec() { # ExecStart of a unit as the image ships it (last one wins)
    sed -n 's/^ExecStart=//p' "$R/etc/systemd/system/$1" "$R/usr/lib/systemd/system/$1" 2>/dev/null | tail -1
}
# Names by rootfs (#234): the previous release may predate 5.3.0.5, which renamed the project to
# enginex (units, scripts, /etc and /usr dirs, the API prefix). /data/enginex is both.
names() { # <rootfs>
    if [ -e "$1/usr/libexec/enginex-prepare" ]; then
        N_ETC=/etc/enginex N_SHARE=/usr/share/enginex N_LIBEXEC=/usr/libexec/enginex N_BIN=/usr/local/bin/enginex
        N_UNIT=enginex N_API=/v1/enginex N_PACKER='enginex*'
    else
        N_ETC=${legacy_etc} N_SHARE=${legacy_share} N_LIBEXEC=${legacy_libexec} N_BIN=${legacy_bin}
        N_UNIT=$legacy_unit N_API=${legacy_api} N_PACKER='${legacy_packer}'
    fi
}

# The shipped suite embeds the release public key (#239). The gate cannot sign with the real
# private key, so the sandbox's copy of the binary gets the throwaway key in its place: the key is
# found by its base64 body (exactly once per embedded key, else this fails: the image has no key,
# or not the one the checkout lists), every other byte stays as shipped. enginex-suite-exec unpacks
# the same archive on first start and keeps the result while the archive's hash is unchanged.
patch_release_key() { # [lenient]: every listed key (new image) / at least one of them (previous release)
    local bin=$(data_dir)/bin archive=$R$N_SHARE/$N_UNIT-suite.xz
    [ -s "$archive" ] || { echo "no $archive"; return 1; }
    mkdir -p "$bin"
    xz -dc "$archive" > "$bin/$N_UNIT-suite.swap" || return 1
    python3 -I - "$bin/$N_UNIT-suite.swap" "$W/signing/embedded.txt" "$SIGN_BODY" "${1:-strict}" <<'PY' || return 1
import sys
path, listing, new, mode = sys.argv[1:5]
data = open(path, 'rb').read()
new = new.encode()
swapped = 0
for line in open(listing):
    if not line.strip():
        continue
    body = line.split()[2].encode()
    if len(body) != len(new):
        sys.exit('key body lengths differ')
    n = data.count(body)
    if n == 0 and mode == 'lenient':
        continue  # a key this older release does not carry (a rotation added it later)
    if n != 1:
        sys.exit('the embedded release key is in the binary %d times, want 1' % n)
    data = data.replace(body, new)
    swapped += 1
if not swapped:
    sys.exit('none of the listed release keys is in the binary')
open(path, 'wb').write(data)
PY
    chmod 755 "$bin/$N_UNIT-suite.swap"
    mv -f "$bin/$N_UNIT-suite.swap" "$bin/$N_UNIT-suite"
    sha256sum < "$archive" | cut -d' ' -f1 > "$bin/$N_UNIT-suite.id"
}

# Does the previous release verify update signatures (5.3.0.5 and later)? Then its own updater is
# the one the gate drives, with the sandbox key; otherwise it is the stock updater (UpdateFromUrl).
# The asset name of the signature is in the binaries that verify it, and in no older one.
old_verifies_signatures() {
    # grep -c reads all of the input: with -q it would stop at the first match, xz would get SIGPIPE and
    # pipefail would report the pipeline as failed.
    xz -dc "$R$N_SHARE/$N_UNIT-suite.xz" 2>/dev/null | grep -ac 'SHA256SUMS.txt.sig' > /dev/null
}

# A deck refuses an update that does not verify: say why, install nothing (#239).
refusal() { # <suffix of the mock repo / release> <message the deck shows>
    local sfx=$1 msg=$2 ui=$(data_dir)/ui/settings.conf
    echo "github_repo=Cd1s/EngineX-OS-$sfx" >> "$ui"
    : > "$R/tmp/gate-shim.log"
    curl -sf http://127.0.0.1:8080$N_API/update > "$W/boot2-$sfx-offer.json" || :
    check "boot2: the $sfx release is offered, so the refusal is the signature's" json "$W/boot2-$sfx-offer.json" \
        "j.get('updateAvailable') is True and j.get('latestVersion') == 'v$NEXTV-$sfx'"
    curl -sf "http://127.0.0.1:8080$N_API/update?apply=1" > /dev/null || :
    settled() { curl -sf http://127.0.0.1:8080$N_API/update > "$W/boot2-$sfx-result.json" 2>/dev/null && json "$W/boot2-$sfx-result.json" "not j.get('updating') and j.get('error')"; }
    wait_for 900 settled || :
    check "boot2: the $sfx release is refused: $msg" json "$W/boot2-$sfx-result.json" "j.get('error') == '$msg' and not j.get('updating')"
    check "boot2: the $sfx release: az01-update never ran, no image kept" \
        bash -c "! grep -q 'az01-update' '$R/tmp/gate-shim.log' && test ! -e '$W/data/az01-update.img' && test ! -e '$W/data/az01-update.img.part'"
    sed -i "\#^github_repo=Cd1s/EngineX-OS-$sfx\$#d" "$ui"
}

# The deck's data directory after prepare ran: /data/enginex since 5.3.0.3 (#103), the real
# ${legacy_data} on an older previous release (#234 review R5). Not the rootfs names above:
# a 5.3.0.2 or older baseline has not migrated it, and the new boot moves it over.
data_dir() {
    if [ -d "$W/data/enginex" ] && [ ! -L "$W/data/enginex" ]; then echo "$W/data/enginex"; else echo "$W${legacy_data}"; fi
}

# --- phase: one boot of one rootfs, PID 1 of its own pid + mount namespace ---
phase() {
    local name=$1 R=$W/$1 v
    [ "$name" != boot2 ] || R=$W/new
    local legacy_ota=0
    names "$R"
    mount --make-rprivate /
    for d in tmp run dev sys media; do mount -t tmpfs tmpfs "$R/$d"; done
    if [ -d "$R/var/volatile" ]; then
        mount -t tmpfs tmpfs "$R/var/volatile"
        mkdir -p "$R/var/volatile/log" "$R/var/volatile/tmp" "$R/var/volatile/cache"
    fi
    for n in null zero full urandom random; do touch "$R/dev/$n"; mount --bind "/dev/$n" "$R/dev/$n"; done
    mkdir -p "$R/dev/pts" "$R/dev/shm" "$R/run/gate" "$R/sys/firmware/devicetree/base" "$R/sys/devices/system/cpu" "$R/media/az01-internal"
    printf '%s' "$PRODUCT" > "$R/sys/firmware/devicetree/base/inmusic,product-code"
    printf '%s\0rockchip,rk3288\0' "$COMPAT" > "$R/sys/firmware/devicetree/base/compatible"
    for f in online possible present; do echo 0-3 > "$R/sys/devices/system/cpu/$f"; done
    mount --bind "$W/data" "$R/data"
    mount --bind "$W/drive" "$R/media/az01-internal"
    mount --bind "$W/hosts" "$R$(chroot "$R" /bin/readlink -f /etc/hosts)"
    local bundle; bundle=$R$(chroot "$R" /bin/readlink -f /etc/ssl/certs/ca-certificates.crt)
    cat "$bundle" "$W/tls/ca.pem" > "$W/$name-ca.crt"
    mount --bind "$W/$name-ca.crt" "$bundle"
    # Deck-destructive commands: record and succeed.
    cp "$R$(chroot "$R" /bin/readlink -f /usr/sbin/az01-update)" "$R/run/gate/az01-update.real"
    cp "$REPO/tools/az01-packer/gate-record.sh" "$R/run/gate/record"
    printf '#!/bin/sh\necho "SHIM $0 $*" >> /tmp/gate-shim.log\n[ "$1" = --update ] && exec /usr/sbin/az01-update --net "$2"\n' > "$R/run/gate/planck"
    cat > "$R/run/gate/az01-update" <<'SH'
#!/bin/sh
echo "SHIM az01-update $*" >> /tmp/gate-shim.log
case " $* " in *" --erase-data "*) echo "SHIM refused $0 $*" >> /tmp/gate-shim.log; exit 1 ;; esac
{ /run/gate/az01-update.real "$@"; echo "rc=$?"; } 2>&1 | tee -a /tmp/gate-az01.log
rc=$(sed -n 's/^rc=//p' /tmp/gate-az01.log | tail -1); exit "${rc:-1}"
SH
    # qemu-user shows an emulated process as "<qemu> <path> <argv0> <args>" in
    # /proc/PID/cmdline, so the suite's "pkill -f ^/usr/Engine/Engine" would miss
    # Engine. This pkill, first in the deck's PATH, drops that prefix (none when native).
    mkdir -p "$R/usr/local/sbin"
    mount -t tmpfs tmpfs "$R/usr/local/sbin"
    cat > "$R/usr/local/sbin/pkill" <<SH
#!/bin/sh
[ "\$2" = -f ] || exec /usr/bin/pkill "\$@"
rc=1
for c in /proc/[0-9]*/cmdline; do
    pid=\${c#/proc/}; pid=\${pid%/cmdline}
    cmd=\$(tr '\0' ' ' < "\$c" 2>/dev/null) || continue
    [ -z "$QEMU_INTERP" ] || case \$cmd in "$QEMU_INTERP "*) cmd=\${cmd#* }; cmd=\${cmd#* } ;; esac
    # A handler this namespace cannot see (Docker Desktop registers "arm" in its VM, and binfmt_misc
    # is not mounted in the container) leaves QEMU_INTERP empty but still adds the prefix.
    case \$cmd in */qemu-arm\ *|*/qemu-arm-static\ *) cmd=\${cmd#* }; cmd=\${cmd#* } ;; esac
    [ "\$pid" = \$\$ ] || ! printf '%s\n' "\${cmd% }" | grep -Eq -- "\$3" || { kill "\$1" "\$pid" && rc=0; }
done
exit \$rc
SH
    chmod 755 "$R/run/gate/"* "$R/usr/local/sbin/pkill"
    local p
    for p in /usr/sbin/kexec /usr/bin/systemctl /sbin/reboot /usr/Engine/Scripts/encrypt-fs.sh; do
        p=$(chroot "$R" /bin/readlink -f "$p") && [ -e "$R$p" ] && mount --bind "$R/run/gate/record" "$R$p"
    done
    mount --bind "$R/run/gate/planck" "$R/usr/bin/planck-remote-screen"
    mount --bind "$R/run/gate/az01-update" "$R/usr/sbin/az01-update"

    # Boot scripts see a fake /proc and /sys: they tune IRQs and sysctls of the host otherwise.
    mount -t tmpfs tmpfs "$R/proc"
    mkdir -p "$R/proc/sys/net/core" "$R/proc/sys/net/ipv4" "$R/proc/sys/vm" "$R/proc/sys/fs" "$R/proc/irq"
    for k in net/core/rmem_max net/core/wmem_max net/ipv4/tcp_rmem net/ipv4/tcp_wmem vm/swappiness fs/file-max; do
        echo 0 > "$R/proc/sys/$k"
    done
    printf '           CPU0\n' > "$R/proc/interrupts"
    in_root $N_LIBEXEC-etc-reset > "$W/$name-boot.log" 2>&1 || fail "$name: etc-reset"
    if in_root $N_LIBEXEC-prepare >> "$W/$name-boot.log" 2>&1; then pass "$name: prepare"
    else fail "$name: prepare"; fi
    local D
    D=$(data_dir)
    if [ "$name" = old ]; then
        printf 'lang=%s\n' "$LANG_PACK" > "$D/ui/settings.conf"
        check "old: version $OLDV installed" grep -qx "$OLDV" "$D/version.txt"
    elif [ "$name" = new ]; then
        check "new: version.txt is $NEWV" grep -qx "$NEWV" "$W/data/enginex/version.txt"
        check "new: .pack-version is $NEWV" grep -qx "$NEWV" "$W/data/enginex/ui/.pack-version"
        check "new: SSH host key kept across the update" cmp -s "$W/old-hostkey.pub" "$W/data/enginex/ssh_host_ed25519_key.pub"
        check "new: no SSH key in a public image" test ! -s "$R$N_SHARE/authorized_keys"
        check "new: internal drive Engine Library mounted at /media/az01-internal" test -s "$R/media/az01-internal/Engine Library/Database2/m.db"
        check "new: debloat --apply-runtime" in_root $N_BIN-debloat --apply-runtime
        check "new: perf-tune" in_root ENGINEX_PROC_ROOT=/proc ENGINEX_SYS_ROOT=/sys $N_BIN-perf-tune
        check "new: 8 MiB TCP buffers" grep -qx '4096 131072 8388608' "$R/proc/sys/net/ipv4/tcp_rmem"
        mkdir -p "$R/run/sshd"
        check "new: sshd -t" in_root /usr/sbin/sshd -t -f $N_SHARE/sshd_config
    else
        check "boot2: version.txt stays $NEWV" grep -qx "$NEWV" "$W/data/enginex/version.txt"
        check "boot2: .pack-version stays $NEWV" grep -qx "$NEWV" "$W/data/enginex/ui/.pack-version"
        check "boot2: SSH host key preserved across power cut" cmp -s "$W/old-hostkey.pub" "$W/data/enginex/ssh_host_ed25519_key.pub"
        check "boot2: upfader_echo=1 persisted across power cut" grep -qx 'upfader_echo=1' "$W/data/enginex/ui/settings.conf"
        check "boot2: internal drive Engine Library intact across power cut" python3 -I -c 'import sqlite3,sys; sys.exit(0 if sqlite3.connect(sys.argv[1]).execute("select count(*) from Track").fetchone()[0] == 8 else 1)' "$R/media/az01-internal/Engine Library/Database2/m.db"
        check "boot2: debloat --apply-runtime" in_root $N_BIN-debloat --apply-runtime
        check "boot2: perf-tune" in_root ENGINEX_PROC_ROOT=/proc ENGINEX_SYS_ROOT=/sys $N_BIN-perf-tune
    fi
    umount "$R/proc"
    mount -t proc proc "$R/proc"
    # Engine aborts without the deck's serial IRQ ("No IRQ matching 'ttyS0'").
    printf '           CPU0\n 41:        100     GICv2  32 Level     ttyS0\n' > "$R/run/gate/interrupts"
    mount --bind "$R/run/gate/interrupts" "$R/proc/interrupts"
    # Engine then pins that IRQ to CPU 0. Without this it wrote the build host's own
    # IRQ 41, and aborts where the host has no such IRQ (native ARM hosts).
    mount -t tmpfs tmpfs "$R/proc/irq"
    mkdir "$R/proc/irq/41"
    printf 'f\n' > "$R/proc/irq/41/smp_affinity"
    printf '0-3\n' > "$R/proc/irq/41/smp_affinity_list"

    legacy_ota=0  # the previous release hands the URL to the stock updater (no signature check)
    if [ "$name" != old ]; then
        check "$name: the suite carries the release key (swapped for the throwaway key in this sandbox)" patch_release_key
    elif old_verifies_signatures; then
        note "old: the previous release verifies update signatures: its signed updater is driven, with the sandbox key"
        check "old: the suite carries a release key (swapped for the throwaway key in this sandbox)" patch_release_key lenient
    else
        legacy_ota=1
        note "old: the previous release predates signed updates: it hands the URL to the stock updater"
    fi
    mkdir -p "$R/run/dbus"
    chroot "$R" /usr/bin/dbus-daemon --system --fork --nopidfile >> "$W/$name-boot.log" 2>&1 || chroot "$R" /usr/bin/dbus-daemon --system --fork
    declare -A pid
    # shellcheck disable=SC2046
    in_root $(unit_exec stream-sync.service) > "$W/$name-stream-sync.log" 2>&1 & pid[stream-sync]=$!
    if [ "$name" != old ]; then
        if [ "$name" = new ]; then
            # No udev here: edisksd quits after "Failed to get initial devices". Binding every
            # symbol of the preloaded hook at start is the check; the mount path itself is
            # tools/edisksd-hook/test_edisksd_hook.c --mounts (step 2).
            # shellcheck disable=SC2046
            in_root LD_BIND_NOW=1 LD_PRELOAD=$N_ETC/libedisksd-hook.so $(unit_exec edisksd.service) > "$W/new-edisksd.log" 2>&1 &
            check "new: engine-guardian --watch (retired database watch) exits 0" in_root /usr/local/bin/engine-guardian --watch
        fi
        # The repurposed engine-guardian.service is the boot watch (UI-ready deadline, reports).
        # shellcheck disable=SC2046
        in_root $(unit_exec engine-guardian.service) > "$W/$name-boot-guardian.log" 2>&1 & pid[boot-guardian]=$!
        # shellcheck disable=SC2046
        check "$name: storage-mount --discover" in_root $(unit_exec $N_UNIT-storage-discover.service)
    fi
    # engine.service: ExecStartPre (guard), runengine's environment, the stock engine script.
    mkdir -p -m 0700 "$R/tmp/enginex-engine-home"
    local ui=$D/ui want=0
    local engine_env=(HOME=/tmp/enginex-engine-home MESA_SHADER_CACHE_MAX_SIZE=32M QML_DISABLE_DISK_CACHE=1
        LD_PRELOAD=$N_ETC/libengine-ui-hook.so QT_QPA_PLATFORM=offscreen MALLOC_ARENA_MAX=1 LD_LIBRARY_PATH=/usr/qt/lib)
    if [ "$name" = new ]; then
        # The 5.3.0.1 deck kept the stock UI (2026-11-05): Engine 5.3.0 once ran without the
        # pack, and its forced QML disk cache in /data outlived every later boot with it.
        # Seed that cache with one stock run (safe-mode), then boot as a deck would.
        : > "$ui/safe-mode"
        in_root "${engine_env[@]}" /usr/Engine/Engine -d0 > "$W/new-stock-engine.log" 2>&1 &
        local stock=$! qmlc
        qmlc=$(printf '%s' :/Skins/Embedded/Views/ControlCenter/Tabs/Preferences/Entries/StreamingServices.qml | sha1sum | cut -c1-40).qmlc
        check "new: a stock Engine run cached StreamingServices.qml in /data (stale-cache seed)" \
            wait_for "$ENGINE_START" bash -c "find '$W/data' -name '$qmlc' | grep -q ."
        sleep 20  # let it finish writing the rest of the cache
        in_root /usr/local/sbin/pkill -TERM -f '^/usr/Engine/Engine( |$)' || :
        (sleep 60; in_root /usr/local/sbin/pkill -KILL -f '^/usr/Engine/Engine( |$)') & local reaper=$!
        wait "$stock" 2>/dev/null || :
        kill "$reaper" 2>/dev/null || :
        note "new: stale QML cache seeded: $(find "$W/data" -name '*.qmlc' | wc -l) .qmlc files"
        rm -f "$ui/safe-mode" "$ui/boot-count" "$ui/boot-token" "$R/tmp/engine_runguard.lock"
        # The probe stands in for a stock file Engine always creates; it is not in the image.
        want=$(find "$ui/packs/$LANG_PACK" -type f ! -name QmlWarnings.qml | wc -l)
        mkdir -p "$ui/packs/$LANG_PACK/Skins/Common/Items"
        cp "$REPO/tools/az01-packer/gate-ui-probe.qml" "$ui/packs/$LANG_PACK/Skins/Common/Items/QmlWarnings.qml"
    elif [ "$name" = boot2 ]; then
        want=$(find "$ui/packs/$LANG_PACK" -type f ! -name QmlWarnings.qml | wc -l)
    fi
    # The shipped guard chooses the preload for every new-release Engine attempt.
    [ "$name" = old ] || engine_env=(HOME=/tmp/enginex-engine-home MESA_SHADER_CACHE_MAX_SIZE=32M QML_DISABLE_DISK_CACHE=1
        QT_QPA_PLATFORM=offscreen MALLOC_ARENA_MAX=1 LD_LIBRARY_PATH=/usr/qt/lib)
    in_root $N_ETC/engine-ui-guard pre >> "$W/$name-boot.log" 2>&1 || :
    if [ "$name" = new ]; then
        # #56: without a TIDAL account Engine 5.3.0 opens the Engine DJ Profile login
        # (device.enginedj.com) instead of logging in to the local gateway.
        check "new: engine-ui-guard pre left Engine a TIDAL account on a fresh /data (#56)" \
            python3 -I -c 'import json,sys; a=json.load(open(sys.argv[1])); sys.exit(json.loads(a["TIDAL"])["providerType"] != "TIDAL")' "$W/data/StreamingAccounts.json"
    elif [ "$name" = boot2 ]; then
        check "boot2: engine-ui-guard purged dirty QML cache after power cut (#140)" \
            test ! -e "$W/data/AppDataUser/AIR Music Technology/Engine/.cache/qml/powercut-truncated.qmlc" -a ! -e "$ui/qml-cache/powercut-truncated.qmlc"
        check "boot2: healthy boot before power cut did not trigger safe-mode (#140)" \
            bash -c "test ! -e '$ui/safe-mode' && test \"\$(cat '$ui/boot-count')\" = 1"
        check "boot2: running-sentinel re-armed for second boot (#140)" test -e "$ui/running-sentinel"
    fi
    if [ "$name" = old ]; then
        in_root "${engine_env[@]}" /usr/Engine/Scripts/engine "$PRODUCT" > "$W/$name-engine.log" 2>&1 & pid[engine]=$!
    else
        in_root "${engine_env[@]}" $N_ETC/engine-ui-guard service /usr/Engine/Scripts/engine "$PRODUCT" > "$W/$name-engine.log" 2>&1 & pid[engine]=$!
    fi
    check "$name: stream-sync listens on :8080" wait_for 120 curl -sf -o /dev/null http://127.0.0.1:8080$N_API/ui
    check "$name: UI hook loaded the $LANG_PACK pack" wait_for "$ENGINE_START" grep -aq "packs/$LANG_PACK: [0-9]* files" "$W/$name-engine.log"
    in_root $N_ETC/engine-ui-guard post >> "$W/$name-boot.log" 2>&1 || :

    # Engine removes a stale /tmp/update-file-url while it starts: a deck owner can only
    # press Update once it is up, so the gate waits the same way before ?apply=1.
    local run_seconds=$ENGINE_SECONDS
    [ "$name" != boot2 ] || run_seconds=$BOOT2_SECONDS
    sleep "$run_seconds"
    if [ "$name" != old ]; then
        check "$name: EngineX generated private QML bytecode" \
            bash -c "find '$ui/qml-cache' -name '*.qmlc' -print -quit 2>/dev/null | grep -q ."
        check "$name: stock's shared QML cache contains no EngineX bytecode" \
            bash -c "! find '$W/data/AppDataUser/AIR Music Technology/Engine/.cache/qml' -name '*.qmlc' -print -quit 2>/dev/null | grep -q ."
    fi
    if [ "$name" = new ]; then
        local log=$W/new-engine.log files label
        check "new: render probe reported (Settings -> Services, About)" wait_for "$ENGINE_START" grep -aq 'SCPROBE done|' "$log"
        files=$(sed -n "s|.*packs/$LANG_PACK: \([0-9]*\) files.*|\1|p" "$log" | awk '{s += $1} END {print s + 0}')
        # At least, not exactly: Engine 5.3.0 registers ControlSurfaceModules (Sync.qml) twice
        # at run time and the hook replaces it in both, one line each. What rendered is checked below.
        check "new: UI hook replaced all $want pack files + the gate probe (got ${files:-0})" test "${files:-0}" -ge $((want + 1)) -a "$want" -gt 0
        # What Engine rendered, not what the hook counted: a stale .qmlc showed the stock UI
        # while the hook still logged every file.
        check "new: main UI acknowledged the current boot attempt without fallback (#140)" \
            wait_for "$ENGINE_START" bash -c 'test -s "$1/boot-ready" && cmp -s "$1/boot-token" "$1/boot-ready" && test ! -e "$1/safe-mode"' sh "$ui"
        check "new: render probe ran without errors" bash -c "! grep -aq 'SCPROBE error|' '$log'"
        check "new: boot splash unlocked and dismissed (#140)" grep -aqF 'SCPROBE splash|0|1|' "$log"
        check "new: Source Demo Tracks and Sampler Content connect without freeze" grep -aqF 'SCPROBE demosource|1|1|' "$log"
        check "new: TrackList artwork has a synchronous placeholder" grep -aqF 'SCPROBE trackart|1|1|' "$log"
        label=$(grep -ao 'SCPROBE entry|[^|]*|Deezer|1|' "$log" | head -1 | cut -d'|' -f2) || :
        check "new: Settings -> Services -> Streaming shows the pack's Deezer row" test -n "$label"
        check "new: Streaming shows SoundCloud once (stock row hidden)" test "$(grep -acF "SCPROBE entry|$label|SoundCloud|1|" "$log")" -eq 1
        check "new: Streaming shows Beatport once (stock row hidden)" test "$(grep -acF "SCPROBE entry|$label|Beatport|1|" "$log")" -eq 1
        check "new: Streaming hides stock Tidal" bash -c "! grep -aqF 'SCPROBE entry|$label|Tidal|1|' '$log'"
        check "new: About shows EngineX OS $NEWV" grep -aqF "SCPROBE version|EngineX OS $NEWV " "$log"
        check "new: Settings -> Services has the Live Stream entry (#50)" grep -aqF 'SCPROBE tile|ControlCenter_LiveStream|1|' "$log"
        check "new: Control Center has the waveform style tile (#45)" grep -aqF 'SCPROBE tile|ControlCenter_WaveformStyle|1|' "$log"
        if [ "$PRODUCT" = JP07 ] || [ "$PRODUCT" = JP08 ] || [ "$PRODUCT" = JP13 ] || [ "$PRODUCT" = JP14 ]; then
            check "new: Control Center hides Fader Echo tiles on standalone player $PRODUCT (#52)" bash -c "grep -aqF 'SCPROBE tile|ControlCenter_UpfaderEcho|0|' '$log' && grep -aqF 'SCPROBE tile|ControlCenter_StockFaderEcho|0|' '$log'"
        else
            check "new: Control Center uses stock Fader Echo tile without duplicate on console $PRODUCT (#52)" bash -c "grep -aqF 'SCPROBE tile|ControlCenter_StockFaderEcho|1|' '$log' && grep -aqF 'SCPROBE tile|ControlCenter_UpfaderEcho|0|' '$log'"
        fi
        check "new: Control Center fills uiContainer at UI Scale 75 % (root.transformed, not defaultScreenSize)" grep -aq 'SCPROBE ccsize|75|[0-9x]*|[0-9x]*|1|' "$log"
        check "$name: stock Engine Lighting defaults off on toggleable hardware" grep -aq 'SCPROBE lighting|1|0|\|SCPROBE lighting|0|1|' "$log"
        check "new: auto-analyze preference retained, automatic submission unavailable (#55)" grep -aqF 'SCPROBE analyze|boolean|false|' "$log"
        case $PRODUCT in
        JP07|JP08|JP13|JP14) check "new: player $PRODUCT has no recorder (#206 sites not applied)" grep -aqF 'SCPROBE recstream|none|0|' "$log" ;;
        *) check "new: recording active + streaming selection: loads, no record block/abort (#206)" grep -aqF 'SCPROBE recstream|1|1|1|0|0|' "$log" ;;
        esac
        # Color FX on the channel knobs patches SweepFxControl's vtable slot 4 (install_cfx_scope): a base change that
        # breaks its slot or prologue check is silent otherwise (the install logs one line and the UI row stays hidden).
        case $PRODUCT in
        JP07|JP08|JP13|JP14) check "new: player $PRODUCT has no Color FX channel knobs (no Sweep FX)" bash -c "! grep -aqF 'engine-ui-hook: Color FX channel knobs installed' '$log'" ;;
        *) check "new: Color FX channel knobs installed on console $PRODUCT (SweepFxControl slot patch)" grep -aqF 'engine-ui-hook: Color FX channel knobs installed' "$log" ;;
        esac
        note "new: render probe: $(grep -ao 'SCPROBE [a-z]*|.*|' "$log" | grep -v 'SCPROBE done' | tr '\n' ' ')"
        check "new: Engine build matched (Engine $BASE)" grep -aq "engine-ui-hook: Engine $BASE" "$log"
        check "new: $EXPECT_APPLIED Engine patches applied (TidalAPI gateway, Stems, getConfig...)" \
            test "$(grep -ac 'engine-ui-hook: applied 0x' "$log")" -eq "$EXPECT_APPLIED"
        check "new: $EXPECT_DSP DSP guards installed" grep -aq "engine-ui-hook: $EXPECT_DSP DSP guards/transitions installed" "$log"
        check "new: SQLite hooks installed" grep -aq 'engine-ui-hook: SQLite open/open_v2 hooks installed' "$log"
        check "new: no QML load errors" bash -c "! grep -aE 'Type [A-Za-z_][A-Za-z0-9_]* unavailable|PropertyChanges does not support creating|state-specific objects|is not a type|is not installed|Cannot assign to non-existent|Expected token|Syntax error|QQmlComponent: Component is not ready|failed to load component|possible QQuickItem::polish\\(\\)|called polish\\(\\) inside updatePolish' '$log'"
        check "new: no Engine crash" bash -c "! grep -aE 'Crash with|Unknown exit code' '$log'"
        for v in "${!pid[@]}"; do check "new: $v still running after ${ENGINE_SECONDS}s" kill -0 "${pid[$v]}"; done
        # Fields 41/19 are policy/nice: fair background work must retain progress.
        check "new: OfflineAnalyzer uses SCHED_OTHER and nice 10 (#55)" bash -c "chroot '$R' /bin/sh -c 'cat /proc/[0-9]*/stat 2>/dev/null' | awk '\$2 == \"(OfflineAnalyzer)\" { n++; if (\$41 != 0 || \$19 != 10) bad = 1 } END { exit !(n && !bad) }'"
        check "new: edisksd starts with the hook preloaded (LD_BIND_NOW)" bash -c "grep -aq 'Loaded configuration' '$W/new-edisksd.log' && ! grep -aiE 'symbol lookup error|undefined symbol|cannot open shared object|cannot be preloaded' '$W/new-edisksd.log'"
        curl -sf http://127.0.0.1:8080$N_API/ui > "$W/new-ui.json" || :
        check "new: GET $N_API/ui reports $NEWV" json "$W/new-ui.json" "j.get('version') == '$NEWV'"
        check "new: retired API namespace returns 404" test "$(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:8080${legacy_api}/ui)" = 404
        check "new: no compatibility data link" test ! -e "$W${legacy_data}" -a ! -L "$W${legacy_data}"
        curl -sf -X POST "http://127.0.0.1:8080$N_API/ui?upfaderEcho=1" > "$W/new-ui-echo.json" || :
        check "new: POST $N_API/ui?upfaderEcho=1 returns upfaderEcho: true" json "$W/new-ui-echo.json" "j.get('upfaderEcho') is True"
        curl -sf -X POST http://127.0.0.1:8080/au/oauth2/token > "$W/new-token.json" || :
        check "new: POST /au/oauth2/token (TIDAL gateway)" json "$W/new-token.json" "j.get('access_token')"
        check "new: Beatport is one of the deck's sources" json "$W/new-ui.json" "'beatport' in j.get('sources', [])"
        curl -sf -X POST "http://127.0.0.1:8080$N_API/login?provider=beatport" > "$W/new-beatport-login.json" || :
        check "new: Beatport login flow starts" json "$W/new-beatport-login.json" "j.get('provider') == 'beatport' and '/m/beatport?t=' in j.get('target', '')"
        local phone
        phone=$(python3 -I -c 'import json,sys,urllib.parse as u; p=u.urlsplit(json.load(open(sys.argv[1]))["target"]); print(p.path + "?" + p.query)' "$W/new-beatport-login.json" 2>/dev/null || :)
        check "new: Beatport phone login page" bash -c "curl -sf 'http://127.0.0.1:8080$phone' | grep -q 'Beatport'"
        check "new: UI pack carries the Beatport source" grep -rqs 'id: "beatport"' "$W/data/enginex/ui/packs/$LANG_PACK"
        check "new: single 3-in-1 stream-sync daemon running (0 standalone rb-bridge/deemixd)" check_single_resident_suite "$R"
        curl -sf http://127.0.0.1:6595/healthz > "$W/new-deemixd.json" || :
        check "new: embedded deemixd /healthz" json "$W/new-deemixd.json" "j.get('ok') is True"
        check "new: Pro DJ Link UDP 50000-50002 closed when prolink_share=0" test -z "$(prolink_udp_ports "$R")"
        curl -sf -X POST "http://127.0.0.1:8080$N_API/prolink?share=1" > "$W/new-prolink-on.json" || :
        check "new: embedded Pro DJ Link opens UDP 50000 and 50002 when prolink_share=1" wait_for 10 prolink_udp_50000_50002 "$R"
        printf '{"devices":[{"number":4,"name":"Stale Gate"}]}\n' > "$R/tmp/enginex-prolink.json"
        curl -sf -X POST "http://127.0.0.1:8080$N_API/prolink?share=0" > "$W/new-prolink-off.json" || :
        check "new: embedded Pro DJ Link closes UDP 50000-50002 and cleans stale snapshot on prolink_share=0" wait_for 10 prolink_udp_closed_and_clean "$R"
        curl -sf -X POST -d '{"number":1,"name":"CDJ-3000","track_id":77,"bpm":128.0,"playing":true,"title":"Prolink Gate"}' http://127.0.0.1:8080$N_API/prolink > "$W/new-prolink.json" || :
        check "new: Pro DJ Link loopback API syncs CDJ-3000 to Deck 3 (#51)" json "$W/new-prolink.json" "j.get('enabled') is True and j.get('decks', {}).get('3', {}).get('title') == 'Prolink Gate'"
        curl -sf -X POST "http://127.0.0.1:8080$N_API/broadcast/metadata?artist=Denon&title=Prime" > "$W/new-broadcast.json" || :
        check "new: Icecast/Shoutcast broadcast API updates live track metadata (#50)" json "$W/new-broadcast.json" "j.get('currentTrack') == 'Denon - Prime'"
        cp "$W/bin/stems-probe" "$R/tmp/stems-probe"
        check "new: Stems handshake and render (stems-probe -> stems-processor)" \
            timeout 600 chroot "$R" /usr/bin/env -i PATH=$PATH_DECK HOME=/tmp /tmp/stems-probe -seconds 3 /usr/local/bin/stems-processor
        cp -a "$W/usb" "$R/tmp/usb"
        check "new: rb-bridge converts a Rekordbox export" in_root /usr/local/bin/rb-bridge --mount-path /tmp/usb
        check "new: Engine Library written with tracks" python3 -I -c 'import sqlite3,sys; sys.exit(0 if sqlite3.connect(sys.argv[1]).execute("select count(*) from Track").fetchone()[0] > 0 else 1)' "$R/tmp/usb/Engine Library/Database2/m.db"
        check "new: fsck.hfsplus runs" bash -c "chroot '$R' /usr/sbin/fsck.hfsplus 2>&1 | grep -qi usage"
        check "new: UI-ready cleared the crash count while Engine stayed up (#140)" \
            bash -c 'test ! -e "$1/boot-count" && cmp -s "$1/boot-token" "$1/boot-ready"' sh "$ui"
        check "new: running-sentinel armed before power cut (#140)" test -e "$ui/running-sentinel"
        cp "$R/tmp/gate-shim.log" "$W/new-shim.log" 2>/dev/null || :
        : > "$W/new-powercut.ready"
        sleep 300
        return
    elif [ "$name" = boot2 ]; then
        local log=$W/boot2-engine.log files label
        check "boot2: render probe reported (Settings -> Services, About)" wait_for "$ENGINE_START" grep -aq 'SCPROBE done|' "$log"
        check "boot2: main UI acknowledged the current boot attempt without fallback (#140)" \
            wait_for "$ENGINE_START" bash -c 'test -s "$1/boot-ready" && cmp -s "$1/boot-token" "$1/boot-ready" && test ! -e "$1/safe-mode"' sh "$ui"
        files=$(sed -n "s|.*packs/$LANG_PACK: \([0-9]*\) files.*|\1|p" "$log" | awk '{s += $1} END {print s + 0}')
        check "boot2: UI hook replaced all $want pack files + the gate probe (got ${files:-0})" test "${files:-0}" -ge $((want + 1)) -a "$want" -gt 0
        check "boot2: render probe ran without errors" bash -c "! grep -aq 'SCPROBE error|' '$log'"
        check "boot2: stock Engine Lighting defaults off on toggleable hardware" grep -aq 'SCPROBE lighting|1|0|\|SCPROBE lighting|0|1|' "$log"
        check "boot2: boot splash unlocked and dismissed (#140)" grep -aqF 'SCPROBE splash|0|1|' "$log"
        check "boot2: Source Demo Tracks and Sampler Content connect without freeze" grep -aqF 'SCPROBE demosource|1|1|' "$log"
        check "boot2: TrackList artwork has a synchronous placeholder" grep -aqF 'SCPROBE trackart|1|1|' "$log"
        label=$(grep -ao 'SCPROBE entry|[^|]*|Deezer|1|' "$log" | head -1 | cut -d'|' -f2) || :
        check "boot2: Settings -> Services -> Streaming shows the pack's Deezer row" test -n "$label"
        check "boot2: About shows EngineX OS $NEWV" grep -aqF "SCPROBE version|EngineX OS $NEWV " "$log"
        check "boot2: Engine build matched (Engine $BASE)" grep -aq "engine-ui-hook: Engine $BASE" "$log"
        check "boot2: $EXPECT_APPLIED Engine patches applied" \
            test "$(grep -ac 'engine-ui-hook: applied 0x' "$log")" -eq "$EXPECT_APPLIED"
        check "boot2: $EXPECT_DSP DSP guards installed" grep -aq "engine-ui-hook: $EXPECT_DSP DSP guards/transitions installed" "$log"
        check "boot2: SQLite hooks installed" grep -aq 'engine-ui-hook: SQLite open/open_v2 hooks installed' "$log"
        check "boot2: no QML load errors" bash -c "! grep -aE 'Type [A-Za-z_][A-Za-z0-9_]* unavailable|PropertyChanges does not support creating|state-specific objects|is not a type|is not installed|Cannot assign to non-existent|Expected token|Syntax error|QQmlComponent: Component is not ready|failed to load component|possible QQuickItem::polish\\(\\)|called polish\\(\\) inside updatePolish' '$log'"
        check "boot2: no Engine crash" bash -c "! grep -aE 'Crash with|Unknown exit code' '$log'"
        for v in "${!pid[@]}"; do check "boot2: $v still running after ${BOOT2_SECONDS}s" kill -0 "${pid[$v]}"; done
        check "boot2: UI-ready cleared the crash count (#140)" \
            bash -c 'test ! -e "$1/boot-count" && cmp -s "$1/boot-token" "$1/boot-ready"' sh "$ui"
        curl -sf http://127.0.0.1:8080$N_API/ui > "$W/boot2-ui.json" || :
        check "boot2: GET $N_API/ui reports $NEWV and persisted upfaderEcho" \
            json "$W/boot2-ui.json" "j.get('version') == '$NEWV' and j.get('upfaderEcho') is True"
        check "boot2: single 3-in-1 stream-sync daemon running (0 standalone rb-bridge/deemixd)" check_single_resident_suite "$R"
        check "boot2: Pro DJ Link UDP 50000-50002 closed when prolink_share=0" test -z "$(prolink_udp_ports "$R")"
        curl -sf http://127.0.0.1:6595/healthz > "$W/boot2-deemixd.json" || :
        check "boot2: embedded deemixd /healthz" json "$W/boot2-deemixd.json" "j.get('ok') is True"
    fi
    if [ "$name" != old ]; then
        # This image must not be offered the release it was built for (a same-version
        # re-release has the tag v<version>-rN, which is newer than <version> alone).
        # Another repository name is another cache entry; the mock answers it with that release.
        echo 'github_repo=Cd1s/EngineX-OS-installed' >> "$W/data/enginex/ui/settings.conf"
        curl -sf http://127.0.0.1:8080$N_API/update > "$W/$name-update-installed.json" || :
        sed -i '/^github_repo=Cd1s\/EngineX-OS-installed$/d' "$W/data/enginex/ui/settings.conf"
        check "$name: the installed release $RELTAG is not offered again" json "$W/$name-update-installed.json" \
            "j.get('currentVersion') == '$NEWV' and j.get('latestVersion') == '$RELTAG' and j.get('updateAvailable') is False"
    fi
    # The online update, exactly as Settings -> Update does it.
    local cur=$OLDV tag=$RELTAG asset
    [ "$name" = old ] || { cur=$NEWV; tag=v$NEXTV; }
    asset=$(cat "$W/mock/asset-$name")
    curl -sf http://127.0.0.1:8080$N_API/update > "$W/$name-update.json" || :
    check "$name: $N_API/update offers $tag over $cur" json "$W/$name-update.json" \
        "j.get('currentVersion') == '$cur' and j.get('latestVersion') == '$tag' and j.get('updateAvailable') is True and j.get('downloadUrl') == 'https://github.com/Cd1s/EngineX-OS/releases/download/$tag/$asset'"
    check "$name: Engine still running before the update" bash -c "! grep -aqE 'Crash with|SOFT RESET' '$W/$name-engine.log'"
    if [ "$name" = boot2 ]; then
        # Releases the deck must refuse, each a mock release of its own (#239). The online update runs in
        # the old phase and, for the new image, here: the new phase ends in the power cut before it.
        refusal unsigned 'update refused: this release is not signed'
        refusal badsig 'update refused: the release signature is not valid'
        refusal edited 'update refused: the release signature is not valid'
        refusal tampered 'update refused: the file does not match the signed checksum'
        refusal r3 'update refused: the signature is for a different release'
        rm -f "$W/mock/corrupt-Update.img"
        curl -sf http://127.0.0.1:8080$N_API/update > "$W/$name-update.json" || :
        check "$name: after the refusals the signed $tag is offered again" json "$W/$name-update.json" \
            "j.get('latestVersion') == '$tag' and j.get('updateAvailable') is True"
    fi
    : > "$R/tmp/gate-shim.log"
    : > "$R/tmp/gate-az01.log"
    curl -sf "http://127.0.0.1:8080$N_API/update?apply=1" > "$W/$name-apply.json" || :
    if [ "$legacy_ota" = 1 ]; then
        check "$name: Engine quit with UpdateFromUrl" wait_for 120 grep -aq "Starting update from url: https://github.com/Cd1s/EngineX-OS/releases/download/$tag/" "$W/$name-engine.log"
        check "$name: the engine script handed the URL to the updater" wait_for 60 grep -qF "SHIM /usr/bin/planck-remote-screen --update https://github.com/Cd1s/EngineX-OS/releases/download/$tag/$asset" "$R/tmp/gate-shim.log"
        # libaz01-prog only starts "Applying" after the image verified; flashing itself
        # needs the deck's eMMC (the sandbox has none) and is checked on a real deck.
        wait_for "$UPDATE_TIMEOUT" grep -q '^rc=' "$R/tmp/gate-az01.log" || :
        check "$name: az01-update downloaded and verified the image" \
            grep -aq "Applying https://github.com/Cd1s/EngineX-OS/releases/download/$tag/$asset" "$R/tmp/gate-az01.log"
    else
        # From 5.3.0.5 the deck verifies the signature, downloads the file itself, compares its
        # SHA-256 with the signed list and only then runs az01-update on the staged copy (#239).
        # The previous release takes this path too once it is a 5.3.0.5 or later.
        check "$name: the signed update was verified, downloaded and handed to az01-update --file" \
            wait_for "$UPDATE_TIMEOUT" grep -qF "SHIM az01-update --file /data/az01-update.img" "$R/tmp/gate-shim.log"
        check "$name: the engine was not told to quit for the stock updater (no UpdateFromUrl)" \
            bash -c "! grep -aq 'Starting update from url' '$W/$name-engine.log' && ! grep -q 'planck-remote-screen' '$R/tmp/gate-shim.log'"
        check "$name: the staged image is the signed one" test "$(sha256sum < "$W/data/az01-update.img" | cut -d' ' -f1)" = "$IMG_SHA"
        wait_for "$UPDATE_TIMEOUT" grep -q '^rc=' "$R/tmp/gate-az01.log" || :
        # az01-update --file prints nothing while it verifies; on a good image it stops only at the step the
        # sandbox cannot do (no eMMC: "unsupported operation"), on a damaged one it says "file corrupt".
        check "$name: az01-update accepted the staged image (it stops only at the missing eMMC)" \
            bash -c "grep -aq 'unsupported operation' '$R/tmp/gate-az01.log' && ! grep -aq 'file corrupt' '$R/tmp/gate-az01.log'"
    fi
    check "$name: no download, signature or compatibility error" \
        bash -c "! grep -aiE 'verification failed|not compatible|no valid signature|download error|failed to download' '$R/tmp/gate-az01.log'"
    note "$name: sandbox apply step: $(grep -a 'failed to update\|^rc=' "$R/tmp/gate-az01.log" | tr '\n' ' ')"
    if [ "$name" = old ]; then
        # Control: the same download + verify path must reject the image with one byte flipped.
        cp "$R/tmp/gate-az01.log" "$W/old-az01.log"
        : > "$R/tmp/gate-az01.log"
        ln -sf "$W/mock/corrupt-Update.img" "$W/mock/assets/$tag/gate-corrupt-Update.img"
        in_root /usr/sbin/az01-update --net "https://github.com/Cd1s/EngineX-OS/releases/download/$tag/gate-corrupt-Update.img" > /dev/null 2>&1 || :
        check "old: a one-byte corrupted image is rejected before Applying" bash -c "grep -aq Verifying '$R/tmp/gate-az01.log' && ! grep -aq Applying '$R/tmp/gate-az01.log'"
        note "old: corrupted image: $(tr '\r' '\n' < "$R/tmp/gate-az01.log" | grep -av '^Downloading' | tr '\n' ' ')"
        rm -f "$W/mock/assets/$tag/gate-corrupt-Update.img"
        cp "$R/tmp/gate-az01.log" "$W/old-corrupt-az01.log"
        cp "$W/old-az01.log" "$R/tmp/gate-az01.log"
    elif [ "$name" = boot2 ]; then
        in_root SERVICE_RESULT=success $N_ETC/engine-ui-guard stop >> "$W/boot2-boot.log" 2>&1 || :
        check "boot2: clean stop clears running-sentinel (#140)" test ! -e "$ui/running-sentinel"
    fi
    cp "$R/tmp/gate-shim.log" "$W/$name-shim.log" 2>/dev/null || :
    cp "$R/tmp/gate-az01.log" "$W/$name-az01.log" 2>/dev/null || :
    [ "$name" != old ] || cp "$D/ssh_host_ed25519_key.pub" "$W/old-hostkey.pub"
    # The update ramdisk consumes the staged image; the next boot never sees it.
    rm -f "$W/data/az01-update.img" "$W/data/az01-update.img.url"
}

# --- inner: private mount + network namespace around all three phases ---
inner() {
    check "sandbox: CAP_SYS_TIME dropped" python3 -I -c 'import re; s=open("/proc/self/status").read(); m={k:int(v,16) for k,v in re.findall(r"^(Cap(?:Inh|Prm|Eff|Bnd)):\s*([0-9a-f]+)", s, re.M)}; assert len(m)==4 and all(((v>>25)&1)==0 for v in m.values())'
    mount --make-rprivate /
    ip link set lo up
    mkdir -p "$W/old" "$W/new" "$W/data"
    mount -o loop "$W/old-img/rootfs.ext2" "$W/old"
    mount -o loop "$W/new-img/rootfs.ext2" "$W/new"
    python3 -I "$W/mock/server.py" "$W/mock" "$W/tls/leaf.pem" "$W/tls/leaf.key" 2> "$W/mock.log" &
    # shellcheck disable=SC2064
    trap "kill $! 2>/dev/null" EXIT  # the netns and loop mounts go when the last process does
    wait_for 30 curl -sf --cacert "$W/tls/ca.pem" --resolve api.github.com:443:127.0.0.1 \
        https://api.github.com/repos/Cd1s/EngineX-OS/releases/latest -o /dev/null || { fail "TLS GitHub mock"; return; }

    local R=$W/new interp f
    names "$R"
    check "image: $N_ETC/version.txt is $NEWV" grep -qx "$NEWV" "$R$N_ETC/version.txt"
    check "image: $N_ETC/release-tag is $RELTAG" grep -qx "$RELTAG" "$R$N_ETC/release-tag"
    check "image: hfsplusx.ko at the LoadPin path, built for the image's kernel" sh "$REPO/tools/az01-packer/check-hfsplusx.sh" "$W/new-img/rootfs.ext2"
    check "image: static armhf /usr/bin/apfs-fuse for read-only APFS sticks" bash -c "[ -x '$R/usr/bin/apfs-fuse' ] && readelf -h '$R/usr/bin/apfs-fuse' | grep -Eq 'Class:[[:space:]]+ELF32' && readelf -h '$R/usr/bin/apfs-fuse' | grep -q 'Machine:.*ARM' && ! readelf -l '$R/usr/bin/apfs-fuse' | grep -q INTERP"
    if [ "$N_ETC" = /etc/enginex ]; then # #234: what an older installer or gate reads, and the names it enables
        # Match unit names only: ls of several dirs prints their paths, and a /var/tmp/enginex-gate-* work dir matched.
        check "image: no unit under the old project name is enabled" bash -c "! find '$R/usr/lib/systemd/system/multi-user.target.wants' '$R/etc/systemd/system/multi-user.target.wants' '$R/usr/lib/systemd/system/enginex.target.wants' -mindepth 1 -maxdepth 1 -name '*$legacy_unit*' 2>/dev/null | grep -q ."
    fi
    if python3 -I "$REPO/tools/az01-packer/rootfs_audit.py" "$R" --overlay "$REPO/rootfs-overlay" \
        $(for c in $SUITE_CMDS; do printf -- '--require-cmd %s ' "$c"; done) > "$W/audit.txt" 2>&1
    then pass "image: unit/command/tool audit ($(tail -1 "$W/audit.txt"))"
    else fail "image: unit/command/tool audit, see audit.txt"; grep '^FAIL' "$W/audit.txt" || :; fi
    # The host's own systemd resolves the same transactions (it printed
    # "Unit var.mount not found" for the first 5.3.0.1 build).
    local units='' u
    for u in $(cd "$REPO/rootfs-overlay/etc/systemd/system" && ls -d *.service *.target *.d) $(cd "$R/usr/lib/systemd/system" && ls $N_PACKER); do
        u=${u%.d}; u=${u/@./@gate.}
        [ -e "$R/usr/lib/systemd/system/${u/@gate./@.}" ] || [ -e "$R/etc/systemd/system/${u/@gate./@.}" ] && units="$units $u"
    done
    # shellcheck disable=SC2086
    systemd-analyze verify --root="$R" --man=no $units > "$W/systemd-verify.txt" 2>&1 || :
    check "image: systemd-analyze verify of $(echo $units | wc -w) units is clean" test ! -s "$W/systemd-verify.txt"
    interp=$(readelf -l "$R/usr/sbin/az01-update" | sed -n 's/.*interpreter: \(.*\)]/\1/p')
    local rc
    while IFS= read -r f; do
        rc=0; elf_loader_audit "$R" "$interp" "$f" > "$W/ldd.txt" 2>&1 || rc=$?
        case $rc in
            0) pass "image: libraries of $f" ;;
            1) fail "image: libraries of $f"; cat "$W/ldd.txt" ;;
        esac
    done < <(cd "$REPO/rootfs-overlay" && find . -type f | sed 's|^\.||'; echo /usr/sbin/fsck.hfsplus; echo /usr/local/lib/enginex/enginex-aacenc)
    # The live stream's Shoutcast mode: build-release.sh adds the encoder front end; it must be there
    # and open the AAC encoder of this image's own libavcodec (review of the SHOUTcast mode, finding 2).
    check "image: enginex-aacenc opens the stock AAC encoder" chroot "$R" /usr/local/lib/enginex/enginex-aacenc --check
    gen2_aacenc_audit
    check "image: engine script no longer forces 100 Mbps" bash -c "! grep -Eq 'az01-ethernet-speed[[:space:]]+100([^0-9]|\$)' '$R/usr/Engine/Scripts/engine'"
    for f in "$R"/usr/Engine/Scripts/*.sh "$R/usr/Engine/Scripts/engine" "$R/usr/Engine/Scripts/runengine"; do
        check "image: sh -n ${f#"$R"}" chroot "$R" /bin/sh -n "${f#"$R"}"
    done

    unshare -m -p -f --kill-child "$SELF" --phase old || fail "old phase aborted"
    cp "$W/mock/release-new.json" "$W/mock/release.json"
    unshare -m -p -f --kill-child "$SELF" --phase new &
    local new_ns=$!
    while kill -0 "$new_ns" 2>/dev/null && [ ! -e "$W/new-powercut.ready" ]; do sleep 1; done
    if [ -e "$W/new-powercut.ready" ]; then
        kill -KILL "$new_ns" 2>/dev/null || :
        wait "$new_ns" 2>/dev/null || :
        pass "powercut: hard SIGKILL of running new namespace (no clean stop)"
    else
        wait "$new_ns" || fail "new phase aborted before power cut"
    fi
    check "powercut: running-sentinel survived unclean power cut (#140)" test -e "$W/data/enginex/ui/running-sentinel"
    mkdir -p "$W/data/AppDataUser/AIR Music Technology/Engine/.cache/qml" "$W/data/enginex/ui/qml-cache"
    printf 'truncated-qmlc' > "$W/data/AppDataUser/AIR Music Technology/Engine/.cache/qml/powercut-truncated.qmlc"
    printf 'truncated-qmlc' > "$W/data/enginex/ui/qml-cache/powercut-truncated.qmlc"
    unshare -m -p -f --kill-child "$SELF" --phase boot2 || fail "boot2 phase aborted"
}

case ${1:-} in
--inner) inner; exit 0 ;;
--phase) phase "$2"; exit 0 ;;
esac

[ $# -ge 3 ] || { sed -n '2,4p' "$SELF" >&2; exit 2; }
[ "$(id -u)" = 0 ] || { echo "run as root on the build host" >&2; exit 2; }
# A registered qemu-arm handler wins over native execution, so only its absence means native.
QEMU_INTERP=
if grep -qs '^enabled' /proc/sys/fs/binfmt_misc/qemu-arm; then
    grep -qs '^flags:.*F' /proc/sys/fs/binfmt_misc/qemu-arm || { echo "qemu-arm binfmt needs the F flag" >&2; exit 2; }
    QEMU_INTERP=$(sed -n 's/^interpreter //p' /proc/sys/fs/binfmt_misc/qemu-arm)
else
    case $(uname -m) in aarch64|arm*) ;; *) echo "needs an ARM host or qemu-arm binfmt with the F flag" >&2; exit 2 ;; esac
fi
for t in python3 openssl curl unshare chroot ip readelf realpath systemd-analyze setpriv xz sha256sum; do command -v $t >/dev/null || { echo "missing $t" >&2; exit 2; }; done
OLD_IMG=$(realpath "$1"); NEW_IMG=$(realpath "$2"); NEWV=$3
W=$(realpath -m "${4:-$(mktemp -d /var/tmp/enginex-gate.XXXXXX)}")
[ ! -e "$W/results.txt" ] || { echo "$W was used before; give a new work dir" >&2; exit 2; }
NEW_NAME=$(basename "$NEW_IMG"); OLD_NAME=$(basename "$OLD_IMG")
[[ $NEW_NAME =~ ^([A-Z0-9]+)-$NEWV-EngineX-OS-(.*)-([A-Z]{2}[0-9]{2})-Update\.img$ ]] || { echo "unexpected new image name $NEW_NAME" >&2; exit 2; }
PREFIX=${BASH_REMATCH[1]} MODEL=${BASH_REMATCH[2]} PRODUCT=${BASH_REMATCH[3]}
[[ $OLD_NAME =~ ^$PREFIX-([0-9.]+)-EngineX-OS-.*-$PRODUCT-Update\.img$ ]] || { echo "old image must be the same model: $OLD_NAME" >&2; exit 2; }
OLDV=${BASH_REMATCH[1]}
NEXTV=${NEWV%.*}.$(( ${NEWV##*.} + 1 ))
COMPAT=inmusic,$(echo "$PRODUCT" | tr 'A-Z' 'a-z')
# GATE_RELEASE_TAG: the tag of the release the new image is published under. A same-version
# re-release (old and new image both <version>) is published as v<version>-rN.
RELTAG=${GATE_RELEASE_TAG:-v$NEWV}
export W REPO OLDV NEWV NEXTV RELTAG PREFIX PRODUCT COMPAT QEMU_INTERP NEW_IMG
# Stock second-generation rootfs for the bundle encoder audit (gen2_aacenc_audit).
ENGINEX_LAB=${ENGINEX_LAB:-$legacy_lab}
export GATE_GEN2_ROOTFS=${GATE_GEN2_ROOTFS:-$ENGINEX_LAB/sclive4-rea61-followup/rootfs}
export GATE_AZ04_ROOTFS=${GATE_AZ04_ROOTFS:-$ENGINEX_LAB/systemone-analysis/rootfs}
export LANG_PACK=${GATE_LANG:-zh-Hans} ENGINE_START=${GATE_ENGINE_START:-300} ENGINE_SECONDS=${GATE_ENGINE_SECONDS:-90}
export BOOT2_SECONDS=${GATE_BOOT2_SECONDS:-30}
# #206: all-in-ones also get the 8 recording-with-streaming sites; players (no recorder) do not.
# #207: and the Reverb decay site (players have no FX units).
# #336 S17: +2 InstantDouble remote TrackLength edits on all models.
# #381: Mixstream Pro MainFxCollection (all 26 Beat FX) edit is strictly board-gated to NH08/NH08S/NH10.
case $PRODUCT in JP07|JP08|JP13|JP14) applied=22 ;; NH08) applied=32 ;; *) applied=31 ;; esac
export UPDATE_TIMEOUT=${GATE_UPDATE_TIMEOUT:-900} EXPECT_APPLIED=${GATE_EXPECT_APPLIED:-$applied} EXPECT_DSP=${GATE_EXPECT_DSP:-21}
mkdir -p "$W/bin" "$W/tls" "$W/mock/assets"
: > "$W/results.txt"
echo "gate: $OLD_NAME -> $NEW_NAME as $RELTAG (next $NEXTV), work $W"

for side in old new; do
    img=$OLD_IMG; [ $side = old ] || img=$NEW_IMG
    python3 -I "$REPO/tools/az01-packer/az01_packer.py" unpack "$img" --output "$W/$side-img" > "$W/$side-unpack.json"
    check "$side image unpacks and verifies" json "$W/$side-unpack.json" "j.get('verified') is True"
done
export BASE=$(cut -d. -f1-3 <<< "$NEWV")  # the official Engine the image is built on, as the UI hook names it (5.3.0 for 5.3.0.1.1)
# Tools the suite runs directly; the installer and shared Samba fixture are separate binaries, and *_darwin.go and
# *_windows.go files are built only for another OS (a Mac renderer's vm_stat), never into the deck's Linux suite.
SUITE_CMDS=$(cd "$REPO" && grep -rhoE 'exec\.Command(Context)?\((ctx, )?"[^"]+"' --include='*.go' --exclude='*_test.go' --exclude='*_darwin.go' --exclude='*_windows.go' --exclude-dir=enginex-installer --exclude-dir=testsmb cmd internal pkg | sed -E 's/.*"([^"]+)"$/\1/' | sort -u | tr '\n' ' ')
export SUITE_CMDS

# Host-side helpers: an armhf stems-probe, the Rekordbox fixture, and the internal Engine library.
[ -r /etc/profile.d/buildtools.sh ] && . /etc/profile.d/buildtools.sh
(cd "$REPO" && GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -trimpath -o "$W/bin/stems-probe" ./cmd/stems-probe)
(cd "$REPO" && ENGINEX_GATE_EXPORT=$W/usb go test -count=1 -run '^TestGateExport$' ./internal/testfixture >/dev/null)
(cd "$REPO" && ENGINEX_GATE_LIBRARY=$W/drive go test -count=1 -run '^TestGateLibrary$' ./internal/testlibrary >/dev/null)

# A throwaway CA for the GitHub mock; only the sandboxes trust it.
(cd "$W/tls" &&
 openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=enginex-gate-ca -keyout ca.key -out ca.pem \
     -addext basicConstraints=critical,CA:true -addext keyUsage=critical,keyCertSign,cRLSign 2>/dev/null &&
 openssl req -newkey rsa:2048 -nodes -subj /CN=github.com -keyout leaf.key -out leaf.csr 2>/dev/null &&
 printf 'subjectAltName=DNS:github.com,DNS:api.github.com\nextendedKeyUsage=serverAuth\n' > leaf.ext &&
 openssl x509 -req -in leaf.csr -CA ca.pem -CAkey ca.key -CAcreateserial -days 2 -out leaf.pem -extfile leaf.ext 2>/dev/null)
printf '127.0.0.1 localhost\n127.0.0.1 api.github.com github.com\n' > "$W/hosts"
# Throwaway release keys (#239): the first signs the mock releases, the second is "someone else".
mkdir -p "$W/signing"
(umask 077; openssl genpkey -algorithm ed25519 -out "$W/signing/release.key" 2>/dev/null; openssl genpkey -algorithm ed25519 -out "$W/signing/other.key" 2>/dev/null)
openssl pkey -in "$W/signing/release.key" -pubout -out "$W/signing/release.pub" 2>/dev/null
SIGN_BODY=$(grep -v '^-----' "$W/signing/release.pub" | tr -d '\n')
(cd "$REPO" && CGO_ENABLED=0 go build -trimpath -o "$W/bin/enginex-sign" ./cmd/enginex-sign)
if "$W/bin/enginex-sign" --list-keys > "$W/signing/embedded.txt" 2> "$W/signing/embedded.err"; then
    pass "release key: $(wc -l < "$W/signing/embedded.txt") trusted public key(s) embedded in internal/releasesig/keys.go"
else
    fail "release key: $(cat "$W/signing/embedded.err")"
fi
IMG_SHA=$(sha256sum "$NEW_IMG" | cut -d' ' -f1)
export SIGN_BODY IMG_SHA
asset_json() { printf '{"name":"%s","browser_download_url":"https://github.com/Cd1s/EngineX-OS/releases/download/%s/%s"}' "$2" "$1" "$2"; }
release() { # <file> <tag> <asset name> <image file> [unsigned|<key file>] [edit] [<tag the list is for>]: GitHub's releases/latest answer
    local d=$W/mock/assets/$2 assets key=${5:-$W/signing/release.key} listtag=${7:-$2}
    mkdir -p "$d"
    ln -sf "$4" "$d/$3"
    assets=$(asset_json "$2" "$3")
    if [ "$key" != unsigned ]; then
        # The list names the files and, like a real release's, its own tag (RELEASE-TAG.txt).
        printf '%s\n' "$listtag" > "$d/RELEASE-TAG.txt"
        { printf '%s  %s\n' "$IMG_SHA" "$3"; printf '%s  RELEASE-TAG.txt\n' "$(sha256sum < "$d/RELEASE-TAG.txt" | cut -d' ' -f1)"; } > "$d/SHA256SUMS.txt"
        printf '%s\n' "$2" > "$d/RELEASE-TAG.txt"
        ENGINEX_RELEASE_KEY=$key "$W/bin/enginex-sign" --allow-untrusted "$d/SHA256SUMS.txt" > /dev/null
        [ "${6:-}" != edit ] || printf '%s  %s\n' "$(printf x | sha256sum | cut -d' ' -f1)" extra-file.bin >> "$d/SHA256SUMS.txt"
        assets="$assets,$(asset_json "$2" SHA256SUMS.txt),$(asset_json "$2" SHA256SUMS.txt.sig),$(asset_json "$2" RELEASE-TAG.txt)"
    fi
    printf '{"tag_name":"%s","html_url":"https://github.com/Cd1s/EngineX-OS/releases/tag/%s","assets":[%s]}\n' "$2" "$2" "$assets" > "$1"
}
release "$W/mock/release-old.json" "$RELTAG" "$NEW_NAME" "$NEW_IMG"
echo "$NEW_NAME" > "$W/mock/asset-old"
cp "$W/mock/release-old.json" "$W/mock/release.json"
NEXT_NAME=$PREFIX-$NEXTV-EngineX-OS-$MODEL-$PRODUCT-Update.img
release "$W/mock/release-new.json" "v$NEXTV" "$NEXT_NAME" "$NEW_IMG"
echo "$NEXT_NAME" > "$W/mock/asset-new"
cp "$W/mock/asset-new" "$W/mock/asset-boot2"
# Releases the new image must refuse: not signed, signed by another key, list edited after
# signing, and an image with one byte changed under a correct signature.
python3 -I -c 'import shutil,sys; shutil.copyfile(sys.argv[1], sys.argv[2]); f=open(sys.argv[2], "r+b"); n=f.seek(0, 2)//2; f.seek(n); b=f.read(1); f.seek(n); f.write(bytes([b[0]^0xff]))' \
    "$NEW_IMG" "$W/mock/corrupt-Update.img"
release "$W/mock/release-unsigned.json" "v$NEXTV-unsigned" "$NEXT_NAME" "$NEW_IMG" unsigned
release "$W/mock/release-badsig.json" "v$NEXTV-badsig" "$NEXT_NAME" "$NEW_IMG" "$W/signing/other.key"
release "$W/mock/release-edited.json" "v$NEXTV-edited" "$NEXT_NAME" "$NEW_IMG" "$W/signing/release.key" edit
release "$W/mock/release-tampered.json" "v$NEXTV-tampered" "$NEXT_NAME" "$W/mock/corrupt-Update.img"
# A genuine, correctly signed list of revision r1 shown under the tag of r3 (the file names are the same).
release "$W/mock/release-r3.json" "v$NEXTV-r3" "$NEXT_NAME" "$NEW_IMG" "$W/signing/release.key" signed "v$NEXTV-r1"
cat > "$W/mock/server.py" <<'PY'
import http.server, os, re, ssl, sys
root = sys.argv[1]
class H(http.server.BaseHTTPRequestHandler):
    def reply(self, body):
        if self.path.endswith('/releases/latest'):
            # EngineX-OS-installed is the release the new image is; EngineX-OS-<x> is the mock release of scenario x.
            m = re.match(r'/repos/Cd1s/EngineX-OS(?:-([A-Za-z0-9]+))?/releases/latest', self.path)
            sfx = m.group(1) if m else None
            name = 'release.json' if sfx is None else 'release-old.json' if sfx == 'installed' else 'release-%s.json' % sfx
            if not os.path.isfile(os.path.join(root, name)):
                return self.send_error(404)
            data = open(os.path.join(root, name), 'rb').read()
            self.send_response(200); self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', str(len(data))); self.end_headers()
            if body: self.wfile.write(data)
            return
        # .../releases/download/<tag>/<file>: every mock release has a directory of its own.
        tail = self.path.split('?')[0].partition('/releases/download/')[2]
        tag, _, fname = tail.partition('/')
        path = os.path.join(root, 'assets', os.path.basename(tag), os.path.basename(fname))
        if not tail or not os.path.isfile(path):
            return self.send_error(404)
        self.send_response(200); self.send_header('Content-Type', 'application/octet-stream')
        self.send_header('Content-Length', str(os.path.getsize(path))); self.end_headers()
        if body:
            with open(path, 'rb') as f:
                while chunk := f.read(1 << 20):
                    self.wfile.write(chunk)
    def do_GET(self): self.reply(True)
    def do_HEAD(self): self.reply(False)
    def log_message(self, fmt, *args): sys.stderr.write('mock: ' + fmt % args + '\n')
srv = http.server.ThreadingHTTPServer(('127.0.0.1', 443), H)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(sys.argv[2], sys.argv[3])
srv.socket = ctx.wrap_socket(srv.socket, server_side=True)
srv.serve_forever()
PY

clock0=$(python3 -I -c 'import time; print(f"{time.time():.3f} {time.monotonic():.3f}")')
setpriv --inh-caps=-sys_time --bounding-set=-sys_time unshare -m -n --kill-child "$SELF" --inner || fail "inner namespace aborted"
clock1=$(python3 -I -c 'import time; print(f"{time.time():.3f} {time.monotonic():.3f}")')
check "sandbox: host CLOCK_REALTIME undisturbed (<= 2 s drift vs monotonic)" python3 -I -c 'import sys; w0,m0=map(float,sys.argv[1].split()); w1,m1=map(float,sys.argv[2].split()); sys.exit(0 if abs((w1-w0)-(m1-m0)) <= 2.0 else 1)' "$clock0" "$clock1"
n=$(grep -c '^FAIL' "$W/results.txt" || :)
echo "gate: $(grep -c '^PASS' "$W/results.txt") PASS, $n FAIL ($W/results.txt)"
[ "$n" = 0 ]
