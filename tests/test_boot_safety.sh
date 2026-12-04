#!/bin/bash
# Boot state machine with fake Engine/systemd; no host service or media changes.
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/.." && pwd)
export ENGINEX_MIGRATION=${ENGINEX_MIGRATION:-$ROOT/rootfs-overlay/usr/libexec/enginex-migration}
GUARD=${BOOT_GUARD_TEST_TARGET:-$ROOT/rootfs-overlay/etc/enginex/engine-ui-guard}
W=$(mktemp -d "$ROOT/tests/.tmp.boot-safety.XXXXXX")
pids=()
cleanup() { for p in "${pids[@]}"; do kill "$p" 2>/dev/null || :; done; wait 2>/dev/null || :; rm -rf "$W"; }
trap cleanup EXIT
mkdir -p "$W/bin"
export BOOT_TEST_LOG=$W/systemctl.log ENGINEX_ENGINE_GUARDIAN=$W/bin/guardian
export BOOT_TEST_RB_BRIDGE_LOG=$W/rb-bridge.log ENGINEX_RB_BRIDGE=$W/bin/rb-bridge ENGINEX_STREAM_SYNC=$W/bin/forbidden
export ENGINEX_PERF_TUNE=/bin/true
export ENGINEX_BOOT_TIMEOUT=2 ENGINEX_BOOT_POLL_INTERVAL=.1 ENGINEX_UI_HOOK=/nonexistent/test-only-hook.so
cat > "$W/bin/systemctl" <<'SH'
#!/bin/sh
echo "$*" >> "$BOOT_TEST_LOG"
[ "$1" != is-system-running ] || echo running
SH
cat > "$W/bin/guardian" <<'SH'
#!/bin/sh
exit 0
SH
cat > "$W/bin/rb-bridge" <<'SH'
#!/bin/sh
printf '%s\n' "$*" >> "$BOOT_TEST_RB_BRIDGE_LOG"
SH
cat > "$W/bin/engine" <<'SH'
#!/bin/sh
printf '%s\n' "${LD_PRELOAD-unset}" > "$ENGINEX_UI_DIR/observed-preload"
case ${BOOT_TEST_MODE:-hang} in
    fail) exit 17 ;;
    mux) exit 7 ;;
    intentional) echo UpdateFromUrl > "$ENGINEX_QUIT_REASON_FILE"; exit 143 ;;
    stock) exit 0 ;;
    ready) cp "$ENGINEX_UI_DIR/boot-token" "$ENGINEX_UI_DIR/boot-ready" ;;
esac
sleep 30 &
child=$!
trap 'kill "$child" 2>/dev/null; exit 0' TERM INT HUP
wait "$child"
SH
chmod +x "$W/bin/"*
cat > "$W/bin/forbidden" <<'SH'
#!/bin/sh
printf '%s\n' "$0 $*" >> "$BOOT_TEST_FORBIDDEN_LOG"
exit 99
SH
chmod +x "$W/bin/forbidden"
for tool in pkill killall reboot az01-update mount umount; do ln -s forbidden "$W/bin/$tool"; done
export BOOT_TEST_FORBIDDEN_LOG=$W/forbidden.log
export PATH=$W/bin:$PATH
# The guard's own mark must stay inside the test root: the build host is not a deck.
host_mark=/run/enginex-engine-guard.pre
host_mark_before=$(stat -c %Y "$host_mark" 2>/dev/null || echo absent)
fail() { echo "FAIL $*" >&2; exit 1; }
has_file() { for _ in {1..70}; do [ ! -e "$1" ] || return 0; sleep .1; done; fail "missing $1"; }
has_text() { for _ in {1..70}; do grep -q -- "$1" "$2" 2>/dev/null && return 0; sleep .1; done; fail "missing $1 in $2"; }
fixture() {
    export ENGINEX_UI_DIR=$W/$1 ENGINEX_ENGINE_DATA_DIR=$W/$1-data ENGINEX_STREAMING_ACCOUNTS=$W/$1-accounts.json
    export ENGINEX_QUIT_REASON_FILE=$W/$1-reason
    export ENGINEX_PRIMARY_UI_DIR=$ENGINEX_UI_DIR ENGINEX_LEGACY_UI_DIR=$W/$1-legacy
    export ENGINEX_ASSIGNMENT_DIR=$W/$1-assignments ENGINEX_ASSIGNMENT_PATCHED=$W/$1-patched
    export ENGINEX_CUSTOM=$W/$1-custom
    export ENGINEX_STATE_DIR=$W/$1-state ENGINEX_PLANCK_STATE=$W/$1-planck.json
    export ENGINEX_GUARD_PRE_MARK=$W/$1-pre-mark
    mkdir -p "$ENGINEX_UI_DIR"
    : > "$BOOT_TEST_LOG"
}
launch() { sh "$GUARD" launch "$W/bin/engine" > "$W/engine.log" 2>&1 & pids+=("$!"); }
watch() { sh "$GUARD" watch > "$W/watch.log" 2>&1 & pids+=("$!"); }

