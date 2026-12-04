# EngineX OS 5.4.0.1 Release and Issue Fix Record

- **Date**: `2026-12-03` (UTC+7)
- **Scope**: `v5.3.0.5-r2` (`8eb94805`) → `v5.4.0.1` (base commit `cee0a23c`, which includes the XDJ-AZ + dual SC6000 Pro DJ Link / Shadow fix)
- **Rollback point**: tag `v5.3.0.5-r2` (`8eb94805`)
- **Artifacts**: 20 release artifacts (`16 *-Update.img` [8 Gen-1 + 8 Gen-2] + `4 EngineX-Installer-5.4.0.1-*`; legacy `*-Data-Bundle.tar.gz` retired per `#215`), plus `RELEASE-TAG.txt`, `SHA256SUMS.txt`, and `SHA256SUMS.txt.sig` (23 files total)
- **Signature**: `SHA256SUMS.txt` signed with the EngineX Ed25519 release key on the build host (`sign-release.sh`) and verified against the embedded public key via `enginex-sign --verify`; no private key material is stored in this repository or evidence
- **Publication status**: SC5000 hardware-verified with schema `3.0.3` and Multi-Service Offline Library fixes; full 20-artifact signed release + 3 release gates to be rebuilt/re-signed after maintainer hardware testing before `git push`, tagging `v5.4.0.1`, and creating the GitHub Release

---

## 1. Change & Issue Fix Summary (`v5.3.0.5-r2` → `v5.4.0.1`)

