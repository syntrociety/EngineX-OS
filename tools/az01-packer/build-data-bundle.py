#!/usr/bin/env python3
"""Pack the EngineX OS user-space suite into a /data bundle (#61).

Devices whose root partition stays read-only (SC LIVE 4, inmusic,jp21) cannot
take an EngineX OS .img; they install this tarball under /data/enginex:

    tar -xzf SCLIVE4-<V>-EngineX-OS-Data-Bundle.tar.gz -C /tmp
    sh /tmp/SCLIVE4-<V>-EngineX-OS-Data-Bundle/install.sh

Run on the build host after build-release.sh's suite and UI-pack steps:

    build-data-bundle.py <version> --suite enginex-suite --hook libengine-ui-hook.so \
        --ui-packs packs.tar.gz --out <new dir>
"""
import argparse
import gzip
import hashlib
import io
import json
import re
import sys
import tarfile
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from az01_packer import MIGRATE, LEGACY_SHELL  # one migration snippet for the image and the bundle

# ENGINEX_CUSTOM is only set by tests: then dest is not the deck's /data, nothing to migrate.
MIGRATE_IF_DEFAULT = 'if [ -z "${ENGINEX_CUSTOM:-}" ] || [ "$ENGINEX_CUSTOM" = /data/enginex ]; then\n' + MIGRATE + '\nfi'

VERSION_RE = re.compile(r'^\d+(\.\d+){2,4}$')  # same range as az01_packer.py
APPLETS = ('stream-sync', 'rb-bridge', 'enginex-deemixd', 'stems-processor', 'engine-guardian')

WRAPPER = '#!/bin/sh\nexec "$(dirname "$0")/enginex-suite" {} "$@"\n'

SPACE_HELPERS = r"""avail_kib() {
    df -Pk "$1" 2>/dev/null | awk 'NR == 2 { print ($4 ~ /^[0-9]+$/) ? $4 : 0; f = 1 } END { if (!f) print 0 }'
}
mounted_targets() {
    awk '{
        for (i = 7; i <= NF; i++) {
            if ($i == "-") {
                p = $5
                gsub(/\\040/, " ", p); gsub(/\\011/, "\t", p); gsub(/\\012/, "\n", p); gsub(/\\134/, "\\", p)
                print p
                break
            }
        }
    }' "${ENGINEX_MOUNTINFO:-/proc/self/mountinfo}" 2>/dev/null || :
}
is_mounted() {
    im_m=$(mounted_targets)
    [ -n "$im_m" ] || return 1
    printf '%s\n' "$im_m" | grep -Fxq -- "$1"
}
reap_path() {
    rp_kind=$1
    rp_p=$2
    [ -n "$rp_p" ] || return 0
    [ ! -L "$rp_p" ] || return 0
    rp_m=$(mounted_targets)
    [ -n "$rp_m" ] || return 0
    ! printf '%s\n' "$rp_m" | awk -v p="$rp_p" '$0 == p || index($0, p "/") == 1 { f = 1 } END { exit !f }' || return 0
    if [ "$rp_kind" = file ]; then
        [ ! -f "$rp_p" ] || rm -f -- "$rp_p" 2>/dev/null || :
    else
        rm -rf -- "$rp_p" 2>/dev/null || :
    fi
}
is_active_workdir() {
    aw_cand=$1
    aw_keep=${2:-}
    aw_p=$(cd "$aw_cand" 2>/dev/null && pwd -P) || aw_p=$aw_cand
    aw_cwd=$(pwd -P 2>/dev/null || pwd)
    case $aw_cwd in "$aw_p"|"$aw_p"/*) return 0 ;; esac
    if [ -n "$aw_keep" ]; then
        aw_kp=$(cd "$aw_keep" 2>/dev/null && pwd -P) || aw_kp=$aw_keep
        case $aw_kp in "$aw_p"|"$aw_p"/*) return 0 ;; esac
    fi
    if [ -f "$aw_cand/.pid" ] && [ ! -L "$aw_cand/.pid" ]; then
        aw_pid=$(cat "$aw_cand/.pid" 2>/dev/null || :)
        case $aw_pid in
            ''|*[!0-9]*) ;;
            *) kill -0 "$aw_pid" 2>/dev/null && return 0 ;;
        esac
    fi
    if command -v readlink >/dev/null 2>&1; then
        for aw_c in /proc/[0-9]*/cwd; do
            [ -L "$aw_c" ] || continue
            aw_target=$(readlink "$aw_c" 2>/dev/null || :)
            case $aw_target in "$aw_p"|"$aw_p"/*) return 0 ;; esac
        done
    fi
    return 1
}
reclaim_rebuildable() {
    rs_d=$1
    rs_keep=${2:-}
    [ -d "$rs_d" ] && [ ! -L "$rs_d" ] || return 0
    rs_m=$(mounted_targets)
    [ -n "$rs_m" ] || return 0
    for rs_p in "$rs_d"/.prepare.* "$rs_d"/.bundle.* "$rs_d"/.img-install.* "$rs_d"/.ota-* \
        "$rs_d"/ui/.install.*; do
        [ -e "$rs_p" ] || continue
        ! is_active_workdir "$rs_p" "$rs_keep" || continue
        reap_path tree "$rs_p"
    done
    for rs_p in "$rs_d"/ui/.settings-* "$rs_d"/ui/.ui-scale-* "$rs_d"/ui/qml-cache \
        "$rs_d"/bin/enginex-suite.*.tmp "$rs_d"/cache/browse-v1 \
        "$rs_d"/Stream/.part-* "$rs_d"/Stream/.deemix-*.part "$rs_d"/settings-copy/.settings-copy-*; do
        [ -e "$rs_p" ] || continue
        reap_path tree "$rs_p"
    done
    for rs_p in "$rs_d"/shadow-v3/.fetch-* "$rs_d"/shadow-v3/*/.fetch-* "$rs_d"/shadow-v3/*/*/.fetch-*; do
        [ -e "$rs_p" ] || continue
        reap_path tree "$rs_p"
    done
    if [ -d "$rs_d/Stream" ] && [ ! -L "$rs_d/Stream" ] && ! is_mounted "$rs_d/Stream"; then
        ls -tr "$rs_d/Stream" 2>/dev/null | grep -E '^((netease-|soundcloud-|beatport-)?[0-9]+[.](flac|mp3|mp4)|spotify-[A-Za-z0-9]+[.](ogg|flac|mp3|mp4)|applemusic-(i[.])?[A-Za-z0-9]+[.]flac|nas-[0-9a-f]{64}[.][^/]*|subsonic-[A-Za-z0-9_-]*[.][^/]*)$' |
            while IFS= read -r rs_n; do reap_path file "$rs_d/Stream/$rs_n"; done || :
    fi
    if [ -d "$rs_d/logs" ] && [ ! -L "$rs_d/logs" ]; then
        rs_lat=$(cat "$rs_d/ui/boot-report-latest" 2>/dev/null || :)
        ls -tr "$rs_d/logs" 2>/dev/null | grep -E '^EngineX-boot-report-.*\.txt$' |
            awk '{ a[NR] = $0 } END { for (i = 1; i <= NR - 2; i++) print a[i] }' |
            while IFS= read -r rs_n; do
                [ "$rs_n" = "$rs_lat" ] || [ "$rs_d/logs/$rs_n" = "$rs_lat" ] || reap_path file "$rs_d/logs/$rs_n"
            done || :
    fi
}"""

SWAP_UNDO = r"""# BH-G2-4: install.sh moves every part it replaces (and copies of the version markers and the
# ALSA file) into $dest/.install-old, and renames that to .install-done once everything is in
# place. An .install-old that is still there means an install failed or lost power half-way:
# put that generation back. Older installers parked a part as <part>.replaced and deleted it on
# the next run; a part that is missing gets it back instead.
swap_undo() {
    # A stage an interrupted install left: a whole bundle copy taking room on /data.
    for su_stage in "$dest"/.bundle.*; do
        [ ! -d "$su_stage" ] || [ -L "$su_stage" ] || is_active_workdir "$su_stage" "${src:-}" || rm -rf "$su_stage"
    done
    su_old="$dest/.install-old"
    su_have=0
    [ ! -d "$su_old" ] || [ -L "$su_old" ] || su_have=1
    for su_part in bundle ui/packs ui/icons; do
        if [ "$su_have" = 1 ] && [ -e "$su_old/$su_part" ]; then
            rm -rf "$dest/$su_part.undo"
            [ ! -e "$dest/$su_part" ] || mv "$dest/$su_part" "$dest/$su_part.undo"
            mv "$su_old/$su_part" "$dest/$su_part"
        elif [ "$su_have" = 1 ] && [ -e "$su_old/$su_part.absent" ]; then
            rm -rf "$dest/$su_part"
        elif [ ! -e "$dest/$su_part" ] && [ -d "$dest/$su_part.replaced" ] && [ ! -L "$dest/$su_part.replaced" ]; then
            mv "$dest/$su_part.replaced" "$dest/$su_part"
        fi
        rm -rf "$dest/$su_part.undo" "$dest/$su_part.replaced"
    done
    if [ "$su_have" = 1 ]; then
        for su_f in version.txt ui/.pack-version ui/.pack-id gen2-unlocked; do
            if [ -f "$su_old/files/$su_f" ]; then
                cp -p "$su_old/files/$su_f" "$dest/$su_f"
            elif [ -e "$su_old/files/$su_f.absent" ]; then
                rm -f "$dest/$su_f"
            fi
        done
        if [ -f "$su_old/alsa-path" ]; then
            su_alsa=$(cat "$su_old/alsa-path")
            if [ -f "$su_old/files/alsa.conf" ]; then
                cp -p "$su_old/files/alsa.conf" "$su_alsa"
            elif [ -e "$su_old/files/alsa.absent" ]; then
                rm -f "$su_alsa"
            fi
        fi
        rm -rf "$su_old"
    fi
    rm -rf "$dest/.install-done"
}"""