fixture hung
sh "$GUARD" pre
launch; has_file "$ENGINEX_UI_DIR/boot-token"; watch
has_file "$ENGINEX_UI_DIR/safe-mode"
grep -q '^ui-ready-timeout$' "$ENGINEX_UI_DIR/boot-stage" || fail 'hang stage missing'
has_text 'restart --no-block engine.service' "$BOOT_TEST_LOG"
BOOT_TEST_MODE=stock sh "$GUARD" launch "$W/bin/engine"
[ "$(cat "$ENGINEX_UI_DIR/observed-preload")" = unset ] || fail 'fallback inherited LD_PRELOAD'
[ -e "$ENGINEX_UI_DIR/mods-quarantined" ] || fail 'mods not quarantined'
SERVICE_RESULT=success sh "$GUARD" stop; sh "$GUARD" pre; sh "$GUARD" post
[ -e "$ENGINEX_UI_DIR/safe-mode" ] || fail 'clean stop/pre/post cleared persistent fallback'
echo 'PASS hang timeout, stock environment, quarantine and fallback persistence'

fixture healthy
sh "$GUARD" pre
BOOT_TEST_MODE=ready launch
has_file "$ENGINEX_UI_DIR/boot-ready"
# Once the UI is ready the watch forks nothing but its sleep: it ran cut, cat (three times)
# and rm every second of a session, more CPU than any of our daemons.
mkdir "$W/counted"
for tool in cat cut rm; do
    printf '#!/bin/sh\necho %s >> "$BOOT_TEST_FORK_LOG"\nexec %s "$@"\n' "$tool" "$(command -v "$tool")" > "$W/counted/$tool"
done
chmod +x "$W/counted/"*
PATH=$W/counted:$PATH BOOT_TEST_FORK_LOG=$W/forks.log sh "$GUARD" watch > "$W/watch.log" 2>&1 & pids+=("$!")
sleep 1
: > "$W/forks.log"
sleep 2
[ ! -s "$W/forks.log" ] || fail "the ready watch still forks: $(sort "$W/forks.log" | uniq -c | tr '\n' ' ')"
grep -q '^ui-ready$' "$ENGINEX_UI_DIR/boot-stage" || fail 'ready stage not recorded'
[ ! -e "$ENGINEX_UI_DIR/boot-count" ] || fail 'ready boot kept its failure count'
[ ! -e "$ENGINEX_UI_DIR/safe-mode" ] || fail 'normal UI-ready boot fell back'
echo 'PASS normal boot never falls back; the ready watch forks nothing'

fixture progress
sh "$GUARD" pre; launch
has_file "$ENGINEX_UI_DIR/boot-token"; watch
for step in 1 2 3 4; do
    sh "$GUARD" progress media-heal "$step"
    sleep 1
    [ ! -e "$ENGINEX_UI_DIR/safe-mode" ] || fail 'genuine completed progress triggered fallback'
done
has_file "$ENGINEX_UI_DIR/safe-mode"
echo 'PASS completed work extends deadline; stalled progress times out'

# ui-packs switched off in hook-disable.conf: the stock interface never acknowledges the
# attempt, so a timeout would force safe mode about three minutes after every start.
fixture packs-off
mkdir -p "$ENGINEX_CUSTOM"
printf 'stems\nui-packs             # stock interface\n' > "$ENGINEX_CUSTOM/hook-disable.conf"
sh "$GUARD" pre; launch
has_file "$ENGINEX_UI_DIR/boot-token"; watch
sleep 3.5
[ ! -e "$ENGINEX_UI_DIR/safe-mode" ] || fail 'ui-packs off fell back to safe mode'
! grep -q 'restart' "$BOOT_TEST_LOG" || fail 'ui-packs off restarted Engine'
fixture packs-commented
mkdir -p "$ENGINEX_CUSTOM"
printf '# ui-packs           # stock interface\n' > "$ENGINEX_CUSTOM/hook-disable.conf"
sh "$GUARD" pre; launch
has_file "$ENGINEX_UI_DIR/boot-token"; watch
has_file "$ENGINEX_UI_DIR/safe-mode"
echo 'PASS ui-packs off never times out; a commented ui-packs line still does'

