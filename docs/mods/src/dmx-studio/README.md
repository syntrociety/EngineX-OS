# DMX Studio 1.2.0

Official, source-included Mod for EngineX OS. MIT licensed. Community requests:
[#134](https://github.com/Cd1s/EngineX-OS/issues/134),
[#137](https://github.com/Cd1s/EngineX-OS/issues/137),
[#208](https://github.com/Cd1s/EngineX-OS/issues/208), and
[#209](https://github.com/Cd1s/EngineX-OS/issues/209).

For the Maestro build, start with [wiring and player setup](#maestrodmx-setup), then [prepare tracks for a set](#prepare-tracks-for-a-set).

## Runtime

The decks have no Python, compiler, or package manager (#208). Requires Linux,
busybox `sh`, QtQuick 2.12 / Controls 2.5 / Layouts 1.12, and a compatible USB
or network interface. The bundled helper is a static Go binary
(`bin/enginex-mod-helper-armv7` for `linux/arm` `GOARM=7` on all gen-1 and
gen-2 armhf decks, and `bin/enginex-mod-helper-arm64` for PRIME 4 G2 / SYSTEM
ONE), selected in `start.sh` via `uname -m`. No dependencies are installed.
Uploading 1.2.0 in the web console replaces an installed 1.0.0 or 1.1.0 in
place (keeps its enabled state and settings).
The loader invokes `sh start.sh start` / `sh start.sh stop`. Start detaches a
`nohup` helper and checks readiness; stop verifies the saved PID's command line
before sending SIGTERM. Manual foreground use: `sh start.sh serve`.
The helper HTTP control API listens only on `127.0.0.1:17834`; it is not a
remote web server. State: `/data/enginex/mods-state/<mod id>/show.json` (`dmx-studio`, or `maestro-dmx-studio` for the Maestro build below)
(override the state parent with `ENGINEX_MOD_STATE`). Restarts always stop
outputs and disarm smoke.

## Live control panel

Open **MaestroDMX → Live** on the sending player. The deck-specific SC6000 r2 package also opens it from the lighting icon alongside the performance controls. The grid fits every cue of the selected show on one screen in show order and highlights the cue Maestro confirms as active. Manual cue selection works with the deck stopped. The panel includes transport, zone and master controls, smoke on/off, and momentary strobe and blackout over OSC. See the [Maestro install guide](Maestro-install.md) and [MaestroDMX OSC specification](https://maestrodmx.freshdesk.com/support/solutions/articles/153000224681-open-sound-control-osc-specification).

## Prepare tracks for a set

| Level | Prepare in Lexicon | What happens during playback |
| --- | --- | --- |
| 1 · Show per track | Put one `[licht:…]` marker in **Comment**. Use the saved show's 32-character UUID without hyphens, or an alias mapped under **Tags**. | The player requests the show on a phrase boundary. Choose a show with finite cue durations so Maestro advances through it. |
| 2 · Cues per track | Tag a shared show with holding cues. Append a light code such as `[L:F02]` to the name of each hot cue or saved loop that should trigger a look. | Each recording selects looks from the shared show at its own marker times. Many tracks can use the same show. |
| 3 · Dedicated show | Tag the recording with its own show's UUID and install the matching cue plan on the sending player. | Deck Follow selects cues in the dedicated show from the playing track's position, including after a jump or loop. |

Keep existing comment text, for example `4A [licht:warmup]` when **warmup** is mapped on the player. A Lexicon custom tag helps organise the library. The player reads the marker in the exported **Comment** field.

**Export and check.** Sync the playlist from Lexicon into Engine DJ, including comments and, for level 2, hot cues and saved loops. Use Engine DJ to sync the updated library to the USB drive. Reload the exact recording from the playlist on the player. Two versions of a track can have the same title and different comments. Under **Decks**, check the track, light tag and target show on the audible deck. Under **Show → Playing on Maestro**, check the actual show and cue.

### Named markers in the Engine library (level 2)

1. Choose one Maestro show per recording in Lexicon's **Comment** field. A compact UUID works directly. For a readable alias, assign `core-live` to Flourish Core Live once in the **Tags** tab and use `[licht:core-live]` in any number of tracks.
2. In Lexicon, append one code to each hot cue or saved loop that should change the lighting. For example, name the build `Build [L:F02]` and the drop `Drop [L:P01]`. On Maestro these refer to `F02 - Flow Deep` and `P01 - Peak White`. Codes have one uppercase letter and two digits and must be the first word of a unique Maestro cue name within the chosen show. All cues in the show must hold (duration −1).
3. Sync the comments, cue names, positions and saved loops to the **Engine DJ** drive, then reload the track. Use the marker-aware EngineX gateway on the player with the drive and the matching Maestro helper on the sending player. Enable OSC and MCP feedback so Deck Follow can resolve the exported cue codes.
4. The first cue in the show is the opening look up to the first marker. Playback and jumps select the latest marker at or before the audible deck's track position. A saved loop contributes its start time. A loop inside one lighting cue keeps that look. If a valid code has no unique destination, the **Show** tab reports it and holds the last look.

Each recording uses its own exported markers (up to eight hot cues and eight saved loop starts). A shared show or two identical track titles can have different timelines. The gateway reads the loaded track and caches its markers per deck. Adding tracks requires only a library sync. Tracks with ordinary DJ cue names continue to use their existing show assignment or bundled plan. Untagged tracks use the configured fallback.

### Dedicated show plans (level 3)

This branch accepts per-recording JSON files in the installed mod's `track-plans/` folder or in `/data/enginex/mods-state/<mod id>/track-plans/`. Restart the helper after adding a file. A state-directory plan overrides a bundled plan with the same show ID. The show must contain holding cues (duration −1) and have its own UUID. Set the Lexicon track comment to include that UUID as a compact `[licht:…]` tag and export the track to the deck. On paired SC6000 r2 players, the helper can also recognize a dedicated recording from fresh deck metadata and its matching plan. For library tags and standalone deck clock mode, use the matching gateway and track-identity UI pack.

Each version 1 plan contains `showId`, `durationMs`, the accepted deck `titles`, and ordered `markers` with integer `atMs` and a Maestro `cueId`. The first marker starts at zero. With Deck Follow, MCP feedback and Maestro OSC armed, the audible deck's sampled track position selects the current cue at its played pitch. Loop wrap and hot-cue jumps select the destination directly. A loop inside one cue holds its look. Cue preview, paused decks and ambiguous handovers do not trigger cues. A fresh MCP reading resolves cue IDs against the controller's ordering. The **Show** tab shows the requested cue and its confirmation separately. Turn off **Send shows to Maestro** for manual control. Actual response time depends on deck polling, the network and Maestro transitions.

## Patch and output

Outputs JSON example (internal universes are **1-based**, Art-Net wire addresses
are 0-based; sACN wire universes retain the internal value):

```json
[
  {"protocol":"artnet","universe":1,"host":"192.168.1.50"},
  {"protocol":"sacn","universe":2,"host":"239.255.0.2"},
  {"protocol":"ftdi","universe":3,"device":"/dev/ttyUSB0"},
  {"protocol":"udmx","universe":4,"bus":1,"address":2}
]
```

FTDI/OpenDMX uses an existing Linux tty driver and Linux termios2 at 250000 baud,
8N2, 120 µs break + 12 µs mark-after-break, sending a 513-byte frame (~38 Hz,
no audio impact, validated on a Mixstream Pro+ NH08S in #208). uDMX selects
VID/PID `16c0:05dc` by USB bus/address via Linux `usbfs` directly (no `libusb`
needed; requires device permissions). At most 8 outputs and 128 fixtures are
accepted; USB devices cannot be assigned twice. Both network protocols send
512-channel frames, nominally at 30 Hz. Timing is best effort in a non-realtime
static Go helper process and must be measured on each target.

Patch example:

```json
[
  {"profile":"Moving Head 3-in-1","universe":1,"address":1,"x":0.2,"y":0.5,"gobo":0,"beam":0,"mode":0},
  {"profile":"LED Par","universe":1,"address":30,"x":0.8,"y":0.5},
  {"profile":"Smoke","universe":1,"address":100,"x":0.5,"y":0.8}
]
```

Fixtures are generic templates, **not verified vendor personalities**. The
`profiles` status field lists the actual channel order. Check and adapt
`feature.go:Profiles` to the fixture manual before output; do not guess mode,
strobe, smoke, gobo or beam channel semantics. Patch overlap and channel overflow
are rejected. Stop output before changing routes or patch.

## Beat Sync, Phrase Scenes, and MIDI Clock (#209)

Circle, 8-Figure and Pan-Tilt Sweep move `speed` beats per cycle (default 4).
With `followDeck` enabled (default `true`), the helper automatically obtains the
MASTER deck's beat phase (`BeatNumber`), played tempo (`CurrentBPM`), and play
state from `stream-sync` on `http://127.0.0.1:8080/v1/enginex/clock` (no deck
Mod panel is required; overrides via `ENGINEX_WEBUI_URL` for tests). It selects
in priority order:

1. Playing MASTER / LEAD deck (`local` > paired `peer` > Pro DJ Link `prolink`)
2. Any playing deck (`local` > `peer` > `prolink`)
3. Paused MASTER / LEAD deck (holds the look steady)
4. Manual BPM fallback (`deck: 0`) when no deck plays, no track BPM is available
   (`bpm <= 0`), or updates stop for 2 s

Between polls the helper extrapolates continuously; phase errors below half a
frame of slewing snap at once, while larger steps (nudges, seeks, unsynced
MASTER handoffs) slew smoothly in at half the tempo without frame jumps. CUE
held with advancing `TrackPosition` counts as playing. The beat clock is kept
strictly in memory and **never writes `show.json`** while running. Note that Pro
DJ Link CDJ beat phase is approximate (`BeatInBar` + `PlayPositionMS` modulo beat
duration, without beatgrid offset/pitch adjustment). Requires EngineX OS `5.3.0.5` or later for `/v1/enginex/clock` and
`/v1/enginex/prolink` (with `/peer/decks` fallback).

Optional **phrase awareness** (`phraseBeats`, 0–256, default `0` = off; optional
`phraseScenes` array of scene overrides or built-in 4-color palette rotation)
switches looks on every `phraseBeats` boundary (for example 16 or 32 beats)
aligned to the deck beat counter starting at helper launch / lock-on (bar-synced
beat counter, not analyzed musical intro/verse/drop track phrases).

Optional **MIDI clock out** (`midiClock`: `true`, default `false`) opens a
readable ALSA Sequencer port (`EngineX-DMX-Clock`, `/dev/snd/seq`) and sends 24
PPQN MIDI Timing Clock (`0xF8`) plus Start / Continue / Stop (`0xFA` / `0xFB` /
`0xFC`) without bursting on seeks or loops. Uses a 5 ms timer tick (~±5 ms jitter
at 120 BPM's ~21 ms clock interval), does not emit MIDI Song Position Pointer
(`0xF2`) on seeks, and requires kernel `/dev/snd/seq` plus an explicit ALSA
subscriber connection (e.g. `aconnect`).

Pan/tilt center and width/height can be set through `/action` configuration. RGB
and intensity apply to the generic fixtures. The 2D canvas is a diagnostic
preview, not a calibrated beam simulation; the monitor shows all 512 values per
universe.

Smoke requires an explicit Smoke fixture, arming and an applied output level.
Interval/duration use seconds; duration 0 disables scheduled smoke while leaving
momentary flash available. SMOKE FLASH renews a 0.5s lease while held; losing the
UI expires the lease. Scheduled smoke remains active while explicitly armed.
Blackout, helper termination and output errors attempt zero frames on all routes
and disarm smoke. Hardware behavior after cable loss is fixture-specific.

## HTTP API and verification boundary

Local `GET /status`; `POST /action` with JSON:
`{"action":"configure","config":{...}}`, `{"action":"start"}`,
`{"action":"stop"}`, `{"action":"flash","held":true}`,
`{"action":"follow","enabled":true|false}`, and non-persisting
`{"action":"clock","deck":0..4,"playing":bool,"beat":n,"bpm":n,"position":n,"at":unixMs}`.
Only local Host headers / QML origins are accepted. No shell evaluation.

Packet layout references (independent implementation, no upstream code copied):
[Art-Net implementation](https://github.com/OpenLightingProject/ola/blob/master/plugins/artnet/ArtNetNode.cpp),
[ETC E1.31 layout](https://github.com/ETCLabs/sACN/blob/main/src/sacn/private/pdu.h).
FTDI/OpenDMX output was validated on a Mixstream Pro+ NH08S in #208 (~38 Hz, no
audio impact); uDMX, Art-Net/sACN fixtures, live beat-synced fixture output,
phrase scene cycling, ALSA MIDI clock out, and all remaining model variants
remain **unverified on real lighting / MIDI hardware**. Do not infer full
hardware validation from manifest validation, unit tests, or registry model
targeting.

## MaestroDMX setup

### The Maestro build has its own Mod id

The MaestroDMX features ship as their own Mod, **Maestro DMX Studio** with id
`maestro-dmx-studio`, built by `tools/mods/build_maestro_mod.py` (CI artifact
`maestro-dmx-studio`). It shares this source but not the official DMX Studio's
id, folder, panel port (17841 instead of 17834) or update path, so an upload of
the official `dmx-studio` can never replace it, and both can be installed.

Earlier Maestro builds used the shared id `dmx-studio`. To switch a player:

1. Update the player's clock gateway and UI pack to a build that knows both ids
   (the Control Center tab and the deck clock follow whichever is enabled).
2. In the web console, turn the old `dmx-studio` off. Its settings stay in
   `/data/enginex/mods-state/dmx-studio/`.
3. Upload `maestro-dmx-studio` and turn it on. On its first start it copies the
   old settings (Maestro address, tags, MIDI, lead time, brightness and Stage
   backups) into `/data/enginex/mods-state/maestro-dmx-studio/` and writes
   `adopted-from-dmx-studio` there. It never overwrites settings it already has.
4. Check the MaestroDMX tab, then remove the old `dmx-studio`. Removing a Mod
   keeps its state folder, so you can switch back.


### Connect the equipment

| Signal | Connection |
| --- | --- |
| Deck audio | Connect the players' audio outputs to the mixer's line inputs. |
| Programme audio | Connect a stereo line output from the mixer, such as REC OUT, to MaestroDMX's RCA audio input. |
| Network control | Connect the players and MaestroDMX to the same Ethernet switch or wired LAN. The devices need to be reachable on that network. |
| Lighting | Power MaestroDMX via its USB-C power input. Connect its DMX OUT to the fixture chain, or configure Art-Net in the active Maestro Stage. |
| Optional mixer MIDI | Connect the Xone:96 MIDI OUT through a USB-MIDI interface or router to a USB-A port on the sending player. See the fader mapping below. |
| Optional manual lighting control | Connect a USB MIDI controller to MaestroDMX's MIDI-capable USB-A port. Its buttons control Maestro directly. |

Choose one player to send Maestro OSC. For two-player tag following, both
players need the matching EngineX clock gateway. Use paired/shadow mode so the
sender can see its peer. The sender also needs the matching UI pack for the
Control Center tab. A computer or phone can open the web console for setup.
The players and Maestro handle the show during the set.

### Configure and verify

1. Configure the fixture patch and load a test show on MaestroDMX.
2. Enable **Maestro DMX Studio** in the sending player's web console. Swipe down on the player and open **Control Center → MaestroDMX**.
3. In **Settings**, enter **Maestro address** (its wired IPv4 address), **OSC port** (default `7672`) and **Feedback port (MCP)** (default `8888`). The native panel saves each change as you make it. **Maestro connected** confirms that the player can read the controller. Deck Follow needs MCP feedback.
4. In **Tags**, select a saved show and assign an alias if you use one. In **Settings → MIDI input**, choose the mixer interface for fader following or **Off** to follow the deck clock.
5. In **Show**, turn on **Send shows to Maestro** and check for **OSC active**. Start a tagged track, open its mixer channel and check **Decks** and **Show** as described above. If settings are greyed out, turn off **Send shows to Maestro** while editing, then turn it back on.

Earlier panels label these pages **Output & MIDI**, **Tags & Shows**, **Deck Mix** and **Show Control**. On those panels use **Save Settings** to apply configuration changes.

See [MaestroDMX's quick start](https://maestrodmx.freshdesk.com/support/solutions/articles/153000189671-quick-start-guide)
for audio input and fixture patching.

### Default show for untagged tracks

1. In **Show**, turn off **Send shows to Maestro**. In **Tags → Show on Maestro**, select a saved show with finite cue durations. In **Tracks without a light tag**, press **Set** beside **Use selected show as default**. Check **Default show**, then turn sending back on.
2. Play an identifiable track with an empty light tag on the audible deck for at least one second. With MCP enabled, the mod checks which show is selected and playing. Maestro advances the fallback's cues according to their durations. Consecutive untagged tracks can continue the same show.
3. In the Flourish setup, choose **Flourish Core Live · Auto** for this role. It starts with **I01 - Invite Warm** (12 seconds), then **G01 - Gather**. The original **01 - FLOURISH CORE LIVE** opens on **U00 - Safe Base**, which waits indefinitely for a cue command. Keep that version for manual selection and level 2 markers.

If an expected track show gives way to the default, check **Decks → Light tag** for the file actually loaded and repeat the Engine DJ export if its comment is missing. If the correct default is playing but stays on the opening cue, check its duration and **Show type**. Use **Clear default show** to disable the fallback. Private packages can supply an initial choice with `--fallback-show UUID`.

### Show switching and feedback

**Start sending after a restart** in **Settings** arms OSC when the helper starts with a saved Maestro address. The standard build defaults to off. Switch off **Send shows to Maestro** to pause sending for the current session. Turn off the startup setting to keep sending off after a restart. A fresh, unambiguous playing deck supplies the clock. For a level 1 show, the worker sends the show name or UUID followed by `/show/play` on a future phrase boundary, ahead of it by **Lead time** (default 300 ms, 0 to 1000) so the show has started when
the boundary arrives. UDP does
not confirm the active show, so the panel also reads Maestro's MCP endpoint
(port 8888 by default, **MCP Port** 0 switches it off). Every two seconds it
lists the saved shows and the playing show and cue; it never changes anything
on Maestro. **Show** then shows what Maestro plays and whether a request
was confirmed, and marks shows that run by themselves (every cue has a finite
duration), shows that need manual cue selection, and shows that light a zone
whose fixture group is named like a laser. Each show also gets an energy range
(0–100), and the playing cue its energy: per lit zone the mean of brightness
and whichever of intensity, motion and motion speed the cue sets, averaged over
the lit zones. **Tags** offers Maestro's
show names and flags mappings to shows Maestro does not have. Timing of a full
show load depends on the controller firmware. Audio and fixture control stay
on Maestro. Closing the panel leaves the helper running. With automatic
startup disabled, turn on **Send shows to Maestro** after restarting the helper or the player.

**Brightness** sets the brightness per fixture group live, for when the floor
says the lights are too bright. Maestro drives a fixture's colour channels and
its master dimmer is a static channel, so scaling that value scales the fixture
in every show and cue at once. The helper scales it (or, for a fixture without
a master dimmer, the output range of its colour channels) against a baseline it
keeps in `maestro-dim.json`; 100 % restores what the Stage had. This is the only
write the helper makes over MCP, it touches nothing else, and it saves the
active Stage to `stage-backups/` (five newest kept) before its first write in a
run. The setting lives on Maestro, so it stays when the player is off. A group
without a brightness channel, such as a laser, is listed but cannot be dimmed;
**All Fixtures** sends `/global/brightness` over OSC for every light, the laser too.
Snapshots that set a master dimmer themselves are not scaled.

Lightstage Viewer can assign a Maestro show to a Lexicon track. It saves the
show's 32-character UUID in the track's `[licht:…]` comment marker. Sync the
track comment to Engine DJ and export the track library to the deck. The mod
sends `/show` with the UUID at the same phrase boundary. An explicit mapping
in **Tags** takes precedence.

The clock extension in this fork supplies track identity and the tag read from
the source volume's Engine database, read-only. When the paired player loads
music from a USB drive on the OSC sender, the sender's gateway uses the Engine
Link file address to look up that recording on its own drive. A track loaded
from media attached to the paired player needs that player's gateway to
provide its tag. Run the Maestro OSC sender on one player. The lightweight local-clock mode also needs the matching
UI pack. A stock 1.2.0 clock lacks these fields and can only display deck timing.
Paired/shadow mode is needed to expose the second player. An identifiable track with no light tag can use the configured default show. Use one local and one peer playback
layer for two-channel fader tracking.

### Map the mixer faders

With a CME H4MIDI WC, connect the Xone:96 MIDI OUT to a CME DIN input. In
HxMIDI Tools route that input to a USB-C output, then connect the CME USB-C
device port to the sender's USB-A host with a data cable. If the CME already
uses USB-C for power, route its DIN input to a DIN output and connect that
output to the MIDI IN plug of a separate USB-MIDI interface on the sender.
In **Settings → MIDI input**, select the detected interface and the Xone's
MIDI channel (the DMX Studio default is 16).
Assign channel faders (CC 0–3) to the local and peer player. Leave crossfader
on bypass when the channels go directly to the mix. For X/Y assignments, select
the matching orientation and CC (normally 5).

With two dual-layer players paired as decks 1/3 and 2/4, select
**Four decks** under **Fader mapping**. Set the MIDI CC for each
deck number. For a Xone wired left A, right A, left B, right B to mixer channels
1–4, use CC 0, 1, 2 and 3 respectively. This mode uses the four channel faders
with the crossfader on bypass. It skips duplicate deck numbers from different
players.

Move each mapped fader once to establish its position. **Decks** shows live
values and the latest CC. Before
initialization or after unplug, the clock chooses the source. A closed fader
suppresses its deck once the mixer is initialized. This is an estimate from
controls. The controller's physical audio input remains the mixed programme.


### Flourish wiring with the Launch Control XL 3

| Source | H4MIDI route | Destination |
| --- | --- | --- |
| Xone:96 MIDI OUT | DIN IN 1 → DIN OUT 1 | USB-MIDI interface **MIDI IN** plug → USB-A on the left SC6000 |
| Launch Control XL 3 MIDI OUT | DIN IN 2 → USB-C Virtual Out 1 | H4MIDI USB-C device port → Maestro USB-A host, using a data cable |

Power the Launch Control separately through its USB-C port when using DIN. Maestro uses its own USB-C power input. For setup with a laptop, connect the H4MIDI USB-C to the computer to edit its routing in HxMIDI Tools. Connect the Launch Control directly to the computer to edit its custom mode in Components. For a set, reconnect the H4MIDI USB-C to Maestro and select **Flourish Live** on the controller. The Xone route selects the audible deck. The Launch Control route sends manual lighting controls to Maestro. A blinking DIN IN 2 LED confirms reception at the router. To check the full route, move a mapped brightness fader and read the value on Maestro.
