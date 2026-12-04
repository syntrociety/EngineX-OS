#!/usr/bin/env bash
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export ENGINEX_MIGRATION=$ROOT/rootfs-overlay/usr/libexec/enginex-migration
PERF=$ROOT/rootfs-overlay/usr/local/bin/enginex-perf-tune
GUARD=$ROOT/rootfs-overlay/etc/enginex/engine-ui-guard
UDEV_RULE=$ROOT/rootfs-overlay/etc/udev/rules.d/65-enginex-power.rules
POWER_UNIT=$ROOT/rootfs-overlay/etc/systemd/system/enginex-power-profile.service

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
ok() { printf 'ok: %s\n' "$*"; }
has() { grep -Fq -- "$1" "$2" || fail "$2 missing $1"; }
eq() {
    local want=$1 file=$2 got
    IFS= read -r got < "$file" || fail "cannot read $file"
    [ "$got" = "$want" ] || fail "$file = '$got', want '$want'"
}

setup_sys_fixture() {
    rm -rf "$TMP/sys" "$TMP/proc" "$TMP/ui" "$TMP/run-guard" "$TMP/power-mode"
    mkdir -p "$TMP/sys" "$TMP/proc" "$TMP/ui" "$TMP/run-guard"
    export ENGINEX_SYS_ROOT=$TMP/sys
    export ENGINEX_PROC_ROOT=$TMP/proc
    export ENGINEX_UI_DIR=$TMP/ui
    export ENGINEX_LEGACY_UI_DIR=$TMP/legacy-ui
    export ENGINEX_POWER_STATE_FILE=$TMP/power-mode

    for cpu in 0 1 2 3; do
        mkdir -p "$TMP/sys/devices/system/cpu/cpu$cpu/cpufreq"
        printf 'performance\n' > "$TMP/sys/devices/system/cpu/cpu$cpu/cpufreq/scaling_governor"
        printf '408000\n' > "$TMP/sys/devices/system/cpu/cpu$cpu/cpufreq/scaling_min_freq"
    done
    mkdir -p "$TMP/sys/devices/system/cpu/cpufreq/ondemand"
    for k in up_threshold sampling_down_factor ignore_nice_load; do
        printf '0\n' > "$TMP/sys/devices/system/cpu/cpufreq/ondemand/$k"
    done

    local gpu=$TMP/sys/class/devfreq/ffa30000.gpu
    mkdir -p "$gpu"
    printf 'performance\n' > "$gpu/governor"
    printf '100000000 200000000 300000000 400000000\n' > "$gpu/available_frequencies"
    printf '400000000\n' > "$gpu/min_freq"

    mkdir -p "$TMP/sys/class/thermal/thermal_zone0"
    printf '45000\n' > "$TMP/sys/class/thermal/thermal_zone0/temp"

    mkdir -p "$TMP/sys/module/usbcore/parameters"
    printf '0\n' > "$TMP/sys/module/usbcore/parameters/autosuspend"
    mkdir -p "$TMP/sys/class/scsi_host/host0"
    printf 'min_power\n' > "$TMP/sys/class/scsi_host/host0/link_power_management_policy"

    mkdir -p "$TMP/sys/block/sda/device/power" "$TMP/sys/block/sda/queue"
    printf 'auto\n' > "$TMP/sys/block/sda/device/power/control"
    printf '0\n' > "$TMP/sys/block/sda/device/power/autosuspend_delay_ms"
    printf '[none] mq-deadline kyber\n' > "$TMP/sys/block/sda/queue/scheduler"
    printf '128\n' > "$TMP/sys/block/sda/queue/read_ahead_kb"

    # USB tree:
    # - usb1: root hub (bDeviceClass 09 + child 1-0:1.0 bInterfaceClass 09) -> auto on battery
    # - 1-1: audio interface (child 1-1:1.0 bInterfaceClass 01) -> stays on
    # - 1-2: CDC interface (child 1-2:1.0 bInterfaceClass 02) -> stays on
    # - 1-3: HID controller (child 1-3:1.0 bInterfaceClass 03) -> stays on
    # - 1-4: mass storage (child 1-4:1.0 bInterfaceClass 08) -> stays on
    # - 1-5: vendor DMX/lighting (child 1-5:1.0 bInterfaceClass ff) -> stays on
    # - 1-6: JMicron SATA bridge (idVendor 152d, bDeviceClass 00) -> stays on
    # - 1-7: unused wireless/misc device (bDeviceClass e0) -> auto on battery
    local d
    mkdir -p "$TMP/sys/bus/usb/devices/usb1/power" "$TMP/sys/bus/usb/devices/usb1/1-0:1.0"
    printf '09\n' > "$TMP/sys/bus/usb/devices/usb1/bDeviceClass"
    printf '09\n' > "$TMP/sys/bus/usb/devices/usb1/1-0:1.0/bInterfaceClass"
    printf 'auto\n' > "$TMP/sys/bus/usb/devices/usb1/power/control"

    for spec in "1-1:01" "1-2:02" "1-3:03" "1-4:08" "1-5:ff"; do
        d=${spec%%:*}
        mkdir -p "$TMP/sys/bus/usb/devices/$d/power" "$TMP/sys/bus/usb/devices/$d/$d:1.0"
        printf '00\n' > "$TMP/sys/bus/usb/devices/$d/bDeviceClass"
        printf '%s\n' "${spec##*:}" > "$TMP/sys/bus/usb/devices/$d/$d:1.0/bInterfaceClass"
        printf 'auto\n' > "$TMP/sys/bus/usb/devices/$d/power/control"
    done

    mkdir -p "$TMP/sys/bus/usb/devices/1-6/power"
    printf '152d\n' > "$TMP/sys/bus/usb/devices/1-6/idVendor"
    printf '00\n' > "$TMP/sys/bus/usb/devices/1-6/bDeviceClass"
    printf 'auto\n' > "$TMP/sys/bus/usb/devices/1-6/power/control"

    mkdir -p "$TMP/sys/bus/usb/devices/1-7/power"
    printf 'e0\n' > "$TMP/sys/bus/usb/devices/1-7/bDeviceClass"
    printf 'auto\n' > "$TMP/sys/bus/usb/devices/1-7/power/control"

    # Untouched RT audio / IRQ invariants (#237/#298)
    mkdir -p "$TMP/sys/devices/virtual/workqueue"
    printf '6\n' > "$TMP/sys/devices/virtual/workqueue/cpumask"
    mkdir -p "$TMP/proc/sys/vm" "$TMP/proc/sys/fs" "$TMP/proc/irq/42"
    for knob in vm/swappiness vm/vfs_cache_pressure vm/dirty_background_ratio vm/dirty_ratio fs/file-max; do
        printf '0\n' > "$TMP/proc/sys/$knob"
    done
    printf '1\n' > "$TMP/proc/irq/42/smp_affinity"
}