fixture crashes
sh "$GUARD" pre
echo UpdateFromUrl > "$ENGINEX_QUIT_REASON_FILE"
for n in 1 2 3; do
    if BOOT_TEST_MODE=fail sh "$GUARD" launch "$W/bin/engine" > "$W/crash.log" 2>&1; then fail 'fake crash lost exit status'; fi
    [ ! -e "$ENGINEX_UI_DIR/safe-mode" ] || fail 'fallback before three failed attempts'
done
BOOT_TEST_MODE=stock sh "$GUARD" launch "$W/bin/engine"
[ -e "$ENGINEX_UI_DIR/safe-mode" ] || fail 'internal vendor retries escaped crash threshold'
[ "$(cat "$ENGINEX_UI_DIR/observed-preload")" = unset ] || fail 'crash fallback still preloaded hook'
echo 'PASS three crashes in five minutes force next attempt to stock'

fixture intentional
sh "$GUARD" pre
for mode in mux intentional; do
    if BOOT_TEST_MODE=$mode sh "$GUARD" launch "$W/bin/engine" > "$W/intentional.log" 2>&1; then fail 'intentional nonzero exit code was lost'; fi
    [ ! -e "$ENGINEX_UI_DIR/last-crash" ] && [ ! -e "$ENGINEX_UI_DIR/boot-token" ] || fail 'intentional handoff counted as crash or left watchdog armed'
    sh "$GUARD" pre
    [ "$(cat "$ENGINEX_UI_DIR/boot-count")" = 1 ] || fail 'intentional handoff raised boot count'
done
ENGINEX_BOOT_TIMEOUT=invalid ENGINEX_BOOT_CRASH_WINDOW=0 ENGINEX_BOOT_CRASH_LIMIT=999999999999999999999 BOOT_TEST_MODE=stock sh "$GUARD" launch "$W/bin/engine"
echo 'PASS intentional USB/update handoffs and invalid environment do not prevent boot'

fixture inherited
BOOT_TEST_MODE=stock sh "$GUARD" service "$W/bin/engine" > "$W/service.log" 2>&1
[ "$(cat "$ENGINEX_UI_DIR/observed-preload")" = "$ENGINEX_UI_HOOK" ] || fail 'normal vendor helpers lost the updater hook'
[ -s "$ENGINEX_UI_DIR/boot-token" ] || fail 'vendor launcher not protected before preload'
sh "$GUARD" fallback previous-fallback
BOOT_TEST_MODE=stock sh "$GUARD" service "$W/bin/engine"
[ "$(cat "$ENGINEX_UI_DIR/observed-preload")" = unset ] || fail 'stock vendor launcher inherited hook'
echo 'PASS vendor updater inheritance and hook-free fallback launcher'
export ENGINEX_DEBLOAT=$W/bin/forbidden-runtime
printf '#!/bin/sh\nexit 99\n' > "$ENGINEX_DEBLOAT"
chmod +x "$ENGINEX_DEBLOAT"
sh "$GUARD" runtime || fail 'fallback called EngineX runtime tuning'
rm "$ENGINEX_UI_DIR/safe-mode"
if sh "$GUARD" runtime; then fail 'normal start lost its runtime preparation'; fi
rm "$ENGINEX_DEBLOAT"
unset ENGINEX_DEBLOAT

fixture runtime-broken
export ENGINEX_DEBLOAT=$W/bin/broken-runtime
printf '#!/bin/sh\nexit 99\n' > "$ENGINEX_DEBLOAT"
chmod +x "$ENGINEX_DEBLOAT"
for n in 1 2 3; do
    sh "$GUARD" pre
    if sh "$GUARD" runtime; then fail 'a broken runtime step was not reported'; fi
    SERVICE_RESULT=exit-code sh "$GUARD" stop
    [ ! -e "$ENGINEX_UI_DIR/safe-mode" ] || fail "stock fallback after only $n failed starts"
done
sh "$GUARD" pre
[ -e "$ENGINEX_UI_DIR/safe-mode" ] || fail 'a runtime step that fails at every start never reaches the stock fallback'
sh "$GUARD" runtime || fail 'the stock fallback still ran the broken runtime step'
rm "$ENGINEX_DEBLOAT"
unset ENGINEX_DEBLOAT
echo 'PASS a runtime step that fails at every start falls back to stock on the fourth start'