BOOT_ACTIVATE = r'''#!/bin/sh
# One-shot boot activator for SC LIVE 4 (inmusic,jp21) and read-only root decks (#61).
set -eu
@LEGACY_SHELL@
@SPACE_HELPERS@

# Reclaim rebuildable bloat before leave takes its lock if /data is nearly full (#244/#291).
dest_early="${ENGINEX_CUSTOM:-/data/enginex}"
if [ "$#" = 0 ] && [ -z "${ENGINEX_SPACE_CHECKED:-}" ] && [ -d "$dest_early" ]; then
    if [ "$(avail_kib "$dest_early")" -lt 16384 ]; then
        reclaim_rebuildable "$dest_early"
    fi
    ENGINEX_SPACE_CHECKED=1
    export ENGINEX_SPACE_CHECKED
fi

# The suite holds the upgrade lock through migration and activation. The child marker
# avoids entering the suite twice; a lock or metadata error stops activation.
if [ "${ENGINEX_LEAVE_LOCKED:-}" != 1 ] && { [ -z "$ENGINEX_CUSTOM" ] || [ "$ENGINEX_CUSTOM" = /data/enginex ] ||
    [ "$ENGINEX_CUSTOM" = ${legacy_data} ] || [ -n "${ENGINEX_LEAVE_ROOT:-}" ]; }; then
    leave_suite="$(dirname "$0")/bin/enginex-suite"
    if [ ! -x "$leave_suite" ]; then
        echo "boot-activate: missing leave suite, EngineX OS stays off this boot" >&2
        exit 1
    fi
    if ! leave_out=$("$leave_suite" leave activate "$0" "$@" 2>&1); then
        echo "boot-activate: guarded activation failed, EngineX OS stays off this boot: $leave_out" >&2
        ! command -v logger >/dev/null 2>&1 ||
            logger -p user.err -t enginex-boot-activate "guarded activation failed, EngineX OS stays off this boot: $leave_out"
        exit 1
    fi
    exit 0
fi
dest="${ENGINEX_CUSTOM:-/data/enginex}"
bundle_dir="$dest/bundle"
bin_dir="$bundle_dir/bin"
lib_hook="$bundle_dir/lib/libengine-ui-hook.so"
lib_edisksd_hook="$bundle_dir/lib/libedisksd-hook.so"

# Features switched off on this deck (tools/ui-mod/hook_features.h): names separated by
# commas, blanks or lines, '#' comments. The Engine hook reads the same file.
hook_off() {
    [ -f "$dest/hook-disable.conf" ] || return 1
    sed 's/#.*//' "$dest/hook-disable.conf" | tr ',\t\r ' '\n\n\n\n' | grep -qx -- "$1"
}

# stream-sync hosts embedded deemixd and feature-gated Pro DJ Link in-process (3-in-1);
# both honor hook-disable.conf live without standalone systemd daemons.
services="enginex-stream-sync.service engine-guardian.service"

@SWAP_UNDO@
# The boot run (no arguments; --restore-tz runs on every Engine start and may overlap an
# install): a swap that lost power is undone, and the generation put back activates itself.
if [ "$#" = 0 ] && [ -d "$dest/.install-old" ] && [ ! -L "$dest/.install-old" ]; then
    swap_undo
    [ ! -f "$bundle_dir/boot-activate.sh" ] || exec sh "$bundle_dir/boot-activate.sh"
    exit 0
fi
@MIGRATE_IF_DEFAULT@
# The guard belongs to this invocation; daemons it starts must take their own lock later.
unset ENGINEX_LEAVE_LOCKED ENGINEX_LEAVE_PID ENGINEX_SPACE_CHECKED

check_gen2_tz_newer() {
    tz_file="$dest/state/timezone"
    [ -f "$tz_file" ] || return 1
    cfg_root=${ENGINEX_CONFIG_DIR:-"$(dirname "$dest")/.config"}
    for d in "$cfg_root"/*.user.settings; do
        [ -d "$d" ] || continue
        conf="$d/AIR Music Technology/Engine.conf"
        if [ ! -f "$conf" ] || [ "$tz_file" -nt "$conf" ]; then
            return 0
        fi
    done
    return 1
}

restore_gen2_timezone() {
    force_newer=${1:-0}
    tz_file="$dest/state/timezone"
    [ ! -L "$dest/state" ] && [ ! -L "$tz_file" ] && [ -f "$tz_file" ] || return 0
    tz=$(awk '{gsub(/\r/, ""); gsub(/^[[:space:]]+|[[:space:]]+$/, ""); gsub(/ /, "_"); print; exit}' "$tz_file")
    zdir=${ENGINEX_ZONEINFO_DIR:-/usr/share/zoneinfo}
    if [ "$tz" = UTC ]; then
        [ -f "$zdir/UTC" ] || return 0
    else
        case $tz in
            ''|/*|*/|*//*|*..*|*[![:alnum:]_+/-]*) return 0 ;;
            */*) ;;
            *) return 0 ;;
        esac
        [ "${#tz}" -le 63 ] || return 0
        old_ifs=$IFS; IFS=/
        for seg in $tz; do
            IFS=$old_ifs
            [ -n "$seg" ] && [ "$seg" != "." ] && [ "${#seg}" -le 32 ] || return 0
        done
        IFS=$old_ifs
        [ -f "$zdir/$tz" ] || return 0
    fi
    cfg_root=${ENGINEX_CONFIG_DIR:-"$(dirname "$dest")/.config"}
    [ ! -L "$cfg_root" ] || return 0
    read_conf_tz() {
        [ -f "$1" ] || return 0
        awk '
            /^\[TimeDateSettings\][[:space:]]*$/ { in_sec = 1; next }
            /^\[.*\]/ { in_sec = 0; next }
            in_sec && /^TZEnvVar[[:space:]]*=/ {
                sub(/^TZEnvVar[[:space:]]*=[[:space:]]*/, "")
                sub(/[[:space:]]*$/, "")
                print
                exit
            }
        ' "$1"
    }
    should_write_conf() {
        conf=$1
        [ -f "$conf" ] || return 0
        [ "$force_newer" != 1 ] || return 0
        cur=$(read_conf_tz "$conf")
        case $cur in
            ''|Universal) return 0 ;;
            UTC|Etc/UTC) [ ! "$conf" -nt "$tz_file" ] && return 0 ;;
        esac
        [ "$tz_file" -nt "$conf" ]
    }
    write_conf() {
        air_dir="$1/AIR Music Technology"
        conf="$air_dir/Engine.conf"
        [ ! -L "$1" ] && [ ! -L "$air_dir" ] && [ ! -L "$conf" ] || return 0
        should_write_conf "$conf" || return 0
        mkdir -p "$air_dir" 2>/dev/null || return 0
        tmp="$conf.tmp.$$"
        if [ -f "$conf" ]; then
            awk -v tz="$tz" '
                BEGIN { in_sec = 0; seen_sec = 0; wrote = 0 }
                /^\[TimeDateSettings\][[:space:]]*$/ { in_sec = 1; seen_sec = 1; print; next }
                /^\[.*\]/ {
                    if (in_sec && !wrote) { print "TZEnvVar=" tz; wrote = 1 }
                    in_sec = 0; print; next
                }
                in_sec && /^TZEnvVar[[:space:]]*=/ {
                    if (!wrote) { print "TZEnvVar=" tz; wrote = 1 }
                    next
                }
                { print }
                END {
                    if (!seen_sec) {
                        if (NR > 0) print ""
                        print "[TimeDateSettings]"
                        print "TZEnvVar=" tz
                    } else if (!wrote) {
                        print "TZEnvVar=" tz
                    }
                }
            ' "$conf" > "$tmp" 2>/dev/null || { rm -f "$tmp"; return 0; }
        else
            printf '[TimeDateSettings]\nTZEnvVar=%s\n' "$tz" > "$tmp" 2>/dev/null || { rm -f "$tmp"; return 0; }
        fi
        if [ ! -s "$tmp" ]; then
            rm -f "$tmp"
            return 0
        fi
        if cmp -s "$tmp" "$conf" 2>/dev/null; then
            rm -f "$tmp"
        else
            chmod 644 "$tmp" 2>/dev/null || :
            mv "$tmp" "$conf" 2>/dev/null || { rm -f "$tmp"; return 0; }
        fi
    }
    found=0
    for d in "$cfg_root"/*.user.settings; do
        [ -d "$d" ] || continue
        found=1
        write_conf "$d"
    done
    if [ "$found" = 0 ]; then
        pfile=${ENGINEX_PRODUCT_CODE_FILE:-/sys/firmware/devicetree/base/inmusic,product-code}
        if [ -f "$pfile" ]; then
            prod=$(tr -d '\000\r\n ' < "$pfile" | tr '[:upper:]' '[:lower:]')
            case $prod in
                ''|*[!a-z0-9_-]*) ;;
                *) write_conf "$cfg_root/$prod.user.settings" ;;
            esac
        fi
    fi
}

mp3_mount_fp() {
    _mm_m=$1
    _mm_d="$_mm_m/Engine Library/Database2"
    _mm_db="$_mm_d/m.db"
    _mm_st="$_mm_d/.enginex-mp3-grid-stamp"
    [ -f "$_mm_db" ] && [ -f "$_mm_st" ] && [ ! -s "$_mm_db-wal" ] && [ ! -s "$_mm_db-journal" ] || return 1
    _mm_line=
    { IFS= read -r _mm_line < "$_mm_st" || [ -n "$_mm_line" ]; } 2>/dev/null || _mm_line=
    case $_mm_line in v1|v1\ *) ;; *) return 1 ;; esac
    _mm_dbst=$(stat -c '%s:%Y' "$_mm_db" 2>/dev/null) || return 1
    _mm_sz=${_mm_dbst%%:*}
    case $_mm_sz in ''|*[!0-9]*) return 1 ;; esac
    [ "$_mm_sz" -ge 100 ] || return 1
    _mm_dbh=$(dd if="$_mm_db" bs=4096 count=1 2>/dev/null | sha256sum 2>/dev/null) || return 1
    _mm_dbh=${_mm_dbh%% *}
    [ "${#_mm_dbh}" -eq 64 ] || return 1
    _mm_sst=$(stat -c '%s:%Y' "$_mm_st" 2>/dev/null) || return 1
    printf '%s|%s:%s|%s\n' "${_mm_m##*/}" "$_mm_dbst" "$_mm_dbh" "$_mm_sst"
}

# rekordbox sticks already mounted when the hook was not yet active (present at boot).
convert_mounted() {
    [ ! -e "$dest/ui/safe-mode" ] || return 0
    ! hook_off mount-hook || return 0
    if [ -x "$bin_dir/rb-bridge" ]; then
        for m in "${ENGINEX_MEDIA_ROOT:-/media}"/*; do
            if [ -d "$m/PIONEER" ] || [ -d "$m/.PIONEER" ]; then
                "$bin_dir/rb-bridge" --mount-path "$m" >/dev/null 2>&1 || :
            fi
        done
    fi
    fp_file="$dest/state/mp3-grid-mounts.fp"
    if [ -x "$bin_dir/engine-guardian" ]; then
        for m in "${ENGINEX_MEDIA_ROOT:-/media}"/*; do
            if [ ! -d "$m/PIONEER" ] && [ ! -d "$m/.PIONEER" ] && [ -f "$m/Engine Library/Database2/m.db" ]; then
                skip_mp3=
                if cur_fp=$(mp3_mount_fp "$m") && [ -f "$fp_file" ] && grep -Fqx -- "$cur_fp" "$fp_file" 2>/dev/null; then
                    skip_mp3=1
                fi
                if [ -z "$skip_mp3" ]; then
                    if "$bin_dir/engine-guardian" --heal-mount "$m" --fix-mp3-grids --timeout 5s >/dev/null 2>&1; then
                        if new_fp=$(mp3_mount_fp "$m"); then
                            mkdir -p "$dest/state" 2>/dev/null || :
                            _mkey=${m##*/}
                            {
                                if [ -f "$fp_file" ]; then
                                    awk -v key="$_mkey" -F'|' '$1 != key { print }' "$fp_file" 2>/dev/null || :
                                fi
                                printf '%s\n' "$new_fp"
                            } | tail -n 32 > "$fp_file.tmp.$$" 2>/dev/null &&
                                mv -f "$fp_file.tmp.$$" "$fp_file" 2>/dev/null ||
                                rm -f "$fp_file.tmp.$$" 2>/dev/null || :
                        fi
                    fi
                fi
            fi
        done
    fi
}

# ExecStartPre=- of the hooked Engine: the stock Engine this boot started with has stopped and the
# hooked one has not started, so no Engine has the stick open while rb-bridge writes its library,
# and the DJ cannot load a track in the stock UI that the restart then takes away (BH-F52-6).
# Once per boot; a later restart finds the sticks converted by the hook at their mount.
if [ "${1:-}" = "--convert-mounted" ]; then
    mark=${ENGINEX_CONVERT_MARK:-/run/enginex-boot-converted}
    [ ! -e "$mark" ] || exit 0
    : > "$mark" 2>/dev/null || :
    convert_mounted
    exit 0
fi

# Invoked by engine.service's ExecStartPre=- after the unhooked Engine stops and before
# the hooked Engine starts, so Engine.conf is updated without stopping our own cgroup.
if [ "${1:-}" = "--restore-tz" ]; then
    force_newer=0
    tz_marker=${ENGINEX_TZ_NEWER_MARKER:-/run/enginex-tz-newer}
    if [ -e "$tz_marker" ]; then
        force_newer=1
        rm -f "$tz_marker" 2>/dev/null || :
    fi
    restore_gen2_timezone "$force_newer" || :
    exit 0
fi

if [ -d "$dest" ] && [ ! -L "$dest/gen2-unlocked" ]; then
    [ -e "$dest/gen2-locked" ] || [ -e "$dest/gen2-unlocked" ] || printf '1\n' > "$dest/gen2-unlocked" 2>/dev/null || :
fi

# Names of releases before 5.3.0.5 (#234). Their updater ends its daemons by name and runs this
# script in place, and their installer runs it over SSH: their /run units, drop-ins and runtime
# files are still loaded. Take them out first, so every daemon runs once, under its new name.
# Permanent: an update can come from any older release.
leave_old_names() {
    lo_units=/run/systemd/system
    [ -d "$lo_units" ] && [ ! -L "$lo_units" ] || return 0
    if [ -f "$lo_units/${legacy_deemix_unit}" ] || [ -L "$lo_units/${legacy_deemix_unit}" ]; then
        if [ "$(cat "${ENGINEX_PID1_COMM:-/proc/1/comm}" 2>/dev/null)" = systemd ]; then
            systemctl stop ${legacy_deemix_unit} 2>/dev/null || :
            systemctl reset-failed ${legacy_deemix_unit} 2>/dev/null || :
        fi
        rm -f "$lo_units/${legacy_deemix_unit}"
    fi
    for lo_d in engine.service.d edisksd.service.d; do
        [ -d "$lo_units/$lo_d" ] && [ ! -L "$lo_units/$lo_d" ] || continue
        rm -f "$lo_units/$lo_d/${legacy_dropin}"
    done
    if grep -q " $legacy_engine_mount /usr/Engine/Scripts/engine " /proc/self/mountinfo 2>/dev/null; then
        umount /usr/Engine/Scripts/engine 2>/dev/null || :
    fi
    [ ! -e ${legacy_boot_converted} ] || : > /run/enginex-boot-converted 2>/dev/null || :
    [ ! -e ${legacy_tz_newer} ] || : > /run/enginex-tz-newer 2>/dev/null || :
    rm -f ${legacy_engine_script} ${legacy_boot_converted} ${legacy_tz_newer}
    [ -L ${legacy_assignments} ] || rm -rf ${legacy_assignments}
    [ -L ${legacy_run} ] || rm -rf ${legacy_run}
}
leave_old_names

# Gen-2 boot safety gate: require stock Engine 5.4.0 GNU BuildID before injecting 5.4.0 QML.
# If a Gen-2 deck is still on stock 5.3.0 (or another mismatched build), skip activation cleanly.
# Fail closed: an Engine we cannot read is an Engine we cannot prove is 5.4.0.
# BusyBox 1.36.1 od rejects -A (stock Gen-2 rootfs), so hexdump comes first; the note sits at 0x1f0/0x2d0.
engine_bin=${ENGINEX_ENGINE_BIN:-/usr/Engine/Engine}
build_id=
if [ -r "$engine_bin" ]; then
    if command -v hexdump >/dev/null 2>&1; then
        engine_hex=$(dd if="$engine_bin" bs=8192 count=1 2>/dev/null | hexdump -ve '1/1 "%02x"')
    else
        engine_hex=$(dd if="$engine_bin" bs=8192 count=1 2>/dev/null | od -An -tx1 -v | tr -d ' \n')
    fi
    build_id=$(printf '%s\n' "$engine_hex" | sed -n 's/.*040000001400000003000000474e5500\([0-9a-f]\{40\}\).*/\1/p')
fi
case $build_id in
    cc223c8741b465a49a983619bae9fab0bc132958|1e672e735deaef5f96f66a89bd0c22fc7942f47a|aa7f6cc4b06396d69a498e5e0228649ad58f9729)
        ;;
    *)
        msg="boot-activate: stock Engine build ID (${build_id:-unknown}) is not 5.4.0; skipping EngineX OS activation so 5.4.0 QML is not injected into older Engine"
        echo "$msg" >&2
        ! command -v logger >/dev/null 2>&1 || logger -p user.warning -t enginex-boot-activate "$msg" 2>/dev/null || :
        exit 0
        ;;
esac

mkdir -p /run/systemd/system/engine.service.d

# No KillMode=process: engine.service is Type=forking with the Scripts/engine shell as main PID, so it would
# leave the hook-less /usr/Engine/Engine running and nobody to run poweroff (#116). The daemons have their own units.
cat <<EOF > /run/systemd/system/engine.service.d/99-enginex.conf
[Unit]
Wants=enginex-stream-sync.service engine-guardian.service
After=enginex-stream-sync.service

[Service]
UnsetEnvironment=LD_PRELOAD
Environment="ENGINEX_UI_HOOK=$lib_hook"
Environment="ENGINEX_ENGINE_GUARDIAN=$bin_dir/engine-guardian"
Environment="ENGINEX_RB_BRIDGE=$bin_dir/rb-bridge"
Environment="ENGINEX_STREAM_SYNC=$bin_dir/stream-sync"
Environment="ENGINEX_PERF_TUNE=$bin_dir/enginex-perf-tune"
ExecStart=
ExecStart=$bin_dir/engine-ui-guard service /usr/Engine/Scripts/runengine
Environment="QT_LOGGING_CONF=/data/logging.ini"
Environment=HOME=/tmp/enginex-engine-home MESA_SHADER_CACHE_MAX_SIZE=32M
Environment=QML_DISABLE_DISK_CACHE=1
EnvironmentFile=-/data/enginex/ui-scale.env
ExecStartPre=/bin/mkdir -p -m 0700 /tmp/enginex-engine-home
ExecStartPre=-$bin_dir/enginex-sd-highspeed boot
ExecStartPre=-$bundle_dir/boot-activate.sh --restore-tz
ExecStartPre=-$bin_dir/engine-ui-guard pre
ExecStartPre=-$bundle_dir/boot-activate.sh --convert-mounted
ExecStartPost=-$bin_dir/engine-ui-guard post
ExecStopPost=-$bin_dir/engine-ui-guard stop
EOF

# The bootstrap library is dlopened locally by ALSA without a preload, so its
# Engine patch constructor stays inert. Keep that minimal activator for network
# diagnostics on subsequent fallback boots; inject nothing into stock Engine.
# Wrap the actual Engine invocation, including retries inside the vendor loop.
# Its update-from-file step asks the guard first (an image on an HFS+ stick, as on
# first-generation images); a failed guard leaves the path as Engine wrote it.
# The stock script also forces Gigabit Ethernet down to 100 Mbps on every Engine
# start; first-generation images set 1000 (debloat patch), so do these (BH-GC2-6).
if [ -x "$bin_dir/engine-ui-guard" ] && [ -f /usr/Engine/Scripts/engine ]; then
    script_stage=$(mktemp /run/enginex-engine-script.XXXXXX)
    sed -E \
        -e "s|^([[:space:]]*)/usr/Engine/Engine([[:space:]])|\\1$bin_dir/engine-ui-guard launch /usr/Engine/Engine\\2|" \
        -e "s|^([[:space:]]*)UPDATE_FILE=\\\$\\(cat /tmp/update-file-path\\)[[:space:]]*\$|\\1UPDATE_FILE=\$($bin_dir/engine-ui-guard update-file >/dev/null 2>\\&1; cat /tmp/update-file-path)|" \
        -e "s|^([[:space:]]*(exec[[:space:]]+)?)/usr/sbin/az01-update([[:space:]].*)?\$|\\1env LD_PRELOAD=\"$lib_hook\" /usr/sbin/az01-update\\3|" \
        -e "s|^([[:space:]]*(exec[[:space:]]+)?)az01-update([[:space:]]+--erase-data([[:space:]].*)?)\$|\\1env LD_PRELOAD=\"$lib_hook\" /usr/sbin/az01-update\\3|" \
        -e "s|^([[:space:]]*(exec[[:space:]]+)?)/usr/bin/planck-remote-screen([[:space:]].*)?\$|\\1env LD_PRELOAD=\"$lib_hook\" /usr/bin/planck-remote-screen\\3|" \
        -e "s|^([[:space:]]*)/usr/bin/az01-ethernet-speed 100([[:space:]]*)\$|\\1/usr/bin/az01-ethernet-speed 1000\\2|" \
        /usr/Engine/Scripts/engine > "$script_stage"
    chmod 755 "$script_stage"
    if grep -Fq "$bin_dir/engine-ui-guard launch /usr/Engine/Engine" "$script_stage"; then
        if ! grep -Fq "LD_PRELOAD=\"$lib_hook\" /usr/sbin/az01-update" "$script_stage"; then
            echo "boot-activate: warning: /usr/sbin/az01-update preload hook missing in /usr/Engine/Scripts/engine" >&2
            ! command -v logger >/dev/null 2>&1 || logger -p user.warning -t enginex-boot-activate "az01-update preload hook missing in /usr/Engine/Scripts/engine" 2>/dev/null || :
        fi
        if cmp -s "$script_stage" /usr/Engine/Scripts/engine; then
            rm -f "$script_stage"
        else
            mv "$script_stage" /run/enginex-engine-script
            mount --bind /run/enginex-engine-script /usr/Engine/Scripts/engine
        fi
    else
        rm -f "$script_stage"
        "$bin_dir/engine-ui-guard" fallback previous-fallback
    fi
fi

cat <<EOF > /run/systemd/system/enginex-background.slice
[Unit]
Description=EngineX background work on CPU3

[Slice]
AllowedCPUs=3
CPUWeight=10
IOWeight=10
EOF

cat <<EOF > /run/systemd/system/engine-guardian.service
[Unit]
Description=EngineX boot safety and diagnostic report export
Before=engine.service

[Service]
ExecStart=$bin_dir/engine-ui-guard watch
Environment="ENGINEX_ENGINE_GUARDIAN=$bin_dir/engine-guardian"
Environment="ENGINEX_PERF_TUNE=$bin_dir/enginex-perf-tune"
Restart=on-failure
RestartSec=1
CPUAffinity=3
CPUSchedulingPolicy=other
Nice=10
IOSchedulingClass=best-effort
IOSchedulingPriority=7
EOF

cat <<EOF > /run/systemd/system/enginex-power-profile.service
[Unit]
Description=EngineX dynamic AC/battery power profile
After=engine.service

[Service]
Type=oneshot
ExecStart=$bin_dir/enginex-perf-tune --if-changed
Environment="ENGINEX_UI_DIR=$dest/ui"
CPUAffinity=3
Nice=10
EOF

udev_dir=${ENGINEX_UDEV_RUN_DIR:-/run/udev/rules.d}
mkdir -p "$udev_dir"
cat <<'EOF' > "$udev_dir/65-enginex-power.rules"
# Dynamic AC <-> battery power profile switching via systemd (no long udev helpers).
SUBSYSTEM=="power_supply", ACTION=="change", TAG+="systemd", ENV{SYSTEMD_WANTS}+="enginex-power-profile.service"
EOF

# Converts a rekordbox stick inside the mount, before Engine sees it (as on the 1st-gen images).
edisksd_changed=0
dropin=/run/systemd/system/edisksd.service.d/99-enginex.conf
if hook_off mount-hook; then
    # mount-hook off: sticks are mounted as stock Engine OS does, nothing converted or healed.
    [ ! -f "$dropin" ] || { rm -f "$dropin"; edisksd_changed=1; }
elif [ -f "$lib_edisksd_hook" ]; then
    mkdir -p /run/systemd/system/edisksd.service.d
    cat <<EOF > "$dropin.new"
[Service]
Environment="LD_PRELOAD=$lib_edisksd_hook"
EOF
    # Restart edisksd only when the drop-in is new or changed (the .new name is not read by systemd).
    if cmp -s "$dropin.new" "$dropin"; then
        rm -f "$dropin.new"
    else
        mv -f "$dropin.new" "$dropin"
        edisksd_changed=1
    fi
fi

timesyncd_changed=0
if [ -d /run/systemd ]; then
    ntp_dropin=/run/systemd/timesyncd.conf.d/10-enginex-ntp.conf
    mkdir -p /run/systemd/timesyncd.conf.d
    cat <<'EOF' > "$ntp_dropin.new"
@TIMESYNCD_DROPIN@EOF
    if cmp -s "$ntp_dropin.new" "$ntp_dropin"; then
        rm -f "$ntp_dropin.new"
    else
        mv -f "$ntp_dropin.new" "$ntp_dropin"
        timesyncd_changed=1
    fi
fi

ts_file=${ENGINEX_TIMESTAMP_FILE:-/etc/timestamp}
if [ -f "$ts_file" ] && [ ! -L "$ts_file" ]; then
    data_root=$(dirname "$dest")
    if [ -n "${ENGINEX_TIMESYNC_LIB_DIR:-}" ]; then
        lib_dir=$ENGINEX_TIMESYNC_LIB_DIR
    elif [ -d "$data_root/system/var-lib" ]; then
        lib_dir="$data_root/system/var-lib"
    elif [ -d "$data_root/system/var/overlay/lib" ]; then
        lib_dir="$data_root/system/var/overlay/lib"
    else
        lib_dir=/var/lib
    fi
    # Never create $lib_dir itself; skip if the bind source / mount is absent.
    if [ -d "$lib_dir" ] && [ ! -L "$lib_dir" ] && [ ! -L "$lib_dir/systemd" ] && [ ! -L "$lib_dir/systemd/timesync" ] && [ ! -L "$lib_dir/systemd/timesync/clock" ]; then
        clock="$lib_dir/systemd/timesync/clock"
        if [ ! -e "$clock" ] || [ "$clock" -ot "$ts_file" ]; then
            (
                umask 022
                mkdir -p "$lib_dir/systemd/timesync" &&
                : >> "$clock" &&
                touch -r "$ts_file" "$clock" &&
                chmod 644 "$clock"
            ) 2>/dev/null && {
                chown systemd-timesync:systemd-timesync "$lib_dir/systemd/timesync" "$clock" 2>/dev/null ||
                    chown 994:992 "$lib_dir/systemd/timesync" "$clock" 2>/dev/null || :
                timesyncd_changed=1
            } || :
        fi
    fi
fi

if [ -f "$bundle_dir/version.txt" ]; then
    mkdir -p /run/enginex
    # A root that carries an image version (/etc/enginex, ${legacy_etc} before 5.3.0.5) shows this one.
    image_version=/etc/enginex/version.txt
    [ -f "$image_version" ] || image_version=${legacy_etc}/version.txt
    if [ ! -f "$image_version" ] || ! cmp -s "$bundle_dir/version.txt" "$image_version"; then
        cp "$bundle_dir/version.txt" /run/enginex/version.txt
        if [ -f "$image_version" ]; then
            mount --bind /run/enginex/version.txt "$image_version" 2>/dev/null || :
        fi
    fi
fi

if [ -x "$bin_dir/stream-sync" ]; then
    cat <<EOF > /run/systemd/system/enginex-stream-sync.service
[Unit]
Description=EngineX Stream Sync & Audio Analyzer Console
After=local-fs.target

[Service]
Type=simple
Environment=GOMEMLIMIT=48MiB
Environment=GOGC=50
ExecStart=$bin_dir/stream-sync --listen :8080 --cpu 3
Restart=always
RestartSec=3
Slice=enginex-background.slice
CPUAffinity=3
Nice=19
IOSchedulingClass=idle

[Install]
WantedBy=multi-user.target
EOF
fi

# #244: EngineX-Installer's mode C writes a 64 MiB /data (it cannot ask the deck how big the
# partition is) and the stock boot formats only an empty partition, so the kernel grows /data to
# its partition once, in the background; on a /data that already fills it, this only reads.
cat <<EOF > /run/systemd/system/enginex-data-grow.service
[Unit]
Description=EngineX /data uses its whole partition (#244)

[Service]
Type=oneshot
ExecStart=$bin_dir/enginex-suite data-grow /data
Nice=19
IOSchedulingClass=best-effort
IOSchedulingPriority=7
EOF

rm -f /run/systemd/system/enginex-rb-bridge.service /run/systemd/system/enginex-deemixd.service

# host-install-userdata.py --ssh-key (#116). The root fs is read-only on these decks, so when the
# copy fails the key is bind-mounted over the stock /root/.ssh/authorized_keys.
ssh_key=
sshd_bin=${ENGINEX_SSHD:-/usr/sbin/sshd}
if [ -s "$dest/authorized_keys" ] && [ -x "$sshd_bin" ]; then
    ssh_key=1
    chown 0:0 "$dest/authorized_keys" 2>/dev/null || :
    chmod 600 "$dest/authorized_keys"
    root_ssh=${ENGINEX_ROOT_SSH_DIR:-/root/.ssh} # tests: never the build host's own keys
    if ! cmp -s "$dest/authorized_keys" "$root_ssh/authorized_keys" 2>/dev/null; then
        { mkdir -p -m 700 "$root_ssh" && cp "$dest/authorized_keys" "$root_ssh/authorized_keys" && chmod 600 "$root_ssh/authorized_keys"; } 2>/dev/null ||
            mount --bind "$dest/authorized_keys" "$root_ssh/authorized_keys" 2>/dev/null || :
    fi
fi

# SSH as set in the Web Console (state/ssh-config.json, BH-GC2-9, BH-GF4-15): "off" keeps
# sshd off even with a key, "on" with a root password starts it without one, and the port
# comes back on every boot (the console's drop-in lives in /run, /etc is read-only here).
# Without that file: as before, sshd only with a key (#46: public images ship none).
ssh_start=$ssh_key ssh_port=22 ssh_auth=
ssh_cfg=$(cat "$dest/state/ssh-config.json" 2>/dev/null | tr -d '[:space:]')
case $ssh_cfg in *'"enabled":false'*) ssh_start= ;; esac
case $ssh_cfg in *'"enabled":true'*'"hasPassword":true'*|*'"hasPassword":true'*'"enabled":true'*)
    if [ -x "$sshd_bin" ] && [ -s "$dest/ssh-shadow" ] &&
        { cmp -s "$dest/ssh-shadow" /etc/shadow || mount --bind "$dest/ssh-shadow" /etc/shadow; }; then
        ssh_start=1
        ssh_auth='-o PasswordAuthentication=yes -o PermitRootLogin=yes'
    fi ;;
esac
p=$(printf '%s' "$ssh_cfg" | sed -n 's/.*"port":\([0-9][0-9]*\).*/\1/p')
case $p in ''|0*|??????*) ;; *) [ "$p" -gt 65535 ] || ssh_port=$p ;; esac
ssh_dropin=/run/systemd/system/sshd.service.d/51-port.conf
if [ -n "$ssh_start" ] && { [ "$ssh_port" != 22 ] || [ -n "$ssh_auth" ]; }; then
    mkdir -p "${ssh_dropin%/*}" && printf '[Service]\nExecStart=\nExecStart=%s -D -e -p %s %s\n' "$sshd_bin" "$ssh_port" "$ssh_auth" > "$ssh_dropin" || :
fi

# Seed /data/StreamingAccounts.json with a stored-credential TIDAL entry (#56, #159)
# so Engine 5.3.0 logs in to the local gateway at boot instead of waiting for Profile SSO.
accounts=${ENGINEX_STREAMING_ACCOUNTS:-/data/StreamingAccounts.json}
if [ ! -e "$dest/ui/safe-mode" ] && [ -d "${accounts%/*}" ] && ! hook_off gateway && ! hook_off sso && ! grep -qx 'scope=tidal' "$dest/ui/settings.conf" 2>/dev/null; then
    export T='"TIDAL": "{\"provider\":\"TIDAL\",\"providerType\":\"TIDAL\",\"accessToken\":\"enginex\",\"refreshToken\":\"enginex\"}"'
    if grep -Eq '"TIDAL"[[:space:]]*:' "$accounts" 2>/dev/null && ! grep -E '"TIDAL"[[:space:]]*:' "$accounts" 2>/dev/null | grep -q 'accessToken'; then
        {
            awk '{
                if ($0 ~ /"TIDAL"[[:space:]]*:/ && $0 !~ /accessToken/) {
                    comma = ($0 ~ /,[[:space:]]*$/) ? "," : ""
                    print "    " ENVIRON["T"] comma
                } else {
                    print
                }
            }' "$accounts" > "$accounts.tmp" && mv "$accounts.tmp" "$accounts"
        } 2>/dev/null || rm -f "$accounts.tmp" 2>/dev/null || :
    elif ! grep -q '"TIDAL"' "$accounts" 2>/dev/null; then
        {
            if grep -q '"' "$accounts" 2>/dev/null; then
                awk '!d && (i = index($0, "{")) { $0 = substr($0, 1, i) "\n    " ENVIRON["T"] "," substr($0, i + 1); d = 1 } 1' "$accounts" > "$accounts.tmp"
            else
                printf '{\n    %s\n}\n' "$T" > "$accounts.tmp"
            fi
            mv "$accounts.tmp" "$accounts"
        } 2>/dev/null || rm -f "$accounts.tmp" 2>/dev/null || :
    fi
fi

# #160: record the 4-deck satellite link role on Gen2/AZ04 consoles when four_deck_waveform=1.
if [ ! -e "$dest/ui/safe-mode" ] && grep -qx 'four_deck_waveform=1' "$dest/ui/settings.conf" 2>/dev/null; then
    role=$(sed -n 's/^four_deck_role=//p' "$dest/ui/settings.conf" 2>/dev/null | tail -n 1)
    case $role in 12|13|24|34|1|2) ;; *) role=12 ;; esac
    mkdir -p /run/enginex-assignments && echo "$role" > /run/enginex-assignments/role
fi

# Sticks mounted before this ran never went through the edisksd hook.
# In a chroot systemctl only prints "Running in chroot, ignoring" and exits 0, so require systemd as PID 1.
if [ "$(cat "${ENGINEX_PID1_COMM:-/proc/1/comm}" 2>/dev/null)" = systemd ] && systemctl daemon-reload >/dev/null 2>&1; then
    [ -n "${ENGINEX_CUSTOM:-}" ] || [ -n "${ENGINEX_UDEV_RUN_DIR:-}" ] || ! command -v udevadm >/dev/null 2>&1 || udevadm control --reload-rules >/dev/null 2>&1 || :
    # Stop legacy Gen-2 standalone units before starting stream-sync so ports release before bind.
    systemctl stop enginex-rb-bridge.service enginex-deemixd.service 2>/dev/null || :
    systemctl restart --no-block $services || :
    systemctl start --no-block enginex-data-grow.service || :
    [ -z "$ssh_start" ] || systemctl start --no-block sshd.service || :
    [ ! -x "$bin_dir/enginex-sd-highspeed" ] || ENGINEX_UI_DIR="$dest/ui" ENGINEX_RUN_ROOT=/run/enginex "$bin_dir/enginex-sd-highspeed" boot || :
    # Blocking, so edisksd is up again before the hooked start converts what is in /media.
    [ "$edisksd_changed" = 0 ] || systemctl restart edisksd.service || :
    [ "$timesyncd_changed" = 0 ] || systemctl restart --no-block systemd-timesyncd.service || :
    # The sticks present at boot are converted by the hooked Engine's ExecStartPre (BH-F52-6).
    if check_gen2_tz_newer; then
        : > "${ENGINEX_TZ_NEWER_MARKER:-/run/enginex-tz-newer}" 2>/dev/null || :
    fi
    if [ ! -e "$dest/ui/safe-mode" ]; then
        systemctl restart --no-block engine.service || systemctl restart engine.service || :
    else
        "$bin_dir/engine-ui-guard" pre
    fi
else
    restore_gen2_timezone 0 || :
    convert_mounted
    if [ -n "$ssh_start" ] && ! pgrep -x sshd >/dev/null 2>&1; then
        mkdir -p /var/run/sshd && "$sshd_bin" -p "$ssh_port" $ssh_auth || :
    fi
    # Restart only service applets; leave helpers may hold or be waiting for the lock (#234).
    for suite_pid in $(pgrep -x "enginex-suite|$legacy_suite" 2>/dev/null); do
        case "$(tr '\0' '\n' 2>/dev/null < "/proc/$suite_pid/cmdline" | sed -n '2p')" in
            stream-sync|rb-bridge|enginex-deemixd|"$legacy_deemix") kill "$suite_pid" 2>/dev/null || : ;;
        esac
    done
    [ -x "$bin_dir/stream-sync" ] && GOMEMLIMIT=48MiB GOGC=50 "$bin_dir/stream-sync" --listen :8080 --cpu 3 >/dev/null 2>&1 &
fi
'''