| Topic / Issue | Scope | Summary of Changes | Verification |
| --- | --- | --- | --- |
| **Official Engine OS 5.4.0 Base** | `tools/ui-mod/`<br>`rootfs-overlay/`<br>`pkg/webui/`<br>`cmd/enginex-installer/`<br>`tools/az01-packer/` | Migrated all Gen-1 (`5.4.0`), Gen-2 armhf (`5.4.0-sclive4`), and Gen-2 aarch64 (`5.4.0-az04`) hook tables, BuildIDs, QML packs, installer official-firmware checksums (`5.4.0+`), and Gen-2 boot-activation BuildID safety gate (fail-closed, BusyBox `hexdump`-safe) to official Engine OS `5.4.0`. Adopted Engine 5.4.0's native 32-tap Kaiser Sinc `FFmpegResampler`; removed `#172 Hi-Fi Output` (silently ignoring legacy `hifi_output=1` on upgrade), dead master-bus Echo Out / Pioneer FX DSP, 5.0.4/5.3.0 QML branches, `OneLibraryMessageBox` / `HasPopulatedLibrary` (preserving `LibraryHasFile`), and legacy `*-Data-Bundle.tar.gz` release archives (`#215`). Reduced armhf `libengine-ui-hook.so` BSS by 15.33 MiB (`mlockall` RAM savings). Added `#305` guard for Engine 5.4.0's `onShowLoginMethodDialog`. | `check_hook_features.py`, all native armhf/aarch64 C & RT callback tests (`banned=0 misses=0`), `test_rootfs_overlay.sh` (48/48), `tools/ui-mod` (72/72), `test_ui_mod.py` (447/447), `test_data_bundle.py` (56/56), all 3 release gates (200/200 each), `SCLIVE4 + PRIME4PLUS (JC11S) + PRIME4G2 (AZ04)` bootstraps. |
| **Wi-Fi Speedup & Open-Source Stems (Plan A + `aac2`)** | `internal/stems/`<br>`internal/stemsproc/`<br>`tools/stems/`<br>`rootfs-overlay/` | Integrated Wi-Fi optimizations and pure open-source Plan A Stems + `aac2` pipeline while preserving the strict open-source boundary (zero proprietary inMusic/zplane binary, model weights, or download URLs). | `tools/stems` (39/39), `go test -race ./internal/stems/... ./pkg/wifi/...`, live Stems handshake & render inside all 3 release gates. |
| **Streaming Stems Deck-Free Import & Immediate Playback** | `tools/ui-mod/engine_ui_hook.c`<br>`tools/ui-mod/build_packs.py`<br>`tools/ui-mod/i18n.tsv`<br>`pkg/webui/tidal_gateway.go`<br>`pkg/webui/stems_lists.go` | Removed deck-free/playing/lock gates and `"Every deck has a track loaded..."` eject prompts. Tapping Stems on a streamed track now either fast-paths via `trackId` when already imported or triggers `/Client/Librarian/AddToDatabaseAndLoadToDeck1` with fragment `#enginex-import-only=<seq>` (escaping `#`/`?` in paths); non-RT `hook_load_track_to_deck` (`HF_GATEWAY`) intercepts the marker across all 3 official 5.4.0 ELFs so `AddTracksToDatabaseJob` completes silently without touching any deck or refreshing browse views. `/v1/enginex/stems/local` reports `"ready"` (with bounded SQLite lock retry returning `false` on locked/unreadable `m.db`, and `503` on `/stems/source` DB errors) so immediate playback never prematurely reloads a playing deck during rendering. | `test_stems_import_only.c` (all 3 official 5.4.0 ELFs, armhf + aarch64), `StreamingStemsProgressTest`, `StemImportDeckTest`, `TestStemsLocalReportsReadyOnlyAfterStemsFileExists`, `TestStemsSourceReturnsExistingInternalTrackID`, `TestStemsUnreadableInternalDBIsNotReady`, `docs/REGRESSION-CHECKLIST.md` Row `516`. Real-deck smoke test with all 2/4 decks loaded & playing recommended before wide rollout. |
| **#318** (Rekordbox MP3/M4A Offsets & `ondemand` Rules Refill) | `pkg/rbstate/`<br>`pkg/bridge/rules_reset.go`<br>`pkg/compat/audio_mp4.go`<br>`tools/ui-mod/rekordbox_stage.h` | Bumped `rbstate.Rules` and `SC_RBS_RULES` (`6 -> 7`). On first mount of a USB previously filled under older rules (including `ondemand` mode), `rules_reset.go` resets untouched stale rows to import stubs so they refill with corrected offsets on next load while strictly preserving `PerfDeck`, `PerfMissing`, and on-deck user edits (cues, loops, beatgrids). Fixed leading-empty `elst` M4A encoder-delay offset (~23 ms bug; iTunes `iTunSMPB` still prioritized). | 13 new unit/fixture/C-hook SQL replay tests (`rules318_test.go`, `issue318_rules_*_test.go`, `mp3_issue318_test.go`, `audio_mp4_test.go`), `go test -race ./pkg/bridge/... ./pkg/rbstate/... ./pkg/compat/...`, Row `515`. |
| **#372 & #373** (USB Mount Hook Lock & Unbounded Reap) | `tools/edisksd-hook/edisksd_hook.c`<br>`tools/edisksd-hook/test_edisksd_hook.c` | Skipped redundant root directory rescan under `post_lock` during `MOUNT_POST` (`#372`). Replaced all 5 unbounded post-`SIGKILL` `waitpid(..., 0)` calls under `view_lock` with lock-free 64-slot `abandoned_children` bounded reaping with start-time PID-reuse guards and overflow fallback/diagnostics (`#373`). | `test_edisksd_hook.c` (armhf + aarch64 + `unshare -m --mounts`), `test_rootfs_overlay.sh` (ok 37), Row `517`. |
| **#374** (`scGcCheck` Null Deck Handles) | `tools/ui-mod/build_packs.py`<br>`tools/az01-packer/test_ui_mod.py` | Re-resolves null `play`/`cmd`/`length` handles per deck in `scGcCheck()` instead of permanently caching `null` when a deck registers late. | `ShadowDisplayTest.test_gc_check_refreshes_late_deck_handles_without_collecting_during_playback`, Row `518`. |
| **#375** (Temp Cache Cleanup with Unavailable `/proc` Start Time) | `internal/cli/enginetemp.go`<br>`internal/cli/enginetemp_test.go` | Avoids deleting fresh cached tracks when Engine's `/proc` start time cannot be read. | `go test -race ./internal/cli/...`, Row `519`. |
| **#376, #377, #378** (Pro DJ Link Rekordbox Prefetch, Large Collection Pagination & Tmpfs Cache Cap) | `pkg/webui/rekordbox_source.go`<br>`pkg/webui/rekordbox_analysis.go` | Prevented slice misalignment/panics when gateway ID allocation skips rows (`#376`); registered only the requested page in `rbxTracks` so >40k collections no longer evict page-1 tracks (`#377`); added 32 MiB byte budget + 16 MiB tmpfs free-space floor with atomic sidecar/inode-hardlink group eviction, loaded-track protection (`g.rbxLoadedIDs()`), and atomic `savePerf` failure cleanup (`#378`). | `TestRekordboxPrefetchZeroIDRowNoShiftOrPanic`, `TestRekordboxLargeCollectionPaginatesWithoutEvictingPageOne`, `TestRekordboxAnalysisCacheEnforcesBudget*`, `TestRekordboxAnalysisCacheKeepsLoadedTrackUnderPressure`, `TestRekordboxPublishFailsWhenPerfWriteFails`, Row `520`. |
| **#381** (`ShowStemsList` Boot Persistence & Re-Exported Cue Sync) | `tools/ui-mod/build_packs.py`<br>`pkg/bridge/{apply,fill,next,rules_reset}.go`<br>`pkg/bridge/issue381_cue_sync_test.go` | Removed `/Client/Preferences/Profile/Application/ShowStemsList` from the 2-second boot `Timer` so turning off the Stems sidebar survives reboot (`#381-1`). Added `ExportRefresh` detection for re-exported rekordbox USBs (including `ondemand` mode) so updated Cue Points sync while preserving user on-deck edits (`#381-2`). | `StemsProcessingQmlTest.test_services_main_does_not_force_show_stems_list`, `TestIssue381*`, Row `521`. |
| **Engine 5.4.0 Database Schema `3.0.3`** | `pkg/enginedb/`<br>`pkg/dbhealer/`<br>`pkg/analyzer/`<br>`internal/testlibrary/` | Widened all `m.db` and `hm.db` schema gates to accept both `3.0.2` (Engine 5.0–5.3) and `3.0.3` (Engine 5.4.0, which adds `OfflineStreamingMetadata` to `m.db` and bumps `schemaVersionPatch` on `hm.db`), while preserving `OfflineStreamingMetadata` and `schemaVersionPatch=3` across heal/rebuild/snapshot/Dropbox paths and keeping `3.0.1`, `3.0.4+`, `3.1.x`, and `4.x` fail-closed. | `schema303_test.go` across `enginedb`, `dbhealer`, `analyzer`; full `go test -race` (`enginedb`, `dbhealer -timeout 45m`, `analyzer`, `bridge`, `internal/cli`, `internal/testlibrary`); verified on real SC5000 hardware with a 6,013-track `3.0.3` library (`0` schema errors). |
| **Multi-Service Offline Library Browser & TIDAL Icon Fix** | `pkg/webui/offline_library.go`<br>`pkg/webui/{jobs,server,tidal_gateway}.go`<br>`tools/ui-mod/build_packs.py`<br>`tools/ui-mod/i18n.tsv`<br>`tools/az01-packer/test_ui_mod.py` | Removed `scSlotIcon("TIDAL", 0)` bleed on stock `BreadcrumbViewListEntryDelegate.qml` (`TidalIcon` keeps `SourceTIDAL.png`). Added loopback-only `/v1/enginex/offline{,/tracks,/remove,/download}` APIs backed by `/data/enginex/Stream/` + atomic `/data/enginex/state/offline-library.json` (zero SQLite writes via `Jobs.FetchNoImport`, TOCTOU-safe `os.OpenRoot` removal) and `EngineX_OfflineLibraryOverlay` inside `BrowseView.qml` (`CollectionCategoryOfflineLibrary`) supporting Spotify, Deezer, NetEase, Apple Music, SoundCloud, Beatport, and stock `TIDAL (Engine)` across 4 locales, with 100% offline `file://` segment-encoded deck loading. | `go test -race ./pkg/webui/...` (`TestOfflineLibrary*` incl. `#49` `forbidImporter` guard), `test_ui_mod.py` (443 OK + targeted post-review checks), 5.4.0 UI pack build across all 4 locales, GPT-6.2 Sol review (3 P1 + 1 P2 fixed), verified live on real SC5000 hardware (`HTTP 200`, cached Apple Music FLAC discovery). |
| **Docs, Boot Splash & Screenshots** | `README*.md`, `docs/site/content.js`, `docs/assets/`, `docs/manual/` | Bumped version to `5.4.0.1` across trilingual READMEs, website, hero SVG titles, and manuals; rendered `docs/assets/boot-splash-enginex.png` from official `SC5000-5.4.0-Update.img`; re-rendered 14 trilingual OpenGL `eglfs` screenshots (`About`, `OTA`, `Settings -> Device`, `Settings -> Services`). | `test_docs_audit.py` (7/7), `node --check docs/site/content.js`, privacy audit clean. |