fixture expired
echo 2 > "$ENGINEX_UI_DIR/boot-failures"
echo $(( $(date +%s) - 301 )) > "$ENGINEX_UI_DIR/boot-window"
touch "$ENGINEX_UI_DIR/last-crash"
sh "$GUARD" pre
[ ! -e "$ENGINEX_UI_DIR/safe-mode" ] && [ "$(cat "$ENGINEX_UI_DIR/boot-count")" = 2 ] || fail 'old crashes did not expire'
sh "$GUARD" post
token=$(cat "$ENGINEX_UI_DIR/boot-token")
if sh "$GUARD" ready stale-attempt; then fail 'stale ready acknowledgement accepted'; fi
[ ! -e "$ENGINEX_UI_DIR/boot-ready" ] || fail 'stale attempt became ready'
sh "$GUARD" ready "$token"
echo 'PASS crash-window expiry and stale readiness rejection'

fixture primary-alias
export ENGINEX_PRIMARY_UI_DIR=$W/primary-ui
mkdir -p "$ENGINEX_PRIMARY_UI_DIR/mods-overlay" "$ENGINEX_UI_DIR/mods-overlay"
sh "$GUARD" fallback previous-fallback
for ui in "$ENGINEX_PRIMARY_UI_DIR" "$ENGINEX_UI_DIR"; do
    [ -e "$ui/mods-quarantined" ] && [ ! -e "$ui/mods-overlay" ] || fail 'redirected compatibility UI was not quarantined'
done
echo 'PASS compatibility UI paths stay inside the test root'
if grep -Eq 'erase-data|FactoryReset|reboot' "$BOOT_TEST_LOG"; then fail 'destructive action'; fi
[ "$(stat -c %Y "$host_mark" 2>/dev/null || echo absent)" = "$host_mark_before" ] || fail 'the test wrote the host mark /run/enginex-engine-guard.pre'
[ ! -e "$BOOT_TEST_FORBIDDEN_LOG" ] || fail 'test attempted host process or mount control'
[ -s "$BOOT_TEST_RB_BRIDGE_LOG" ] || fail 'rb-bridge stand-in was not called (ENGINEX_RB_BRIDGE ignored)'
while IFS= read -r call; do
    case $call in
        "--prune-rgb-overviews $W/"*"/Engine Library/Database2") ;;
        *) fail "rb-bridge call escaped test root: $call" ;;
    esac
done < "$BOOT_TEST_RB_BRIDGE_LOG"
echo 'PASS rb-bridge calls stayed inside the test root and stream-sync stayed unused'

# #353: ENOSPC after begin_attempt wrote boot-token must still let boot-ready succeed via ENGINEX_GUARD_RUN_DIR,
# while genuine hangs still reach safe-mode via ENGINEX_GUARD_RUN_DIR when /data refuses writes.
fixture ready-rundir-fallback
export ENGINEX_GUARD_RUN_DIR=$W/run-guard-ready
sh "$GUARD" pre
BOOT_TEST_MODE=hang launch
has_file "$ENGINEX_UI_DIR/boot-token"
token=$(cat "$ENGINEX_UI_DIR/boot-token")
# Block writes to $ENGINEX_UI_DIR/{boot-ready,boot-stage} even when running as UID 0 root.
rm -f "$ENGINEX_UI_DIR/boot-ready" "$ENGINEX_UI_DIR/boot-stage"
mkdir -p "$ENGINEX_UI_DIR/boot-ready/full" "$ENGINEX_UI_DIR/boot-stage/full"
sh "$GUARD" ready "$token"
watch
has_file "$ENGINEX_GUARD_RUN_DIR/boot-stage"
grep -q '^ui-ready$' "$ENGINEX_GUARD_RUN_DIR/boot-stage" || fail 'run_ui ui-ready stage missing'
sleep 2.5
[ ! -e "$ENGINEX_UI_DIR/safe-mode" ] && [ ! -e "$ENGINEX_GUARD_RUN_DIR/safe-mode" ] || fail 'run_ui boot-ready still timed out'
echo 'PASS run_ui boot-ready fallback keeps EngineX up when /data cannot write boot-ready'

fixture hang-rundir-fallback
export ENGINEX_GUARD_RUN_DIR=$W/run-guard-hang
: > "$W/not-a-dir"
export ENGINEX_UI_DIR=$W/not-a-dir/ui
sh "$GUARD" pre
BOOT_TEST_MODE=hang sh "$GUARD" service "$W/bin/engine" > "$W/hang-rundir.log" 2>&1 &
pids+=("$!")
has_file "$ENGINEX_GUARD_RUN_DIR/boot-token"
watch
has_file "$ENGINEX_GUARD_RUN_DIR/safe-mode"
grep -q '^ui-ready-timeout$' "$ENGINEX_GUARD_RUN_DIR/boot-stage" || fail 'run_ui hang stage missing'
echo 'PASS genuine hang still falls back via ENGINEX_GUARD_RUN_DIR when /data is unwritable'