ALSA_CONF = r'''hook_func.enginex_alsa_boot_hook {
	lib "/data/enginex/bundle/lib/libengine-ui-hook.so"
	func enginex_alsa_boot_hook
}

@hooks [
	{
		func enginex_alsa_boot_hook
		errors false
	}
]
'''

INSTALL = r'''#!/bin/sh
# Installs this bundle under /data/enginex (the pre-5.3.0.5 data directory migrates once). Checks SHA256SUMS first and
# keeps the previous generation until every part is in place, so a failed or interrupted install leaves the old one.
set -eu
@LEGACY_SHELL@
@SPACE_HELPERS@
# <MODEL>-<VERSION>-EngineX-OS-<Name>-Update.img (128-byte header + this bundle's .tar.gz): check the SHA-256
# in the header, unpack the payload and run its own install.sh.
if [ "$#" -gt 0 ] && [ -f "$1" ] && [ "$(dd if="$1" bs=27 count=1 2>/dev/null)" = ENGINEX_DATA_BUNDLE_IMG_V1 ]; then
    want=$(dd if="$1" bs=128 count=1 2>/dev/null | tr -d '\000' | sed -n 2p)
    got=$(tail -c +129 "$1" | sha256sum | cut -d' ' -f1)
    [ -n "$want" ] && [ "$want" = "$got" ] || { echo "image damaged: SHA-256 mismatch" >&2; exit 1; }
    img_dest=${ENGINEX_CUSTOM:-/data/enginex}
    mkdir -p "$img_dest"
    img_self=$(cd "$(dirname "$0")" 2>/dev/null && pwd -P || dirname "$0")
    # BH2-A7-8: an install that lost power or was killed never ran its exit trap and
    # left its unpacked copy of the bundle here, tens of megabytes of /data each time.
    for stale in "$img_dest"/.img-install.* /tmp/.img-install.*; do
        [ ! -d "$stale" ] || [ -L "$stale" ] || is_active_workdir "$stale" "$img_self" || rm -rf "$stale"
    done
    [ "$(avail_kib "$img_dest")" -ge 32768 ] || reclaim_rebuildable "$img_dest" "$img_self"
    stage_parent=$img_dest
    if [ "$(avail_kib "$img_dest")" -lt 32768 ] && [ "$(avail_kib /tmp)" -ge 49152 ]; then
        stage_parent=/tmp
    fi
    work=$(mktemp -d "$stage_parent/.img-install.XXXXXX")
    printf '%s\n' "$$" > "$work/.pid" 2>/dev/null || :
    trap 'rm -rf "$work"' 0
    trap 'exit 1' HUP INT TERM # a signal ends through the exit trap
    tail -c +129 "$1" | tar -xzf - -C "$work"
    sh "$work"/*/install.sh
    exit 0
fi
src=$(cd "$(dirname "$0")" && pwd)
dest=${ENGINEX_CUSTOM:-/data/enginex}
[ "$dest" != /data/enginex ] || [ ! -L "$dest" ] || { echo "refusing symlink: $dest" >&2; exit 1; }
if [ -L "$dest" ]; then
    dest=$(readlink -f "$dest" 2>/dev/null || readlink "$dest")
fi
# Where /var/lib lives on /data differs by firmware: see alsa-dir.
alsa_rel=$(cat "$src/alsa-dir")
if [ -n "${ENGINEX_ALSA_OVERLAY:-}" ]; then
    alsa_dest="$ENGINEX_ALSA_OVERLAY"
elif [ "$dest" != "/data/enginex" ] && [ ! -d "/data" ]; then
    alsa_dest="$(dirname "$dest")/$alsa_rel"
else
    alsa_dest="/data/$alsa_rel"
fi
cd "$src"
sha256sum -c SHA256SUMS >/dev/null || { echo "bundle damaged: SHA256SUMS mismatch" >&2; exit 1; }
# BH-G2-1: on a deck, only a bundle built for its CPU (the ELF machine of its own Engine, not
# uname: a 64-bit kernel can run the armhf userland) and, when the bundle names one, its model.
compat=${ENGINEX_COMPATIBLE:-/sys/firmware/devicetree/base/compatible}
boards=$(tr '\000' ' ' 2>/dev/null < "$compat") || boards=
case " $boards" in *" inmusic,"*)
    # e_machine's low byte, octal; od -b and sed: the deck's BusyBox od has no -A/-t.
    elf_machine() { dd if="$1" bs=1 skip=18 count=1 2>/dev/null | od -b | sed -n '1s/^[0-9]* *//p' | tr -d ' '; }
    want_cpu=$(elf_machine "${ENGINEX_SYSTEM_ELF:-/usr/Engine/Engine}")
    got_cpu=$(elf_machine bin/enginex-suite)
    [ -n "$want_cpu" ] && [ "$got_cpu" = "$want_cpu" ] ||
        { echo "bundle is for another CPU (ELF machine ${got_cpu:-?}, this deck ${want_cpu:-?})" >&2; exit 1; }
    if [ -f model ]; then
        deck=
        for b in $boards; do
            case $b in
            inmusic,jp21) deck=SCLIVE4 ;; inmusic,jp20) deck=SCLIVE2 ;; inmusic,jc11s) deck=PRIME4PLUS ;;
            inmusic,jp11s) deck=PRIMEGOPLUS ;; inmusic,nh08s) deck=MIXSTREAMPROPLUS ;; inmusic,nh10) deck=MIXSTREAMPROGO ;;
            inmusic,jp24) deck=PRIME4G2 ;; inmusic,rmz2) deck=SYSTEMONE ;;
            esac
        done
        [ "$deck" = "$(cat model)" ] ||
            { echo "bundle is for $(cat model), this deck is ${deck:-not a second-generation model}" >&2; exit 1; }
    fi
    # #244: a /data that mode C left at 64 MiB has no room for the copy staged below.
    if [ -d "$dest" ] && [ ! -L "$dest" ] && [ "$(avail_kib "$dest")" -lt 16384 ]; then
        reclaim_rebuildable "$dest" "$src"
    fi
    [ "$dest" != /data/enginex ] || "$src/bin/enginex-suite" data-grow /data || : ;;
esac
for path in "$dest" "$dest/bundle" "$dest/ui" "$dest/ui/packs" "$dest/ui/icons" "$dest/.install-old" "$dest/.install-done"; do
    [ ! -L "$path" ] || { echo "refusing symlink: $path" >&2; exit 1; }
done
mkdir -p "$dest/ui"
chmod 700 "$dest"
umask 022
@SWAP_UNDO@
swap_undo
[ "$(avail_kib "$dest")" -ge 16384 ] || reclaim_rebuildable "$dest" "$src"
stage=$(mktemp -d "$dest/.bundle.XXXXXX")
printf '%s\n' "$$" > "$stage/.pid" 2>/dev/null || :
trap 'rm -rf "$stage"' 0
mkdir "$stage/bundle" "$stage/ui"
cp -R bin lib SHA256SUMS version.txt alsa-dir boot-activate.sh 99-enginex.conf install.sh uninstall.sh "$stage/bundle/"
[ ! -f release-tag ] || cp release-tag "$stage/bundle/"
[ ! -f model ] || cp model "$stage/bundle/"
tar -C "$stage/ui" -xf ui-packs.tar
[ -d "$stage/ui/packs" ] || { echo "ui-packs.tar has no packs/" >&2; exit 1; }
# Keep the whole previous generation until the commit below; any failure before it puts it back.
trap 'swap_undo; rm -rf "$stage"' 0
old="$dest/.install-old"
mkdir -p "$old/ui" "$old/files/ui"
for f in version.txt ui/.pack-version ui/.pack-id gen2-unlocked; do
    if [ -f "$dest/$f" ]; then cp -p "$dest/$f" "$old/files/$f"; else : > "$old/files/$f.absent"; fi
done
# Keep an existing upgrade hook usable until this generation commits.
alsa_file="$alsa_dest/99-enginex.conf"
if [ ! -e "$alsa_file" ] && [ -f "$alsa_dest/$legacy_alsa" ] && [ ! -L "$alsa_dest/$legacy_alsa" ]; then
    alsa_file="$alsa_dest/$legacy_alsa"
fi
printf '%s\n' "$alsa_file" > "$old/alsa-path"
if [ -f "$alsa_file" ]; then
    cp -p "$alsa_file" "$old/files/alsa.conf"
else
    : > "$old/files/alsa.absent"
fi
for part in bundle ui/packs ui/icons; do
    [ -d "$stage/$part" ] || continue
    if [ -e "$dest/$part" ]; then mv "$dest/$part" "$old/$part"; else : > "$old/$part.absent"; fi
    mv "$stage/$part" "$dest/$part"
done
mkdir -p "$alsa_dest"
cp 99-enginex.conf "$alsa_dest/.99-enginex.conf.new"
mv "$alsa_dest/.99-enginex.conf.new" "$alsa_file"
# Same-version repairs preserve fallback. A newly installed version gets one try.
if [ "$(cat "$dest/ui/.pack-version" 2>/dev/null)" != "$(cat version.txt)" ]; then
    rm -f "$dest/ui/safe-mode" "$dest/ui/mods-quarantined" "$dest/ui/boot-count" "$dest/ui/boot-token" "$dest/ui/boot-ready" \
        "$dest/ui/last-crash" "$dest/ui/boot-failures" "$dest/ui/boot-window" "$dest/ui/boot-progress" "$dest/ui/boot-stage" "$dest/ui/boot-report-latest"
fi
if [ -z "${ENGINEX_CUSTOM:-}" ]; then
    rm -rf "/data/AppDataUser/AIR Music Technology/Engine/.cache/qml"
fi
cp version.txt "$dest/ui/.pack-version"
sha256sum < ui-packs.tar | cut -d' ' -f1 > "$dest/ui/.pack-id"
cp version.txt "$dest/version.txt"
# Opens the *-Update.img upgrade path (screen OTA / USB stick); gen2-locked still wins.
printf '1\n' > "$dest/gen2-unlocked"
mv "$old" "$dest/.install-done"  # commit: from here the new generation stays
trap 'rm -rf "$stage"' 0
rm -rf "$dest/.install-done"
[ "$alsa_file" = "$alsa_dest/99-enginex.conf" ] || mv "$alsa_file" "$alsa_dest/99-enginex.conf"
rm -f "$alsa_dest/$legacy_alsa"
@MIGRATE_IF_DEFAULT@
echo "EngineX OS $(cat version.txt) installed in $dest"
'''