---

## 2. Verification & Release Gate Results

### 2.1 Automated Suites & Code Review
- **Go (`-race` across ARM64 build hosts)**: `gofmt -l .` clean, `go vet ./...` exit 0, `GOOS=linux GOARCH=arm GOARM=7` cross-build clean, full-repo `go test -race -timeout 20m ./...` PASS (plus post-review targeted `go test -race -count=1 -run "TestRekordbox|TestStems|TestTidalGateway" ./pkg/webui/...` PASS in 46.19s).
- **C Hooks, RT Audio & Overlay (`armhf` + `aarch64`)**: `check_hook_features.py` PASS, `test_stems_import_only` PASS (`5.4.0`, `5.4.0-sclive4`, `5.4.0-az04`), `test_edisksd_hook` + `unshare -m --mounts` PASS, `test_rt_callback` + `selftest` PASS (`banned=0 misses=0`), `test_rt_budget` PASS (`misses=0`), `test_rootfs_overlay.sh` **48/48 PASS** (including byte-for-byte `.so` parity), `test_battery_power_opt.sh` & `test_phono_response.py` PASS.
- **Python / QML / Packer Suites**: `tools/ui-mod` **72/72**, `tools/stems` **39/39**, `tools/splash` **8/8**, `test_docs_audit.py` **7/7**, `test_ui_mod.py` **447/447** (+ targeted `#374`/`#381-1` **38/38**), `test_data_bundle.py` **56/56**, `test_rekordbox_stage.py`, `test_rekordbox_analysis.py`, `test_rename234_names.py`, `test_release_manifest.py` — ALL PASS.
- **Gen-2 5.4.0 End-to-End Bootstraps (`test_sclive4_bootstrap.sh`)**:
  - **`SCLIVE4-5.4.0` (armhf)**: **PASS** (Stage 1 ALSA activation, Stage 2 `5.4.0-sclive4` 31 edits, Method A/B, legacy upgrade, preloaded `az01-update`).
  - **`PRIME4PLUS-5.4.0` (`JC11S`)**: **PASS** (`JC11S stock mkfs and fscrypt first boot: PASS`, Stage 1/2 31 edits, Method A/B, preloaded `az01-update`).
  - **`PRIME4G2-5.4.0` (`AZ04=1`, aarch64)**: **PASS** (Stage 1/2 `5.4.0-az04` 28 edits, Method A/B, preloaded `az01-update`).