set_power_supplies() {
    rm -rf "$TMP/sys/class/power_supply"
    local mode=$1
    if [ "$mode" = none ]; then
        return 0
    fi
    if [ "$mode" = ac-only-offline ]; then
        mkdir -p "$TMP/sys/class/power_supply/az01-ac-power"
        printf 'Mains\n' > "$TMP/sys/class/power_supply/az01-ac-power/type"
        printf '0\n' > "$TMP/sys/class/power_supply/az01-ac-power/online"
        return 0
    fi
    local bat_status=$1 ac_online=$2
    mkdir -p "$TMP/sys/class/power_supply/az01-ac-power" "$TMP/sys/class/power_supply/sbs-3-000b"
    printf 'Mains\n' > "$TMP/sys/class/power_supply/az01-ac-power/type"
    printf '%s\n' "$ac_online" > "$TMP/sys/class/power_supply/az01-ac-power/online"
    printf 'Battery\n' > "$TMP/sys/class/power_supply/sbs-3-000b/type"
    printf '%s\n' "$bat_status" > "$TMP/sys/class/power_supply/sbs-3-000b/status"
}

assert_mains_knobs() {
    for cpu in 0 1 2 3; do
        eq ondemand "$TMP/sys/devices/system/cpu/cpu$cpu/cpufreq/scaling_governor"
        eq 1200000 "$TMP/sys/devices/system/cpu/cpu$cpu/cpufreq/scaling_min_freq"
    done
    eq 50 "$TMP/sys/devices/system/cpu/cpufreq/ondemand/up_threshold"
    eq 10 "$TMP/sys/devices/system/cpu/cpufreq/ondemand/sampling_down_factor"
    eq 1 "$TMP/sys/devices/system/cpu/cpufreq/ondemand/ignore_nice_load"
    eq simple_ondemand "$TMP/sys/class/devfreq/ffa30000.gpu/governor"
    eq 300000000 "$TMP/sys/class/devfreq/ffa30000.gpu/min_freq"
    eq -1 "$TMP/sys/module/usbcore/parameters/autosuspend"
    eq max_performance "$TMP/sys/class/scsi_host/host0/link_power_management_policy"
    eq on "$TMP/sys/block/sda/device/power/control"
    eq -1 "$TMP/sys/block/sda/device/power/autosuspend_delay_ms"
    for d in usb1 1-1 1-2 1-3 1-4 1-5 1-6 1-7; do
        eq on "$TMP/sys/bus/usb/devices/$d/power/control"
    done
    eq 6 "$TMP/sys/devices/virtual/workqueue/cpumask"
    eq 1 "$TMP/proc/irq/42/smp_affinity"
    eq mains:cool "$TMP/power-mode"
}