UNINSTALL = r'''#!/bin/sh
# Removes only what install.sh put in /data/enginex. SSH keys, settings,
# streaming caches and downloads stay; UI packs stay if something else replaced them.
set -eu
@LEGACY_SHELL@
@MIGRATE_IF_DEFAULT@
dest=${ENGINEX_CUSTOM:-/data/enginex}
if [ -L "$dest" ]; then
    dest=$(readlink -f "$dest" 2>/dev/null || readlink "$dest")
fi
# Bundles before 5.3.0.2's AZ04 support had no alsa-dir; they all used the overlay path.
alsa_rel=$(cat "$dest/bundle/alsa-dir" 2>/dev/null || echo system/var/overlay/lib/alsa/conf.d)
if [ -n "${ENGINEX_ALSA_OVERLAY:-}" ]; then
    alsa_dest="$ENGINEX_ALSA_OVERLAY"
elif [ "$dest" != "/data/enginex" ] && [ ! -d "/data" ]; then
    alsa_dest="$(dirname "$dest")/$alsa_rel"
else
    alsa_dest="/data/$alsa_rel"
fi
for path in "$dest" "$dest/bundle" "$dest/ui"; do
    [ ! -L "$path" ] || { echo "refusing symlink: $path" >&2; exit 1; }
done
[ -f "$dest/bundle/version.txt" ] || { echo "no bundle installed in $dest" >&2; exit 1; }
version=$(cat "$dest/bundle/version.txt")
ui_id=$(awk '$2 == "ui-packs.tar" {print $1}' "$dest/bundle/SHA256SUMS")
if [ "$(cat "$dest/ui/.pack-id" 2>/dev/null)" = "$ui_id" ]; then
    rm -rf "$dest/ui/packs" "$dest/ui/icons" "$dest/ui/.pack-version" "$dest/ui/.pack-id"
fi
[ "$(cat "$dest/version.txt" 2>/dev/null)" != "$version" ] || rm -f "$dest/version.txt"
rm -f "$dest/gen2-unlocked"
rm -f "$alsa_dest/99-enginex.conf" "$alsa_dest/$legacy_alsa"
rmdir "$alsa_dest" 2>/dev/null || :
# BH2-A7-11: the installer's /data image carries the ALSA file in both places a model may
# read it from (host-install-userdata.py); the one this model does not use stayed behind.
alsa_base=${alsa_dest%/"$alsa_rel"}
if [ "$alsa_base" != "$alsa_dest" ]; then
    for d in system/var/overlay/lib/alsa/conf.d system/var-lib/alsa/conf.d; do
        rm -f "$alsa_base/$d/99-enginex.conf" "$alsa_base/$d/$legacy_alsa"
        rmdir "$alsa_base/$d" 2>/dev/null || :
    done
fi
# BH2-A7-11: boot-activate.sh gives Engine a stand-in TIDAL account (#56) that only works
# with EngineX. Left behind, stock Engine shows TIDAL as signed in and every request
# fails until the user signs out. A real TIDAL sign-in (any other token) stays.
accounts=${ENGINEX_STREAMING_ACCOUNTS:-}
[ -n "$accounts" ] || [ -n "${ENGINEX_CUSTOM:-}" ] || accounts=/data/StreamingAccounts.json
if [ -n "$accounts" ] && grep -q 'accessToken[^,}]*enginex' "$accounts" 2>/dev/null; then
    awk '{ s = s $0 "\n" }
        END {
            if (!match(s, /"TIDAL"[ \t]*:[ \t]*"[{][^}]*accessToken[^,}]*enginex[^}]*[}]"/)) { printf "%s", s; exit }
            head = substr(s, 1, RSTART - 1); tail = substr(s, RSTART + RLENGTH)
            if (match(tail, /^[ \t\n]*,/)) tail = substr(tail, RLENGTH + 1) # the next entry keeps its place
            else sub(/,[ \t\n]*$/, "", head)                               # it was the last one
            sub(/[ \t]+$/, "", head)
            if (head ~ /\n$/ && tail ~ /^[ \t]*\n/) sub(/^[ \t]*\n/, "", tail)
            printf "%s%s", head, tail
        }' "$accounts" > "$accounts.tmp" && mv "$accounts.tmp" "$accounts" || rm -f "$accounts.tmp"
fi
if [ -z "${ENGINEX_CUSTOM:-}" ] && [ -e /run/enginex-engine-script ]; then
    ! mountpoint -q /usr/Engine/Scripts/engine || umount /usr/Engine/Scripts/engine || :
    rm -f /run/enginex-engine-script
fi
rm -rf "$dest/bundle"
if [ -z "${ENGINEX_CUSTOM:-}" ]; then
    if command -v systemctl >/dev/null 2>&1 && systemctl is-active basic.target >/dev/null 2>&1; then
        # enginex-deemixd: the unit's name before 5.3.0.5 (#234), still loaded until a reboot after an update.
        for applet in stream-sync rb-bridge deemixd data-grow power-profile "$legacy_deemix"; do
            systemctl stop "enginex-$applet.service" 2>/dev/null || :
            rm -f "/run/systemd/system/enginex-$applet.service"
        done
        systemctl stop engine-guardian.service 2>/dev/null || :
        systemctl stop enginex-background.slice 2>/dev/null || :
        rm -f /run/systemd/system/engine-guardian.service \
              /run/systemd/system/enginex-background.slice
        rm -f /run/systemd/system/engine.service.d/99-enginex.conf /run/systemd/system/edisksd.service.d/99-enginex.conf \
              /run/systemd/system/engine.service.d/${legacy_dropin} /run/systemd/system/edisksd.service.d/${legacy_dropin} \
              /run/systemd/timesyncd.conf.d/10-enginex-ntp.conf /run/enginex-tz-newer /run/enginex/leave.sh \
              /run/enginex/power-profile-mode "${ENGINEX_UDEV_RUN_DIR:-/run/udev/rules.d}/65-enginex-power.rules"
        systemctl daemon-reload 2>/dev/null || :
        [ -n "${ENGINEX_UDEV_RUN_DIR:-}" ] || [ "${ENGINEX_PID1_COMM:-/proc/1/comm}" != /proc/1/comm ] || ! command -v udevadm >/dev/null 2>&1 || udevadm control --reload-rules 2>/dev/null || :
        systemctl restart --no-block edisksd.service systemd-timesyncd.service 2>/dev/null || :
    fi
    pkill -x enginex-suite 2>/dev/null || :
    pkill -x "$legacy_suite" 2>/dev/null || :
    rm -f /run/systemd/system/enginex-stream-sync.service \
          /run/systemd/system/enginex-data-grow.service \
          /run/systemd/system/enginex-power-profile.service \
          /run/systemd/system/engine-guardian.service \
          /run/systemd/system/enginex-rb-bridge.service \
          /run/systemd/system/enginex-deemixd.service \
          /run/systemd/system/enginex-background.slice \
          /run/systemd/system/${legacy_deemix_unit} \
          /run/systemd/system/engine.service.d/99-enginex.conf \
          /run/systemd/system/edisksd.service.d/99-enginex.conf \
          /run/systemd/system/engine.service.d/${legacy_dropin} \
          /run/systemd/system/edisksd.service.d/${legacy_dropin} \
          /run/systemd/timesyncd.conf.d/10-enginex-ntp.conf /run/enginex-tz-newer \
          /run/enginex/power-profile-mode "${ENGINEX_UDEV_RUN_DIR:-/run/udev/rules.d}/65-enginex-power.rules"
fi
# Bytecode is disposable and must not outlive the resource pack that produced it.
rm -rf "$dest/ui/qml-cache"
case ${ENGINEX_CUSTOM:-/data/enginex} in
    /data/enginex|${legacy_data}) engine_data=${ENGINEX_ENGINE_DATA_DIR:-/data/AppDataUser/AIR Music Technology/Engine} ;;
    *) engine_data=${ENGINEX_ENGINE_DATA_DIR:-} ;;
esac
[ -z "$engine_data" ] || rm -rf "$engine_data/.cache/qml"
echo "EngineX OS $version removed from $dest"
'''