- **Two Parallel Read-Only GPT-6.2 Sol Reviews**:
  - Reviewer A (C/QML/Overlay): `APPROVE WITH MINOR NOTES` (0 P0, 0 P1; both minor P2 notes addressed and re-verified).
  - Reviewer B (Go/Rekordbox/Docs/Privacy): 3 P1 + 2 P2 findings — all fixed, regression-tested, and re-verified.

### 2.2 Mandatory Release Gates (`5.3.0.5 -> 5.4.0.1`)

| Image Group | Baseline (`<OLD>`) | Candidate (`5.4.0.1`) | Result | Key Checks |
| --- | --- | --- | --- | --- |
| **SC5000 (`JP07`)** | `SC5000-5.3.0.5-...-JP07-Update.img` | `SC5000-5.4.0.1-...-JP07-Update.img` | **200 PASS, 0 FAIL** (`rc=0`) | Live Engine `5.4.0` boot, 22 patches, 21 DSP guards, SQLite hooks, 0 QML errors, 8 Gen-2 `enginex-aacenc` bundle audits, Stems render, Rekordbox convert, SIGKILL power-cut recovery, signed update & 5 refusal cases |
| **SC6000 (`JP13`)** | `SC6000-5.3.0.5-...-JP13-Update.img` | `SC6000-5.4.0.1-...-JP13-Update.img` | **200 PASS, 0 FAIL** (`rc=0`) | Same full static, upgrade, live Engine `5.4.0` render, 8 Gen-2 audits, power-cut recovery, and signature enforcement |
| **PRIME 4 (`JC11`)** | `PRIME4-5.3.0.5-...-JC11-Update.img` | `PRIME4-5.4.0.1-...-JC11-Update.img` | **200 PASS, 0 FAIL** (`rc=0`) | All-in-one console boot: 31 patches, 21 DSP guards, Color FX channel knobs installed, `#206` recording with streaming, 8 Gen-2 audits, power-cut recovery, signed update checks |