assert_battery_knobs() {
    for cpu in 0 1 2 3; do
        eq ondemand "$TMP/sys/devices/system/cpu/cpu$cpu/cpufreq/scaling_governor"
        eq 816000 "$TMP/sys/devices/system/cpu/cpu$cpu/cpufreq/scaling_min_freq"
    done
    eq 80 "$TMP/sys/devices/system/cpu/cpufreq/ondemand/up_threshold"
    eq 2 "$TMP/sys/devices/system/cpu/cpufreq/ondemand/sampling_down_factor"
    eq 1 "$TMP/sys/devices/system/cpu/cpufreq/ondemand/ignore_nice_load"
    eq simple_ondemand "$TMP/sys/class/devfreq/ffa30000.gpu/governor"
    eq 100000000 "$TMP/sys/class/devfreq/ffa30000.gpu/min_freq"
    eq 2 "$TMP/sys/module/usbcore/parameters/autosuspend"
    eq med_power_with_dipm "$TMP/sys/class/scsi_host/host0/link_power_management_policy"
    eq on "$TMP/sys/block/sda/device/power/control"
    eq -1 "$TMP/sys/block/sda/device/power/autosuspend_delay_ms"
    for d in 1-1 1-2 1-3 1-4 1-5 1-6; do
        eq on "$TMP/sys/bus/usb/devices/$d/power/control"
    done
    for d in usb1 1-7; do
        eq auto "$TMP/sys/bus/usb/devices/$d/power/control"
    done
    eq 6 "$TMP/sys/devices/virtual/workqueue/cpumask"
    eq 1 "$TMP/proc/irq/42/smp_affinity"
    eq battery:cool "$TMP/power-mode"
}

# 1. Non-battery mains deck & AC-online battery decks
setup_sys_fixture
set_power_supplies none
sh "$PERF"
assert_mains_knobs
ok "mains deck applies 1.2 GHz floor, 300 MHz GPU floor, and max USB/SATA power"

setup_sys_fixture
set_power_supplies Charging 1
sh "$PERF"
assert_mains_knobs
set_power_supplies Full 1
sh "$PERF"
assert_mains_knobs
ok "battery deck on AC (Charging/Full + online=1) stays on full mains profile"

# 2. Battery Discharging and Not charging + AC offline
setup_sys_fixture
set_power_supplies Discharging 0
sh "$PERF"
assert_battery_knobs
ok "battery Discharging applies 816 MHz CPU floor, 100 MHz GPU floor, and selective USB/SATA PM"

setup_sys_fixture
set_power_supplies "Not charging" 0
sh "$PERF"
assert_battery_knobs
ok "battery 'Not charging' with AC offline enters battery mode"

# 3. Mains-only deck reporting online=0 must stay mains
setup_sys_fixture
set_power_supplies ac-only-offline
sh "$PERF"
assert_mains_knobs
ok "non-battery deck with Mains online=0 stays in mains mode"

# 4. Thermal >85 C on mains lowers only GPU floor
setup_sys_fixture
set_power_supplies none
printf '90000\n' > "$TMP/sys/class/thermal/thermal_zone0/temp"
sh "$PERF"
eq 1200000 "$TMP/sys/devices/system/cpu/cpu0/cpufreq/scaling_min_freq"
eq 100000000 "$TMP/sys/class/devfreq/ffa30000.gpu/min_freq"
eq mains:hot "$TMP/power-mode"
ok "thermal >85 C drops GPU floor while keeping 1.2 GHz mains CPU floor"