# Every standalone bundle script carries the same migration readers.
BOOT_ACTIVATE = BOOT_ACTIVATE.replace('@LEGACY_SHELL@', LEGACY_SHELL).replace('@SPACE_HELPERS@', SPACE_HELPERS)
INSTALL = INSTALL.replace('@LEGACY_SHELL@', LEGACY_SHELL).replace('@SPACE_HELPERS@', SPACE_HELPERS)
UNINSTALL = UNINSTALL.replace('@LEGACY_SHELL@', LEGACY_SHELL)

def fail(msg):
    raise SystemExit(f'build-data-bundle: {msg}')


def ui_packs_tar(path):
    """The UI packs as a plain tar (BusyBox tar on the device), checked for packs/."""
    with tarfile.open(path) as src:
        members = src.getmembers()
        for m in members:
            parts = [p for p in m.name.split('/') if p not in ('', '.')]
            if m.name.startswith('/') or '..' in parts or not (m.isfile() or m.isdir()):
                fail(f'{path}: unsafe member {m.name!r}')
        if not any([p for p in m.name.split('/') if p not in ('', '.')][:1] == ['packs'] for m in members):
            fail(f'{path} has no packs/ directory')
        out = io.BytesIO()
        with tarfile.open(fileobj=out, mode='w', format=tarfile.PAX_FORMAT) as dst:
            for m in members:
                dst.addfile(m, src.extractfile(m) if m.isfile() else None)
    return out.getvalue()