### 2.3 Gen-1 Spot-Checks & Same-Group Hash Parity
- Unpack verification (`az01_packer.py unpack`): `SC5000`, `SC6000`, `PRIME4` all `"verified": true`, `/etc/enginex/version.txt == 5.4.0.1`, decoded `splash.payload` (`12,194 B` PNG) valid for all 3 groups.
- Same-group byte identity confirmed: `SC5000 == SC5000M == PRIMEGO`, `SC6000 == SC6000M`, `PRIME4 == PRIME2 == MIXSTREAMPRO`.

---

## 3. Release Artifacts SHA-256 (`v5.4.0.1`, 20 Artifacts + `RELEASE-TAG.txt`)

`check-release-manifest.sh`: **21 entries for `v5.4.0.1`, complete** (`SHA256SUMS.txt.sig` verified).

| Artifact | SHA-256 |
| --- | --- |
| `SC5000-5.4.0.1-EngineX-OS-Denon-SC5000-Prime-JP07-Update.img` | `9e7b26cf2ccc6af0ad1aee5e41a3a6d05011defd94a1a0d06b3d4b0209efc4bb` |
| `SC5000M-5.4.0.1-EngineX-OS-Denon-SC5000M-Prime-JP08-Update.img` | `9e7b26cf2ccc6af0ad1aee5e41a3a6d05011defd94a1a0d06b3d4b0209efc4bb` |
| `PRIMEGO-5.4.0.1-EngineX-OS-Denon-PRIME-GO-JP11-Update.img` | `9e7b26cf2ccc6af0ad1aee5e41a3a6d05011defd94a1a0d06b3d4b0209efc4bb` |
| `SC6000-5.4.0.1-EngineX-OS-Denon-SC6000-Prime-JP13-Update.img` | `d5f7eaffee798b8e4f25a10ce2d0ffbbe50fb605af76d6d2d365c3ba42117cb2` |
| `SC6000M-5.4.0.1-EngineX-OS-Denon-SC6000M-Prime-JP14-Update.img` | `d5f7eaffee798b8e4f25a10ce2d0ffbbe50fb605af76d6d2d365c3ba42117cb2` |
| `PRIME4-5.4.0.1-EngineX-OS-Denon-PRIME-4-JC11-Update.img` | `b48112032c7b696232ca66385f59e9d1b3fae5476e03dcbb3497df6c096c8219` |
| `PRIME2-5.4.0.1-EngineX-OS-Denon-PRIME-2-JC16-Update.img` | `b48112032c7b696232ca66385f59e9d1b3fae5476e03dcbb3497df6c096c8219` |
| `MIXSTREAMPRO-5.4.0.1-EngineX-OS-Numark-Mixstream-Pro-NH08-Update.img` | `b48112032c7b696232ca66385f59e9d1b3fae5476e03dcbb3497df6c096c8219` |
| `SCLIVE4-5.4.0.1-EngineX-OS-Denon-SC-LIVE-4-JP21-Update.img` | `9e6520a7ea9df07fb86d945920e9e4210cce103474cea99fddf51ba2e6c519b5` |
| `SCLIVE2-5.4.0.1-EngineX-OS-Denon-SC-LIVE-2-JP20-Update.img` | `abb0d3003c6ad2a88813f3579418a33e75835a95cf06c90c4ecb8dd805e75175` |
| `PRIME4PLUS-5.4.0.1-EngineX-OS-Denon-PRIME-4-Plus-JC11S-Update.img` | `5c2d3dc352f7712151df4a4f39d7bfeb4650cc327de0cf60f2f473a6c8623ccb` |
| `PRIMEGOPLUS-5.4.0.1-EngineX-OS-Denon-PRIME-GO-Plus-JP11S-Update.img` | `5279ef3f66b858a104f29ec2cd4d495cac72f0949735a8eeadf601e440b57c60` |
| `MIXSTREAMPROPLUS-5.4.0.1-EngineX-OS-Numark-Mixstream-Pro-Plus-NH08S-Update.img` | `817742e4b4b3b2c3fe13055c3e2b415cb0f402764901331b4b18dad6ddb4a855` |
| `MIXSTREAMPROGO-5.4.0.1-EngineX-OS-Numark-Mixstream-Pro-Go-NH10-Update.img` | `2ded73cc9753a3370888397b87fc36676f7f0d1aa321f96948daa56cb13f85a8` |
| `PRIME4G2-5.4.0.1-EngineX-OS-Denon-PRIME-4-G2-JP24-Update.img` | `578336eeeb6cf814b913de192f0adaa882116542c234d27b4d594ea525bc951e` |
| `SYSTEMONE-5.4.0.1-EngineX-OS-Rane-SYSTEM-ONE-RMZ2-Update.img` | `8c44734f812882e04ebbc9c76ae01b8994a6d314c3915128bd2cf3904f0f60b8` |
| `EngineX-Installer-5.4.0.1-linux-amd64.tar.gz` | `b4ea1fda24cbfa8a45776ad1ab893c877d5421909d11b82f5fc88cb32a30585c` |
| `EngineX-Installer-5.4.0.1-macos-amd64.zip` | `ec15a3110bbaa4a60e433ad5eeca3e4752ee035d89816920b1f4aad7830e292b` |
| `EngineX-Installer-5.4.0.1-macos-arm64.zip` | `aac483259201d66a71ecdad60b2b63ad151afe835fd580ec256fa9d84b2d0f98` |
| `EngineX-Installer-5.4.0.1-windows-amd64.zip` | `679236185d8b8f586a01378c2362fce0604d38b647e9b9400b849834b99f1a07` |
| `RELEASE-TAG.txt` | `9612a03e04b6ab1b385b6591903f35cf3bd766a0719c01bbe759eae4f7320f2f` |

---

## 4. Real-Deck Verification Notes (Pending Hardware Check)
- Streaming Stems deck-free import + immediate playback while all 2 or 4 decks are actively loaded/playing (`docs/REGRESSION-CHECKLIST.md` Row `516`).
- Issue `#318` on-demand USB re-insert on real hardware verifying untouched stale tracks refill with corrected offsets while deck-edited cues/grids stay intact (Row `515`).
- Issue `#381` `ShowStemsList` toggle surviving reboot and updated rekordbox Cue Points syncing on re-exported USB (Row `521`).
- Manual two-deck `MASTER` handoff and standard `[NO AUTOMATED TEST]` hardware checklist items.