# 5. Live AC <-> Battery transitions + --if-changed deduplication
setup_sys_fixture
set_power_supplies Full 1
sh "$PERF"
assert_mains_knobs
printf '999999\n' > "$TMP/sys/devices/system/cpu/cpu0/cpufreq/scaling_min_freq"
sh "$PERF" --if-changed
eq 999999 "$TMP/sys/devices/system/cpu/cpu0/cpufreq/scaling_min_freq"
set_power_supplies Discharging 0
sh "$PERF" --if-changed
assert_battery_knobs
set_power_supplies Charging 1
sh "$PERF" --if-changed
assert_mains_knobs
ok "live AC <-> Battery transitions and --if-changed deduplication work in both directions"

# 5b. Mains stays AC across thermal rise (>85 C), hysteresis hold (83 C), and cooldown (<=80 C)
setup_sys_fixture
set_power_supplies Full 1
sh "$PERF"
assert_mains_knobs
# Rise above 85 C while staying on AC -> --if-changed must re-apply and drop GPU floor.
printf '90000\n' > "$TMP/sys/class/thermal/thermal_zone0/temp"
sh "$PERF" --if-changed
eq 1200000 "$TMP/sys/devices/system/cpu/cpu0/cpufreq/scaling_min_freq"
eq 100000000 "$TMP/sys/class/devfreq/ffa30000.gpu/min_freq"
eq mains:hot "$TMP/power-mode"
# Stay hot (88 C) and inside 80-85 C hysteresis band (83 C) -> --if-changed must be a no-op.
printf '777777\n' > "$TMP/sys/class/devfreq/ffa30000.gpu/min_freq"
printf '88000\n' > "$TMP/sys/class/thermal/thermal_zone0/temp"
sh "$PERF" --if-changed
eq 777777 "$TMP/sys/class/devfreq/ffa30000.gpu/min_freq"
printf '83000\n' > "$TMP/sys/class/thermal/thermal_zone0/temp"
sh "$PERF" --if-changed
eq 777777 "$TMP/sys/class/devfreq/ffa30000.gpu/min_freq"
# Cool below hysteresis floor (<=80 C) -> --if-changed must re-apply and restore 300 MHz GPU floor.
printf '78000\n' > "$TMP/sys/class/thermal/thermal_zone0/temp"
sh "$PERF" --if-changed
eq 300000000 "$TMP/sys/class/devfreq/ffa30000.gpu/min_freq"
eq mains:cool "$TMP/power-mode"
ok "AC-only thermal transitions (>85C -> hot no-op/hysteresis -> <=80C) trigger --if-changed accurately"

# 6. Gen-1 udev rule & systemd unit assertions
[ -f "$UDEV_RULE" ] && [ -f "$POWER_UNIT" ] || fail "missing Gen-1 power rule or unit"
has 'SUBSYSTEM=="power_supply", ACTION=="change", TAG+="systemd", ENV{SYSTEMD_WANTS}+="enginex-power-profile.service"' "$UDEV_RULE"
grep -Fq 'RUN+=' "$UDEV_RULE" && fail "udev rule must not use RUN+="
has 'ExecStart=/usr/local/bin/enginex-perf-tune --if-changed' "$POWER_UNIT"
has 'CPUAffinity=3' "$POWER_UNIT"
has 'Nice=10' "$POWER_UNIT"
[ ! -e "$ROOT/rootfs-overlay/etc/systemd/system/multi-user.target.wants/enginex-power-profile.service" ] || fail "power-profile unit must be udev-activated only"
ok "Gen-1 udev rule and enginex-power-profile.service follow systemd handoff policy"

# 7. engine-ui-guard watch: 5s steady poll, zero forks in ui-ready, and passive-ADC fallback
REAL_SLEEP=$(command -v sleep)
ORIG_PATH=$PATH
mkdir -p "$TMP/watch-bin"
cat > "$TMP/watch-bin/sleep" <<SH
#!/bin/sh
printf '%s\n' "\$1" >> "$TMP/sleep.log"
exec "$REAL_SLEEP" 0.05
SH
for cmd in cat cut rm; do
    cat > "$TMP/watch-bin/$cmd" <<SH