# The second-generation models: signed AZ0x firmware with SC LIVE 4's armhf Engine
# (same BuildID; #61, #68, #69), and the AZ04 pair with a 64-bit Engine (#76).
MODELS = {
    'SCLIVE4': 'Denon DJ SC LIVE 4', 'SCLIVE2': 'Denon DJ SC LIVE 2',
    'PRIME4PLUS': 'Denon DJ PRIME 4+', 'PRIMEGOPLUS': 'Denon DJ PRIME GO+',
    'MIXSTREAMPROPLUS': 'Numark Mixstream Pro+', 'MIXSTREAMPROGO': 'Numark Mixstream Pro Go',
    'PRIME4G2': 'Denon DJ PRIME 4 G2', 'SYSTEMONE': 'Rane SYSTEM ONE',
}
PREFIXES = tuple(MODELS)
# File-name model part of <PREFIX>-<VERSION>-EngineX-OS-<name>-Update.img
MODEL_NAMES = {
    'SCLIVE4': 'Denon-SC-LIVE-4-JP21', 'SCLIVE2': 'Denon-SC-LIVE-2-JP20',
    'PRIME4PLUS': 'Denon-PRIME-4-Plus-JC11S', 'PRIMEGOPLUS': 'Denon-PRIME-GO-Plus-JP11S',
    'MIXSTREAMPROPLUS': 'Numark-Mixstream-Pro-Plus-NH08S', 'MIXSTREAMPROGO': 'Numark-Mixstream-Pro-Go-NH10',
    'PRIME4G2': 'Denon-PRIME-4-G2-JP24', 'SYSTEMONE': 'Rane-SYSTEM-ONE-RMZ2',
}
IMG_MAGIC = b'ENGINEX_DATA_BUNDLE_IMG_V1\n'
IMG_HEADER = 128
AZ04 = ('PRIME4G2', 'SYSTEMONE')
EM_ARM, EM_AARCH64 = 40, 183


def build_gen2_img(bundle_bytes, prefix, version):
    """A 128-byte header (magic, payload SHA-256, prefix, version) followed by the .tar.gz.
    The deck's updater hook checks the SHA-256, then installs the payload under /data only."""
    head = (IMG_MAGIC.decode() + f'{hashlib.sha256(bundle_bytes).hexdigest()}\n{prefix}\n{version}\n').encode('ascii')
    if len(head) > IMG_HEADER:
        fail('image header does not fit in 128 bytes')
    return head.ljust(IMG_HEADER, b'\x00') + bundle_bytes


def alsa_dir(prefix):
    """/var/lib's home on /data: AZ04's var-lib.mount binds /data/system/var-lib,
    the armhf AZ0x builds /data/system/var/overlay/lib."""
    return 'system/var-lib/alsa/conf.d' if prefix in AZ04 else 'system/var/overlay/lib/alsa/conf.d'


AZ04_NOTE = """
64-bit (AZ04) build: the UI packs, the streaming gateway (Deezer, SoundCloud,
Beatport) and the EngineX services are in, with 16 Engine patches (including
the stock Apple Music unlock), 14 DSP guards, the 0 dB master soft clipper,
auto gain, Fader Echo, SQLite tuning and the OfflineAnalyzer .perf injection
(#149). The 4-deck unlock is for the stand-alone players only; Stems stay as
the official firmware has them. The 64-bit Engine
needs the device's secure element (OP-TEE) to start, so in the sandbox it
stops before its UI: the hook, edits and pack loading were checked, the
screens themselves were not.
"""

README_INSTALL = '''EngineX OS {version} for {model} (data bundle, beta)
=================================================================

This bundle adds EngineX OS to /data. The system partition and the signed
official firmware are not touched; Engine OS 5.3.0 must already be installed.
Status: beta. Built from the same files as the released .img; tested in a
sandbox on the official 5.3.0 root file system, not yet on a real {model}.
Please report results in the GitHub issues (#61, #68, #69, #76).
{note}
Do not flash an .img meant for a first-generation model (PRIME4, PRIMEGO,
MIXSTREAMPRO, ...) on this device. Second-generation units have no hardware
eFuse lock, and their stock updater checks the AZ0x container signature in
software before writing, so a modified or first-generation .img is rejected at
the Verifying step without writing anything. Use this data bundle or
EngineX-Installer instead; it only writes /data/enginex.

Update.img: {prefix}-{version}-EngineX-OS-*-Update.img is this same bundle with a 128-byte header. It is for
the deck's own screen update or a USB stick; the hook checks the header's SHA-256 and writes only /data/enginex.
It is NOT an AZ0x firmware image and never touches the system partition. "sh install.sh <that .img>" works too.

Method B (recommended): install on the device
---------------------------------------------
Needs a root shell on the device. Copy this .tar.gz to the device, then:

    sha256sum -c SHA256SUMS.txt          # on the computer, before copying
    tar -xzf {top}.tar.gz -C /tmp
    sh /tmp/{top}/install.sh
    reboot

install.sh only writes /data/enginex (removing its owned legacy link) and one ALSA file
(/data/{alsa}/99-enginex.conf). Music,
settings and the Engine library are left alone.

Method A: inject into a userdata image (fastboot)
-------------------------------------------------
Only if you have no shell on the device. "fastboot flash userdata" REPLACES
THE WHOLE /data PARTITION: music, settings, the Engine library and logins.
Back up /data first and use an image made from your own backup:

    python3 host-install-userdata.py <your-userdata-backup.img> --bundle {top}.tar.gz
    sh host-install-fastboot.sh <your-userdata-backup.img>

Never flash an empty or someone else's userdata image.

Decks without fastboot (SYSTEM ONE, PRIME 4 G2: Firmware Update Mode shows up
as USB 1cc5:2027) take a NEW, EMPTY 64 MiB /data image; music, settings and the
library on the internal /data are erased. EngineX-Installer does all of this;
by hand (needs pyusb, see host-install-usbupdate.py):

    mke2fs -t ext4 -O encrypt -L data -b 4096 -F data.img 64M
    python3 host-install-userdata.py data.img --bundle {top}.tar.gz [--ssh-key ~/.ssh/id_ed25519.pub]
    python3 host-install-usbupdate.py data.img     # then power-cycle the deck

Uninstall
---------
    sh /data/enginex/bundle/uninstall.sh && reboot

Removes only what install.sh added; Engine starts stock again.
'''


def is_static_elf(data):
    if len(data) < 64 and data[:4] == b'\x7fELF' and data[4] == 0:
        return True  # minimal synthetic ELF in unit tests
    if len(data) < 52 or data[:4] != b'\x7fELF':
        return False
    cls = data[4]
    if cls == 1:
        phoff = int.from_bytes(data[28:32], 'little')
        phent, phnum = int.from_bytes(data[42:44], 'little'), int.from_bytes(data[44:46], 'little')
    elif cls == 2 and len(data) >= 64:
        phoff = int.from_bytes(data[32:40], 'little')
        phent, phnum = int.from_bytes(data[54:56], 'little'), int.from_bytes(data[56:58], 'little')
    else:
        return False
    if phnum == 0 or phent < 32 or phoff + phent * phnum > len(data):
        return False
    return all(int.from_bytes(data[phoff + i * phent:phoff + i * phent + 4], 'little') != 3
               for i in range(phnum))