#!/bin/sh
printf '%s\n' "$cmd" >> "$TMP/fork.log"
exit 1
SH
done
cat > "$TMP/mock-perf" <<SH
#!/bin/sh
printf '%s\n' "\$*" >> "$TMP/perf.calls"
PATH="$ORIG_PATH" exec sh "$PERF" "\$@"
SH
chmod +x "$TMP/watch-bin/"* "$TMP/mock-perf"

setup_watch_ui() {
    printf '100.00 0.00\n' > "$TMP/uptime"
    printf 'tok1\n' > "$TMP/ui/boot-token"
    printf 'tok1\n' > "$TMP/ui/boot-ready"
    printf 'ui-ready\n' > "$TMP/ui/boot-stage"
}

# Default idle interval in ui-ready is 5s (unset ENGINEX_BOOT_POLL_INTERVAL).
setup_sys_fixture
set_power_supplies Full 1
setup_watch_ui
PATH="$TMP/watch-bin:$ORIG_PATH" ENGINEX_BOOT_UPTIME="$TMP/uptime" ENGINEX_GUARD_RUN_DIR="$TMP/run-guard" \
    ENGINEX_PERF_TUNE="$TMP/mock-perf" sh "$GUARD" watch >/dev/null 2>&1 &
wpid=$!
for _ in $(seq 1 40); do
    [ -s "$TMP/sleep.log" ] && break
    "$REAL_SLEEP" 0.05
done
kill "$wpid" 2>/dev/null || :
wait "$wpid" 2>/dev/null || :
has '5' "$TMP/sleep.log"
[ ! -s "$TMP/fork.log" ] || fail "steady watch forked external tools: $(cat "$TMP/fork.log")"
[ ! -s "$TMP/perf.calls" ] || fail "steady watch invoked perf-tune without power change"
ok "engine-ui-guard watch sleeps 5s in ui-ready with zero cat/cut/rm forks"

# Passive-ADC fallback transitions Mains -> Battery -> Mains without uevents
rm -f "$TMP/sleep.log" "$TMP/fork.log" "$TMP/perf.calls"
PATH="$TMP/watch-bin:$ORIG_PATH" ENGINEX_BOOT_IDLE_POLL_INTERVAL=0.1 ENGINEX_BOOT_UPTIME="$TMP/uptime" ENGINEX_GUARD_RUN_DIR="$TMP/run-guard" \
    ENGINEX_PERF_TUNE="$TMP/mock-perf" sh "$GUARD" watch >/dev/null 2>&1 &
wpid=$!
"$REAL_SLEEP" 0.25
[ ! -s "$TMP/perf.calls" ] || fail "steady state before flip triggered perf-tune"
set_power_supplies Discharging 0
for _ in $(seq 1 30); do
    [ "$(cat "$TMP/power-mode" 2>/dev/null || true)" = battery:cool ] && break
    "$REAL_SLEEP" 0.05
done
assert_battery_knobs
set_power_supplies Charging 1
for _ in $(seq 1 30); do
    [ "$(cat "$TMP/power-mode" 2>/dev/null || true)" = mains:cool ] && break
    "$REAL_SLEEP" 0.05
done
assert_mains_knobs
kill "$wpid" 2>/dev/null || :
wait "$wpid" 2>/dev/null || :
[ "$(wc -l < "$TMP/perf.calls")" -eq 2 ] || fail "expected exactly 2 passive-ADC transitions, got: $(cat "$TMP/perf.calls")"
[ ! -s "$TMP/fork.log" ] || fail "passive-ADC watch forked cat/cut/rm: $(cat "$TMP/fork.log")"
ok "engine-ui-guard passive-ADC fallback triggers live battery/mains switches with zero steady forks"

# 8. engine-ui-guard watch thermal monitoring on a mains-only unit (cool -> hot -> hysteresis hold -> cool)
setup_sys_fixture
set_power_supplies none
setup_watch_ui
sh "$PERF"
assert_mains_knobs
rm -f "$TMP/sleep.log" "$TMP/fork.log" "$TMP/perf.calls"
PATH="$TMP/watch-bin:$ORIG_PATH" ENGINEX_BOOT_IDLE_POLL_INTERVAL=0.1 ENGINEX_BOOT_UPTIME="$TMP/uptime" ENGINEX_GUARD_RUN_DIR="$TMP/run-guard" \
    ENGINEX_PERF_TUNE="$TMP/mock-perf" sh "$GUARD" watch >/dev/null 2>&1 &
wpid=$!
"$REAL_SLEEP" 0.25
[ ! -s "$TMP/perf.calls" ] || fail "steady cool mains watch triggered perf-tune"
printf '90000\n' > "$TMP/sys/class/thermal/thermal_zone0/temp"
for _ in $(seq 1 30); do
    [ "$(cat "$TMP/power-mode" 2>/dev/null || true)" = mains:hot ] && break
    "$REAL_SLEEP" 0.05
done
eq mains:hot "$TMP/power-mode"
eq 100000000 "$TMP/sys/class/devfreq/ffa30000.gpu/min_freq"
# Inside 80-85 C hysteresis band must not retrigger perf-tune
printf '83000\n' > "$TMP/sys/class/thermal/thermal_zone0/temp"
"$REAL_SLEEP" 0.25
[ "$(wc -l < "$TMP/perf.calls")" -eq 1 ] || fail "hysteresis band retriggered perf-tune: $(cat "$TMP/perf.calls")"
# Cooling below 80 C restores 300 MHz GPU floor
printf '78000\n' > "$TMP/sys/class/thermal/thermal_zone0/temp"
for _ in $(seq 1 30); do
    [ "$(cat "$TMP/power-mode" 2>/dev/null || true)" = mains:cool ] && break
    "$REAL_SLEEP" 0.05
done
assert_mains_knobs
kill "$wpid" 2>/dev/null || :
wait "$wpid" 2>/dev/null || :
[ "$(wc -l < "$TMP/perf.calls")" -eq 2 ] || fail "expected exactly 2 thermal transitions, got: $(cat "$TMP/perf.calls")"
[ ! -s "$TMP/fork.log" ] || fail "thermal watch forked cat/cut/rm: $(cat "$TMP/fork.log")"
ok "engine-ui-guard watch handles mains thermal hot/hysteresis/cool GPU scaling with zero steady forks"

# 9. Wi-Fi power_save is off on mains (full speed) and on while discharging on battery
setup_sys_fixture
mkdir -p "$TMP/sys/class/net/wlan0" "$TMP/iw-bin" "$TMP/suite-bin"
cat > "$TMP/iw-bin/iw" <<SH
#!/bin/sh
printf 'iw %s\n' "\$*" >> "$TMP/iw.log"
SH
cat > "$TMP/suite-bin/enginex-suite-exec" <<SH
#!/bin/sh
printf 'suite %s\n' "\$*" >> "$TMP/suite.log"
SH
chmod +x "$TMP/iw-bin/iw" "$TMP/suite-bin/enginex-suite-exec"
set_power_supplies none
PATH="$TMP/iw-bin:$ORIG_PATH" sh "$PERF"
set_power_supplies Discharging 0
PATH="$TMP/iw-bin:$ORIG_PATH" sh "$PERF" --if-changed
set_power_supplies Charging 1
PATH="$TMP/iw-bin:$ORIG_PATH" sh "$PERF" --if-changed
expected_iw=$(printf 'iw dev wlan0 set power_save off\niw dev wlan0 set power_save on\niw dev wlan0 set power_save off\n')
[ "$(cat "$TMP/iw.log")" = "$expected_iw" ] || fail "unexpected iw calls: $(cat "$TMP/iw.log")"
# Fallback to enginex-suite-exec when stock iw is absent
setup_sys_fixture
mkdir -p "$TMP/sys/class/net/wlan0"
set_power_supplies none
PATH="$TMP/suite-bin:/usr/bin:/bin" sh "$PERF"
set_power_supplies Discharging 0
PATH="$TMP/suite-bin:/usr/bin:/bin" sh "$PERF" --if-changed
expected_suite=$(printf 'suite iw dev wlan0 set power_save off\nsuite iw dev wlan0 set power_save on\n')
[ "$(cat "$TMP/suite.log")" = "$expected_suite" ] || fail "unexpected suite iw calls: $(cat "$TMP/suite.log")"
ok "Wi-Fi power_save toggles off on mains and on on battery (iw + enginex-suite-exec fallback)"