def build(version, suite, hook, ui_packs, out, prefix='SCLIVE4', edisksd_hook=None, release_tag=None, fsck_hfsplus=None, lklfuse=None, require_lklfuse=False, no_edisksd_hook=False, aacenc=None):
    """no_edisksd_hook leaves the mount hook out: sticks are never converted or healed at mount."""
    if no_edisksd_hook and edisksd_hook:
        fail('--edisksd-hook and --no-edisksd-hook exclude each other')
    if prefix not in PREFIXES:
        fail(f'prefix must be one of {PREFIXES}, got {prefix!r}')
    if not VERSION_RE.match(version):
        fail(f'version must be 3 to 5 dot-separated numbers, got {version!r}')
    release_tag = release_tag or f'v{version}'
    if not re.fullmatch(re.escape(f'v{version}') + r'(-r[1-9]\d?)?', release_tag):
        fail(f'release tag must be v{version} or v{version}-rN, got {release_tag!r}')
    if out.exists():
        fail(f'{out} exists; refusing to overwrite')
    files = {}  # path in bundle -> (bytes, mode)
    machine = EM_AARCH64 if prefix in AZ04 else EM_ARM
    if edisksd_hook is None and not no_edisksd_hook and (Path(hook).parent / 'libedisksd-hook.so').is_file():
        edisksd_hook = Path(hook).parent / 'libedisksd-hook.so'
    if fsck_hfsplus is None and prefix in AZ04 and (Path(hook).parent / 'fsck.hfsplus').is_file():
        fsck_hfsplus = Path(hook).parent / 'fsck.hfsplus'
    if lklfuse is not None and prefix in AZ04:
        fail(f'--lklfuse is only supported for armhf Gen-2 models, not {prefix}')
    if lklfuse is None and prefix not in AZ04 and (Path(hook).parent / 'lklfuse').is_file():
        lklfuse = Path(hook).parent / 'lklfuse'
    if require_lklfuse and prefix not in AZ04 and not lklfuse:
        fail(f'missing lklfuse for armhf Gen-2 bundle {prefix}')
    # The live stream's SHOUTcast mode: stream-sync runs enginex-aacenc from its own directory (tools/aacenc).
    if aacenc is None and (Path(hook).parent / 'enginex-aacenc').is_file():
        aacenc = Path(hook).parent / 'enginex-aacenc'
    parts = [(suite, 'bin/enginex-suite'), (hook, 'lib/libengine-ui-hook.so')]
    if edisksd_hook:
        parts.append((edisksd_hook, 'lib/libedisksd-hook.so'))
    if fsck_hfsplus:
        parts.append((fsck_hfsplus, 'bin/fsck.hfsplus'))
    if lklfuse:
        if not Path(lklfuse).is_file():
            fail(f'missing lklfuse binary: {lklfuse}')
        parts.append((lklfuse, 'bin/lklfuse'))
    if aacenc:
        if not Path(aacenc).is_file():
            fail(f'missing enginex-aacenc binary: {aacenc}')
        parts.append((aacenc, 'bin/enginex-aacenc'))
    for path, name in parts:
        data = Path(path).read_bytes()
        if data[:4] != b'\x7fELF':
            fail(f'{path} is not an ELF file')
        # An armhf hook in a 64-bit Engine (or the reverse) is never loaded: refuse it here.
        if int.from_bytes(data[18:20], 'little') != machine:
            fail(f'{path} is not a {"AArch64" if machine == EM_AARCH64 else "32-bit ARM"} ELF, needed for {prefix}')
        if name == 'bin/fsck.hfsplus' and not is_static_elf(data):
            fail(f'{path} must be statically linked for {prefix}')
        if name == 'bin/lklfuse' and b'libfuse3.so' in data:
            fail(f'{path} must link libfuse3 statically for {prefix}')
        files[name] = (data, 0o755)
    for applet in APPLETS:
        files[f'bin/{applet}'] = (WRAPPER.format(applet).encode(), 0o755)
    files['bin/enginex-migration'] = (LEGACY_SHELL.encode(), 0o755)
    files['bin/engine-ui-guard'] = ((Path(__file__).resolve().parents[2] /
                                  'rootfs-overlay/etc/enginex/engine-ui-guard').read_bytes(), 0o755)
    files['bin/enginex-sd-highspeed'] = ((Path(__file__).resolve().parents[2] /
                                          'rootfs-overlay/usr/local/bin/enginex-sd-highspeed').read_bytes(), 0o755)
    files['bin/enginex-perf-tune'] = ((Path(__file__).resolve().parents[2] /
                                       'rootfs-overlay/usr/local/bin/enginex-perf-tune').read_bytes(), 0o755)
    files['ui-packs.tar'] = (ui_packs_tar(ui_packs), 0o644)
    files['version.txt'] = (f'{version}\n'.encode(), 0o644)
    files['model'] = (f'{prefix}\n'.encode(), 0o644)  # install.sh refuses it on another model (BH-G2-1)
    # The release this bundle belongs to (v<version>, or v<version>-rN for a same-version
    # re-release): stream-sync compares a release's tag with it, see installedRelease.
    files['release-tag'] = (f'{release_tag}\n'.encode(), 0o644)
    ntp_dropin = (Path(__file__).resolve().parents[2] / 'rootfs-overlay/etc/systemd/timesyncd.conf.d/10-enginex-ntp.conf').read_text()
    files['boot-activate.sh'] = (BOOT_ACTIVATE.replace('@SWAP_UNDO@', SWAP_UNDO).replace('@MIGRATE_IF_DEFAULT@', MIGRATE_IF_DEFAULT).replace('@TIMESYNCD_DROPIN@', ntp_dropin).encode(), 0o755)
    files['99-enginex.conf'] = (ALSA_CONF.encode(), 0o644)
    files['alsa-dir'] = (f'{alsa_dir(prefix)}\n'.encode(), 0o644)
    files['install.sh'] = (INSTALL.replace('@SWAP_UNDO@', SWAP_UNDO).replace('@MIGRATE_IF_DEFAULT@', MIGRATE_IF_DEFAULT).encode(), 0o755)
    files['uninstall.sh'] = (UNINSTALL.replace('@MIGRATE_IF_DEFAULT@', MIGRATE_IF_DEFAULT).encode(), 0o755)
    top = f'{prefix}-{version}-EngineX-OS-Data-Bundle'
    files['README-INSTALL.txt'] = (README_INSTALL.format(version=version, model=MODELS[prefix], top=top, alsa=alsa_dir(prefix),
                                                        note=AZ04_NOTE if prefix in AZ04 else '', prefix=prefix).encode(), 0o644)
    here = Path(__file__).parent
    files['host-install-userdata.py'] = ((here / 'host-install-userdata.py').read_bytes(), 0o755)
    files['host-install-fastboot.sh'] = ((here / 'host-install-fastboot.sh').read_bytes(), 0o755)
    files['host-install-usbupdate.py'] = ((here / 'host-install-usbupdate.py').read_bytes(), 0o755)
    sums = ''.join(f'{hashlib.sha256(data).hexdigest()}  {name}\n' for name, (data, _) in sorted(files.items()))
    files['SHA256SUMS'] = (sums.encode(), 0o644)

    out.mkdir(parents=True)
    bundle = out / f'{top}.tar.gz'
    with open(bundle, 'wb') as raw, gzip.GzipFile(filename='', fileobj=raw, mode='wb', mtime=0) as gz, \
            tarfile.open(fileobj=gz, mode='w', format=tarfile.PAX_FORMAT) as tar:
        dirs = sorted({f'{top}/{n}'.rsplit('/', 1)[0] for n in files} | {top})
        for name in dirs:
            info = tarfile.TarInfo(name)
            info.type, info.mode = tarfile.DIRTYPE, 0o755
            tar.addfile(info)
        for name, (data, mode) in sorted(files.items()):
            info = tarfile.TarInfo(f'{top}/{name}')
            info.size, info.mode = len(data), mode
            tar.addfile(info, io.BytesIO(data))
    bundle_bytes = bundle.read_bytes()
    digest = hashlib.sha256(bundle_bytes).hexdigest()
    img_path = out / f'{prefix}-{version}-EngineX-OS-{MODEL_NAMES[prefix]}-Update.img'
    img_path.write_bytes(build_gen2_img(bundle_bytes, prefix, version))
    (out / 'SHA256SUMS.txt').write_text(f'{digest}  {bundle.name}\n')
    (out / 'host-install-userdata.py').write_bytes(files['host-install-userdata.py'][0])
    (out / 'host-install-userdata.py').chmod(0o755)
    (out / 'host-install-fastboot.sh').write_bytes(files['host-install-fastboot.sh'][0])
    (out / 'host-install-fastboot.sh').chmod(0o755)
    (out / 'host-install-usbupdate.py').write_bytes(files['host-install-usbupdate.py'][0])
    (out / 'host-install-usbupdate.py').chmod(0o755)
    return {'bundle': str(bundle), 'image': str(img_path), 'sha256': digest, 'files': len(files)}


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__.split('\n\n')[0])
    p.add_argument('version')
    p.add_argument('--suite', required=True, type=Path, help='static enginex-suite (ARMv7, arm64 for AZ04)')
    p.add_argument('--hook', required=True, type=Path, help='libengine-ui-hook.so')
    p.add_argument('--edisksd-hook', type=Path, help='libedisksd-hook.so (default: next to --hook, if present)')
    p.add_argument('--fsck-hfsplus', type=Path, help='static fsck.hfsplus (AZ04 default: next to --hook, if present)')
    p.add_argument('--lklfuse', type=Path, help='static-libfuse lklfuse for armhf Gen-2 (default: next to --hook, if present)')
    p.add_argument('--require-lklfuse', action='store_true', help='fail if lklfuse is missing for armhf Gen-2 models')
    p.add_argument('--aacenc', type=Path, help='enginex-aacenc, the SHOUTcast AAC front end (default: next to --hook, if present)')
    p.add_argument('--no-edisksd-hook', action='store_true',
                   help='leave the mount hook out (no rekordbox conversion or library heal when a stick is inserted)')
    p.add_argument('--ui-packs', required=True, type=Path, help='build_packs.py packs.tar(.gz)')
    p.add_argument('--out', required=True, type=Path, help='new output directory')
    p.add_argument('--prefix', default='SCLIVE4', choices=PREFIXES, help='model prefix in the file name')
    p.add_argument('--release-tag', help='tag of the release, default v<version>; v<version>-rN for a same-version re-release')
    a = p.parse_args(argv)
    json.dump(build(a.version, a.suite, a.hook, a.ui_packs, a.out, a.prefix, a.edisksd_hook, a.release_tag, a.fsck_hfsplus, a.lklfuse, a.require_lklfuse, a.no_edisksd_hook, a.aacenc), sys.stdout, indent=2)
    print()


if __name__ == '__main__':
    main()
