package webui

// Shadow decks (#49). In the 4-deck layout a player plays the decks of its
// role and shows the other two. By default QML renders source display assets
// (shadow_display.go), keeping the corresponding local Engine slots empty.
// The opt-in legacy mode drives silent local Engine decks and copies audio.
// Sources are the other EngineX player, whose QML posts its own
// decks to POST /v1/enginex/decks, or a CDJ on Pro DJ Link, by player number.
//
// Latency: the sender's QML posts on every edge (play, CUE, jump, pitch) within
// 20 ms, Go pushes the post to the other player over UDP at once, and there it
// wakes the QML's long poll (GET /v1/enginex/shadow?ver=N). GET /peer/decks,
// polled every 250 ms, is the fallback for lost datagrams.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/bridge"
	"github.com/Cd1s/EngineX-OS/pkg/compat"
	"github.com/Cd1s/EngineX-OS/pkg/deemixclient"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/lighting"
	"github.com/Cd1s/EngineX-OS/pkg/prolink"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
)

const shadowBeaconPort = 50199 // EngineX players find each other here

// Where Engine's volumes live, and the beacon; New copies them, tests change them.
var shadowDataRoot, shadowMediaRoot, shadowBeaconOn = "/data", "/media", true

// deckState is one deck as a shadow deck follows it.
type deckState struct {
	LightTag     string            `json:"lightTag,omitempty"`
	LightCues    []lighting.Marker `json:"lightCues,omitempty"`
	baseKey      string            // source-only file identity; Key also identifies the loaded session
	Deck         int               `json:"deck"`
	Src          int               `json:"src,omitempty"`  // shadow deck in another slot than the source's own deck number (#160): that number, by which stock's position mirror names it
	Path         string            `json:"path,omitempty"` // a file on this deck
	Net          string            `json:"net,omitempty"`  // Engine's TrackNetworkPath, posted by the QML
	Key          string            `json:"key,omitempty"`  // changes with the track
	Ext          string            `json:"ext,omitempty"`
	Name         string            `json:"name,omitempty"`  // the file's name, which the copy keeps
	Title        string            `json:"title,omitempty"` // a streaming track's real title (QML or stm.db): the copy is named after it
	Artist       string            `json:"artist,omitempty"`
	KeyName      string            `json:"keyName,omitempty"`      // the key as the source's header writes it ("-": none); the shadow header shows it, not the copy's own analysis
	ID           string            `json:"id,omitempty"`           // Engine mode, what the source has loaded: its Key (a copy), its Net (this player's own file), a CDJ's slot and track id. The QML loads again when it changes
	DurationMS   float64           `json:"durationMs,omitempty"`   // the track's length on the source: tells the QML whether Engine holds this track or another
	Loading      bool              `json:"loading,omitempty"`      // shadow deck: the peer has a track whose audio is still being fetched
	SongLoading  bool              `json:"songLoading,omitempty"`  // Engine's /Track/SongLoading on this local deck (used to halt background USB I/O)
	Progress     float64           `json:"progress,omitempty"`     // while loading, 0..1: how much of the copy (Engine mode) or of the source's detail waveform is done. Absent: not known, the QML shows a ring that turns
	Error        string            `json:"error,omitempty"`        // Engine mode: why the copy failed (shadowCopy.err); it is tried again
	Stale        bool              `json:"stale,omitempty"`        // frozen display sample; not an eject/goodbye
	MetadataOnly bool              `json:"metadataOnly,omitempty"` // CDJ state has no peer display asset endpoint
	LineIn       bool              `json:"lineIn,omitempty"`       // all-in-one console: shadow source mapped to Line In channel
	DisplayOnly  bool              `json:"displayOnly,omitempty"`  // this slot goes to the display renderer; Engine must not load it
	Fallback     string            `json:"fallback,omitempty"`     // a CDJ on the display renderer: why Engine cannot have its file (cdjFallback, auto mode), or on a console's Line In lane why it has no waveform (cdjProlinkOff); the QML says so on the lane
	Playing      bool              `json:"playing"`
	PositionMS   float64           `json:"positionMs"`
	Pitch        float64           `json:"pitch"` // percent
	// Rate is how fast PositionMS runs on the receiver's clock, track ms per ms,
	// measured (peerDeck.skew). Absent: 1 + Pitch/100.
	Rate float64 `json:"rate,omitempty"`
	// Range is the source deck's pitch range in percent (Engine's SpeedRange) and
	// KeyLock its key lock: the shadow Engine deck is set to both. Absent from a
	// CDJ and an older sender: the shadow deck keeps its own.
	Range   float64 `json:"range,omitempty"`
	KeyLock *bool   `json:"keylock,omitempty"`
	Master  *bool   `json:"master,omitempty"`
	// Lead is the deck's own DeckIsMaster, what its header shows as LEAD, for the
	// shadow header only. Master also marks the player that holds the network
	// master with no master deck, and is cleared for a standalone player's copy.
	Lead *bool `json:"lead,omitempty"`
	// Aligned, PhaseActive and PhaseMeter are the deck's own stock phase meter (its
	// controller's isAligned, active and enabled), for the shadow header only: the
	// copy is out of Sync, so its own meter never turns green. Absent from a CDJ and
	// an older sender: the shadow deck keeps its own.
	Aligned     *bool `json:"aligned,omitempty"`
	PhaseActive *bool `json:"phaseActive,omitempty"`
	PhaseMeter  *bool `json:"phaseMeter,omitempty"`
	// Phase is that meter's phase offset (0 when aligned, in 1/50 steps): the
	// shadow meter draws it instead of its copy's, which jumps as the copy follows.
	// Pointer so an aligned sender (0) still sends "phase":0 while an older sender omits it.
	Phase *float64 `json:"phase,omitempty"`
	// PhaseAgeMS is milliseconds elapsed since the sender sampled Phase (0 when
	// unknown/fresh), carried through ownForPeer -> takePeer -> shadowLegacy so
	// the receiver's tempo-rate phase extrapolation removes pipeline lag.
	PhaseAgeMS int64 `json:"phaseAgeMs,omitempty"`
	// Loop, LoopStatus, LoopIndex, KeyOffset, Stems and Slip are what the source's header and waveforms
	// show beside the track: active loop state, Engine's CurrentLoopStatus bitmask (1: in, 2: out, 3: both;
	// stays 3 while inactive after loop exit), AutoLoopIndex (0..11 for 1/32..64 beats), key shift in
	// semitones, the Stems icon, and the slip timeline's position in samples while slip is active (0: off).
	// LoopStatus and LoopIndex are pointers so explicit 0 stays on the wire while CDJs and older senders omit them.
	// For the shadow deck's display only: the copy's own loop engine stays inactive.
	Loop       bool  `json:"loop,omitempty"`
	LoopStatus *int  `json:"loopStatus,omitempty"`
	LoopIndex  *int  `json:"loopIndex,omitempty"`
	KeyOffset  int   `json:"keyOffset,omitempty"`
	Stems      bool  `json:"stems,omitempty"`
	Slip       int64 `json:"slip,omitempty"`
	// LoopIn and LoopOut are the source loop's ends, track ms (0 when no loop boundary is set, or
	// from an older sender). Active loops wrap copy playback at LoopOut (L4-2); exited loops (Loop=false,
	// LoopStatus=3) keep their waveform region visible without wrapping copy playback.
	LoopIn  float64 `json:"loopIn,omitempty"`
	LoopOut float64 `json:"loopOut,omitempty"`
	// Active: this deck is on the sender's active layer (its Layer A/B), what the
	// paired 2-deck view (#201) shows of that player. An empty deck says it too.
	Active bool `json:"active,omitempty"`
	// Player is the sender's Engine Link player number, posted by the QML (read once, not per tick), and
	// Model its board's image prefix, added by stream-sync from the board it runs on. A console showing a
	// linked unit on a Line / AUX channel orders the units by Player and labels the lane with both. Absent
	// from a CDJ (its number and name come from Pro DJ Link) and from an older sender. Never sent on to the
	// QML of a player.
	Player int    `json:"player,omitempty"`
	Model  string `json:"model,omitempty"`
	// Console (stage 2) is the number of the console deck this lane shows, on a player with the row Show Console
	// on: the lane is a console's deck, display only, the QML labels it so. 0: an ordinary lane.
	Console int `json:"console,omitempty"`
	// ShadowMaster is the sender's shadow deck (a copy of the receiver's deck of
	// that number) that Engine Link left holding master: the receiver's QML takes
	// master back to a real deck. On every deck the sender posts; 0: none.
	ShadowMaster int     `json:"shadowMaster,omitempty"`
	Sync         bool    `json:"sync,omitempty"`       // Sync on: a CDJ's BEAT SYNC becomes Engine's Sync on the shadow deck
	BPM          float64 `json:"bpm,omitempty"`        // the track's
	CurrentBPM   float64 `json:"currentBpm,omitempty"` // an EngineX deck's played tempo (Pitch is derived from it)
	Beat         float64 `json:"beat,omitempty"`       // Engine's BeatNumber: beats into the bar, 0..4
	// Service is the streaming service the deck's track comes from ("" for a local one): the
	// shadow deck's header shows its mark (#305).
	Service string `json:"service,omitempty"`
	// At is when PositionMS was read, Unix ms on this machine's clock: the QML's
	// GUI thread and our niced HTTP handler both lag by tens of ms, so the
	// position is extrapolated from the sample time, not from arrival.
	At int64 `json:"at,omitempty"`
	// Sent is when this update left for the peer, Unix ms on the sender's clock,
	// with PositionMS carried to it: the receiver adds what the trip took over
	// the quickest one (peerLate).
	Sent int64 `json:"sent,omitempty"`
	// Jumps counts the sender's position jumps (hot cue, beat jump, loop, CUE
	// while playing): a count, not a flag, so a lost or merged update still shows it.
	Jumps int `json:"jumps,omitempty"`
	// Cue: Playing only because CUE is held (Engine's PlayState stays false).
	Cue bool `json:"cue,omitempty"`
	// Scratch: platter touched or scratched (do not extrapolate at +1x or smooth).
	Scratch bool `json:"scratch,omitempty"`
	// MasterPress counts the MASTER presses on this deck since Engine started
	// (the QML's own do not count). Read from the player's own post only, never passed on.
	MasterPress int `json:"masterPress,omitempty"`
	// Link is the sender Engine's /Network/NetworkId: the receiver also follows
	// that Engine's PlayState over Engine Link, which arrives ~80 ms sooner.
	Link string `json:"link,omitempty"`
	// Seq orders one sender's updates (its Unix ns at the post): UDP and the
	// HTTP fallback can arrive out of order.
	Seq int64  `json:"seq,omitempty"`
	Dbg string `json:"dbg,omitempty"` // shortcut: Engine's raw master state, until verified on hardware
	// CuePos and Cues are the sender's CUE point and hot cues in track samples;
	// the receiver's QML sets them through Engine's own deck properties. Cues is
	// null when the sender does not say (a CDJ), [] when the track has none.
	CuePos *float64    `json:"cuePos,omitempty"`
	Cues   []shadowCue `json:"cues"`
	// DisplayDetail (display compose only): the detail waveform of this deck's
	// display data is ready here, so the QML re-reads it once instead of polling.
	DisplayDetail bool `json:"displayDetail,omitempty"`
	// rbx: a track from the rekordbox source, as our player's status reports it.
	rbx prolink.ExportDeck
	// rbxAnalysis: that track's analysis as the rekordbox load leaves it for Engine
	// here; rbxRow the gateway row it is of.
	rbxAnalysis string
	rbxRow      int64
	// streamURI keeps the original streaming:// URI for non-rekordbox streaming tracks
	// (d.Net is cleared when netPathFile returns "") so /perf can read stm.db by uri
	// and answer 503 while Engine is still analysing the download.
	streamURI       string
	rawNet          string
	pathIdentity    shadowFileIdentity
	isTempFile      bool
	tempIdentity    shadowFileIdentity
	libraryPath     string
	libraryIdentity shadowFileIdentity
	loadedAt        time.Time
	// PerfGen names the analysis /perf serves for a rekordbox Link deck. The
	// audio copy remains reusable while a changed generation refreshes its sidecars.
	PerfGen string `json:"perfGen,omitempty"`
	// StreamURI is a streamed deck's streaming:// ID, sent to peers only (ownForPeer): a copy looks for the row in
	// its own libraries when the source has none (see peerAnalysisPair).
	StreamURI string `json:"streamUri,omitempty"`
	// GridGen names the beat grid (bpm + beatData) of an Engine library track.
	// Peers update their already-loaded copy's grid in-place when it changes.
	GridGen string `json:"gridGen,omitempty"`
}

// shadowCue is one hot cue (I 1..8); the receiver checks it before use.
type shadowCue struct {
	I int     `json:"i"`
	P float64 `json:"p"`
	N string  `json:"n,omitempty"`
	C string  `json:"c,omitempty"`
}

type peerDeck struct {
	deckState
	ip string
	at time.Time
	// The playhead line as of the last version bump: what the QML extrapolates
	// from until the next bump. Updates on this line do not bump (see takePeer).
	anchorPos float64
	anchorAt  time.Time
	phaseAt   time.Time // monotonic receipt-clock timestamp when deckState.Phase was sampled on sender
	// skew is how far the deck runs off its pitch on this machine's clock, as a
	// fraction: the peer's audio clock against our system clock (-165 ppm on two
	// SC5000) and its pitch, which is rounded to 0.01 %. Measured from ref, the
	// present line once it has settled, and kept across tracks and pitches.
	skew   float64
	refPos float64
	refAt  time.Time
	local  string // this deck's own copy of the track, see localPeerTrack
	head   bool   // Engine mode: only the head of the display data (cover, key); the source computes no detail waveform for it
}

// speed is how fast the deck's position runs on this machine's clock.
func (p peerDeck) speed() float64 { return (1 + p.Pitch/100) * (1 + p.skew) }

// carried is the deck's position d ago moved on to now, and the Rate to carry
// it further with once that is measured.
func (p peerDeck) carried(d time.Duration) (pos, rate float64) {
	pos = p.PositionMS + float64(d.Microseconds())/1000*p.speed()
	if p.skew != 0 {
		rate = math.Round(p.speed()*1e6) / 1e6
	}
	return pos, rate
}

type peerLocalFile struct {
	file, key string
	at        time.Time
}

// Tolerances of samePeerPicture: a playing deck's position may run this far off
// the line the QML extrapolates before the long poll is woken. The sender posts a
// filtered line (a few ms of noise) and reports a slip of 15 ms at once (jog
// nudge, its audio clock against the nominal pitch); the QML steers its scroll
// to the line it has, so more than that must reach it.
// A paused deck must not move at all.
const (
	shadowPlayingDriftMS      = 12
	shadowPausedFollowDriftMS = 2.0 // chosen from 60 FPS twin sweep: largest deadband keeping p99 within +/-3 ms
	shadowPausedDriftMS       = 0.5
	shadowScratchDriftMS      = 5
	shadowHalfRTTMaxMS        = 20.0
)

// A deck's speed is measured over at least shadowSkewSpan of one line, from
// updates that came within shadowSkewLateMS of the quickest trip (each is a few
// ms of noise: 30 s gives ~50 ppm, and the span grows with the line). The line
// counts from shadowSkewSettle on: the sender's first post of a line is up to
// 12 ms behind, its next one (5 s) is not. The speed in use stays until the
// line it gives misses an update by shadowSkewOffMS, which is beyond the noise.
// A result beyond shadowSkewMax is a nudge inside the tolerance, not a clock.
const (
	shadowSkewSettle = 6 * time.Second
	shadowSkewSpan   = 30 * time.Second
	shadowSkewLateMS = 2
	shadowSkewOffMS  = 2
	shadowSkewMax    = 500e-6
)

func sameOptionalBool(a, b *bool) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

func sameOptionalFloat(a, b *float64) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

func sameOptionalInt(a, b *int) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

// samePeerPicture is true when d shows what old already shows: the same track,
// state, tempo and markers, and a playhead on old's anchored line.
// Seq, At, Beat and Dbg do not count: the display QML does not use them.
func samePeerPicture(old peerDeck, d deckState, now time.Time) bool {
	return samePeerPictureWithDrift(old, d, now, shadowPlayingDriftMS)
}

func samePeerPictureWithDrift(old peerDeck, d deckState, now time.Time, playingDriftMS float64) bool {
	o := old.deckState
	if o.Deck != d.Deck || o.Path != d.Path || o.Net != d.Net || o.Key != d.Key || o.PerfGen != d.PerfGen || o.GridGen != d.GridGen || o.Ext != d.Ext || o.Name != d.Name ||
		o.Title != d.Title || o.Artist != d.Artist || o.KeyName != d.KeyName || o.Loading != d.Loading || o.Active != d.Active || o.Stale != d.Stale || o.MetadataOnly != d.MetadataOnly ||
		o.Playing != d.Playing || o.Pitch != d.Pitch || !sameOptionalBool(o.Master, d.Master) || !sameOptionalBool(o.Lead, d.Lead) ||
		!sameOptionalBool(o.Aligned, d.Aligned) || !sameOptionalBool(o.PhaseActive, d.PhaseActive) || !sameOptionalBool(o.PhaseMeter, d.PhaseMeter) || !sameOptionalFloat(o.Phase, d.Phase) || o.Loop != d.Loop || !sameOptionalInt(o.LoopStatus, d.LoopStatus) || !sameOptionalInt(o.LoopIndex, d.LoopIndex) || o.LoopIn != d.LoopIn || o.LoopOut != d.LoopOut || o.KeyOffset != d.KeyOffset || o.Stems != d.Stems || o.Slip != d.Slip || o.ShadowMaster != d.ShadowMaster || o.Sync != d.Sync || o.BPM != d.BPM || o.Service != d.Service ||
		o.CurrentBPM != d.CurrentBPM || o.Range != d.Range || (o.KeyLock == nil) != (d.KeyLock == nil) || (o.KeyLock != nil && *o.KeyLock != *d.KeyLock) ||
		o.Jumps != d.Jumps || o.Cue != d.Cue || o.Scratch != d.Scratch || o.Link != d.Link || (o.CuePos == nil) != (d.CuePos == nil) ||
		(o.CuePos != nil && *o.CuePos != *d.CuePos) || (o.Cues == nil) != (d.Cues == nil) || !slices.Equal(o.Cues, d.Cues) {
		return false
	}
	if !o.Playing {
		return math.Abs(old.anchorPos-d.PositionMS) <= shadowPausedDriftMS
	}
	if o.Scratch {
		return math.Abs(old.anchorPos-d.PositionMS) <= shadowScratchDriftMS
	}
	expect := old.anchorPos + float64(now.Sub(old.anchorAt).Microseconds())/1000*old.speed()
	return math.Abs(expect-d.PositionMS) <= playingDriftMS
}

// precisePos is a CDJ-3000's playhead from its absolute position packets (0x0b,
// every 30 ms): where its line (observe) was when the last one arrived; the
// status packet's playhead only moves on beats, and following that made the
// shadow deck jump (#49).
type precisePos struct {
	ms float64
	at time.Time
}

// cdjSeen is what observe last saw of a CDJ, to find its edges as they arrive.
type cdjSeen struct {
	playing bool // playing, or previewing with CUE held
	scratch bool
	track   uint32
	ms      float64 // the last absolute position (0x0b) and when it came
	at      time.Time
	moving  bool
	hold    float64 // the spot the last still position packets stayed at (within cdjStillMS)
	still   int
	jumps   int
	// The playhead line (see observe): where the deck is at at, as its quickest
	// packets say, and the rate it runs at.
	line, rate float64
	late       float64 // the least a packet was behind the line, of the n since the line last moved
	n          int
	pitch      float64 // from the status packet (0x0a), exact
	fine       bool
}

// A CDJ whose last cdjStill position packets (30 ms apart) stayed within
// cdjStillMS of one spot is not moving: paused, held on the jog wheel or at the
// track's end. Paused in CDJ jog mode a player repeats one frame, 13 ms.
const (
	cdjStill   = 5
	cdjStillMS = 20.0
)

// cdjPlayhead is where a CDJ's playhead is at now, and whether it runs on from
// there (#217). playing is what its status packet says, which is up to 200 ms
// behind the position packets and waits behind the media lookups: while it
// still said "playing", a paused deck ran forward between two positions and
// was put back by the next. So a deck whose position packets stand still does
// not play, and one that does not play stays on its last absolute position:
// the status packet's own position is the start of its beat, and taking turns
// with it moved a paused deck as well. Caller holds sh.mu.
func (sh *shadowState) cdjPlayhead(dev prolink.Device, playing bool, pitch float64, now time.Time) (float64, bool) {
	ms, at := float64(dev.PlayPositionMS), dev.LastSeen
	if p, ok := sh.precise[dev.Number]; ok {
		fresh := now.Sub(p.at) < time.Second
		if fresh && sh.cdj[dev.Number].still >= cdjStill {
			playing = false
		}
		if fresh || !playing {
			ms, at = p.ms, p.at
		}
	}
	if playing {
		ms += float64(max(int64(0), now.Sub(at).Milliseconds())) * (1 + pitch/100)
	}
	return ms, playing
}

// exact is the CDJ's pitch in percent. Position packets round it to 0.01 %,
// which alone slips 3 ms a minute and, taking turns with the status packet's
// exact value, moved the shadow deck's fader back and forth; so the status
// packet's value counts while the rounded one agrees with it.
func (c cdjSeen) exact(pitch float64) float64 {
	if c.fine && math.Abs(c.pitch-pitch) <= 0.0051 {
		return c.pitch
	}
	return pitch
}

type shadowState struct {
	lightMu        sync.Mutex
	lightCache     [5]*lightLookup
	peerLightCache [5]*lightLookup
	fetchCalls     atomic.Uint64
	fetchCDJCalls  atomic.Uint64
	mu             sync.Mutex
	precise        map[byte]precisePos
	cdjPortmap     int              // tests: the players' portmap port; 0 is UDP 111
	cdj            map[byte]cdjSeen // per CDJ player number: its last edges and jumps
	own            []deckState
	ownMaster      bool
	ownMasterDeck  int
	ownMasterPress int
	ownAt          time.Time            // the newest post or alive ping
	ownExport      prolink.ExportDeck   // what the newest post told the Pro DJ Link export
	ownDecks       []prolink.ExportDeck // and each deck: a Pro DJ Link player of its own
	ownPostAt      int64                // the QML's clock on the newest post
	clockDecks     []deckState          // #209: lightweight local deck clock feed when 4-deck shadow is off
	clockAt        time.Time
	clockPostAt    int64
	clockPolled    time.Time
	peers          map[string]time.Time // EngineX players heard on the beacon
	peerDecks      map[int]peerDeck
	peerLocal      map[string]peerLocalFile // by TrackNetworkPath
	peerSeq        map[string]int64         // newest Seq per peer (Engine Link id, else address)
	ver            uint64                   // bumped on every new peer update
	notify         chan struct{}            // closed on the bump: wakes the long polls
	conn           *net.UDPConn             // the beacon socket while shadowLoop runs
	files          map[string]string        // track key -> local copy
	busy           map[string]bool
	copies         map[string]*shadowCopy // track key -> the copy on its way, or how it failed
	copyRetry      time.Duration          // after a copy's first failure; doubles up to 15 times this
	copyTimeout    time.Duration
	used           map[string]time.Time // when a shadow deck last wanted a copy
	polled         time.Time
	running        bool
	peerPort       int    // tests only; 0 is 8080
	pushPort       int    // tests only; 0 is shadowBeaconPort
	model          string // this board's image prefix, read once: the Model of every deck it sends

	dataRoot, mediaRoot string
	beacon              bool
	unresolved          [5]string              // per deck: the last TrackNetworkPath logged as having no file
	streamFiles         map[string]streamTrack // streaming uri -> Engine's download (zero = none)
	copyGens            map[string]string      // copy key -> the source's PerfGen its analysis is of
	copyGridGens        map[string]string      // copy key -> the source's GridGen staged on disk
	copyGridPending     map[string]string      // copy key -> staged GridGen awaiting native hook datagram delivery
	copyGridNotifyRetry map[string]time.Time
	copyGridTries       map[string]int
	copyGridBusy        map[string]bool
	copyGridRetry       map[string]time.Time
	copyTrackIDs        map[string]int64 // local shadow copy path -> local m.db Track.id
	copyTrackIDBusy     map[string]bool
	regridSockPath      string // Unix datagram socket owned by the 5.3.0 native hook; empty disables notification
	gridGenMu           sync.Mutex
	gridGens            map[string]gridGenEntry
	gridGenQueries      atomic.Uint64
	peerTaken           map[string]time.Time // when takePeer last accepted an update per peer (as peerSeq)
	peerClock           map[string]peerClock // per peer (as peerSeq)
	boot                time.Time            // monotonic time base for lock-free UDP echo timestamps
	echoPeers           atomic.Pointer[[]*udpEchoPeer]
	pingSeq             atomic.Uint64
	pausedFollow        atomic.Bool // running Engine hook has shadow-paused-follow enabled
	dbg                 shadowDebug
	metaOnlyPoll        bool       // the newest compose had a CDJ deck, including cached display assets: 120 ms polls
	resolveMu           sync.Mutex // cold file resolution, independent of the live position lock
	resolved            [5]shadowResolvedFile
	perfMu              sync.Mutex
	deckPerf            [5]*shadowDeckPerf
	perfGens            [5]perfGenAt
	deckEncodeCount     atomic.Int64
	streamLookups       atomic.Int64 // streamRows runs: SQLite lookups of streamed rows
	display             shadowDisplayCache
	sourceDisplay       shadowSourceCache
	lines               []int // Line/Phono mixer channel inputs on all-in-one consoles
	// Console linking, stage 2 (shadow_console_send.go). A player: askConsole is the row, consoleDecks the decks a
	// console sent, by the console's deck number. A console: hears is Line In on, askers the players that asked
	// (address -> newest ask), askNotify wakes the QML's held request when "somebody asks" flips.
	askConsole      atomic.Bool
	hears           atomic.Bool
	shares          atomic.Bool // Share Decks (#329): a player in the Stock layout; the same listener and askers, for a Line In console's ask
	shadowFeatureOn atomic.Bool
	shareSession    uint64 // Share Decks: the id of the current run of asks; a share post and ping carry the one they were sampled for
	askers          map[string]time.Time
	askNotify       chan struct{}
	askConn         *net.UDPConn
	consoleDecks    map[int]peerDeck
	consoleLane     map[int]int // console deck -> the lane it holds on this player
	consoleIP       string

	// The last analysis read for each streamed track (rememberStreamPerf).
	streamPerfMu sync.Mutex
	streamPerf   map[string]streamPerfMem
	// Each streamed download's content fingerprint, read once per file (streamFingerprint); streamFPReads counts the reads.
	streamFPMu    sync.Mutex
	streamFPs     map[string]streamFP
	streamFPReads atomic.Int64
	// The libraries that may hold each streamed track's row, as last listed (cachedStreamLookup).
	streamLookupMu sync.Mutex
	streamLookup   map[string]streamLookupAt
}

func newShadowState() *shadowState {
	return &shadowState{precise: map[byte]precisePos{}, cdj: map[byte]cdjSeen{}, peers: map[string]time.Time{}, peerDecks: map[int]peerDeck{}, peerSeq: map[string]int64{}, notify: make(chan struct{}), files: map[string]string{}, busy: map[string]bool{}, copies: map[string]*shadowCopy{}, copyRetry: time.Second, copyTimeout: 2 * time.Minute, used: map[string]time.Time{}, streamFiles: map[string]streamTrack{}, copyGens: map[string]string{}, copyGridGens: map[string]string{}, copyGridPending: map[string]string{}, copyGridNotifyRetry: map[string]time.Time{}, copyGridTries: map[string]int{}, copyGridBusy: map[string]bool{}, copyGridRetry: map[string]time.Time{}, copyTrackIDs: map[string]int64{}, copyTrackIDBusy: map[string]bool{}, regridSockPath: shadowRegridSockPath, gridGens: map[string]gridGenEntry{}, peerTaken: map[string]time.Time{}, peerClock: map[string]peerClock{}, boot: time.Now(), dataRoot: shadowDataRoot, mediaRoot: shadowMediaRoot, beacon: shadowBeaconOn, model: imagePrefix(deviceCompatible()), askers: map[string]time.Time{}, askNotify: make(chan struct{}), consoleDecks: map[int]peerDeck{}}
}

func (sh *shadowState) clearCDJ() {
	if sh == nil {
		return
	}
	sh.mu.Lock()
	clear(sh.cdj)
	clear(sh.precise)
	for slot, d := range sh.peerDecks {
		if strings.HasPrefix(d.Key, "cdj:") {
			delete(sh.peerDecks, slot)
		}
	}
	sh.mu.Unlock()
}

// releaseShadowMemory clears cached waveforms, display entries, and peer maps when
// shadow/4-deck/console-link features stop or become idle, returning unused heap pages to the OS.
func (s *Server) releaseShadowMemory() {
	if s == nil || s.shadow == nil {
		return
	}
	sh := s.shadow
	hadData := false

	sh.display.mu.Lock()
	if len(sh.display.entries) > 0 {
		clear(sh.display.entries)
		sh.display.entries = nil
		hadData = true
	}
	sh.display.mu.Unlock()

	sh.sourceDisplay.mu.Lock()
	if len(sh.sourceDisplay.entries) > 0 {
		clear(sh.sourceDisplay.entries)
		sh.sourceDisplay.entries = nil
		hadData = true
	}
	sh.sourceDisplay.mu.Unlock()

	sh.perfMu.Lock()
	for i := range sh.deckPerf {
		if sh.deckPerf[i] != nil {
			sh.deckPerf[i] = nil
			hadData = true
		}
		sh.perfGens[i] = perfGenAt{}
	}
	sh.perfMu.Unlock()

	sh.streamPerfMu.Lock()
	if len(sh.streamPerf) > 0 {
		clear(sh.streamPerf)
		sh.streamPerf = nil
		hadData = true
	}
	sh.streamPerfMu.Unlock()

	sh.streamFPMu.Lock()
	if len(sh.streamFPs) > 0 {
		clear(sh.streamFPs)
		sh.streamFPs = nil
		hadData = true
	}
	sh.streamFPMu.Unlock()

	sh.streamLookupMu.Lock()
	if len(sh.streamLookup) > 0 {
		clear(sh.streamLookup)
		sh.streamLookup = nil
		hadData = true
	}
	sh.streamLookupMu.Unlock()

	sh.gridGenMu.Lock()
	if len(sh.gridGens) > 0 {
		clear(sh.gridGens)
		hadData = true
	}
	sh.gridGenMu.Unlock()

	sh.mu.Lock()
	if len(sh.peerDecks) > 0 || len(sh.consoleDecks) > 0 || len(sh.peers) > 0 || len(sh.peerLocal) > 0 || len(sh.files) > 0 {
		hadData = true
	}
	clear(sh.peerDecks)
	clear(sh.consoleDecks)
	clear(sh.peers)
	clear(sh.peerLocal)
	clear(sh.peerSeq)
	clear(sh.peerTaken)
	clear(sh.peerClock)
	clear(sh.cdj)
	clear(sh.precise)
	sh.echoPeers.Store(nil)
	sh.mu.Unlock()

	if hadData {
		debug.FreeOSMemory()
	}
}

// shadow-v3: copies under the old "shadow" were analysed by Engine itself,
// and Engine keeps a path's analysis; new paths get the source's (#49).
func (s *Server) shadowDir() string { return filepath.Join(filepath.Dir(s.uiDir()), "shadow-v3") }

// activeRole is the role engine-ui-guard applied ("13", "24", "12", "34", "1", "2"),
// or "" without the 4-deck layout.
func (s *Server) activeRole(v uiSettings) string {
	if !v.FourDeckWaveform {
		return ""
	}
	b, err := os.ReadFile(fourDeckRolePath)
	if role := strings.TrimSpace(string(b)); slices.Contains(uiFourDeckRoles[1:], role) {
		return role
	}
	// #160: on an all-in-one console (PRIME 4 / PRIME 4+ / PRIME 4 G2 / SC LIVE 4)
	// Engine already has its decks and needs no player assignment bind-mount; when
	// engine-ui-guard has not written fourDeckRolePath yet, resolve the role directly.
	if err != nil && os.IsNotExist(err) {
		if p := imagePrefix(deviceCompatible()); p != "" && !playerBoards[p] {
			if slices.Contains(uiFourDeckRoles[1:], v.FourDeckRole) {
				return v.FourDeckRole
			}
			return "12"
		}
	}
	return ""
}

// peerConflict returns sorted deck numbers (1..4) that this standalone player's
// active role shares with a live linked EngineX player (never a console).
// Called with sh.mu held.
func (sh *shadowState) peerConflict(role string, now time.Time) []int {
	if role == "" || isConsoleModel(sh.model) {
		return nil
	}
	var conflict []int
	for _, p := range sh.peerDecks {
		if p.Stale || now.Sub(p.at) >= shadowPeerDeckTimeout || isConsoleModel(p.Model) {
			continue
		}
		if p.Deck >= 1 && p.Deck <= 4 && strings.Contains(role, strconv.Itoa(p.Deck)) && !slices.Contains(conflict, p.Deck) {
			conflict = append(conflict, p.Deck)
		}
	}
	slices.Sort(conflict)
	return conflict
}

func (s *Server) role() string {
	s.uiMu.Lock()
	v := s.loadUI()
	s.uiMu.Unlock()
	return s.activeRole(v)
}

// netPathFile maps Engine's TrackNetworkPath ("net://<uuid>/<volume>/<path>")
// to the file on this deck: "(Unknown)" is /data, other volumes are /media/<volume>.
func netPathFile(np, dataRoot, mediaRoot string) string {
	rest, ok := strings.CutPrefix(np, "net://")
	if !ok {
		return ""
	}
	parts := strings.SplitN(rest, "/", 3)
	if len(parts) != 3 || parts[1] == "" || parts[2] == "" {
		return ""
	}
	base := filepath.Join(mediaRoot, parts[1])
	if parts[1] == "(Unknown)" {
		base = dataRoot
	}
	rel, ok := prolink.SafeRel(parts[2])
	if !ok || strings.Contains(parts[1], "..") {
		return ""
	}
	return filepath.Join(base, rel)
}

var shadowAudioExt = []string{".mp3", ".flac", ".wav", ".aif", ".aiff", ".m4a", ".mp4", ".aac", ".ogg", ".alac"}

func regularAudioFile(f string) bool {
	if !slices.Contains(shadowAudioExt, strings.ToLower(filepath.Ext(f))) {
		return false
	}
	st, err := os.Stat(f)
	return err == nil && st.Mode().IsRegular()
}

// resolveNetPathFile finds the file behind Engine's TrackNetworkPath. Only the
// player that loaded the track (engineCache) may answer with Engine's own copy
// in inMusicTempFiles: a shadow deck loading such a copy made Engine write a new
// one under a new name, the path changed, and the deck reloaded every ~8 s,
// stalling the GUI (#49 stutter).
func resolveNetPathFile(np, dataRoot, mediaRoot string, engineCache bool) string {
	f := netPathFile(np, dataRoot, mediaRoot)
	temp := filepath.Join(dataRoot, "inMusicTempFiles") + string(filepath.Separator)
	if !engineCache && strings.HasPrefix(f, temp) {
		return ""
	}
	if f == "" || regularAudioFile(f) {
		return f
	}
	parts := strings.SplitN(strings.TrimPrefix(np, "net://"), "/", 3)
	rel, ok := prolink.SafeRel(parts[2])
	if !ok {
		return ""
	}
	if i := strings.LastIndex(parts[1], " ("); i > 0 && strings.HasSuffix(parts[1], ")") {
		candidate := filepath.Join(mediaRoot, parts[1][:i], rel)
		if regularAudioFile(candidate) {
			return candidate
		}
	}
	entries, _ := os.ReadDir(mediaRoot)
	for _, entry := range entries {
		if entry.IsDir() {
			candidate := filepath.Join(mediaRoot, entry.Name(), rel)
			if regularAudioFile(candidate) {
				return candidate
			}
		}
	}
	if !engineCache {
		return ""
	}
	entries, _ = os.ReadDir(filepath.Join(dataRoot, "inMusicTempFiles"))
	var cached string
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), "_"+filepath.Base(f)) {
			continue
		}
		candidate := filepath.Join(dataRoot, "inMusicTempFiles", entry.Name())
		if regularAudioFile(candidate) {
			if cached != "" {
				return "" // ambiguous names cannot identify a track
			}
			cached = candidate
		}
	}
	return cached
}

// stableTrackKey removes the per-load session suffix from a source file key.
func stableTrackKey(key string) string {
	base, seq, ok := strings.Cut(key, "-")
	if ok && base != "local" && len(seq) >= 8 {
		return base
	}
	return key
}

func inMusicTempOrig(f, dataRoot string) (string, bool) {
	temp := filepath.Join(dataRoot, "inMusicTempFiles") + string(filepath.Separator)
	if !strings.HasPrefix(f, temp) {
		return "", false
	}
	_, orig, ok := strings.Cut(filepath.Base(f), "_")
	if !ok || orig == "" {
		return "", false
	}
	return orig, true
}

func resolveInMusicTempPath(ctx context.Context, orig string, size int64, dataRoot string) string {
	lib := filepath.Join(dataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library")
	var match string
	for _, name := range []string{"m.db", "stm.db"} {
		mdb := filepath.Join(lib, "Database2", name)
		if _, err := os.Stat(mdb); err != nil {
			continue
		}
		db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: mdb}).String()+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(500)")
		if err != nil {
			return ""
		}
		rows, err := db.QueryContext(ctx, `SELECT path FROM Track WHERE filename = ?`, orig)
		if err != nil {
			db.Close()
			return ""
		}
		for rows.Next() {
			var rel string
			if err := rows.Scan(&rel); err != nil {
				rows.Close()
				db.Close()
				return ""
			}
			cand := filepath.Join(lib, filepath.FromSlash(rel))
			if st, err := os.Stat(cand); err == nil && st.Mode().IsRegular() && st.Size() == size {
				if match != "" && match != cand {
					rows.Close()
					db.Close()
					return ""
				}
				match = cand
			}
		}
		err = rows.Err()
		rows.Close()
		db.Close()
		if err != nil {
			return ""
		}
	}
	return match
}

// decksPost takes this deck's own decks from its QML (loopback only: /v1/).
func (s *Server) decksPost(w http.ResponseWriter, r *http.Request) {
	var decks []deckState
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&decks); err != nil {
		fail(w, 400, err)
		return
	}
	var prevByDeck [5]deckState
	s.shadow.mu.Lock()
	for _, prev := range s.shadow.own {
		if prev.Deck >= 1 && prev.Deck <= 4 {
			prevByDeck[prev.Deck] = prev
		}
	}
	s.shadow.mu.Unlock()
	own := decks[:0]
	nowMS, seq := time.Now().UnixMilli(), time.Now().UnixNano()
	var postAt int64
	for _, d := range decks {
		if d.Deck < 1 || d.Deck > 4 {
			continue
		}
		d.Seq = seq
		if d.At > nowMS || d.At < nowMS-2000 {
			d.At = nowMS // missing or a clock we cannot trust
		}
		postAt = max(postAt, d.At) // after clamping: one future timestamp must not freeze ownPostAt
		d.Path, d.Name = "", ""
		d.SongLoading = d.SongLoading || d.Loading
		d.Key, d.Ext, d.Loading, d.ID = "", "", false, ""
		np := d.Net
		d.rawNet = np
		// Steady-state 1 s position-post fast path: when the deck still holds
		// the same raw TrackNetworkPath and its resolved file identity has not
		// changed, reuse the verified file/temp/Pro-DJ-Link resolution without
		// re-parsing paths, opening SQLite, or reading analysis files.
		prev := prevByDeck[d.Deck]
		reused := false
		if prev.Deck == d.Deck && prev.rawNet == np && prev.Path != "" && (!prev.isTempFile || prev.libraryPath != "") {
			if st, err := os.Stat(prev.Path); err == nil && st.Mode().IsRegular() && shadowIdentity(st) == prev.pathIdentity {
				libOK := true
				if prev.isTempFile && prev.libraryPath != "" {
					rst, rerr := os.Stat(prev.libraryPath)
					libOK = rerr == nil && rst.Mode().IsRegular() && shadowIdentity(rst) == prev.libraryIdentity
				}
				if libOK {
					d.Path, d.Ext, d.Net = prev.Path, prev.Ext, prev.Net
					if d.Title == "" && prev.streamURI != "" {
						d.Title, d.Artist = prev.Title, prev.Artist
					}
					if d.Artist == prev.Artist && d.Title == prev.Title && prev.Name != "" {
						d.Name = prev.Name
					} else {
						d.Name = filepath.Base(prev.Path)
						if n := displayFileName(d.Artist, d.Title, d.Ext); n != "" {
							d.Name = n
						}
					}
					d.Key, d.baseKey, d.loadedAt = prev.Key, prev.baseKey, prev.loadedAt
					d.pathIdentity = prev.pathIdentity
					d.isTempFile, d.tempIdentity = prev.isTempFile, prev.tempIdentity
					d.libraryPath, d.libraryIdentity = prev.libraryPath, prev.libraryIdentity
					d.streamURI = prev.streamURI
					d.rbxAnalysis, d.rbxRow, d.rbx = prev.rbxAnalysis, prev.rbxRow, prev.rbx
					reused = true
				}
			}
		}
		if !reused {
			f := resolveNetPathFile(np, s.shadow.dataRoot, s.shadow.mediaRoot, true)
			if netPathFile(np, s.shadow.dataRoot, s.shadow.mediaRoot) == "" {
				d.Net = ""
			}
			if f == "" && s.tidal != nil {
				f = s.tidal.streamedFile(np) // loaded from the streaming browser (OmniSource too)
			}
			if f == "" && strings.HasPrefix(np, "streaming://") {
				st := s.shadow.streamingDownload(r.Context(), np) // Engine's own download, analysed in stm.db or selected library m.db
				f = st.path
				if d.Title == "" {
					d.Title, d.Artist = st.title, st.artist
				}
			}
			if s.tidal != nil {
				if ip, id, ok := s.tidal.rekordboxLoaded(np); ok {
					if gid, err := strconv.ParseInt(filepath.Base(np), 10, 64); err == nil {
						d.rbxAnalysis, d.rbxRow = rbxAnalysisPath(gid), gid
					}
					for _, dev := range s.mergedDevices() {
						if dev.Address == ip && prolink.IsRekordbox(dev) {
							d.rbx = prolink.ExportDeck{Source: dev.Number, Slot: 4, Type: 1, Track: id}
							break
						}
					}
				}
			}
			if d.rbxAnalysis == "" && strings.HasPrefix(np, "streaming://") {
				d.streamURI = np
			}
			if f != "" && slices.Contains(shadowAudioExt, strings.ToLower(filepath.Ext(f))) {
				if st, err := os.Stat(f); err == nil && st.Mode().IsRegular() {
					id := shadowIdentity(st)
					d.Path, d.Ext, d.Name = f, strings.ToLower(filepath.Ext(f)), filepath.Base(f)
					d.pathIdentity = id
					if n := displayFileName(d.Artist, d.Title, d.Ext); n != "" {
						d.Name = n // Engine shows a tagless streaming cache file by its name
					}
					d.Key = fmt.Sprintf("%x", fnvSum(fmt.Sprintf("%s %d %d", f, st.Size(), st.ModTime().UnixNano())))
					if orig, ok := inMusicTempOrig(f, s.shadow.dataRoot); ok {
						d.isTempFile = true
						d.tempIdentity = id
						sh := s.shadow
						sh.resolveMu.Lock()
						c := sh.resolved[d.Deck]
						cached := c.path == f && c.identity == id
						if cached && c.libraryPath != "" {
							rst, err := os.Stat(c.libraryPath)
							cached = err == nil && rst.Mode().IsRegular() && shadowIdentity(rst) == c.libraryIdentity
						}
						if !cached {
							c = shadowResolvedFile{path: f, identity: id}
							if fingerprint, err := shadowFingerprint(f, st.Size()); err == nil {
								if real := resolveInMusicTempPath(r.Context(), orig, st.Size(), sh.dataRoot); real != "" {
									if rst, err := os.Stat(real); err == nil && rst.Mode().IsRegular() {
										if other, err := shadowFingerprint(real, rst.Size()); err == nil && fingerprint == other {
											c.libraryPath, c.libraryIdentity = real, shadowIdentity(rst)
											c.key = fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s %d %d %s", real, rst.Size(), rst.ModTime().UnixNano(), fingerprint))))
										}
									}
								}
								if c.key == "" {
									c.key = fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("temp:%s %d %s", orig, id.modified, fingerprint))))
								}
							}
							sh.resolved[d.Deck] = c
						}
						d.Key = c.key
						d.libraryPath = c.libraryPath
						d.libraryIdentity = c.libraryIdentity
						sh.resolveMu.Unlock()
					} else {
						d.libraryPath = d.Path
						d.libraryIdentity = id
					}
				}
			}
			if d.Key != "" && d.rbxAnalysis != "" {
				// One audio file can be two rekordbox rows: the copy is of this row.
				d.Key = fmt.Sprintf("%x", fnvSum(d.Key+" "+np))
			}
			s.enqueueStreamOverviewDeck(d)
			s.shadow.mu.Lock()
			if d.Key != "" {
				d.baseKey = d.Key
				d.Key = fmt.Sprintf("%s-%x", d.baseKey, seq)
				d.loadedAt = time.Now()
				for _, previous := range s.shadow.own {
					if previous.Deck == d.Deck && previous.baseKey == d.baseKey && previous.Path == d.Path && previous.Key != "" {
						d.Key = previous.Key
						if !previous.loadedAt.IsZero() {
							d.loadedAt = previous.loadedAt
						}
						break
					}
				}
			}
			logIt := np != "" && d.Path == "" && s.shadow.unresolved[d.Deck] != np
			if logIt {
				s.shadow.unresolved[d.Deck] = np
			}
			s.shadow.mu.Unlock()
			if logIt {
				log.Printf("stream-sync: shadow: deck %d track %q has no local file", d.Deck, np)
			}
		}
		if d.Key != "" {
			d.PerfGen = s.perfGen(r.Context(), d)
			if d.rbxAnalysis == "" && d.Path != "" {
				d.GridGen = s.gridGen(r.Context(), d.Path)
			}
		}
		d.LightTag, d.LightCues = s.shadow.lightTag(d.Deck, d.Path, d.Key)
		own = append(own, d)
	}
	// Pro DJ Link players see these decks in our status: playing, tempo and
	// master. Taking master asks a CDJ that still holds it to hand it over.
	ex := prolink.ExportDeck{At: time.Now()}
	var players []prolink.ExportDeck
	masterDeck, masterPress, masterPlaying := 0, 0, false
	for i, d := range own {
		master := d.Master != nil && *d.Master
		players = append(players, prolink.ExportDeck{Number: byte(d.Deck), Playing: d.Playing, Master: master, BPM: d.BPM, Pitch: d.Pitch, Beat: d.Beat, At: ex.At,
			Source: d.rbx.Source, Slot: d.rbx.Slot, Type: d.rbx.Type, Track: d.rbx.Track})
		if master {
			masterDeck, masterPress, masterPlaying = d.Deck, d.MasterPress, d.Playing
		}
		own[i].MasterPress = 0
		if master || (d.Playing && !ex.Playing && !ex.Master) {
			ex.BPM, ex.Pitch, ex.Beat = d.BPM, d.Pitch, d.Beat
		}
		ex.Playing = ex.Playing || d.Playing
		ex.Master = ex.Master || master
	}
	s.shadow.mu.Lock()
	nowMS = time.Now().UnixMilli()
	if postAt > nowMS || (postAt != 0 && postAt < s.shadow.ownPostAt && s.shadow.ownPostAt <= nowMS) {
		// Reject older samples, including a pre-rollback handler that finished
		// late. A previous baseline now in the future belongs to the old clock:
		// the first current-clock post replaces it instead of waiting to catch up.
		s.shadow.mu.Unlock()
		respond(w, map[string]any{"ok": true})
		return
	}
	// Share Decks (#329): the row is read once, under the lock its switch takes, so decks posted for sharing never
	// take the peer path below. A share post (?share=<session>, the QML's own) is taken only in the live session it
	// was sampled for: one that crossed the end of a session, a new session's start or the row going off is dropped.
	sharing := s.shadow.shares.Load()
	if tag := r.URL.Query().Get("share"); sharing && !s.shadow.shareAccepts(tag, time.Now()) || !sharing && tag != "" {
		s.shadow.mu.Unlock()
		respond(w, map[string]any{"ok": true})
		return
	}
	s.shadow.ownPostAt = postAt
	deckTrackKey := func(d deckState) string {
		if d.libraryPath != "" {
			return s.canonicalOnDemandTrackKey(d.libraryPath)
		}
		if !d.isTempFile && d.Path != "" {
			return s.canonicalOnDemandTrackKey(d.Path)
		}
		return ""
	}
	var activeTrackKeys map[string]bool
	var droppedTrackKeys []string
	var activeDeckKey [5]string
	for _, cur := range own {
		if cur.Deck >= 1 && cur.Deck < len(activeDeckKey) {
			activeDeckKey[cur.Deck] = cur.Key
		}
	}
	for _, prev := range s.shadow.own {
		prevTK := deckTrackKey(prev)
		if prevTK != "" {
			if activeTrackKeys == nil {
				activeTrackKeys = make(map[string]bool, len(own))
				for _, cur := range own {
					if tk := deckTrackKey(cur); tk != "" {
						activeTrackKeys[tk] = true
					}
				}
			}
			if !activeTrackKeys[prevTK] {
				droppedTrackKeys = append(droppedTrackKeys, prevTK)
			}
		}
	}
	s.shadow.own, s.shadow.ownAt, s.shadow.ownExport, s.shadow.ownDecks = own, time.Now(), ex, players
	s.shadow.dbg.event("post", map[string]any{"decks": slimDecks(own)})
	// Master on another of our decks is a claim too (#217): a console's Line In
	// CDJ has no Engine deck that could take master from ours, so once the CDJ
	// took the link's master, "none of ours to one of ours" never happened again.
	// So is MASTER pressed again on the deck that has it: with one deck loaded
	// there is no other deck to press it on. A count that fell is Engine
	// started again, not a press.
	// A paused deck that became Engine's master without MASTER pressed (Engine started,
	// a track loaded) does not take the link's master: a CDJ would not either.
	// The first post after we started only sets where the presses stand.
	pressed := masterPress > s.shadow.ownMasterPress && !s.shadow.ownAt.IsZero()
	claimed := ex.Master && (!s.shadow.ownMaster || masterDeck != s.shadow.ownMasterDeck || pressed) && (masterPlaying || pressed)
	s.shadow.ownMaster, s.shadow.ownMasterDeck, s.shadow.ownMasterPress = ex.Master, masterDeck, masterPress
	s.shadow.mu.Unlock()
	for _, tk := range droppedTrackKeys {
		s.evictOnDemandCacheForTrackKey(tk)
	}
	s.shadow.perfMu.Lock()
	for deck := 1; deck < len(s.shadow.deckPerf); deck++ {
		if dp := s.shadow.deckPerf[deck]; dp != nil && dp.key != activeDeckKey[deck] {
			s.shadow.deckPerf[deck] = nil
		}
		if s.shadow.perfGens[deck].key != activeDeckKey[deck] {
			s.shadow.perfGens[deck] = perfGenAt{}
		}
	}
	s.shadow.perfMu.Unlock()
	s.noteDeckPriority(own, time.Now())
	if consoleLineBoards[s.shadow.model] {
		respond(w, map[string]any{"ok": true}) // a console's decks are a picture for the players that ask: no Pro DJ Link status, no MASTER claim, no loop, no push
		return
	}
	if sharing {
		s.sharePush() // Share Decks: a picture for the Line In consoles that ask, as a console's: no Pro DJ Link status, no MASTER claim, no loop
		respond(w, map[string]any{"ok": true})
		return
	}
	if s.prolinkExport != nil {
		s.prolinkExport.SetDeck(ex, players...)
		if claimed {
			asked := map[string]bool{} // an all-in-one is one address for several players
			for _, dev := range s.mergedDevices() {
				if ip := net.ParseIP(dev.Address); dev.Master && ip != nil && !asked[dev.Address] && !strings.HasPrefix(dev.Name, "EngineX") && time.Since(dev.LastSeen) < 5*time.Second {
					asked[dev.Address] = true
					s.prolinkExport.RequestMaster(ip)
				}
			}
			if len(asked) == 0 {
				s.prolinkExport.ClaimMaster() // nobody holds it: nothing to ask, take it
			}
		}
	}
	s.shadowWake()
	s.shadowPush()
	respond(w, map[string]any{"ok": true})
}

const (
	shadowDecksMagic = "EngineX-decks 1\n"
	shadowPingMagic  = "EngineX-ping "
	shadowPongMagic  = "EngineX-pong "
)

var (
	shadowPingPrefix = []byte(shadowPingMagic)
	shadowPongPrefix = []byte(shadowPongMagic)
)

// decksAlive is the QML's heartbeat between posts: nothing changed on its decks
// since the last post, so it sends no JSON (each serialisation is garbage on
// Engine's GUI-thread heap). Its decks stay fresh for the peer, which extrapolates
// them; 409 asks the QML for a full post (we restarted, or never had one).
func (s *Server) decksAlive(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	sh := s.shadow
	sh.mu.Lock()
	// Share Decks (#329): read once, under the lock its switch takes, as in decksPost: a share ping of another session
	// (or of none) keeps nothing alive.
	sharing := sh.shares.Load()
	if tag := r.URL.Query().Get("share"); sharing && !sh.shareAccepts(tag, now) || !sharing && tag != "" {
		sh.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if sh.ownAt.IsZero() || now.Sub(sh.ownAt) >= 2*time.Second {
		sh.mu.Unlock()
		w.WriteHeader(http.StatusConflict) // stale or unknown: the post brings the state back
		return
	}
	sh.ownAt = now
	seq := now.UnixNano()
	for i := range sh.own {
		sh.own[i].Seq = seq // a new update for the peer's order check (UDP and HTTP fallback)
	}
	ex := sh.ownExport.Carried(now)
	sh.ownExport = ex
	decks := make([]prolink.ExportDeck, len(sh.ownDecks))
	for i, d := range sh.ownDecks {
		decks[i] = d.Carried(now)
	}
	sh.ownDecks = decks
	ownCopy := append([]deckState(nil), sh.own...)
	sh.mu.Unlock()
	s.refreshOwnGridGens(r.Context(), ownCopy)
	s.noteDeckPriority(ownCopy, now)
	if consoleLineBoards[sh.model] {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if sharing {
		s.sharePush()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if s.prolinkExport != nil {
		s.prolinkExport.SetDeck(ex, decks...)
	}
	s.shadowWake()
	s.shadowPush()
	w.WriteHeader(http.StatusNoContent)
}

func deckEffectiveBPM(d deckState) float64 {
	if d.CurrentBPM > 0 {
		return d.CurrentBPM
	}
	if d.BPM > 0 {
		return d.BPM * (1 + d.Pitch/100)
	}
	return 0
}

func wrapBarBeat(b float64) float64 {
	b = math.Mod(b, 4.0)
	if b < 0 {
		b += 4.0
	}
	return b
}

// ownForPeer is this player's decks for the other one, positions carried to
// now (its clock means nothing there). Called with sh.mu held.
func (sh *shadowState) ownForPeer(now time.Time) []deckState {
	var out []deckState
	if len(sh.own) != 0 {
		for _, d := range sh.own {
			d.Path = ""
			d.StreamURI = d.streamURI
			d.Stale = now.Sub(sh.ownAt) >= 2*time.Second
			if d.Playing && !d.Scratch {
				// The QML posts only on a change and pings in between: carry the
				// position and beat phase on while it is alive, at most 2 s past its last word.
				until := min(now.UnixMilli(), sh.ownAt.UnixMilli()+2000)
				dtMS := max(int64(0), until-d.At)
				d.PositionMS += float64(dtMS) * (1 + d.Pitch/100)
				if tempo := deckEffectiveBPM(d); tempo > 0 && d.Beat >= 0 {
					d.Beat = wrapBarBeat(d.Beat + float64(dtMS)/1000.0*tempo/60.0)
				}
			}
			if d.Phase != nil && d.At > 0 {
				until := min(now.UnixMilli(), sh.ownAt.UnixMilli()+2000)
				if age := until - d.At; age > 0 {
					d.PhaseAgeMS = min(int64(2000), age)
				}
			}
			d.At, d.Sent = 0, now.UnixMilli()
			d.Model = sh.model
			out = append(out, d)
		}
	}
	return out
}

type clockDeck struct {
	TrackKey   string            `json:"trackKey,omitempty"`
	Title      string            `json:"title,omitempty"`
	LightTag   string            `json:"lightTag,omitempty"`
	LightCues  []lighting.Marker `json:"lightCues,omitempty"`
	Deck       int               `json:"deck"`
	Source     string            `json:"source"`
	SourceID   string            `json:"sourceId,omitempty"`
	Master     bool              `json:"master,omitempty"`
	Lead       bool              `json:"lead,omitempty"`
	Playing    bool              `json:"playing"`
	Cue        bool              `json:"cue,omitempty"`
	BPM        float64           `json:"bpm,omitempty"`
	CurrentBPM float64           `json:"currentBpm,omitempty"`
	Pitch      float64           `json:"pitch,omitempty"`
	Beat       float64           `json:"beat"`
	PositionMS float64           `json:"positionMs,omitempty"`
	At         int64             `json:"at"`
}

// deckClockPost takes lightweight local deck beat samples from Engine's UI pack
// when 4-deck shadow mode is off (#209). Memory only; never starts shadow beacons.
func (s *Server) deckClockPost(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<10))
	if err != nil {
		fail(w, 400, err)
		return
	}
	var decks []deckState
	if err := json.Unmarshal(body, &decks); err != nil {
		var env struct {
			Decks []deckState `json:"decks"`
		}
		if e2 := json.Unmarshal(body, &env); e2 != nil {
			fail(w, 400, err)
			return
		}
		decks = env.Decks
	}
	now := time.Now()
	nowMS := now.UnixMilli()
	var postAt int64
	var seen [5]bool
	clean := decks[:0]
	for _, d := range decks {
		if d.Deck < 1 || d.Deck > 4 || seen[d.Deck] {
			continue
		}
		seen[d.Deck] = true
		local := netPathFile(d.Net, s.shadow.dataRoot, s.shadow.mediaRoot)
		d.Key = ""
		if local != "" {
			d.Key = fmt.Sprintf("%x", fnvSum(d.Net))
		}
		d.LightTag, d.LightCues = s.shadow.lightTag(d.Deck, local, d.Key)
		if d.Title == "" && local != "" {
			d.Title = filepath.Base(local)
		}
		if d.At > nowMS || d.At < nowMS-2000 {
			d.At = nowMS
		}
		postAt = max(postAt, d.At)
		clean = append(clean, d)
	}
	sh := s.shadow
	sh.mu.Lock()
	nowMS = time.Now().UnixMilli()
	if postAt > nowMS || (postAt != 0 && postAt < sh.clockPostAt && sh.clockPostAt <= nowMS) {
		sh.mu.Unlock()
		respond(w, map[string]any{"ok": true})
		return
	}
	sh.clockPostAt = postAt
	sh.clockDecks = clean
	sh.clockAt = now
	sh.mu.Unlock()
	s.noteDeckPriority(clean, now)
	respond(w, map[string]any{"ok": true})
}

func carriedClockDeck(d deckState, source, sourceID string, lastSeen time.Time, now time.Time) clockDeck {
	pos := d.PositionMS
	beat := d.Beat
	at := d.At
	if at <= 0 {
		at = lastSeen.UnixMilli()
	}
	if d.Playing {
		until := min(now.UnixMilli(), lastSeen.UnixMilli()+2000)
		dtMS := max(int64(0), until-at)
		rate := 1 + d.Pitch/100
		if d.Pitch == 0 && d.BPM > 0 && d.CurrentBPM > 0 {
			rate = d.CurrentBPM / d.BPM
		}
		pos += float64(dtMS) * rate
		if tempo := deckEffectiveBPM(d); tempo > 0 && beat >= 0 {
			beat = wrapBarBeat(beat + float64(dtMS)/1000.0*tempo/60.0)
		}
	}
	master := d.Master != nil && *d.Master
	lead := d.Lead != nil && *d.Lead
	return clockDeck{
		TrackKey: d.Key, Title: d.Title, LightTag: d.LightTag, LightCues: d.LightCues,
		Deck:       d.Deck,
		Source:     source,
		SourceID:   sourceID,
		Master:     master,
		Lead:       lead,
		Playing:    d.Playing || d.Cue,
		Cue:        d.Cue,
		BPM:        d.BPM,
		CurrentBPM: d.CurrentBPM,
		Pitch:      d.Pitch,
		Beat:       beat,
		PositionMS: pos,
		At:         now.UnixMilli(),
	}
}

// deckClockGet exposes the current local, peer, and Pro DJ Link deck beat state
// over loopback for Mods such as dmx-studio and maestro-dmx-studio (#209), without starting shadow beacons.
func (s *Server) deckClockGet(w http.ResponseWriter, r *http.Request) {
	devices := s.mergedDevices()
	now := time.Now()
	nowMS := now.UnixMilli()
	sh := s.shadow
	sh.mu.Lock()
	sh.clockPolled = now
	var out []clockDeck
	var local []deckState
	var localAt time.Time
	switch {
	case len(sh.own) > 0 && now.Sub(sh.ownAt) < 2*time.Second:
		local, localAt = sh.own, sh.ownAt
	case len(sh.clockDecks) > 0 && now.Sub(sh.clockAt) < 2*time.Second:
		local, localAt = sh.clockDecks, sh.clockAt
	}
	var owner string
	for _, d := range local {
		out = append(out, carriedClockDeck(d, "local", fmt.Sprintf("local:%d", d.Deck), localAt, now))
		if d.Link != "" {
			owner = d.Link
		}
	}
	type peerFile struct {
		clockIndex int
		netPath    string
	}
	var peerFiles []peerFile
	var peerKeys []int
	for slot := range sh.peerDecks {
		peerKeys = append(peerKeys, slot)
	}
	slices.Sort(peerKeys)
	for _, slot := range peerKeys {
		p := sh.peerDecks[slot]
		if p.Stale || now.Sub(p.at) >= 2*time.Second {
			continue
		}
		srcID := p.ip
		if p.Link != "" {
			srcID = p.Link
		}
		d := p.deckState
		d.At = p.at.UnixMilli()
		if owner != "" && d.Net != "" && (d.Key == "" || d.LightTag == "" || len(d.LightCues) == 0) {
			peerFiles = append(peerFiles, peerFile{len(out), d.Net})
		}
		out = append(out, carriedClockDeck(d, "peer", fmt.Sprintf("peer:%s:%d", srcID, d.Deck), p.at, now))
	}
	sh.mu.Unlock()
	// Reading a USB file or its library must never hold the deck-state lock.
	for _, f := range peerFiles {
		sh.peerClockLighting(&out[f.clockIndex], f.netPath, owner)
	}

	for _, dev := range devices {
		if dev.Number < 1 || dev.Number > 4 || strings.HasPrefix(dev.Name, "EngineX") || now.Sub(dev.LastSeen) >= 2*time.Second {
			continue
		}
		tempo := dev.EffectiveBPM
		if tempo <= 0 && dev.BPM > 0 {
			tempo = dev.BPM * (1 + dev.Pitch/100)
		}
		if tempo <= 0 {
			continue
		}
		beat := dev.BeatPhase
		if dev.BeatInBar >= 1 && dev.BeatInBar <= 4 {
			beat = float64(dev.BeatInBar-1) + dev.BeatPhase
		}
		cue := dev.PlayState1 == cdjCuePlay
		playing := dev.Playing || cue
		if playing {
			beat = wrapBarBeat(beat + now.Sub(dev.LastSeen).Seconds()*tempo/60.0)
		} else {
			beat = wrapBarBeat(beat)
		}
		out = append(out, clockDeck{
			Deck:       int(dev.Number),
			Source:     "prolink",
			SourceID:   fmt.Sprintf("prolink:%d", dev.Number),
			Master:     dev.Master,
			Lead:       dev.Master,
			Playing:    playing,
			Cue:        cue,
			BPM:        dev.BPM,
			CurrentBPM: tempo,
			Pitch:      dev.Pitch,
			Beat:       beat,
			PositionMS: float64(dev.PlayPositionMS),
			At:         nowMS,
		})
	}
	respond(w, map[string]any{"clockApi": true, "now": nowMS, "decks": out})
}

// shadowPush sends this player's decks to the other EngineX players at once
// (unicast, under a millisecond on a LAN).
func (s *Server) shadowPush() {
	sh := s.shadow
	if consoleLineBoards[sh.model] {
		return // a console never pushes: its decks are pulled by the players that asked
	}
	sh.mu.Lock()
	conn, port := sh.conn, sh.pushPort
	var ips []net.IP
	for ip, seen := range sh.peers {
		if time.Since(seen) < 6*time.Second {
			ips = append(ips, net.ParseIP(ip))
		}
	}
	b, err := json.Marshal(sh.ownForPeer(time.Now()))
	sh.mu.Unlock()
	if conn == nil || err != nil {
		return
	}
	if port == 0 {
		port = shadowBeaconPort
	}
	pkt := append([]byte(shadowDecksMagic), b...)
	for _, ip := range ips {
		conn.WriteToUDP(pkt, &net.UDPAddr{IP: ip, Port: port})
	}
}

// peerClock is the smallest (arrival - Sent) a peer's updates have shown, ms:
// its clock's offset from ours plus the quickest trip.
type peerClock struct {
	off float64
	at  time.Time
}

const (
	// pendingProbe packs a non-zero 20-bit nonce (high bits) and 44-bit monotonic
	// send timestamp in microseconds since sh.boot (low bits) into one atomic word
	// so send and pong consume never tear across separate fields.
	udpPingSentBits  = 44
	udpPingSentMask  = (uint64(1) << udpPingSentBits) - 1
	udpPingNonceMask = (uint64(1) << (64 - udpPingSentBits)) - 1

	// rttState packs sample count (high 4 bits, 0 = none, 1..15), running-min RTT
	// in microseconds (20 bits, 0..1,000,000 us), and monotonic timestamp in ms
	// since sh.boot (low 40 bits, ~34.8 years) into one atomic word (0 heap allocs).
	udpRTTAtBits         = 40
	udpRTTAtMask         = (uint64(1) << udpRTTAtBits) - 1
	udpRTTUSBits         = 20
	udpRTTUSMask         = (uint64(1) << udpRTTUSBits) - 1
	udpRTTUSShift        = udpRTTAtBits
	udpRTTSamplesShift   = udpRTTAtBits + udpRTTUSBits
	udpRTTSamplesMax     = 15
	udpRTTMaxStoredUS    = 1_000_000
	udpRTTFutureWindowMS = 5_000 // concurrent sample recorded slightly after caller's now snapshot
)

func packUDPPendingPing(nonce uint64, sentUS int64) uint64 {
	return ((nonce & udpPingNonceMask) << udpPingSentBits) | (uint64(sentUS) & udpPingSentMask)
}

func packUDPRTT(samples, rttUS uint64, atMS int64) uint64 {
	if samples > udpRTTSamplesMax {
		samples = udpRTTSamplesMax
	}
	if rttUS > udpRTTMaxStoredUS {
		rttUS = udpRTTMaxStoredUS
	}
	return (samples << udpRTTSamplesShift) | (rttUS << udpRTTUSShift) | (uint64(atMS) & udpRTTAtMask)
}

func unpackUDPRTT(w uint64) (samples int, rttUS uint64, atMS uint64) {
	return int(w >> udpRTTSamplesShift), (w >> udpRTTUSShift) & udpRTTUSMask, w & udpRTTAtMask
}

// udpRTTAgeMS returns the signed modular difference (nowAt - sampleAt) in the
// 40-bit millisecond ring (~34.8 years).
func udpRTTAgeMS(nowAt, sampleAt uint64) int64 {
	const shift = 64 - udpRTTAtBits
	return int64((nowAt-sampleAt)<<shift) >> shift
}

// udpRTTExpired reports whether sampleAt has expired relative to nowAt. A sample
// recorded after the caller's snapshot within udpRTTFutureWindowMS is treated as
// fresh; legitimate 40-bit clock wraps keep their true positive age.
func udpRTTExpired(nowAt, sampleAt uint64, timeoutMS int64) bool {
	age := udpRTTAgeMS(nowAt, sampleAt)
	if age < 0 {
		return -age > udpRTTFutureWindowMS
	}
	return age >= timeoutMS
}

// udpEchoPeer holds lock-free per-peer UDP echo and RTT state. Peer membership
// updates copy-on-write sh.echoPeers under sh.mu; the UDP receive path only uses
// atomic loads and CAS with zero heap allocations.
type udpEchoPeer struct {
	ip           string
	ip4          [4]byte
	hasIP4       bool
	lastReplyNS  atomic.Int64  // monotonic offset ns from sh.boot; math.MinInt64 = never
	lastPingNS   atomic.Int64  // monotonic offset ns from sh.boot; math.MinInt64 = never
	pingTries    atomic.Int32  // warm-up probe count
	pendingProbe atomic.Uint64 // packed (nonce<<44 | sentUS); 0 = none in flight
	rttState     atomic.Uint64 // packed (samples<<60 | rttUS<<40 | atMS); 0 = none
}

func newUDPEchoPeer(ip string) *udpEchoPeer {
	p := &udpEchoPeer{ip: ip}
	if ip4 := net.ParseIP(ip).To4(); ip4 != nil {
		copy(p.ip4[:], ip4)
		p.hasIP4 = true
	}
	p.lastReplyNS.Store(math.MinInt64)
	p.lastPingNS.Store(math.MinInt64)
	return p
}

func (p *udpEchoPeer) recordRTTUS(rttUS uint64, nowMS int64) {
	if rttUS > udpRTTMaxStoredUS {
		rttUS = udpRTTMaxStoredUS
	}
	nowAt := uint64(nowMS) & udpRTTAtMask
	timeoutMS := int64(shadowPeerSeenTimeout / time.Millisecond)
	for {
		old := p.rttState.Load()
		samples, oldUS, oldAt := unpackUDPRTT(old)
		ageMS := udpRTTAgeMS(nowAt, oldAt)
		var nextSamples, nextUS uint64
		nextAtMS := nowMS
		if samples == 0 || ageMS > timeoutMS || (ageMS < 0 && -ageMS > udpRTTFutureWindowMS) {
			nextSamples = 1
			nextUS = rttUS
		} else {
			var elapsedMS uint64
			if ageMS > 0 {
				elapsedMS = uint64(ageMS)
			} else {
				nextAtMS = int64(oldAt)
			}
			decayedUS := oldUS + elapsedMS/10 // 0.1 ms/s = 1 us per 10 ms
			if rttUS < decayedUS {
				nextUS = rttUS
			} else {
				nextUS = decayedUS
			}
			nextSamples = uint64(samples) + 1
			if nextSamples > udpRTTSamplesMax {
				nextSamples = udpRTTSamplesMax
			}
		}
		next := packUDPRTT(nextSamples, nextUS, nextAtMS)
		if p.rttState.CompareAndSwap(old, next) {
			return
		}
	}
}

func parseHexUint64(b []byte) (uint64, bool) {
	if len(b) == 0 || len(b) > 16 {
		return 0, false
	}
	var v uint64
	for _, c := range b {
		var d byte
		switch {
		case c >= '0' && c <= '9':
			d = c - '0'
		case c >= 'a' && c <= 'f':
			d = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			d = c - 'A' + 10
		default:
			return 0, false
		}
		v = (v << 4) | uint64(d)
	}
	return v, true
}

const (
	shadowUDPPingMaxRTT      = 400 * time.Millisecond
	shadowUDPPingMinGap      = 200 * time.Millisecond
	shadowUDPPingReplyMinGap = 200 * time.Millisecond
	shadowUDPPingWarmupMax   = 3
)

func (sh *shadowState) findEchoPeer(ip string) *udpEchoPeer {
	if ip == "" {
		return nil
	}
	list := sh.echoPeers.Load()
	if list == nil {
		return nil
	}
	for _, p := range *list {
		if p.ip == ip {
			return p
		}
	}
	return nil
}

func (sh *shadowState) findEchoPeerIP(ip net.IP) *udpEchoPeer {
	if ip == nil {
		return nil
	}
	list := sh.echoPeers.Load()
	if list == nil {
		return nil
	}
	if ip4 := ip.To4(); ip4 != nil {
		for _, p := range *list {
			if p.hasIP4 && p.ip4[0] == ip4[0] && p.ip4[1] == ip4[1] && p.ip4[2] == ip4[2] && p.ip4[3] == ip4[3] {
				return p
			}
		}
		return nil
	}
	s := ip.String()
	for _, p := range *list {
		if p.ip == s {
			return p
		}
	}
	return nil
}

// ensureEchoPeerLocked returns the peer entry for ip, adding it copy-on-write.
// Called with sh.mu held.
func (sh *shadowState) ensureEchoPeerLocked(ip string) *udpEchoPeer {
	if ip == "" {
		return nil
	}
	if p := sh.findEchoPeer(ip); p != nil {
		return p
	}
	p := newUDPEchoPeer(ip)
	var next []*udpEchoPeer
	if cur := sh.echoPeers.Load(); cur != nil {
		next = make([]*udpEchoPeer, len(*cur)+1)
		copy(next, *cur)
		next[len(*cur)] = p
	} else {
		next = []*udpEchoPeer{p}
	}
	sh.echoPeers.Store(&next)
	return p
}

// pruneEchoPeersLocked drops expired/pruned peers from sh.echoPeers. Called with sh.mu held.
func (sh *shadowState) pruneEchoPeersLocked(now time.Time, dropped map[string]bool) {
	cur := sh.echoPeers.Load()
	if cur == nil || len(*cur) == 0 {
		return
	}
	nowAt := uint64(now.Sub(sh.boot).Milliseconds()) & udpRTTAtMask
	timeoutMS := int64(shadowPeerSeenTimeout / time.Millisecond)
	var kept []*udpEchoPeer
	changed := false
	for _, p := range *cur {
		w := p.rttState.Load()
		samples, _, atMS := unpackUDPRTT(w)
		if samples > 0 && udpRTTExpired(nowAt, atMS, timeoutMS) {
			if p.rttState.CompareAndSwap(w, 0) {
				samples = 0
			}
		}
		_, alive := sh.peers[p.ip]
		if dropped[p.ip] || (!alive && samples == 0) {
			changed = true
			continue
		}
		kept = append(kept, p)
	}
	if changed {
		sh.echoPeers.Store(&kept)
	}
}

func (sh *shadowState) recordPeerRTT(ip string, rttMS float64, now time.Time) {
	if ip == "" || rttMS < 0 || math.IsNaN(rttMS) || math.IsInf(rttMS, 0) {
		return
	}
	p := sh.findEchoPeer(ip)
	if p == nil {
		sh.mu.Lock()
		p = sh.ensureEchoPeerLocked(ip)
		sh.mu.Unlock()
	}
	rttUS := uint64(math.Round(rttMS * 1000.0))
	p.recordRTTUS(rttUS, now.Sub(sh.boot).Milliseconds())
}

func (sh *shadowState) peerHalfRTT(ip string, now time.Time) float64 {
	p := sh.findEchoPeer(ip)
	if p == nil {
		return 0
	}
	samples, rttUS, atMS := unpackUDPRTT(p.rttState.Load())
	if samples == 0 {
		return 0
	}
	nowAt := uint64(now.Sub(sh.boot).Milliseconds()) & udpRTTAtMask
	if !udpRTTExpired(nowAt, atMS, int64(shadowPeerSeenTimeout/time.Millisecond)) {
		return min(float64(rttUS)/2000.0, shadowHalfRTTMaxMS)
	}
	return 0
}

// sendUDPPingPeer probes UDP transit on the same socket that carries EngineX-decks
// without acquiring sh.mu. Older peers ignore it; peerHalfRTT then stays 0.
func (sh *shadowState) sendUDPPingPeer(conn *net.UDPConn, p *udpEchoPeer, port int, now time.Time) bool {
	if conn == nil || p == nil {
		return false
	}
	var dst net.IP
	if p.hasIP4 {
		dst = net.IPv4(p.ip4[0], p.ip4[1], p.ip4[2], p.ip4[3])
	} else {
		dst = net.ParseIP(p.ip)
	}
	if dst == nil {
		return false
	}
	if port == 0 {
		port = shadowBeaconPort
	}
	elapsed := now.Sub(sh.boot)
	nowNS := elapsed.Nanoseconds()
	for {
		prev := p.lastPingNS.Load()
		if prev != math.MinInt64 && nowNS-prev < int64(shadowUDPPingMinGap) {
			return false
		}
		if p.lastPingNS.CompareAndSwap(prev, nowNS) {
			break
		}
	}
	seq := sh.pingSeq.Add(1) & udpPingNonceMask
	for seq == 0 {
		seq = sh.pingSeq.Add(1) & udpPingNonceMask
	}
	p.pendingProbe.Store(packUDPPendingPing(seq, elapsed.Microseconds()))
	p.pingTries.Add(1)

	var buf [len(shadowPingMagic) + 16]byte
	n := copy(buf[:], shadowPingMagic)
	n += len(strconv.AppendUint(buf[n:n], seq, 16))
	_, _ = conn.WriteToUDP(buf[:n], &net.UDPAddr{IP: dst, Port: port})
	return true
}

func (sh *shadowState) sendUDPPing(conn *net.UDPConn, ip string, port int, now time.Time) {
	if conn == nil || ip == "" {
		return
	}
	p := sh.findEchoPeer(ip)
	if p == nil {
		sh.mu.Lock()
		p = sh.ensureEchoPeerLocked(ip)
		sh.mu.Unlock()
	}
	sh.sendUDPPingPeer(conn, p, port, now)
}

// handleUDP processes one datagram on the shadow UDP socket: echo probes and
// replies run lock-free off atomic per-peer state (known peers only, bounded
// reply rate, zero heap allocations on accepted pongs), while beacons and deck
// pushes delegate once to receiveWithEcho.
func (sh *shadowState) handleUDP(conn *net.UDPConn, b []byte, addr *net.UDPAddr, now time.Time) {
	if addr == nil || addr.IP == nil {
		return
	}
	if rest, ok := bytes.CutPrefix(b, shadowPingPrefix); ok {
		if conn == nil || len(rest) == 0 || len(rest) > 32 {
			return
		}
		p := sh.findEchoPeerIP(addr.IP)
		if p == nil {
			return // only answer known peers
		}
		nowNS := now.Sub(sh.boot).Nanoseconds()
		for {
			prev := p.lastReplyNS.Load()
			if prev != math.MinInt64 && nowNS-prev < int64(shadowUDPPingReplyMinGap) {
				return // rate-limited per peer: drop
			}
			if p.lastReplyNS.CompareAndSwap(prev, nowNS) {
				break
			}
		}
		var buf [len(shadowPongMagic) + 32]byte
		n := copy(buf[:], shadowPongMagic)
		n += copy(buf[n:], rest)
		_, _ = conn.WriteToUDP(buf[:n], addr)
		return
	}
	if rest, ok := bytes.CutPrefix(b, shadowPongPrefix); ok {
		p := sh.findEchoPeerIP(addr.IP)
		if p == nil {
			return
		}
		seq, ok := parseHexUint64(rest)
		if !ok || seq == 0 || seq > udpPingNonceMask {
			return
		}
		word := p.pendingProbe.Load()
		if (word >> udpPingSentBits) != seq {
			return
		}
		if !p.pendingProbe.CompareAndSwap(word, 0) {
			return
		}
		elapsed := now.Sub(sh.boot)
		nowUS := uint64(elapsed.Microseconds()) & udpPingSentMask
		sentUS := word & udpPingSentMask
		rttUS := (nowUS - sentUS) & udpPingSentMask
		if rttUS <= uint64(shadowUDPPingMaxRTT/time.Microsecond) {
			p.recordRTTUS(rttUS, elapsed.Milliseconds())
		}
		return
	}
	coldPeer, port := sh.receiveWithEcho(b, addr.IP.String(), now)
	if conn != nil && coldPeer != nil {
		sh.sendUDPPingPeer(conn, coldPeer, port, now)
	}
}

func (sh *shadowState) playingDriftMS() float64 {
	if sh.pausedFollow.Load() {
		return shadowPausedFollowDriftMS
	}
	return shadowPlayingDriftMS
}

// peerLate is how many ms longer than the peer's quickest update this one took
// to get here (the network, or either suite waiting for the CPU): a playing
// deck has moved on by that much, and anchoring it at arrival showed the wait
// as a slip of the picture. The quickest trip may rise 0.1 ms/s (100 ppm),
// which follows two crystal clocks drifting apart without climbing above T_min
// on a jittery LAN; over 300 ms late is a stepped clock and starts over. Called with sh.mu held.
func (sh *shadowState) peerLate(id string, sent int64, now time.Time) float64 {
	off := float64(now.UnixMicro())/1000.0 - float64(sent)
	c, ok := sh.peerClock[id]
	c.off += 0.1 * now.Sub(c.at).Seconds()
	if !ok || off < c.off || off > c.off+300 {
		c.off = off
	}
	c.at = now
	sh.peerClock[id] = c
	return off - c.off
}

// takePeer stores a peer's decks unless an update with a newer Seq came first,
// and wakes the long polls. Called with sh.mu held.
func (sh *shadowState) takePeer(ip string, decks []deckState, now time.Time) {
	var seq int64
	for _, d := range decks {
		seq = max(seq, d.Seq)
	}
	// A player on eth0 and wlan0 sends every update from both addresses: order
	// by its Engine Link id, or each copy was taken and woke the QML's poll twice.
	id := ip
	if len(decks) > 0 && decks[0].Link != "" {
		id = decks[0].Link
	}
	// A peer silent for over 2 s may have restarted with a clock behind its old Seq.
	if t, ok := sh.peerTaken[id]; !ok || now.Sub(t) > 2*time.Second {
		delete(sh.peerSeq, id)
		delete(sh.peerClock, id)
	}
	// A clock stepped back by more than 10 s (NTP) restarts the order.
	if last := sh.peerSeq[id]; seq != 0 && seq <= last && seq > last-int64(10*time.Second) {
		sh.dbg.event("peer-stale", map[string]any{"ip": ip, "seq": seq, "last": last})
		return
	}
	late, halfRTT := 0.0, 0.0
	if len(decks) > 0 && decks[0].Sent != 0 {
		late = sh.peerLate(id, decks[0].Sent, now)
		halfRTT = sh.peerHalfRTT(ip, now)
	}
	sh.dbg.event("peer", map[string]any{"ip": ip, "seq": seq, "late": late, "halfRtt": halfRTT, "decks": slimDecks(decks)})
	sh.peerSeq[id] = seq
	changed := false
	for slot, v := range sh.peerDecks {
		if (v.ip == ip || v.Link != "" && v.Link == id) && !slices.ContainsFunc(decks, func(d deckState) bool { return d.Deck == v.Deck }) {
			delete(sh.peerDecks, slot) // the peer ejected it, or restarted empty
			changed = true
		}
	}
	sh.peerTaken[id] = now
	driftMS := sh.playingDriftMS()
	for _, d := range decks {
		if d.Deck < 1 || d.Deck > 4 {
			continue
		}
		slot := d.Deck
		for s, v := range sh.peerDecks {
			if (v.ip == ip || v.Link != "" && v.Link == id) && v.Deck == d.Deck {
				slot = s
				break
			}
		}
		if cur, ok := sh.peerDecks[slot]; ok && !(cur.Deck == d.Deck && (cur.ip == ip || cur.Link != "" && cur.Link == id)) {
			slot = 0
			for s := 1; s <= 4; s++ {
				if c, taken := sh.peerDecks[s]; !taken || c.Deck == d.Deck && (c.ip == ip || c.Link != "" && c.Link == id) {
					slot = s
					break
				}
			}
		}
		if slot == 0 {
			continue
		} // all slots belong to other tracks; never overwrite a sibling
		if d.Playing && !d.Stale && !d.Scratch {
			d.PositionMS += (late + halfRTT) * (1 + d.Pitch/100)
		}
		rawPhaseAge := d.PhaseAgeMS
		var phaseAt time.Time
		if d.Phase != nil {
			sampleAge := time.Duration(max(int64(0), min(int64(2000), rawPhaseAge))) * time.Millisecond
			netAge := time.Duration(max(0.0, late+halfRTT)) * time.Millisecond
			phaseAt = now.Add(-(sampleAge + netAge))
		}
		d.Sent, d.Rate, d.PhaseAgeMS = 0, 0, 0
		p := peerDeck{deckState: d, ip: ip, at: now, anchorPos: d.PositionMS, anchorAt: now, phaseAt: phaseAt}
		old, ok := sh.peerDecks[slot]
		if ok = ok && (old.ip == ip || old.Link != "" && old.Link == d.Link); ok {
			p.skew = old.skew
		}
		if d.Scratch {
			p.refAt = time.Time{}
		}
		if ok && samePeerPictureWithDrift(old, d, now, driftMS) {
			p.anchorPos, p.anchorAt, p.refPos, p.refAt = old.anchorPos, old.anchorAt, old.refPos, old.refAt
			if d.Phase != nil && rawPhaseAge == 0 && !old.phaseAt.IsZero() {
				p.phaseAt = old.phaseAt
			}
			// The line's own slope, once it is long enough to tell: anchored anew
			// with the new speed, which reaches the QML as a few ms to steer over.
			if d.Playing && !d.Scratch && late <= shadowSkewLateMS {
				if p.refAt.IsZero() {
					if now.Sub(p.anchorAt) >= shadowSkewSettle {
						p.refPos, p.refAt = d.PositionMS, now
					}
				} else if span := now.Sub(p.refAt); span >= shadowSkewSpan {
					run := float64(span.Microseconds()) / 1000 * (1 + d.Pitch/100)
					skew := (d.PositionMS-p.refPos)/run - 1
					if math.Abs(skew) <= shadowSkewMax && math.Abs(skew-p.skew)*run >= shadowSkewOffMS {
						p.skew, p.anchorPos, p.anchorAt = skew, d.PositionMS, now
						changed = true
					}
				}
			}
		} else {
			changed = true
		}
		sh.peerDecks[slot] = p
	}
	// Heartbeats and steady playback refresh the stored decks (their liveness and
	// extrapolation) without a new version: the display QML then skips the reply
	// body (X-Shadow-State unchanged) instead of parsing it on its GUI thread.
	if changed {
		sh.bump()
	}
}

// bump marks new state and wakes the long polls. Called with sh.mu held.
func (sh *shadowState) bump() {
	sh.ver++
	close(sh.notify)
	sh.notify = make(chan struct{})
}

// shadowQuietPoll bounds a long poll whose answer cannot change by itself.
// Each poll is a QML XMLHttpRequest and its strings on V4's heap: 120 ms
// holds were ~8 requests/s, the largest steady allocation of the display.
var shadowQuietPoll = time.Second

// pollWait is how long a long poll may hold an unchanged answer: a quiet poll
// unless a CDJ deck's positions refresh, cut short when a peer deck would turn
// stale (compose derives that from time, so no bump announces it).
func (sh *shadowState) pollWait(legacy bool, now time.Time) time.Duration {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if legacy || sh.metaOnlyPoll {
		return 120 * time.Millisecond
	}
	d := shadowQuietPoll
	for _, p := range sh.peerDecks {
		if left := p.at.Add(2 * time.Second).Sub(now); !p.Stale && left > 0 && left < d {
			d = left
		}
	}
	return d
}

// wait returns once the peer state is newer than ver, or after d.
func (sh *shadowState) wait(ctx context.Context, ver uint64, d time.Duration) {
	sh.mu.Lock()
	ch, cur := sh.notify, sh.ver
	sh.mu.Unlock()
	if cur != ver {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ch:
	case <-t.C:
	case <-ctx.Done():
	}
}

func fnvSum(v string) uint64 { h := fnv.New64a(); h.Write([]byte(v)); return h.Sum64() }

// peerDecksGet serves this deck's own decks to the other EngineX player (LAN,
// read-only: deck state and the loaded track, nothing else).
func (s *Server) peerDecksGet(w http.ResponseWriter, r *http.Request) {
	sh := s.shadow
	now := time.Now()
	sh.mu.Lock()
	var out []deckState
	switch {
	case sh.shares.Load(): // a player in the Stock layout with Share Decks on: its decks go to a Line In console that asks, and to nobody else
		if r.URL.Query().Get("line") == "1" {
			sh.ask(remoteIP(r), now)
			// Posted while asked: a stall shows as a frozen picture (stale after 2 s), as any player's. Older decks are
			// those of an earlier ask (the QML samples only while asked; an ask lasts 6 s): a new ask never shows them.
			if now.Sub(sh.ownAt) < shadowPeerSeenTimeout {
				out = sh.ownForPeer(now)
			}
		}
	case !consoleLineBoards[sh.model]:
		out = sh.ownForPeer(now)
	case sh.hears.Load() && r.URL.Query().Get("console") == "1": // a console with Line In on: its decks go to a player that asks, and to nobody else
		sh.ask(remoteIP(r), now)
		if now.Sub(sh.ownAt) < 2*time.Second {
			out = sh.ownForPeer(now)
		}
	}
	sh.mu.Unlock()
	w.Header().Set("X-EngineX-Peer", "1")
	if s.board != "" {
		w.Header().Set("X-EngineX-Board", s.board)
	}
	respond(w, map[string]any{"decks": out})
}

// ownDeckFile is the file on this player's deck {n} if ?key= still names it.
func (s *Server) ownDeckFile(r *http.Request) string {
	d, _ := s.ownDeck(r)
	return d.Path
}

func (s *Server) ownDeck(r *http.Request) (deckState, bool) {
	n, _ := strconv.Atoi(r.PathValue("n"))
	s.shadow.mu.Lock()
	defer s.shadow.mu.Unlock()
	s.shadow.shareLive(time.Now())
	for _, d := range s.shadow.own {
		if d.Deck == n && d.Key != "" && d.Key == r.URL.Query().Get("key") {
			return d, true
		}
	}
	return deckState{}, false
}

// shareDisplayOnly refuses what a console's Line In view never asks for: a player with Share Decks gives the deck's
// state and the display data of its track, never the audio file or the performance data a shadow copy is made from.
func (s *Server) shareDisplayOnly(w http.ResponseWriter) bool {
	if !s.shadow.shares.Load() {
		return false
	}
	http.Error(w, "display only", http.StatusForbidden)
	return true
}

func (s *Server) peerAudioGet(w http.ResponseWriter, r *http.Request) {
	if s.shareDisplayOnly(w) {
		return
	}
	path := s.ownDeckFile(r)
	if path == "" {
		http.Error(w, "not loaded", http.StatusConflict)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "gone", http.StatusConflict)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return
	}
	http.ServeContent(w, r, "", st.ModTime(), f)
}

// peerArtGet serves the cover Engine shows for this deck's track. A peer puts it in the tags of
// its silent copy: Engine takes a local file's cover from its tags, and the copy of a track whose
// cover lives in the library (a rekordbox export, Engine's Artwork folder) had none (2026-11-29).
func (s *Server) peerArtGet(w http.ResponseWriter, r *http.Request) {
	if s.shareDisplayOnly(w) {
		return
	}
	d, _ := s.ownDeck(r)
	if d.Path == "" {
		http.Error(w, "not loaded", http.StatusConflict)
		return
	}
	pic, err := s.ownCover(r.Context(), d)
	if err != nil {
		http.Error(w, "no cover", http.StatusNotFound)
		return
	}
	ctype := "image/jpeg"
	if bytes.HasPrefix(pic, []byte("\x89PNG")) {
		ctype = "image/png"
	}
	w.Header().Set("Content-Type", ctype)
	_, _ = w.Write(pic)
}

// ownCover is the cover of d's track in its library (Artwork file or AlbumArt picture).
func (s *Server) ownCover(ctx context.Context, d deckState) ([]byte, error) {
	libPath, err := verifiedDeckLibraryPath(d)
	if err != nil || libPath == "" {
		return nil, os.ErrNotExist
	}
	lib := engineLibrary(libPath, s.shadow.dataRoot, s.shadow.mediaRoot)
	rel, err := filepath.Rel(lib, libPath)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"m.db", "stm.db"} {
		mdb := filepath.Join(lib, "Database2", name)
		if _, err := os.Stat(mdb); err != nil {
			continue
		}
		pic, sum, err := enginedb.TrackArtwork(ctx, mdb, filepath.ToSlash(rel))
		if err == nil {
			return pic, nil
		}
		// A rekordbox stick's cover is its export's picture, read where it is (the browse table).
		if export, ok := rbstate.BrowseArtworkPath(filepath.Join(lib, "Database2"), base64.RawURLEncoding.EncodeToString(sum)); ok && len(sum) == 20 {
			if r, err := compat.NewResolver(filepath.Dir(lib)); err == nil {
				if rp, err := r.ResolveContext(ctx, export); err == nil {
					if pic, err := enginedb.ReadArtworkFile(r.FullPath(rp)); err == nil {
						return pic, nil
					}
				}
			}
		}
	}
	return nil, os.ErrNotExist
}

// peerPerfGet serves the current deck's analysis as EXPF (#49) or as the
// original compressed blobs for a peer that can fill its shadow row at load.
func (s *Server) peerPerfGet(w http.ResponseWriter, r *http.Request) {
	if s.shareDisplayOnly(w) {
		return
	}
	w.Header().Set(shadowPerfFormatsHeader, "expf,native,rgb")
	d, _ := s.ownDeck(r)
	if d.Path == "" {
		http.Error(w, "not loaded", http.StatusConflict)
		return
	}
	if r.URL.Query().Get("format") == "rgb" {
		// The RGB overview Engine built for this deck's track: a copy replays it, so both
		// units draw the same picture under the RGB waveform type.
		rgb, err := s.ownRGB(r.Context(), d)
		if errors.Is(err, errTempLibraryStale) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "analysing", http.StatusServiceUnavailable)
			return
		}
		if err != nil {
			http.Error(w, "no rgb overview", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(rgb)
		return
	}
	// Asked before the read and again after a miss: a load that finishes in between
	// has written the file the read missed.
	running := d.rbxAnalysis != "" && rbxAnalysisRunning(d.rbxRow)
	wantNative := r.URL.Query().Get("format") == "native"
	perf, gen, err := s.ownPerf(r.Context(), d, wantNative)
	afterPerfRead()
	if err != nil && s.perfAnalysisPending(d, err, running) {
		// The source is still loading or reading the analysis (Pro DJ Link,
		// streaming track being analysed into stm.db, temp-file validation
		// stale, or transient on-demand contention): tell the copy to retry
		// instead of running OfflineAnalyzer.
		w.Header().Set("Retry-After", "1")
		http.Error(w, "analysing", http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		http.Error(w, "not analysed", http.StatusNotFound)
		return
	}
	if gen != "" {
		w.Header().Set(shadowPerfGenHeader, gen)
	}
	if d.rbxAnalysis == "" && d.Path != "" {
		if gg := perfGridGen(perf); gg != "" {
			w.Header().Set("X-Shadow-Grid-Gen", gg)
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Write(perf)
}

// shadowStreamAnalysisWait: how long a streamed track's missing analysis counts as "still analysing". Engine took
// 30 to 75 s for a WebDAV MP3 on a JP07 deck (2026-11-28), more on a busy deck, so 25 s gave up on most of them.
const shadowStreamAnalysisWait = 3 * time.Minute

var errTempLibraryStale = errors.New("temp file library mapping no longer valid")

func (s *Server) perfAnalysisPending(d deckState, err error, rbxWasRunning bool) bool {
	if errors.Is(err, errTempLibraryStale) {
		return true
	}
	if d.rbxAnalysis != "" && errors.Is(err, os.ErrNotExist) && (rbxWasRunning || rbxAnalysisRunning(d.rbxRow)) {
		return true
	}
	if errors.Is(err, bridge.ErrOnDemandUnavailable) {
		return true
	}
	if d.SongLoading {
		return true
	}
	if d.streamURI != "" && (d.loadedAt.IsZero() || time.Since(d.loadedAt) < shadowStreamAnalysisWait) {
		return true
	}
	return false
}

// afterPerfRead runs between /perf's read and its second check; tests use it.
var afterPerfRead = func() {}

// rbxAnalysisRunning: the rekordbox load of gateway row id is still reading its analysis.
func rbxAnalysisRunning(id int64) bool {
	_, running := rbxAnalysing.Load(id)
	return running
}

type shadowDBFileID struct {
	db  shadowFileIdentity
	wal shadowFileIdentity
	ok  bool
}

// shadowDeckPerf attaches one verified encoding pair + precomputed generation
// (and optional stat-pinned RGB overview) to an own deck's loaded track.
type shadowDeckPerfSig struct {
	relPath    string
	mdbPath    string
	mdbID      shadowDBFileID
	stmPath    string
	stmID      shadowDBFileID
	uri        string
	uriSTMPath string
	uriSTMID   shadowDBFileID
	// The libraries that may hold a streamed track's row besides stm.db (see streamedRowLibraries); stat-only here.
	uriLibPaths [streamLibMax]string
	uriLibIDs   [streamLibMax]shadowDBFileID
	rbxPath     string
	rbxID       shadowFileIdentity
	rbxOK       bool
}

// shadowDeckPerf attaches one verified DB/Pro DJ Link analysis pair (and RGB
// overview lookup) directly to a loaded deck slot instead of a separate global cache.
// Its sync.Once initializer guarantees concurrent first EXPF and native
// requests decode, encode, and hash the analysis at most once per load.
type shadowDeckPerf struct {
	key        string
	sig        shadowDeckPerfSig
	enc        shadowEncodedPair
	rgbMu      sync.Mutex
	rgbDir     string
	rgbDBPath  string
	rgbDBID    shadowDBFileID
	rgbPDBID   shadowDBFileID
	rgb        []byte
	rgbChecked bool
}

func shadowDBIdentity(path string) shadowDBFileID {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return shadowDBFileID{}
	}
	id := shadowDBFileID{db: shadowIdentity(st), ok: true}
	if wst, err := os.Stat(path + "-wal"); err == nil && wst.Mode().IsRegular() {
		id.wal = shadowIdentity(wst)
	}
	return id
}

func (s *Server) deckPerfSlot(deck int, key string, sig shadowDeckPerfSig) *shadowDeckPerf {
	if s.shadow == nil || key == "" || deck < 1 || deck >= len(s.shadow.deckPerf) {
		return &shadowDeckPerf{key: key, sig: sig}
	}
	s.shadow.perfMu.Lock()
	defer s.shadow.perfMu.Unlock()
	if dp := s.shadow.deckPerf[deck]; dp != nil && dp.key == key && dp.sig == sig {
		return dp
	}
	dp := &shadowDeckPerf{key: key, sig: sig}
	if prev := s.shadow.deckPerf[deck]; prev != nil && prev.key == key {
		prev.rgbMu.Lock()
		if prev.rgbChecked {
			dp.rgbDir, dp.rgbDBPath, dp.rgbDBID, dp.rgbPDBID = prev.rgbDir, prev.rgbDBPath, prev.rgbDBID, prev.rgbPDBID
			dp.rgb, dp.rgbChecked = prev.rgb, prev.rgbChecked
		}
		prev.rgbMu.Unlock()
	}
	s.shadow.deckPerf[deck] = dp
	return dp
}

func (s *Server) getDeckPerf(deck int, key string) *shadowDeckPerf {
	if s.shadow == nil || key == "" || deck < 1 || deck >= len(s.shadow.deckPerf) {
		return nil
	}
	s.shadow.perfMu.Lock()
	dp := s.shadow.deckPerf[deck]
	s.shadow.perfMu.Unlock()
	if dp == nil || dp.key != key {
		return nil
	}
	return dp
}

// verifiedDeckLibraryPath returns the library-side path for a deck load.
// For inMusicTempFiles loads, it strictly verifies both the temp file identity
// and the fingerprint-proven library file identity recorded during decksPost;
// if either changed or disappeared, it returns errTempLibraryStale instead of
// guessing by basename and size.
func verifiedDeckLibraryPath(d deckState) (string, error) {
	if !d.isTempFile {
		if d.libraryPath != "" {
			return d.libraryPath, nil
		}
		return d.Path, nil
	}
	if d.Path == "" || d.libraryPath == "" {
		return "", errTempLibraryStale
	}
	tst, err := os.Stat(d.Path)
	if err != nil || !tst.Mode().IsRegular() || shadowIdentity(tst) != d.tempIdentity {
		return "", errTempLibraryStale
	}
	lst, err := os.Stat(d.libraryPath)
	if err != nil || !lst.Mode().IsRegular() || shadowIdentity(lst) != d.libraryIdentity {
		return "", errTempLibraryStale
	}
	return d.libraryPath, nil
}

func (s *Server) ownRGB(ctx context.Context, d deckState) ([]byte, error) {
	libPath, err := verifiedDeckLibraryPath(d)
	if err != nil {
		return nil, err
	}
	if libPath == "" {
		return nil, os.ErrNotExist
	}
	if dp := s.getDeckPerf(d.Deck, d.Key); dp != nil {
		dp.rgbMu.Lock()
		ok := dp.rgbChecked && dp.rgbDBPath != "" && shadowDBIdentity(dp.rgbDBPath) == dp.rgbDBID && shadowDBIdentity(filepath.Join(dp.rgbDir, "p.db")) == dp.rgbPDBID
		rgb := dp.rgb
		dp.rgbMu.Unlock()
		if ok {
			if len(rgb) > 0 {
				return rgb, nil
			}
			return nil, os.ErrNotExist
		}
	}
	lib := engineLibrary(libPath, s.shadow.dataRoot, s.shadow.mediaRoot)
	rel, err := filepath.Rel(lib, libPath)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(lib, "Database2")
	var usedDB string
	var rgb []byte
	for _, name := range []string{"m.db", "stm.db"} {
		mdb := filepath.Join(dir, name)
		if _, statErr := os.Stat(mdb); statErr != nil {
			continue
		}
		usedDB = mdb
		if got, rerr := enginedb.RGBOverview(ctx, dir, mdb, filepath.ToSlash(rel)); rerr == nil {
			rgb = got
			err = nil
			break
		} else {
			err = rerr
		}
	}
	cacheMiss := true
	if len(rgb) == 0 {
		if got, odDir, odDB, oerr := s.onDemandPeerRGB(ctx, libPath); oerr == nil && len(got) > 0 {
			rgb = got
			err = nil
			if usedDB == "" {
				dir = odDir
				usedDB = odDB
			}
		} else if oerr != nil && !errors.Is(oerr, os.ErrNotExist) && !errors.Is(oerr, bridge.ErrOnDemandNotFound) && !errors.Is(oerr, bridge.ErrOnDemandDegraded) {
			cacheMiss = false
		}
	}
	if usedDB != "" && (len(rgb) > 0 || cacheMiss) && d.Key != "" && d.Deck >= 1 && d.Deck < len(s.shadow.deckPerf) {
		s.shadow.perfMu.Lock()
		dp := s.shadow.deckPerf[d.Deck]
		if dp == nil || dp.key != d.Key {
			dp = &shadowDeckPerf{key: d.Key}
			s.shadow.deckPerf[d.Deck] = dp
		}
		s.shadow.perfMu.Unlock()
		dp.rgbMu.Lock()
		dp.rgbDir = dir
		dp.rgbDBPath = usedDB
		dp.rgbDBID = shadowDBIdentity(usedDB)
		dp.rgbPDBID = shadowDBIdentity(filepath.Join(dir, "p.db"))
		dp.rgb = rgb
		dp.rgbChecked = true
		dp.rgbMu.Unlock()
	}
	if len(rgb) > 0 {
		return rgb, nil
	}
	if err == nil {
		err = os.ErrNotExist
	}
	return nil, err
}

func (s *Server) onDemandPeerRGB(ctx context.Context, libPath string) (rgb []byte, dbDir, dbPath string, err error) {
	mount, rel, ok := s.onDemandMountAndRel(libPath)
	if !ok {
		return nil, "", "", os.ErrNotExist
	}
	dbDir = filepath.Join(mount, "Engine Library", "Database2")
	head, err := rbstate.ReadHeader(dbDir)
	if err != nil || head.Mode != rbstate.ModeOnDemand || head.LibraryUUID == "" {
		return nil, "", "", os.ErrNotExist
	}
	entry, err := s.buildOnDemandEntry(ctx, bridge.OnDemandRequest{
		Mount:      mount,
		UUID:       head.LibraryUUID,
		EnginePath: "../" + filepath.ToSlash(rel),
		EngineKey:  -1,
	}, true)
	if err != nil {
		return nil, "", "", err
	}
	if entry == nil || entry.res == nil || len(entry.res.RGB) == 0 {
		return nil, "", "", os.ErrNotExist
	}
	return entry.res.RGB, dbDir, filepath.Join(dbDir, "m.db"), nil
}

func (s *Server) deckPerfSig(d deckState, libPath string, libErr error) (sig shadowDeckPerfSig, hasSource bool, err error) {
	err = os.ErrNotExist
	if libErr == nil && libPath != "" {
		lib := engineLibrary(libPath, s.shadow.dataRoot, s.shadow.mediaRoot)
		if rel, rerr := filepath.Rel(lib, libPath); rerr == nil {
			sig.relPath = filepath.ToSlash(rel)
			sig.mdbPath = filepath.Join(lib, "Database2", "m.db")
			sig.mdbID = shadowDBIdentity(sig.mdbPath)
			sig.stmPath = filepath.Join(lib, "Database2", "stm.db")
			sig.stmID = shadowDBIdentity(sig.stmPath)
		} else {
			err = rerr
		}
	}
	if d.streamURI != "" {
		hasSource = s.cachedStreamLookup(&sig, d.streamURI) || hasSource
	}
	if d.rbxAnalysis != "" {
		if st, serr := os.Stat(d.rbxAnalysis); serr == nil && st.Mode().IsRegular() {
			sig.rbxPath = d.rbxAnalysis
			sig.rbxID = shadowIdentity(st)
			sig.rbxOK = true
		} else if serr != nil {
			err = serr
		}
	}
	hasSource = hasSource || sig.mdbID.ok || sig.stmID.ok || sig.uriSTMID.ok || sig.rbxOK
	return sig, hasSource, err
}

func (s *Server) ownReadyDeckPerfPair(ctx context.Context, d deckState, sig shadowDeckPerfSig) (native, expf []byte, gen string, err error) {
	dp := s.deckPerfSlot(d.Deck, d.Key, sig)
	dp.enc.once.Do(func() {
		tryDB := func(mdb, col, val string) bool {
			nat, ex, g, derr := dbPerfPairByCol(ctx, mdb, col, val)
			if derr != nil {
				dp.enc.err = derr
				return false
			}
			s.shadow.deckEncodeCount.Add(1)
			dp.enc.native, dp.enc.expf, dp.enc.gen, dp.enc.err = nat, ex, g, nil
			return true
		}
		if sig.mdbID.ok && sig.relPath != "" && tryDB(sig.mdbPath, "path", sig.relPath) {
			return
		}
		if sig.stmID.ok && sig.relPath != "" && tryDB(sig.stmPath, "path", sig.relPath) {
			return
		}
		if sig.uri != "" {
			// Only a row of the loaded track, told by its title: streaming IDs are per player, and a player browsing this
			// deck's stick over Link stores its own rows there under its own IDs. With no title known, no row is served
			// by ID, and the copy asks again (review 2026-11-29).
			for _, title := range s.streamTitles(d) {
				for _, r := range s.streamRows(ctx, sig, title, d.DurationMS) {
					if tryDB(r.lib, "id", strconv.FormatInt(r.id, 10)) {
						return
					}
				}
			}
			if s.recallStreamPerf(d, sig.uri, &dp.enc) {
				return
			}
		}
		if sig.rbxOK {
			nat, ex, g, rerr := rbxPeerPerfPair(sig.rbxPath, d.BPM)
			if rerr == nil {
				s.shadow.deckEncodeCount.Add(1)
				dp.enc.native, dp.enc.expf, dp.enc.gen, dp.enc.err = nat, ex, g, nil
				return
			}
			dp.enc.err = rerr
		}
	})
	if dp.enc.err == nil && len(dp.enc.native) > 0 && len(dp.enc.expf) > 0 {
		s.rememberStreamPerf(d, sig.uri, &dp.enc)
		return dp.enc.native, dp.enc.expf, dp.enc.gen, nil
	}
	// Do not pin a failed DB lookup across an in-place SQLite update that keeps
	// the same coarse filesystem timestamp and size.
	if s.shadow != nil && d.Deck >= 1 && d.Deck < len(s.shadow.deckPerf) {
		s.shadow.perfMu.Lock()
		if s.shadow.deckPerf[d.Deck] == dp {
			s.shadow.deckPerf[d.Deck] = nil
		}
		s.shadow.perfMu.Unlock()
	}
	if dp.enc.err != nil {
		return nil, nil, "", dp.enc.err
	}
	return nil, nil, "", os.ErrNotExist
}

// ownPerfPair resolves one verified load's paired native + EXPF encodings and
// precomputed generation digest. Concurrent first EXPF and native requests
// share one sync.Once encoding initializer per verified load.
func (s *Server) ownPerfPair(ctx context.Context, d deckState) (native, expf []byte, gen string, err error) {
	libPath, libErr := verifiedDeckLibraryPath(d)
	// Fast path: warm on-demand entry (verified identity + single sync.Once encoder).
	if libErr == nil && libPath != "" {
		if tk := s.canonicalOnDemandTrackKey(libPath); tk != "" && s.hasWarmOnDemandEntry(tk) {
			if nat, ex, g, analyzed, odErr := s.onDemandPeerPerfPair(ctx, d, libPath, true); odErr == nil && !analyzed {
				return nat, ex, g, nil
			} else if errors.Is(odErr, bridge.ErrOnDemandUnavailable) {
				return nil, nil, "", odErr
			}
		}
	}

	sig, hasSource, err := s.deckPerfSig(d, libPath, libErr)
	if hasSource {
		if nat, ex, g, derr := s.ownReadyDeckPerfPair(ctx, d, sig); derr == nil {
			return nat, ex, g, nil
		} else {
			err = derr
		}
	}
	// Verified on-demand rekordbox build.
	if libErr == nil && libPath != "" {
		if nat, ex, g, _, odErr := s.onDemandPeerPerfPair(ctx, d, libPath, false); odErr == nil {
			return nat, ex, g, nil
		} else if errors.Is(odErr, bridge.ErrOnDemandUnavailable) {
			return nil, nil, "", odErr
		}
	}
	if libErr != nil {
		return nil, nil, "", libErr
	}
	return nil, nil, "", err
}

func (s *Server) ownPerf(ctx context.Context, d deckState, native bool) ([]byte, string, error) {
	nat, ex, gen, err := s.ownPerfPair(ctx, d)
	if err != nil {
		return nil, "", err
	}
	if native {
		return nat, gen, nil
	}
	return withDeckBPM(ex, d.BPM), gen, nil
}

func (s *Server) onDemandPeerPerf(ctx context.Context, d deckState, native bool) ([]byte, error) {
	libPath, err := verifiedDeckLibraryPath(d)
	if err != nil {
		return nil, err
	}
	nat, ex, _, _, err := s.onDemandPeerPerfPair(ctx, d, libPath, false)
	if err != nil {
		return nil, err
	}
	if native {
		return nat, nil
	}
	return withDeckBPM(ex, d.BPM), nil
}

func (s *Server) onDemandPeerPerfPair(ctx context.Context, d deckState, libPath string, skipIfDBAnalyzed bool) (native, expf []byte, gen string, analyzed bool, err error) {
	if s.rbOnDemandBuilder() == nil {
		return nil, nil, "", false, os.ErrNotExist
	}
	mount, rel, ok := s.onDemandMountAndRel(libPath)
	if !ok {
		return nil, nil, "", false, os.ErrNotExist
	}
	// Omit deck-posted d.BPM from the canonical on-demand request so peer-first
	// (where d.BPM can be 0 at t=0ms) and deck-first builds resolve identical
	// metadata from live m.db and share one build. EXPF still applies withDeckBPM.
	entry, dbAnalyzed, err := s.buildOnDemandEntryChecked(ctx, bridge.OnDemandRequest{
		Mount:      mount,
		EnginePath: "../" + rel,
		EngineKey:  -1,
	}, true, skipIfDBAnalyzed)
	if err != nil {
		return nil, nil, "", false, err
	}
	if skipIfDBAnalyzed && dbAnalyzed {
		return nil, nil, "", true, nil
	}
	nat, ex, g, err := s.onDemandEncodings(entry)
	if err != nil {
		return nil, nil, "", false, err
	}
	return nat, ex, g, false, nil
}

func (s *Server) onDemandMountAndRel(srcPath string) (mount, rel string, ok bool) {
	mediaRoot := filepath.Clean(s.onDemandMediaRoot())
	cleanPath := filepath.Clean(srcPath)
	sub, err := filepath.Rel(mediaRoot, cleanPath)
	if err != nil || sub == "." || sub == ".." || strings.HasPrefix(sub, ".."+string(filepath.Separator)) {
		return "", "", false
	}
	vol, rel, ok := strings.Cut(filepath.ToSlash(sub), "/")
	if !ok || vol == "" || rel == "" {
		return "", "", false
	}
	mount, ok = resolveOnDemandMount(filepath.Join(mediaRoot, vol), "", mediaRoot)
	if !ok {
		return "", "", false
	}
	return mount, rel, true
}

// perfGen reports the precomputed generation digest of whatever ready analysis
// /perf can serve for any source type (m.db, stm.db, Pro DJ Link, or verified
// warm on-demand cache) without ever triggering a cold on-demand build on the
// position-post path. Steady-state position posts hit the stat-pinned per-deck
// cache with zero SQLite queries, file reads, zlib work, or hashing.
var perfGenEvery = time.Second

type perfGenAt struct {
	valid     bool
	key       string
	sig       shadowDeckPerfSig
	warmEntry *rbOnDemandCacheEntry
	gen       string
	at        time.Time
}

func (s *Server) perfGen(ctx context.Context, d deckState) string {
	if s.shadow == nil || d.Key == "" || d.Deck < 1 || d.Deck >= len(s.shadow.perfGens) {
		return ""
	}
	libPath, libErr := verifiedDeckLibraryPath(d)
	var warmEntry *rbOnDemandCacheEntry
	if libErr == nil && libPath != "" {
		warmEntry = s.warmOnDemandCachedEntry(s.canonicalOnDemandTrackKey(libPath))
	}
	sig, hasSource, _ := s.deckPerfSig(d, libPath, libErr)
	s.shadow.perfMu.Lock()
	g := s.shadow.perfGens[d.Deck]
	s.shadow.perfMu.Unlock()
	every := perfGenEvery
	if g.gen == "" && d.streamURI != "" && !d.loadedAt.IsZero() && time.Since(d.loadedAt) > 30*time.Second {
		every = 5 * perfGenEvery // a streamed track still without analysis: its libraries' signatures catch a new row
	}
	if g.valid && g.key == d.Key && g.sig == sig && g.warmEntry == warmEntry {
		if g.gen != "" || !hasSource || time.Since(g.at) < every {
			if warmEntry == nil || time.Since(g.at) < perfGenEvery {
				return g.gen
			}
		}
	}
	if g.valid && g.key == d.Key && g.gen != "" && !sig.rbxOK && g.warmEntry == warmEntry && time.Since(g.at) < perfGenEvery {
		return g.gen
	}
	next := perfGenAt{valid: true, key: d.Key, sig: sig, warmEntry: warmEntry, at: time.Now()}
	if hasSource {
		if _, _, gen, err := s.ownReadyDeckPerfPair(ctx, d, sig); err == nil && gen != "" {
			next.gen = gen
		}
	}
	if next.gen == "" && warmEntry != nil {
		next.gen = s.verifyWarmOnDemandGen(ctx, libPath, warmEntry)
	}
	s.shadow.perfMu.Lock()
	s.shadow.perfGens[d.Deck] = next
	s.shadow.perfMu.Unlock()
	return next.gen
}

// gridGenEvery rate-limits stat checks on m.db / m.db-wal for live beat-grid
// edits; a var so unit tests can set it to 0.
var gridGenEvery = 500 * time.Millisecond

type gridGenEntry struct {
	at              time.Time
	mdb, rel        string
	dbSize, dbMod   int64
	walSize, walMod int64
	gen             string
}

func statFileSig(path string) (size, mod int64) {
	st, err := os.Stat(path)
	if err != nil {
		return -1, 0
	}
	return st.Size(), st.ModTime().UnixNano()
}

// gridGen returns a 16-hex hash of (bpm, beatData) for an Engine library track.
// Steady-state cost while playing: 0 SQLite opens — at most two stat() calls
// every gridGenEvery; SQLite is only opened read-only when m.db or m.db-wal
// actually changes. Hot-cue-only edits leave (bpm, beatData) and the hash equal.
func (s *Server) gridGen(ctx context.Context, path string) string {
	sh := s.shadow
	now := time.Now()
	sh.gridGenMu.Lock()
	e, ok := sh.gridGens[path]
	sh.gridGenMu.Unlock()
	if ok && e.gen != "" && now.Sub(e.at) < gridGenEvery {
		return e.gen
	}
	if ok && e.mdb != "" {
		dbSize, dbMod := statFileSig(e.mdb)
		walSize, walMod := statFileSig(e.mdb + "-wal")
		if dbSize >= 0 && dbSize == e.dbSize && dbMod == e.dbMod && walSize == e.walSize && walMod == e.walMod {
			sh.gridGenMu.Lock()
			if cur, exists := sh.gridGens[path]; exists && cur.mdb == e.mdb {
				cur.at = now
				sh.gridGens[path] = cur
			}
			sh.gridGenMu.Unlock()
			return e.gen
		}
	}
	gen, mdb, rel := s.readLibraryGridGen(ctx, path, e.mdb, e.rel)
	var dbSize, dbMod, walSize, walMod int64 = -1, 0, -1, 0
	if mdb != "" {
		dbSize, dbMod = statFileSig(mdb)
		walSize, walMod = statFileSig(mdb + "-wal")
	}
	next := gridGenEntry{at: now, mdb: mdb, rel: rel, dbSize: dbSize, dbMod: dbMod, walSize: walSize, walMod: walMod, gen: gen}
	sh.gridGenMu.Lock()
	if sh.gridGens == nil {
		sh.gridGens = map[string]gridGenEntry{}
	}
	if len(sh.gridGens) > 64 {
		clear(sh.gridGens)
	}
	sh.gridGens[path] = next
	sh.gridGenMu.Unlock()
	return gen
}

func (s *Server) readLibraryGridGen(ctx context.Context, f, hintDB, hintRel string) (gen, mdb, rel string) {
	if hintDB != "" && hintRel != "" {
		if g, ok := s.dbGridGen(ctx, hintDB, hintRel); ok {
			return g, hintDB, hintRel
		}
	}
	sh := s.shadow
	lib := engineLibrary(f, sh.dataRoot, sh.mediaRoot)
	r, err := filepath.Rel(lib, f)
	if err != nil {
		return "", "", ""
	}
	slashRel := filepath.ToSlash(r)
	fallbackDB := ""
	for _, name := range []string{"m.db", "stm.db"} {
		candidate := filepath.Join(lib, "Database2", name)
		if fallbackDB == "" {
			if _, stErr := os.Stat(candidate); stErr == nil {
				fallbackDB = candidate
			}
		}
		if candidate == hintDB && slashRel == hintRel {
			continue
		}
		if g, ok := s.dbGridGen(ctx, candidate, slashRel); ok {
			return g, candidate, slashRel
		}
	}
	if orig, ok := inMusicTempOrig(f, sh.dataRoot); ok {
		if st, statErr := os.Stat(f); statErr == nil {
			if real := resolveInMusicTempPath(ctx, orig, st.Size(), sh.dataRoot); real != "" && real != f {
				return s.readLibraryGridGen(ctx, real, "", "")
			}
		}
	}
	return "", fallbackDB, slashRel
}

func (s *Server) dbGridGen(ctx context.Context, mdb, rel string) (string, bool) {
	if _, err := os.Stat(mdb); err != nil {
		return "", false
	}
	s.shadow.gridGenQueries.Add(1)
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: mdb}).String()+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(100)")
	if err != nil {
		return "", false
	}
	defer db.Close()
	var bpm sql.NullFloat64
	var beats []byte
	err = db.QueryRowContext(ctx, `SELECT coalesce(t.bpmAnalyzed, t.bpm), p.beatData
		FROM Track t JOIN PerformanceData p ON p.trackId = t.id
		WHERE t.path = ? AND t.isAnalyzed = 1 AND length(p.beatData) > 4`, rel).Scan(&bpm, &beats)
	if err != nil || !(bpm.Float64 > 0 && bpm.Float64 < 1000) || len(beats) <= 4 {
		return "", false
	}
	rawBeats, err := enginedb.QUncompress(beats, 8<<20)
	if err != nil || len(rawBeats) == 0 {
		return "", false
	}
	return gridGenHash(bpm.Float64, rawBeats), true
}

// refreshOwnGridGens keeps own decks' GridGen current on /decks/alive pings so
// paused grid phase shifts (where BPM does not change) still notify peers.
func (s *Server) refreshOwnGridGens(ctx context.Context, own []deckState) {
	type update struct {
		deck          int
		path, key, gg string
	}
	var updates []update
	for _, d := range own {
		if d.Key == "" || d.Path == "" || d.rbxAnalysis != "" {
			continue
		}
		if g := s.gridGen(ctx, d.Path); g != "" && g != d.GridGen {
			updates = append(updates, update{deck: d.Deck, path: d.Path, key: d.Key, gg: g})
		}
	}
	if len(updates) == 0 {
		return
	}
	sh := s.shadow
	sh.mu.Lock()
	for _, u := range updates {
		for i := range sh.own {
			if sh.own[i].Deck == u.deck && sh.own[i].Path == u.path && sh.own[i].Key == u.key {
				sh.own[i].GridGen = u.gg
			}
		}
	}
	sh.mu.Unlock()
	for _, u := range updates {
		sh.dbg.event("grid-gen", map[string]any{"deck": u.deck, "gen": u.gg})
	}
}

// regularAudioFileWithinRoot reports whether cand resolves (after following any
// symlinks) to a regular audio file strictly inside dataRoot.
func regularAudioFileWithinRoot(cand, dataRoot string) bool {
	if cand == "" || dataRoot == "" {
		return false
	}
	realRoot, err := filepath.EvalSymlinks(dataRoot)
	if err != nil {
		return false
	}
	realCand, err := filepath.EvalSymlinks(cand)
	if err != nil {
		return false
	}
	rootPrefix := filepath.Clean(realRoot) + string(filepath.Separator)
	return strings.HasPrefix(filepath.Clean(realCand), rootPrefix) && regularAudioFile(realCand)
}

// resolveStreamingAudioPath resolves a Track.path recorded for a streaming://
// track in mdb (stm.db or a drive/internal/stream-save m.db) to an existing
// regular audio file inside dataRoot. Drive m.db rows can spell Engine's
// download as "../../../data/downloads/<service>/<sha1>[.<ext>]".
func resolveStreamingAudioPath(mdb, rel, dataRoot string) string {
	if rel == "" || dataRoot == "" {
		return ""
	}
	rootPrefix := filepath.Clean(dataRoot) + string(filepath.Separator)
	lib := filepath.Dir(filepath.Dir(mdb))
	cand := filepath.Clean(filepath.Join(lib, filepath.FromSlash(rel)))
	if !strings.HasPrefix(cand, rootPrefix) {
		if _, rest, ok := strings.Cut(filepath.ToSlash(rel), "/data/downloads/"); ok {
			if safe, ok := prolink.SafeRel(rest); ok {
				cand = filepath.Clean(filepath.Join(dataRoot, "downloads", safe))
			}
		}
	}
	if !strings.HasPrefix(cand, rootPrefix) {
		return ""
	}
	if regularAudioFileWithinRoot(cand, dataRoot) {
		return cand
	}
	dlPrefix := filepath.Clean(filepath.Join(dataRoot, "downloads")) + string(filepath.Separator)
	if filepath.Ext(cand) == "" && strings.HasPrefix(cand, dlPrefix) {
		for _, ext := range shadowAudioExt {
			if try := cand + ext; regularAudioFileWithinRoot(try, dataRoot) {
				return try
			}
		}
	}
	return ""
}

// streamingDownload is Engine's own download of a streaming track (Engine
// 5.3.0's TrackNetworkPath for one is just "net://<uuid>/(Unknown)", its
// TrackUri "streaming://<provider>/..."): stm.db or the selected library's
// m.db row for the uri, read-only (#49). Hits are cached per uri and re-verified
// on disk; misses are not cached, since Engine may post before the download or
// row exists.
func (sh *shadowState) streamingDownload(ctx context.Context, uri string) streamTrack {
	sh.mu.Lock()
	t, ok := sh.streamFiles[uri]
	sh.mu.Unlock()
	if ok && regularAudioFileWithinRoot(t.path, sh.dataRoot) {
		return t
	}
	stm := filepath.Join(sh.dataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library/Database2/stm.db")
	libs := append([]string{stm}, streamedRowLibraries(sh.dataRoot, sh.mediaRoot)...)
	var best streamTrack
	var bestEdit, bestID int64
	found := false
	for _, mdb := range libs {
		if st, err := os.Stat(mdb); err != nil || !st.Mode().IsRegular() {
			continue
		}
		db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: mdb}).String()+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(500)")
		if err != nil {
			continue
		}
		rows, qerr := db.QueryContext(ctx, `SELECT path, COALESCE(title,''), COALESCE(artist,''), COALESCE(lastEditTime, 0), id
			FROM Track WHERE uri = ? AND path IS NOT NULL AND path <> '' ORDER BY COALESCE(lastEditTime, 0) DESC, id DESC LIMIT 4`, uri)
		for qerr == nil && rows.Next() {
			var rel, title, artist string
			var edit, id int64
			if rows.Scan(&rel, &title, &artist, &edit, &id) != nil {
				continue
			}
			p := resolveStreamingAudioPath(mdb, rel, sh.dataRoot)
			if p == "" {
				continue
			}
			if !found || edit > bestEdit || (edit == bestEdit && id > bestID) {
				best = streamTrack{path: p, title: title, artist: artist}
				bestEdit, bestID = edit, id
				found = true
			}
			break
		}
		if rows != nil {
			rows.Close()
		}
		db.Close()
	}
	sh.mu.Lock()
	if found {
		if len(sh.streamFiles) >= 64 {
			clear(sh.streamFiles)
		}
		sh.streamFiles[uri] = best
	} else if ok {
		delete(sh.streamFiles, uri)
	}
	sh.mu.Unlock()
	return best
}

// streamTrack is a streaming track's Engine download and its tags in stm.db or a library m.db.
type streamTrack struct{ path, title, artist string }

const streamLibMax = 16

// streamedRowLibraries are the m.db files that may hold Engine's row for a streamed track (TrackUri streaming://...)
// besides stm.db. With a USB/SD drive, the internal library or the EngineX save library selected, Engine 5.3.0 writes a
// streamed track's row into that library's m.db (path ../../../data/downloads/TIDAL/<sha1>[.<ext>]). Stale or non-library
// directories under mediaRoot are skipped so they never crowd out mounted drives. Stat-only: never opens SQLite.
func streamedRowLibraries(dataRoot, mediaRoot string) []string {
	libs := []string{
		filepath.Join(dataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library/Database2/m.db"),
		filepath.Join(dataRoot, "enginex/stream-save/Engine Library/Database2/m.db"),
	}
	vols, _ := os.ReadDir(mediaRoot)
	for _, v := range vols {
		if len(libs) == streamLibMax {
			break
		}
		if !v.IsDir() {
			continue
		}
		mdb := filepath.Join(mediaRoot, v.Name(), "Engine Library", "Database2", "m.db")
		if st, err := os.Stat(mdb); err == nil && st.Mode().IsRegular() {
			libs = append(libs, mdb)
		}
	}
	return libs
}

// streamRow is one stored, complete analysis of a streamed track.
type streamRow struct {
	lib, path string
	id, edit  int64
}

// streamRows lists sig.uri's complete analyses in stm.db and sig.uriLibPaths, newest Engine edit first
// (Track.lastEditTime, which Engine updates at every load), so an older row left in another library never wins and a
// row that fails to encode leaves the next. A title, when given, must match (gateway IDs are per player). expectMS, when
// known, must be at least half covered: the duration-0 WebDAV bug stored grids of 48 to 112 s (see
// libraryShortAnalyzedWebDAV, which checks only flagged rows in stm.db). One indexed query per library (Track.uri).
func (s *Server) streamRows(ctx context.Context, sig shadowDeckPerfSig, title string, expectMS float64) []streamRow {
	s.shadow.streamLookups.Add(1)
	libs := []string{}
	if sig.uriSTMID.ok {
		libs = append(libs, sig.uriSTMPath)
	}
	for i, id := range sig.uriLibIDs {
		if id.ok {
			libs = append(libs, sig.uriLibPaths[i])
		}
	}
	var out []streamRow
	for _, mdb := range libs {
		db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: mdb}).String()+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(500)")
		if err != nil {
			continue
		}
		rows, err := db.QueryContext(ctx, `SELECT t.id, coalesce(t.lastEditTime, 0), coalesce(t.title, ''), coalesce(t.path, ''), p.trackData, p.beatData
			FROM Track t JOIN PerformanceData p ON p.trackId = t.id
			WHERE t.uri = ? AND length(p.trackData) > 4 AND length(p.overviewWaveFormData) > 4 AND length(p.beatData) > 4`, sig.uri)
		for err == nil && rows.Next() {
			var r streamRow
			var rowTitle string
			var trackData, beatData []byte
			if rows.Scan(&r.id, &r.edit, &rowTitle, &r.path, &trackData, &beatData) != nil || (title != "" && rowTitle != title) {
				continue
			}
			if expectMS > 10000 {
				trackSec, beatSec := enginedb.AnalyzedDurationSeconds(trackData, beatData)
				if trackSec == 0 {
					trackSec = beatSec
				}
				if trackSec > 0 && trackSec*1000 < expectMS*0.5 {
					continue
				}
			}
			r.lib = mdb
			out = append(out, r)
		}
		if rows != nil {
			rows.Close()
		}
		db.Close()
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].edit > out[j].edit || (out[i].edit == out[j].edit && out[i].id > out[j].id)
	})
	return out
}

// streamTitles are the titles a streamed deck's own row can carry: the one this player's gateway gave Engine for the
// ID (known from the first post), then the deck's own (Engine's SongName, for an ID the gateway does not hold).
func (s *Server) streamTitles(d deckState) []string {
	var titles []string
	if s.tidal != nil {
		if t := s.tidal.streamedTitle(d.streamURI); t != "" {
			titles = append(titles, t)
		}
	}
	if d.Title != "" && !slices.Contains(titles, d.Title) {
		titles = append(titles, d.Title)
	}
	return titles
}

// setStreamLookup points sig at every library that may hold uri's streamed row (stat only); true if one exists.
func setStreamLookup(sig *shadowDeckPerfSig, dataRoot, mediaRoot, uri string) bool {
	sig.uri = uri
	sig.uriSTMPath = filepath.Join(dataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library/Database2/stm.db")
	sig.uriSTMID = shadowDBIdentity(sig.uriSTMPath)
	found := sig.uriSTMID.ok
	for i, p := range streamedRowLibraries(dataRoot, mediaRoot) {
		sig.uriLibPaths[i], sig.uriLibIDs[i] = p, shadowDBIdentity(p)
		found = found || sig.uriLibIDs[i].ok
	}
	return found
}

// peerAnalysisPair is the source's analysis of p. For a streamed track the source holds no row of, it is the row
// the source's Engine wrote into this deck's library: a player whose selected library is this deck's drive over
// Link stores its streamed rows there (real decks, 2026-11-28), so the source itself can never serve them.
func (s *Server) peerAnalysisPair(ctx context.Context, perfURL string, p peerDeck) (shadowAnalysisPair, error) {
	pair, err := fetchShadowAnalysisPair(ctx, perfURL)
	if err == nil || p.StreamURI == "" || !(errors.Is(err, errAnalysisUnavailable) || errors.Is(err, errPerfPending)) {
		return pair, err
	}
	if p.Title == "" {
		return pair, err // gateway IDs are per player: without a title another track under the same ID could match
	}
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	var sig shadowDeckPerfSig
	if !setStreamLookup(&sig, s.shadow.dataRoot, s.shadow.mediaRoot, p.StreamURI) {
		return pair, err
	}
	for _, r := range s.streamRows(lctx, sig, p.Title, p.DurationMS) {
		nat, ex, gen, lerr := dbPerfPairByCol(lctx, r.lib, "id", strconv.FormatInt(r.id, 10))
		if lerr != nil {
			continue
		}
		local := shadowAnalysisPair{expf: ex, native: nat, gen: gen}
		if !shadowIsPlayerBoard() {
			local.native, local.noFill = nil, "not a player"
		}
		log.Printf("stream-sync: shadow: analysis of %q from this deck's library %s (the source has none)", p.Title, r.lib)
		return local, nil
	}
	return pair, err
}

// streamPerfMem is the last analysis read for one streamed track, with the size of the download it was read for.
type streamPerfMem struct {
	size         int64
	fingerprint  string
	native, expf []byte
	gen          string
	at           time.Time
}

const streamPerfMemMax = 16

// rememberStreamPerf keeps what a streamed deck served. Engine deletes a streamed track's row once the track leaves its
// decks, and a reload of the same track plays Engine's in-memory analysis without writing the row back, so no library
// holds it any more (real deck, 2026-11-28: the copy of a reloaded WebDAV track waited forever).
func (s *Server) rememberStreamPerf(d deckState, uri string, enc *shadowEncodedPair) {
	if uri == "" {
		return
	}
	st, err := os.Stat(d.Path)
	if err != nil {
		return
	}
	sh := s.shadow
	fp, err := sh.streamFingerprint(d.Path, st)
	if err != nil {
		return
	}
	sh.streamPerfMu.Lock()
	defer sh.streamPerfMu.Unlock()
	if sh.streamPerf == nil {
		sh.streamPerf = map[string]streamPerfMem{}
	}
	if _, ok := sh.streamPerf[uri]; !ok && len(sh.streamPerf) >= streamPerfMemMax {
		oldest := ""
		for k, m := range sh.streamPerf {
			if oldest == "" || m.at.Before(sh.streamPerf[oldest].at) {
				oldest = k
			}
		}
		delete(sh.streamPerf, oldest)
	}
	sh.streamPerf[uri] = streamPerfMem{size: st.Size(), fingerprint: fp, native: enc.native, expf: enc.expf, gen: enc.gen, at: time.Now()}
}

// recallStreamPerf fills enc from rememberStreamPerf when the deck plays the same download again (same size and
// content fingerprint: a file still downloading, or another file under the same id, never matches).
// shortcut: a grid edit made after Engine dropped the row is not seen; Engine writes edits to a row it holds.
func (s *Server) recallStreamPerf(d deckState, uri string, enc *shadowEncodedPair) bool {
	st, err := os.Stat(d.Path)
	if err != nil {
		return false
	}
	sh := s.shadow
	sh.streamPerfMu.Lock()
	m, ok := sh.streamPerf[uri]
	sh.streamPerfMu.Unlock()
	if !ok || m.size != st.Size() {
		return false
	}
	if fp, err := sh.streamFingerprint(d.Path, st); err != nil || fp != m.fingerprint {
		return false
	}
	enc.native, enc.expf, enc.gen, enc.err = m.native, m.expf, m.gen, nil
	return true
}

// streamFP is one streamed download's content fingerprint and the file it was read from.
type streamFP struct {
	id shadowFileIdentity
	fp string
}

// streamFingerprint is shadowFingerprint read once per downloaded file (same path, size and modification time). Every
// streamed /perf request and every deck post that resolves analysis asks for it, and one read is up to 128 KiB of audio
// plus its SHA-256 (review 2026-11-29). The lock is held over the read, so two first requests share one.
func (sh *shadowState) streamFingerprint(path string, st os.FileInfo) (string, error) {
	id := shadowIdentity(st)
	sh.streamFPMu.Lock()
	defer sh.streamFPMu.Unlock()
	if c, ok := sh.streamFPs[path]; ok && c.id == id {
		return c.fp, nil
	}
	sh.streamFPReads.Add(1)
	fp, err := shadowFingerprint(path, st.Size())
	if err != nil {
		return "", err
	}
	if _, ok := sh.streamFPs[path]; sh.streamFPs == nil || (!ok && len(sh.streamFPs) >= streamPerfMemMax) {
		sh.streamFPs = map[string]streamFP{}
	}
	sh.streamFPs[path] = streamFP{id: id, fp: fp}
	return fp, nil
}

// displayFileName is "Artist - Title<ext>" without the characters a file name
// cannot carry; "" when there is no title.
func displayFileName(artist, title, ext string) string {
	clean := func(v string) string {
		v = strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f || strings.ContainsRune(`/\:*?"<>|`, r) {
				return -1
			}
			return r
		}, v)
		return strings.TrimSpace(v)
	}
	title, artist = clean(title), clean(artist)
	if title == "" {
		return ""
	}
	if artist != "" {
		title = artist + " - " + title
	}
	if r := []rune(title); len(r) > 120 {
		title = string(r[:120])
	}
	title = strings.TrimRight(title, ". ")
	if strings.EqualFold(filepath.Ext(title), ext) {
		return title // a tagless file is titled by its name: no "x.mp3.mp3"
	}
	return title + ext
}

// engineLibrary is the "Engine Library" folder whose m.db lists f: the
// volume's for /media/<volume>/..., else the internal one.
func engineLibrary(f, dataRoot, mediaRoot string) string {
	if rel, err := filepath.Rel(mediaRoot, f); err == nil && filepath.IsLocal(rel) {
		vol, _, _ := strings.Cut(rel, string(filepath.Separator))
		return filepath.Join(mediaRoot, vol, "Engine Library")
	}
	return filepath.Join(dataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library")
}

// libraryPerf reads f's EXPF analysis from its m.db/stm.db (read-only).
func libraryPerf(ctx context.Context, f, dataRoot, mediaRoot string) ([]byte, error) {
	lib := engineLibrary(f, dataRoot, mediaRoot)
	rel, err := filepath.Rel(lib, f)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"m.db", "stm.db"} {
		if _, ex, _, derr := dbPerfPairByCol(ctx, filepath.Join(lib, "Database2", name), "path", filepath.ToSlash(rel)); derr == nil {
			return ex, nil
		} else {
			err = derr
		}
	}
	return nil, err
}

// libraryRGB is f's RGB overview as its library's Engine built it, uncompressed.
func libraryRGB(ctx context.Context, f, dataRoot, mediaRoot string) ([]byte, error) {
	lib := engineLibrary(f, dataRoot, mediaRoot)
	rel, err := filepath.Rel(lib, f)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(lib, "Database2")
	for _, name := range []string{"m.db", "stm.db"} {
		var rgb []byte
		if _, err = os.Stat(filepath.Join(dir, name)); err != nil {
			continue
		}
		if rgb, err = enginedb.RGBOverview(ctx, dir, filepath.Join(dir, name), filepath.ToSlash(rel)); err == nil {
			return rgb, nil
		}
	}
	if err == nil {
		err = os.ErrNotExist
	}
	return nil, err
}

func dbPerfPairByCol(ctx context.Context, mdb, col, val string) (native, expf []byte, gen string, err error) {
	if _, err := os.Stat(mdb); err != nil {
		return nil, nil, "", err
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: mdb}).String()+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(500)")
	if err != nil {
		return nil, nil, "", err
	}
	defer db.Close()
	where := "t.path = ? AND t.isAnalyzed = 1"
	switch col {
	case "uri":
		// A streamed row's analysis is complete once stored: Engine saved the grid, overview and BPM of WebDAV
		// tracks but left isAnalyzed 0 and no key or length (real deck, 2026-11-28), and showed the key from memory.
		where = "t.uri = ?"
	case "id":
		where = "t.id = ?" // one row streamRows chose
	}
	var bpm sql.NullFloat64
	var p enginedb.Performance
	err = db.QueryRowContext(ctx, `SELECT coalesce(t.bpmAnalyzed, t.bpm), p.trackData, p.overviewWaveFormData, p.beatData, p.quickCues, p.loops
		FROM Track t JOIN PerformanceData p ON p.trackId = t.id
		WHERE `+where+` AND length(p.trackData) > 4 AND length(p.overviewWaveFormData) > 4 AND length(p.beatData) > 4
		ORDER BY t.id DESC LIMIT 1`, val).
		Scan(&bpm, &p.TrackData, &p.Overview, &p.Beats, &p.QuickCues, &p.Loops)
	if err != nil {
		return nil, nil, "", err
	}
	return encodePerfPair(bpm.Float64, p)
}

// cdjCuePlay is a status packet's play state while CUE is held (P1 0x07).
const cdjCuePlay = 7

// observe keeps the absolute positions of Pro DJ Link players and wakes the
// long polls on a CDJ's edge (play, CUE held or released, track, a jump), so
// the shadow deck gets it at once instead of on the next 120 ms refresh.
func (sh *shadowState) observe(d prolink.Device) { sh.observeAt(d, time.Now()) }

func (sh *shadowState) observeAt(d prolink.Device, now time.Time) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	c := sh.cdj[d.Number]
	edge := false
	switch {
	case d.PacketType == 0x0b && d.PrecisePosition:
		ms := float64(d.PlayPositionMS)
		if !c.at.IsZero() && math.Abs(ms-c.hold) <= cdjStillMS {
			switch c.still++; c.still {
			case 1:
				c.hold = ms // where it stopped, not the last spot it passed
			case cdjStill:
				edge = true // it stopped: tell the shadow deck now, not when the status packet does
			}
		} else {
			c.hold, c.still = ms, 0
		}
		if c.still >= cdjStill {
			ms = c.hold
		}
		// A jump: hot cue, CUE back to the cue point, beat jump, loop. The packets
		// come every 30 ms, so a playing deck is off its line by arrival jitter only.
		jump := false
		if !c.at.IsZero() {
			expect := c.ms
			if c.moving {
				expect += float64(now.Sub(c.at).Milliseconds()) * (1 + d.Pitch/100)
			}
			jump = math.Abs(ms-expect) > 80
		}
		if jump {
			c.jumps++
			edge = true
		}
		// The time base is when a packet arrives, and a packet is only ever late
		// (the network, this process waiting for the CPU): anchored at each arrival,
		// the shadow deck steered after that wait. So the line runs at the pitch from
		// the quickest packet; eight late ones in a row (240 ms: the deck was slowed
		// by hand) move it back by the least of them.
		rate := 1 + c.exact(d.Pitch)/100
		expect := c.line + float64(now.Sub(c.at).Microseconds())/1000*c.rate
		late := expect - ms
		moving := !jump && !c.at.IsZero() && ms > c.ms
		// Equal positions are a pause or a delayed GUI update, never a scratch.
		// Once status is known, a paused CDJ cannot engage the shadow platter.
		scratch := !jump && !c.at.IsZero() && (c.playing || !c.fine) && ms <= c.ms-cdjStillMS
		if scratch != c.scratch || (scratch && math.Abs(ms-c.ms) >= 5) {
			edge = true
		}
		c.scratch = scratch
		if !moving || !c.moving || math.Abs(rate-c.rate) > 2e-6 || late <= 0 {
			c.line, c.n = ms, 0
		} else if c.line, c.n = expect, c.n+1; c.n == 1 || late < c.late {
			c.late = late
		}
		if c.n >= 8 {
			c.line, c.n = c.line-c.late, 0
		}
		c.rate, c.moving = rate, moving
		c.ms, c.at = ms, now
		sh.precise[d.Number] = precisePos{c.line, now}
	case d.PacketType == 0x0a:
		playing := d.Playing || d.PlayState1 == cdjCuePlay
		edge = playing != c.playing || d.TrackID != c.track
		if d.TrackID != c.track {
			delete(sh.precise, d.Number) // the other track's position
		}
		if !playing || d.TrackID != c.track {
			edge = edge || c.scratch
			c.scratch = false
		}
		c.playing, c.track = playing, d.TrackID
		c.pitch, c.fine = d.Pitch, true
	}
	sh.cdj[d.Number] = c
	if edge {
		sh.bump()
	}
}

func parseLineChannels(s string) []int {
	var out []int
	for _, part := range strings.Split(s, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(part)); err == nil && n >= 1 && n <= 4 {
			if !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	slices.Sort(out)
	return out
}

// shadowGet is what the QML applies to the decks this player does not play.
// With ?ver=N it is a long poll: it answers at once when the peer state moved
// past N, else as soon as it does, at the latest after pollWait (120 ms while
// CDJ decks refresh their positions, else up to a second).
func (s *Server) shadowGet(w http.ResponseWriter, r *http.Request) {
	s.uiMu.Lock()
	v := s.loadUI()
	s.uiMu.Unlock()
	debug := s.shadow.dbg.set(v.DebugTelemetry || shadowDebugFlagged())
	if v.ConsoleLineView { // console linking, stage 1: the Line In view answers on its own, whatever role is stored
		s.consoleLineGet(w, r, debug)
		return
	}
	role := s.activeRole(v)
	query := r.URL.Query()
	seen, seenErr := strconv.ParseUint(query.Get("ver"), 10, 64)
	out := []deckState{}
	var ver uint64
	var conflict []int
	if role != "" {
		s.shadow.mu.Lock()
		s.shadow.lines = parseLineChannels(query.Get("line"))
		s.shadow.mu.Unlock()
		s.shadowWake()
		if seenErr == nil {
			s.shadow.wait(r.Context(), seen, s.shadow.pollWait(v.ShadowMode != "cdj", time.Now()))
			// The wait can span a Shadow Deck Mode switch (#201): the answer, its
			// headers and displayOnly all follow the settings as they are now.
			s.uiMu.Lock()
			v = s.loadUI()
			s.uiMu.Unlock()
		}
		now := time.Now()
		s.shadow.mu.Lock()
		s.shadow.prunePeers(now)
		ver = s.shadow.ver
		lines := slices.Clone(s.shadow.lines)
		conflict = s.shadow.peerConflict(role, now)
		s.shadow.mu.Unlock()
		out = s.shadowComposeMode(v.ShadowMode, role, now, lines)
	}
	metaOnly := slices.ContainsFunc(out, func(d deckState) bool { return d.MetadataOnly || strings.HasPrefix(d.Key, "cdj:") })
	s.shadow.mu.Lock()
	s.shadow.metaOnlyPoll = metaOnly
	s.shadow.mu.Unlock()
	// The peer version alone says nothing about copy readiness, retries, or
	// extrapolation. Skip only empty Engine slots after the client applied one.
	if role != "" && v.ShadowMode != "cdj" && !debug && !metaOnly && !slices.ContainsFunc(out, func(d deckState) bool {
		return d.Link == "" || d.Path != "" || d.ID != "" || d.Loading || d.Playing ||
			d.ShadowMaster != 0 || d.Master != nil && *d.Master || d.LineIn
	}) {
		if seenErr == nil && seen > 0 && ver == seen && query.Get("idle") == "1" {
			w.Header().Set("X-Shadow-Unchanged", "1")
			respond(w, struct {
				Unchanged bool `json:"unchanged"`
			}{true})
			return
		}
		w.Header().Set("X-Shadow-Idle", "1")
	}
	stale := slices.ContainsFunc(out, func(d deckState) bool { return d.Stale })
	// The version covers peer updates; what compose derives from time and the
	// display cache (stale, loading, the placed slot and key) goes in a digest.
	h := fnv.New64a()
	for _, d := range out {
		fmt.Fprintf(h, "%d|%s|%t|%t|%t|%t|%.2f;", d.Deck, d.Key, d.Loading, d.Stale, d.MetadataOnly, d.DisplayDetail, d.Progress)
	}
	for _, c := range conflict {
		fmt.Fprintf(h, "C%d;", c)
	}
	// CDJ continuous positions do not advance the EngineX peer version. Those
	// responses, like responses with an Engine-loaded deck, must always reach QML.
	if v.ShadowMode == "cdj" && !metaOnly {
		w.Header().Set("X-Shadow-State", fmt.Sprintf("%d:%t:%s:%t:%t:%x", ver, true, role, stale, debug, h.Sum64()))

	}
	// displayOnly is what a deck without its own flag follows (an empty slot too).
	resp := map[string]any{"role": role, "decks": out, "ver": ver, "debug": debug, "displayOnly": v.ShadowMode == "cdj"}
	if len(conflict) > 0 {
		resp["conflict"] = conflict
	}
	respond(w, resp)
}

// shadowCompose picks the path per shadow slot. In auto mode every source goes
// through Engine, drawn by the stock components, when this player can have the
// file: an EngineX peer's track, and a CDJ's from a USB stick or SD card on the
// link. A CDJ whose file it cannot have (cdjFallback) goes to the display
// renderer (displayOnly on its deck) and says why. The two forced modes send
// every source down one path.
func (s *Server) shadowCompose(role string, now time.Time, lines ...[]int) []deckState {
	s.uiMu.Lock()
	mode := s.loadUI().ShadowMode
	s.uiMu.Unlock()
	return s.shadowComposeMode(mode, role, now, lines...)
}

// shadowComposeMode is shadowCompose for a mode the caller already read, so one
// answer never mixes two modes.
func (s *Server) shadowComposeMode(mode, role string, now time.Time, lines ...[]int) []deckState {
	out := s.shadowComposeModeBase(mode, role, now, lines...)
	if lanes := s.consoleLanes(role, out, now); len(lanes) > 0 { // the row Show Console: after everyone else is placed
		for _, l := range lanes {
			out = append(out, l.d)
		}
		slices.SortFunc(out, func(a, b deckState) int { return a.Deck - b.Deck })
	}
	return out
}

func (s *Server) shadowComposeModeBase(mode, role string, now time.Time, lines ...[]int) []deckState {
	switch mode {
	case "cdj":
		return s.shadowComposeDisplay(role, now, lines...)
	case "engine":
		return s.shadowComposeLegacy(role, now, lines...)
	}
	out, free, lineIn, display := s.shadowLegacy(role, now, false, lines...)
	if len(display) > 0 {
		out = append(out, s.shadowDisplayCDJs(free, lineIn, now, display)...)
		slices.SortFunc(out, func(a, b deckState) int { return a.Deck - b.Deck })
	}
	return out
}

func (s *Server) shadowComposeLegacy(role string, now time.Time, lines ...[]int) []deckState {
	out, _, _, _ := s.shadowLegacy(role, now, true, lines...)
	return out
}

// CDJ status packet, the slot a track was loaded from (Deep Symmetry's
// analysis): 1 CD, 2 SD, 3 USB, 4 rekordbox on a computer, 7 the second USB of
// an all-in-one, the others seen are streaming services.
const (
	cdjSlotCD     = 1
	cdjSlotLink   = 4
	cdjSlotSecond = 7
)

// cdjFallback tells why auto mode cannot put a CDJ's track through Engine, ""
// when it can. Only a file a player serves over NFS (SD, USB) can be copied:
// a streamed track, one rekordbox sends from a computer and a CD have none.
// failed is the kind of the copy's last failure (shadowCopy.err) while no
// attempt has succeeded: the copy is still tried again, and Engine takes the
// deck once one does.
func cdjFallback(dev prolink.Device, host net.IP, failed string) string {
	_, err := prolink.SlotExport(dev.SourceSlot)
	switch {
	case dev.SourceSlot == cdjSlotLink:
		return "link"
	case dev.SourceSlot == cdjSlotCD || dev.SourceSlot == cdjSlotSecond:
		return "media"
	case err != nil:
		return "streaming"
	case host == nil || failed != "" && failed != "timeout":
		return "network"
	}
	return failed
}

// shadowLegacy is the Engine path. With all (Engine mode) every CDJ takes it.
// Without (auto mode), display names the CDJ decks left to the display renderer
// and why (cdjFallback; no reason on a console's Line In channel, lineIn, where
// only that renderer draws; its one reason, cdjProlinkOff, is set by consoleLineLanes),
// out of the decks free for CDJs.
func (s *Server) shadowLegacy(role string, now time.Time, all bool, lines ...[]int) (out []deckState, free []int, lineIn bool, display map[int]string) {
	devices := s.mergedDevices()
	// The exporter's lock is taken before ours, never under it: closing the
	// exporter waits for its observer, which takes ours.
	var export prolink.ExportStatus
	exported := map[uint32]string{} // track id -> this deck's own file
	if s.prolinkExport != nil {
		if export = s.prolinkExport.Status(); export.Enabled {
			for _, dev := range devices {
				if dev.TrackID != 0 && dev.SourcePlayer == export.Number && dev.SourceSlot == 3 {
					if f := s.prolinkExport.TrackPath(dev.TrackID); f != "" && regularAudioFile(f) {
						exported[dev.TrackID] = f
					}
				}
			}
		}
	}
	sh := s.shadow
	sh.mu.Lock()
	defer sh.mu.Unlock()
	wanted := sh.used
	// free: shadow decks the other EngineX player does not fill
	var shadowDecks []int
	usedPeer := map[int]bool{}
	placed := map[int]peerDeck{}
	pfx := imagePrefix(deviceCompatible())
	isConsole := pfx != "" && !playerBoards[pfx]
	var consoleLines []int
	if isConsole && len(lines) > 0 && len(lines[0]) > 0 {
		consoleLines = slices.Clone(lines[0])
		slices.Sort(consoleLines)
	}
	for deck := 1; deck <= 4; deck++ {
		if strings.Contains(role, strconv.Itoa(deck)) {
			continue
		}
		shadowDecks = append(shadowDecks, deck)
		if p, ok := sh.peerDecks[deck]; ok && !p.Stale && now.Sub(p.at) < 2*time.Second {
			placed[deck] = p
			usedPeer[deck] = true
		}
	}
	// #160: a linked player whose deck number overlaps with our own role (e.g. an
	// SC5000 playing on Deck 1 while a PRIME 4 owns Decks 1+2) fills the next free
	// shadow deck (Decks 3/4), while shadowFetchPeer still fetches from p.Deck.
	for _, deck := range shadowDecks {
		if _, ok := placed[deck]; ok {
			continue
		}
		for src := 1; src <= 4; src++ {
			if usedPeer[src] {
				continue
			}
			if p, ok := sh.peerDecks[src]; ok && !p.Stale && now.Sub(p.at) < 2*time.Second {
				placed[deck] = p
				usedPeer[src] = true
				break
			}
		}
	}
	if len(consoleLines) == 0 {
		yieldEmptyPeersForCDJs(placed, shadowDecks, devices, now)
	}
	for _, deck := range shadowDecks {
		p, ok := placed[deck]
		if !ok {
			free = append(free, deck)
			continue
		}
		d := p.deckState
		d.Player, d.Model = 0, "" // only a console's Line In lane uses them
		d.Src = 0
		if d.Deck != deck {
			d.Src = d.Deck
		}
		d.Deck = deck
		d.LineIn, d.DisplayOnly = false, false
		if d.Lead == nil {
			d.Lead = d.Master // only older senders omit the deck's own LEAD state
		}
		// Two standalone players share master natively over Engine Link; an
		// all-in-one console linked to an SC5000/SC6000 (#160) does not, so keep
		// the peer's master flag when this unit is not a standalone player.
		if pfx := imagePrefix(deviceCompatible()); pfx == "" || playerBoards[pfx] {
			d.Master = new(false)
		}
		atMS := now.UnixMilli()
		if d.Playing && !d.Scratch {
			// Carry to the exact millisecond stamped in d.At while keeping Go's
			// monotonic clock reading (immune to local wall-clock steps) and
			// never walking backward when composed in the same ms as receipt.
			carry := max(time.Duration(0), now.Sub(p.at)-time.Duration(now.Nanosecond())%time.Millisecond)
			d.PositionMS, d.Rate = p.carried(carry)
		}
		if d.Phase != nil && !p.phaseAt.IsZero() {
			d.PhaseAgeMS = max(int64(0), min(int64(2000), now.Sub(p.phaseAt).Milliseconds()))
		}
		d.Progress, d.Error = 0, "" // ours to say, not the peer's
		// A file of this player's own for a track the peer loaded from this player's
		// drive: both then read one library. Not for a track on the peer's own drive
		// (the net path names the peer itself): the same path here is another
		// library's track with its own analysis, whose waveform peaks drew the low
		// band at half the source's height. That one is copied with the source's.
		d.Path = ""
		if host, _, _ := strings.Cut(strings.TrimPrefix(d.Net, "net://"), "/"); d.Link == "" || !strings.EqualFold(host, strings.Trim(d.Link, "{}")) {
			d.Path = resolveNetPathFile(d.Net, sh.dataRoot, sh.mediaRoot, false)
		}
		// A file of this player's own is named by its path. Not by the peer's key
		// then: that appears once the peer's Engine has cached the file, mid-track.
		d.ID = d.Net
		if d.Path == "" && d.Key != "" {
			// Not by address (eth0+wlan0), and keyed by the source's file identity
			// without the per-load session suffix so reloading the same track reuses
			// the local copy and its Engine m.db analysis.
			key := "peer:" + stableTrackKey(d.Key)
			d.ID = d.Key
			wanted[key] = now
			d.Path = sh.files[key]
			if d.Path == "" {
				s.shadowFetchPeer(key, p)
				d.Progress, d.Error = sh.copyShown(key)
			} else if p.GridGen != "" {
				if p.GridGen != sh.copyGridGens[key] {
					// The source edited this track's beat grid. Refresh sidecars
					// in place without changing d.Path so Engine updates the loaded
					// shadow deck without reloading it.
					s.shadowRefreshPeerGrid(key, p, d.Path)
				}
			} else if p.PerfGen != "" && p.PerfGen != sh.copyGens[key] {
				// The audio copy is reusable, but Engine keeps a path's analysis
				// after load. Publish the edited source analysis on a new path.
				s.shadowRefreshPeerPerf(key, p, d.Path)
			}
			if d.Path != "" {
				d.GridGen = sh.copyGridGens[key]
				if sh.copyGridPending[key] != "" {
					s.shadowNotifyPendingRegrid(key, d.Path)
				}
			}
		}
		// Audio still on its way: the QML shows the deck as loading. No track on
		// the peer at all: nothing to hold, so the QML unloads the shadow deck.
		d.Loading = d.Path == "" && d.Key != ""
		if p.Net == "" && p.Key == "" {
			d.Path, d.Loading = "", false
		}
		// The key of the source's display data: the QML covers the deck with the
		// source's cover and key until Engine holds the track.
		d.Key, d.Ext, d.Net = displayTrackKey(p), "", ""
		d.At = atMS
		out = append(out, d)
	}
	var lineFree []int
	if len(consoleLines) > 0 {
		free = nil
		for _, deck := range consoleLines {
			if _, occupied := placed[deck]; !occupied {
				free = append(free, deck)
			}
		}
		lineFree = free
	}
	lineIn = len(consoleLines) > 0
	display = map[int]string{}
	for deck, dev := range cdjDecks(devices, free, now, lineFree) {
		if lineIn && !all {
			display[deck] = ""
			continue
		}
		cue := dev.PlayState1 == cdjCuePlay
		d := deckState{Deck: deck, Playing: dev.Playing || cue, Cue: cue, Scratch: sh.cdj[dev.Number].scratch, Jumps: sh.cdj[dev.Number].jumps, PositionMS: float64(dev.PlayPositionMS), Pitch: sh.cdj[dev.Number].exact(dev.Pitch), Master: new(dev.Master), Lead: new(dev.Master), Sync: dev.Sync, BPM: dev.BPM, DurationMS: float64(dev.DurationMS), Title: dev.Title, Artist: dev.Artist}
		if len(consoleLines) > 0 {
			d.LineIn = true
		}
		if d.PositionMS, d.Playing = sh.cdjPlayhead(dev, d.Playing, d.Pitch, now); !d.Playing {
			d.Cue = false
		}
		d.At = now.UnixMilli()
		if f := exported[dev.TrackID]; f != "" && dev.SourcePlayer == export.Number {
			d.Path = f // the CDJ plays from this deck's own drive (#63): no copy
			d.ID = fmt.Sprintf("cdj:own:%d", dev.TrackID)
		} else if dev.TrackID != 0 {
			host := sourceHostForDevice(export, devices, dev)
			why := ""
			if !all {
				why = cdjFallback(dev, host, "")
			}
			if host != nil && why == "" {
				key := fmt.Sprintf("cdj:%s:%d:%d", host, dev.SourceSlot, dev.TrackID)
				wanted[key] = now
				d.Path, d.ID = sh.files[key], key
				if d.Path == "" {
					s.shadowFetchCDJ(key, host, dev.SourceSlot, dev.TrackID)
					d.Loading = true
					d.Progress, d.Error = sh.copyShown(key)
					if c := sh.copies[key]; !all && c != nil && c.fails > 0 {
						why = cdjFallback(dev, host, c.err)
					}
				}
			}
			if why != "" {
				display[deck] = why
				continue
			}
		}
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b deckState) int { return a.Deck - b.Deck })
	return out, free, lineIn, display
}

// liveCDJs are the CDJs that stand for a player now, by player number.
func liveCDJs(devices []prolink.Device, now time.Time) []prolink.Device {
	// A CDJ that changed its number keeps its old entry for a few seconds, which
	// became a second (master) CDJ. An all-in-one (XDJ-XZ, XDJ-AZ) is several
	// players on one address, all sending every 200 ms or so. So keep only the
	// numbers an address sent from within 1.5 s of its newest packet.
	var live []prolink.Device
	newest := map[string]time.Time{}
	for _, dev := range devices {
		if dev.Number >= 1 && dev.Number <= 6 && !strings.HasPrefix(dev.Name, "EngineX") && now.Sub(dev.LastSeen) <= 5*time.Second {
			live = append(live, dev)
			if dev.LastSeen.After(newest[dev.Address]) {
				newest[dev.Address] = dev.LastSeen
			}
		}
	}
	var cdjs []prolink.Device
	for _, dev := range live {
		if newest[dev.Address].Sub(dev.LastSeen) <= 1500*time.Millisecond {
			cdjs = append(cdjs, dev)
		}
	}
	slices.SortFunc(cdjs, func(a, b prolink.Device) int { return int(a.Number) - int(b.Number) })
	return cdjs
}

func peerDeckLoaded(p peerDeck) bool {
	return p.Net != "" || p.Key != "" || p.Playing || p.Title != "" || p.Loading
}

func cdjLoaded(dev prolink.Device) bool {
	return dev.TrackID != 0 || dev.Playing
}

func cdjPriority(dev prolink.Device) int {
	switch {
	case dev.Playing:
		return 2
	case dev.TrackID != 0:
		return 1
	default:
		return 0
	}
}

// yieldEmptyPeersForCDJs frees unloaded EngineX peer deck slots when a live
// Pro DJ Link CDJ/XDJ has a track loaded or playing, so linking two SC6000s to
// an XDJ-AZ does not hide the XDJ-AZ's shadow waveforms behind empty layers.
// Loaded EngineX peer decks are never evicted, and when no CDJ/XDJ is loaded
// empty peer slots are left intact.
func yieldEmptyPeersForCDJs(placed map[int]peerDeck, shadowDecks []int, devices []prolink.Device, now time.Time) {
	cdjs := liveCDJs(devices, now)
	var loaded []prolink.Device
	for _, dev := range cdjs {
		if cdjLoaded(dev) {
			loaded = append(loaded, dev)
		}
	}
	if len(loaded) == 0 {
		return
	}
	freeCount := 0
	for _, deck := range shadowDecks {
		if _, ok := placed[deck]; !ok {
			freeCount++
		}
	}
	if freeCount >= len(loaded) {
		return
	}
	// Pass 1: yield an empty slot whose deck number matches a loaded CDJ/XDJ.
	for _, dev := range loaded {
		if freeCount >= len(loaded) {
			return
		}
		deck := int(dev.Number)
		if !slices.Contains(shadowDecks, deck) {
			continue
		}
		if p, ok := placed[deck]; ok && !peerDeckLoaded(p) {
			delete(placed, deck)
			freeCount++
		}
	}
	// Pass 2: yield remaining empty slots — active empty layers first so
	// 2-waveform Paired Player does not stay pinned to an empty peer layer
	// while a loaded CDJ/XDJ sits on the other slot — in cdjDecks preferred
	// slot order (Deck 2 before Deck 4).
	for _, wantActive := range []bool{true, false} {
		for _, deck := range []int{2, 4, 1, 3} {
			if freeCount >= len(loaded) {
				return
			}
			if !slices.Contains(shadowDecks, deck) {
				continue
			}
			if p, ok := placed[deck]; ok && !peerDeckLoaded(p) && p.Active == wantActive {
				delete(placed, deck)
				freeCount++
			}
		}
	}
}

// cdjDecks puts the CDJs on the free shadow decks: on their own player number
// when it is free, the rest on what is left, Deck 2 first. A lone CDJ next to
// a 1+3 player then shows beside Deck 1 also in the 2-waveform layout.
// On an all-in-one console with Line channels, CDJs are mapped to the Line
// channels in player-number order.
func cdjDecks(devices []prolink.Device, free []int, now time.Time, lines ...[]int) map[int]prolink.Device {
	cdjs := liveCDJs(devices, now)
	out := map[int]prolink.Device{}
	if len(lines) > 0 && len(lines[0]) > 0 {
		lineSlots := slices.Clone(lines[0])
		slices.Sort(lineSlots)
		for i := 0; i < len(cdjs) && i < len(lineSlots); i++ {
			out[lineSlots[i]] = cdjs[i]
		}
		return out
	}
	if len(free) == 0 {
		return out
	}
	// When more CDJs exist than free shadow slots, prefer playing and loaded
	// decks over idle ones (preserving player-number order among equal states).
	if len(cdjs) > len(free) {
		ranked := slices.Clone(cdjs)
		slices.SortStableFunc(ranked, func(a, b prolink.Device) int {
			if pa, pb := cdjPriority(a), cdjPriority(b); pa != pb {
				return pb - pa
			}
			return int(a.Number) - int(b.Number)
		})
		cdjs = ranked[:len(free)]
		slices.SortFunc(cdjs, func(a, b prolink.Device) int { return int(a.Number) - int(b.Number) })
	}
	var rest []prolink.Device
	for _, dev := range cdjs {
		if deck := int(dev.Number); slices.Contains(free, deck) {
			out[deck] = dev
		} else {
			rest = append(rest, dev)
		}
	}
	for _, deck := range []int{2, 4, 1, 3} {
		if _, taken := out[deck]; len(rest) > 0 && !taken && slices.Contains(free, deck) {
			out[deck], rest = rest[0], rest[1:]
		}
	}
	return out
}

func sourceHostForDevice(st prolink.ExportStatus, devices []prolink.Device, dev prolink.Device) net.IP {
	if host := sourceHost(st, devices, dev.SourcePlayer); host != nil {
		return host
	}
	if dev.Address != "" && strings.HasPrefix(strings.ToUpper(dev.Name), "XDJ-") {
		return net.ParseIP(dev.Address)
	}
	return nil
}

// sourceHost is the player whose media holds a CDJ's track: another player,
// or this deck's own export (#63).
func sourceHost(st prolink.ExportStatus, devices []prolink.Device, n byte) net.IP {
	if st.Enabled && st.Number == n {
		if host, _, err := net.SplitHostPort(st.DBAddress); err == nil {
			return net.ParseIP(host)
		}
	}
	var host string
	for _, d := range devices {
		if d.Number == n && d.Address != "" && (host == "" || d.Address < host) {
			host = d.Address
		}
	}
	if host != "" {
		return net.ParseIP(host)
	}
	return nil
}

// shadowFetch* run with sh.mu held; the copy itself runs unlocked.
func (s *Server) shadowFetchCDJ(key string, host net.IP, slot byte, id uint32) {
	s.shadow.fetchCDJCalls.Add(1)
	s.shadowFetch(key, func(ctx context.Context, cp *shadowCopy) (string, error) {
		c := &prolink.NFSClient{IP: host, Portmap: s.shadow.cdjPortmap}
		local, err := prolink.FetchTrack(ctx, c, slot, id, s.shadowDir(), func(done, total int64) {
			cp.total.Store(total)
			cp.done.Store(done)
		})
		if err != nil {
			return "", err
		}
		var perf []byte
		if t, a, err := prolink.FetchAnalysis(ctx, c, slot, id); err == nil {
			if info, err := compat.AudioHeader(local); err == nil && info.SampleRate > 0 {
				t.SampleRate = info.SampleRate
				if info.Samples > 0 {
					t.SampleCount = info.Samples
				}
				t.StartOffsetSamples = info.RekordboxOffset()
			}
			if p, err := enginedb.EncodePerformance(t, a); err == nil && p.Complete {
				perf, _ = perfFromBlobs(t.BPM, p.TrackData, p.Beats, p.Overview)
			}
		}
		_ = savePerf(local, perf)
		return local, nil
	})
}

var shadowIsPlayerBoard = func() bool {
	return playerBoards[imagePrefix(deviceCompatible())]
}

func copyShadowAudio(dst io.Writer, resp *http.Response, limit int64) error {
	if resp.ContentLength > limit {
		return fmt.Errorf("peer audio exceeds %d byte limit", limit)
	}
	n, err := io.Copy(dst, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return fmt.Errorf("copy peer audio: %w", err)
	}
	if n > limit {
		return fmt.Errorf("peer audio exceeds %d byte limit", limit)
	}
	return nil
}

func (s *Server) shadowFetchPeer(key string, p peerDeck) {
	port := s.shadow.peerPort
	if port == 0 {
		port = 8080
	}
	audioURL := fmt.Sprintf("http://%s/peer/decks/%d/audio?key=%s", net.JoinHostPort(p.ip, strconv.Itoa(port)), p.Deck, url.QueryEscape(p.Key))
	ext := ".mp3"
	if slices.Contains(shadowAudioExt, p.Ext) {
		ext = p.Ext
	}
	// The copy keeps the peer's file name (Engine shows it for a file without tags).
	name := filepath.Base(p.Name)
	if name == "." || name == ".." || strings.ToLower(filepath.Ext(name)) != ext {
		name = "track" + ext
	}
	dir := filepath.Join(s.shadowDir(), fmt.Sprintf("peer-%x", fnvSum(key)))
	// The UI stretches a rekordbox export's low overview by its Contents/ path
	// (scOverviewScale): a copy of such a track keeps it, so it draws as it does there.
	if strings.Contains(p.Net, "/Contents/") {
		dir = filepath.Join(dir, "Contents")
	}
	local := filepath.Join(dir, name)
	s.shadowFetchForStreamed(key, p.Key, p.PerfGen, p.StreamURI, p.StreamURI != "" || p.Service != "", func(ctx context.Context, cp *shadowCopy) (string, error) {
		// Fail-closed: fetch and validate generation-matched analysis BEFORE
		// downloading or publishing audio, sharing one bounded deadline across
		// both EXPF and native format fetches.
		perfURL := strings.Replace(audioURL, "/audio?", "/perf?", 1)
		analysisCtx, analysisCancel := context.WithDeadline(ctx, cp.analysisDeadline)
		pair, err := s.peerAnalysisPair(analysisCtx, perfURL, p)
		analysisCancel()
		if err != nil {
			if errors.Is(err, errAnalysisUnavailable) && pair.noFill != "" && pair.noFill != "not a player" {
				log.Printf("stream-sync: shadow: copy %s %q native analysis unavailable (%s)", key, name, pair.noFill)
			}
			return "", err
		}
		local := s.shadowCopyForBPM(ctx, key, local, pair.expf)
		req, _ := http.NewRequestWithContext(ctx, "GET", audioURL, nil)
		resp, err := peerFileClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return "", fmt.Errorf("peer audio: %s: %w", resp.Status, errShadowUnavailable)
		}
		cp.total.Store(max(0, resp.ContentLength)) // -1: the peer did not say
		if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
			return "", err
		}
		f, err := os.CreateTemp(filepath.Dir(local), ".fetch-*")
		if err != nil {
			return "", err
		}
		defer os.Remove(f.Name())
		err = copyShadowAudio(io.MultiWriter(f, countWriter{&cp.done}), resp, 1<<30)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return "", err
		}
		// The source's cover in the copy's tags, before Engine first sees the copy.
		embedPeerCover(ctx, f.Name(), filepath.Ext(local), strings.Replace(audioURL, "/audio?", "/art?", 1))
		// Install validated sidecars before exposing local so Engine can never
		// observe a published audio path without playable analysis on disk.
		if err := installShadowSidecars(ctx, local, perfURL, pair); err != nil {
			return "", err
		}
		_ = os.Remove(local + ".perf.regrid")
		_ = os.Remove(local + ".perf.regrid.run")
		if err := os.Rename(f.Name(), local); err != nil {
			removeShadowSidecars(local)
			return "", err
		}
		gotGen := pair.gen
		if gotGen == "" {
			gotGen = p.PerfGen
		}
		s.shadowCopyGen(key, gotGen)
		if pair.gridGen != "" {
			s.shadowCopyGridGen(key, pair.gridGen)
		} else if p.GridGen != "" {
			s.shadowCopyGridGen(key, p.GridGen)
		} else if gg := perfGridGen(pair.expf); gg != "" {
			s.shadowCopyGridGen(key, gg)
		}
		noFill := pair.noFill
		if noFill != "" {
			noFill = " (" + noFill + ")"
		}
		log.Printf("stream-sync: shadow: copy %s %q analysis replay=%t fill=%t%s", key, name, pair.expf != nil, pair.noFill == "", noFill)
		return local, nil
	})
}

// embedPeerCover puts the cover the peer shows for its track into the tags of the copy at path,
// when the copy has none: Engine shows a local file's cover from its tags, and a track whose
// cover lives in the source's library (rekordbox export, Artwork folder) reached the copy without
// one (2026-11-29). A peer without the cover, or an older one, leaves the copy as it was; so does
// a copy that is no MP3 or FLAC by both its name (ext) and its content (deemixclient.EmbedPicture).
func embedPeerCover(ctx context.Context, path, ext, artURL string) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", artURL, nil)
	if err != nil {
		return
	}
	resp, err := peerFileClient.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	pic, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20+1))
	if err != nil || len(pic) == 0 || len(pic) > 8<<20 {
		return
	}
	if err = deemixclient.EmbedPicture(path, ext, pic); err != nil {
		log.Printf("stream-sync: shadow: cover not put in the copy: %v", err)
	}
}

func (s *Server) shadowCopyGen(key, gen string) {
	s.shadow.mu.Lock()
	defer s.shadow.mu.Unlock()
	if s.shadow.copyGens == nil {
		s.shadow.copyGens = map[string]string{}
	}
	s.shadow.copyGens[key] = gen
}

func (s *Server) shadowCopyGridGen(key, gen string) {
	s.shadow.mu.Lock()
	defer s.shadow.mu.Unlock()
	if s.shadow.copyGridGens == nil {
		s.shadow.copyGridGens = map[string]string{}
	}
	s.shadow.copyGridGens[key] = gen
}

const shadowRegridSockPath = "/run/enginex/shadow-regrid.sock"
const shadowRegridMaxTries = 12

func sendShadowRegrid(sockPath string, trackID int64, localPath string) bool {
	if sockPath == "" || trackID <= 0 || localPath == "" {
		return false
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: sockPath, Net: "unixgram"})
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
	_, err = fmt.Fprintf(conn, "%d\t%s", trackID, localPath)
	return err == nil
}

// shadowRefreshPeerGrid updates a cached shadow copy's sidecars in place when
// the source's beat grid changes, writes <local>.perf.regrid for Engine's
// in-place AnalysisQueue replay hook, and notifies the 5.3.0-only native hook
// socket with "<trackId>\t<local>" (zero QML analyzer calls).
// Called with sh.mu held.
func (s *Server) shadowRefreshPeerGrid(key string, p peerDeck, local string) {
	sh := s.shadow
	if sh.copyGridBusy == nil {
		sh.copyGridBusy = map[string]bool{}
	}
	if sh.copyGridRetry == nil {
		sh.copyGridRetry = map[string]time.Time{}
	}
	if sh.copyGridBusy[key] || time.Now().Before(sh.copyGridRetry[key]) {
		return
	}
	port := sh.peerPort
	if port == 0 {
		port = 8080
	}
	perfURL := fmt.Sprintf("http://%s/peer/decks/%d/perf?key=%s", net.JoinHostPort(p.ip, strconv.Itoa(port)), p.Deck, url.QueryEscape(p.Key))
	gen := p.GridGen
	sock := sh.regridSockPath
	cachedID := sh.copyTrackIDs[local]
	sh.copyGridBusy[key] = true
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		pair, err := fetchShadowAnalysisPair(ctx, perfURL)
		if err != nil || !validPerf(pair.expf) {
			sh.mu.Lock()
			delete(sh.copyGridBusy, key)
			sh.copyGridRetry[key] = time.Now().Add(time.Second)
			sh.mu.Unlock()
			return
		}
		if err := savePerf(local, pair.expf); err != nil {
			sh.mu.Lock()
			delete(sh.copyGridBusy, key)
			sh.copyGridRetry[key] = time.Now().Add(time.Second)
			sh.mu.Unlock()
			return
		}
		if pair.native != nil {
			if err := writeShadowAnalysis(local, pair.native); err != nil {
				sh.mu.Lock()
				delete(sh.copyGridBusy, key)
				sh.copyGridRetry[key] = time.Now().Add(time.Second)
				sh.mu.Unlock()
				return
			}
		}
		marker := local + ".perf.regrid"
		if os.WriteFile(marker+".tmp", []byte(gen), 0o644) != nil || os.Rename(marker+".tmp", marker) != nil {
			_ = os.Remove(marker + ".tmp")
			sh.mu.Lock()
			delete(sh.copyGridBusy, key)
			sh.copyGridRetry[key] = time.Now().Add(time.Second)
			sh.mu.Unlock()
			return
		}
		id := cachedID
		if id <= 0 {
			id = s.copyTrackID(ctx, local)
		}
		sent := id > 0 && sendShadowRegrid(sock, id, local)
		sh.dbg.event("regrid", map[string]any{"deck": p.Deck, "gen": gen, "id": id, "sent": sent})
		gotPerfGen := pair.gen
		if gotPerfGen == "" {
			gotPerfGen = p.PerfGen
		}
		sh.mu.Lock()
		delete(sh.copyGridBusy, key)
		delete(sh.copyGridRetry, key)
		if sh.files[key] == local {
			if sh.copyGridGens == nil {
				sh.copyGridGens = map[string]string{}
			}
			sh.copyGridGens[key] = gen
			if gotPerfGen != "" {
				if sh.copyGens == nil {
					sh.copyGens = map[string]string{}
				}
				sh.copyGens[key] = gotPerfGen
			}
			if id > 0 {
				if sh.copyTrackIDs == nil {
					sh.copyTrackIDs = map[string]int64{}
				}
				sh.copyTrackIDs[local] = id
			}
			if sent {
				delete(sh.copyGridPending, key)
				delete(sh.copyGridNotifyRetry, key)
				delete(sh.copyGridTries, key)
			} else {
				if sh.copyGridPending == nil {
					sh.copyGridPending = map[string]string{}
				}
				if sh.copyGridNotifyRetry == nil {
					sh.copyGridNotifyRetry = map[string]time.Time{}
				}
				if sh.copyGridTries == nil {
					sh.copyGridTries = map[string]int{}
				}
				sh.copyGridPending[key] = gen
				sh.copyGridTries[key] = 0
				sh.copyGridNotifyRetry[key] = time.Now().Add(350 * time.Millisecond)
			}
			sh.bump()
		}
		sh.mu.Unlock()
	}()
}

// shadowNotifyPendingRegrid retries resolving the copy's m.db Track.id and
// notifying the 5.3.0 native regrid socket if m.db had not yet committed the
// row (or the socket was not ready) when shadowRefreshPeerGrid ran. Bounded by
// shadowRegridMaxTries so non-5.3.0 builds without the socket do 0 ongoing work.
// Called with sh.mu held.
func (s *Server) shadowNotifyPendingRegrid(key, local string) {
	sh := s.shadow
	if sh.copyTrackIDBusy == nil {
		sh.copyTrackIDBusy = map[string]bool{}
	}
	if sh.copyGridNotifyRetry == nil {
		sh.copyGridNotifyRetry = map[string]time.Time{}
	}
	if sh.copyGridTries == nil {
		sh.copyGridTries = map[string]int{}
	}
	if sh.copyTrackIDBusy[local] || time.Now().Before(sh.copyGridNotifyRetry[key]) {
		return
	}
	if sh.copyGridTries[key] >= shadowRegridMaxTries {
		delete(sh.copyGridPending, key)
		delete(sh.copyGridNotifyRetry, key)
		delete(sh.copyGridTries, key)
		return
	}
	gen := sh.copyGridPending[key]
	cachedID := sh.copyTrackIDs[local]
	sock := sh.regridSockPath
	sh.copyTrackIDBusy[local] = true
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, err := os.Stat(local + ".perf.regrid"); os.IsNotExist(err) {
			sh.mu.Lock()
			delete(sh.copyTrackIDBusy, local)
			if sh.copyGridPending[key] == gen {
				delete(sh.copyGridPending, key)
				delete(sh.copyGridNotifyRetry, key)
				delete(sh.copyGridTries, key)
			}
			sh.mu.Unlock()
			return
		}
		id := cachedID
		if id <= 0 {
			id = s.copyTrackID(ctx, local)
		}
		sent := id > 0 && sendShadowRegrid(sock, id, local)
		sh.mu.Lock()
		delete(sh.copyTrackIDBusy, local)
		if id > 0 {
			if sh.copyTrackIDs == nil {
				sh.copyTrackIDs = map[string]int64{}
			}
			sh.copyTrackIDs[local] = id
		}
		if sh.copyGridPending[key] == gen {
			if sent {
				delete(sh.copyGridPending, key)
				delete(sh.copyGridNotifyRetry, key)
				delete(sh.copyGridTries, key)
			} else {
				sh.copyGridTries[key]++
				sh.copyGridNotifyRetry[key] = time.Now().Add(500 * time.Millisecond)
			}
		}
		sh.mu.Unlock()
	}()
}

// Refresh a cached shadow audio path's analysis without downloading the audio
// again. Engine keeps analysis by path, so the edited generation gets a new
// sidecar path and is loaded as a new copy.
func (s *Server) shadowRefreshPeerPerf(key string, p peerDeck, old string) {
	port := s.shadow.peerPort
	if port == 0 {
		port = 8080
	}
	perfURL := fmt.Sprintf("http://%s/peer/decks/%d/perf?key=%s", net.JoinHostPort(p.ip, strconv.Itoa(port)), p.Deck, url.QueryEscape(p.Key))
	dir := filepath.Join(s.shadowDir(), fmt.Sprintf("peer-%x", fnvSum(key+" "+p.PerfGen)))
	if filepath.Base(filepath.Dir(old)) == "Contents" {
		dir = filepath.Join(dir, "Contents")
	}
	local := filepath.Join(dir, filepath.Base(old))
	gen := p.PerfGen
	s.shadowFetchFor(key, p.Key, p.PerfGen, "", func(ctx context.Context, cp *shadowCopy) (string, error) {
		analysisCtx, analysisCancel := context.WithDeadline(ctx, cp.analysisDeadline)
		pair, err := fetchShadowAnalysisPair(analysisCtx, perfURL)
		analysisCancel()
		if err != nil {
			return "", err
		}
		if pair.gen != "" {
			gen = pair.gen
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		if err := installShadowSidecars(ctx, local, perfURL, pair); err != nil {
			return "", err
		}
		if local != old {
			_ = os.Remove(local)
			if err := os.Link(old, local); err != nil {
				removeShadowSidecars(local)
				return "", err
			}
		}
		s.shadowCopyGen(key, gen)
		if local != old {
			_ = os.Remove(old)
			removeShadowSidecars(old)
		}
		for d := filepath.Dir(old); d != s.shadowDir() && strings.HasPrefix(d, s.shadowDir()); d = filepath.Dir(d) {
			_ = os.Remove(d)
		}
		return local, nil
	})
}

// shadowCopyForBPM is where the copy goes. Engine analyses a copy once and keeps its row
// for the path, so a copy the source now gives another BPM (an older build's replay, a
// row the source analysed again) would keep the old one: it goes under a path of its
// own and is analysed afresh (LEFT, 2026-11-20: Fons et Origo's copy kept 130.0 from
// before, its source shows 129.00).
func (s *Server) shadowCopyForBPM(ctx context.Context, key, local string, perf []byte) string {
	bpm, ok := expfBPM(perf)
	if !ok {
		return local
	}
	had, ok := s.copyRowBPM(ctx, local)
	if !ok || math.Abs(had-bpm) < 0.005 {
		return local
	}
	dir := filepath.Join(s.shadowDir(), fmt.Sprintf("peer-%x", fnvSum(key+" bpm "+strconv.FormatFloat(bpm, 'f', 2, 64))))
	if filepath.Base(filepath.Dir(local)) == "Contents" {
		dir = filepath.Join(dir, "Contents")
	}
	return filepath.Join(dir, filepath.Base(local))
}

// copyRowBPM is the BPM this player's library has for the copy at local, read-only.
func (s *Server) copyRowBPM(ctx context.Context, local string) (float64, bool) {
	lib := engineLibrary(local, s.shadow.dataRoot, s.shadow.mediaRoot)
	rel, err := filepath.Rel(lib, local)
	if err != nil {
		return 0, false
	}
	mdb := filepath.Join(lib, "Database2", "m.db")
	if _, err := os.Stat(mdb); err != nil {
		return 0, false
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: mdb}).String()+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(500)")
	if err != nil {
		return 0, false
	}
	defer db.Close()
	var bpm sql.NullFloat64
	if db.QueryRowContext(ctx, `SELECT bpmAnalyzed FROM Track WHERE path = ? AND isAnalyzed = 1 ORDER BY id DESC LIMIT 1`, filepath.ToSlash(rel)).Scan(&bpm) != nil || !bpm.Valid {
		return 0, false
	}
	return bpm.Float64, true
}

// copyTrackID is the m.db Track.id for the shadow copy at local, read-only.
func (s *Server) copyTrackID(ctx context.Context, local string) int64 {
	lib := engineLibrary(local, s.shadow.dataRoot, s.shadow.mediaRoot)
	rel, err := filepath.Rel(lib, local)
	if err != nil {
		return 0
	}
	mdb := filepath.Join(lib, "Database2", "m.db")
	if _, err := os.Stat(mdb); err != nil {
		return 0
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: mdb}).String()+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(500)")
	if err != nil {
		return 0
	}
	defer db.Close()
	var id int64
	if db.QueryRowContext(ctx, `SELECT id FROM Track WHERE path = ? ORDER BY id DESC LIMIT 1`, filepath.ToSlash(rel)).Scan(&id) != nil || id <= 0 {
		return 0
	}
	return id
}

// Bounded wait before a persistently 503 source transitions to a visible
// terminal "no analysis yet" state (retries only on a new source generation
// or deck reload). The timeout starts when waiting begins and is shared across
// both EXPF and native format fetches.
var (
	shadowPendingMaxFails = 3
	shadowPendingTimeout  = 25 * time.Second
	// A streamed track's copy waits as long as its source counts it as analysing; only the time ends that wait.
	shadowStreamPendingMaxFails = math.MaxInt
	shadowStreamPendingTimeout  = shadowStreamAnalysisWait + 15*time.Second
	// A stuck streamed copy looks at its own libraries at most this often: the source's Engine may store the row there.
	shadowStreamLibsEvery = 5 * time.Second
)

// shadowCopy is one track's copy on its way to this player: how far it is, and
// after a failure why it failed and when it is tried again.
type shadowCopy struct {
	done, total      atomic.Int64 // bytes; total 0: the source did not say
	fails            int
	pendingFails     int
	pendingSince     time.Time
	analysisDeadline time.Time
	retry            time.Time // no new attempt before this
	err              string    // the last failure, by kind: never the error's text, which can hold addresses
	terminal         bool      // true once pending timed out or analysis unavailable; cleared on new gen/key
	sourceKey        string
	sourceGen        string
	libsID           string    // a streamed copy: its own libraries' identities when the attempt began
	libsAt           time.Time // when libsID was last compared
}

var errShadowUnavailable = errors.New("the source does not have the track")

// errPerfPending: the source is still reading the track's analysis.
var errPerfPending = errors.New("the source's analysis is not ready")

// errAnalysisUnavailable: the source cannot supply validated playable analysis;
// copies wait and report this rather than falling back to Engine's OfflineAnalyzer.
var errAnalysisUnavailable = errors.New("the source has no playable analysis")

type countWriter struct{ n *atomic.Int64 }

func (w countWriter) Write(p []byte) (int, error) {
	w.n.Add(int64(len(p)))
	return len(p), nil
}

// copyShown is what the QML shows of a copy (sh.mu held): how far it is, 0 while
// the length is not known, or the failure it is retried after. The failure stays
// until bytes of the next attempt arrive, so the line does not blink.
func (sh *shadowState) copyShown(key string) (float64, string) {
	c := sh.copies[key]
	if c == nil {
		return 0, ""
	}
	done, total := c.done.Load(), c.total.Load()
	if done <= 0 {
		return 0, c.err
	}
	if total <= 0 {
		return 0, ""
	}
	return min(1, max(0.01, math.Round(float64(done)/float64(total)*100)/100)), ""
}

func (s *Server) shadowFetch(key string, fetch func(context.Context, *shadowCopy) (string, error)) {
	s.shadowFetchFor(key, "", "", "", fetch)
}

// streamLookupAt is setStreamLookup's answer for one track and when it was taken.
type streamLookupAt struct {
	sig   shadowDeckPerfSig
	found bool
	at    time.Time
}

// cachedStreamLookup is setStreamLookup at most once a second per track: every 120 ms deck post reaches it through
// perfGen, and a listing of /media plus a stat of each library costs on every post (review, 2026-11-29).
func (s *Server) cachedStreamLookup(sig *shadowDeckPerfSig, uri string) bool {
	sh := s.shadow
	sh.streamLookupMu.Lock()
	defer sh.streamLookupMu.Unlock()
	c, ok := sh.streamLookup[uri]
	if !ok || time.Since(c.at) >= time.Second {
		c = streamLookupAt{at: time.Now()}
		c.found = setStreamLookup(&c.sig, sh.dataRoot, sh.mediaRoot, uri)
		if len(sh.streamLookup) >= 8 || sh.streamLookup == nil {
			sh.streamLookup = map[string]streamLookupAt{}
		}
		sh.streamLookup[uri] = c
	}
	sig.uri, sig.uriSTMPath, sig.uriSTMID = c.sig.uri, c.sig.uriSTMPath, c.sig.uriSTMID
	sig.uriLibPaths, sig.uriLibIDs = c.sig.uriLibPaths, c.sig.uriLibIDs
	return c.found
}

// streamLibsID names the identities of every library that may hold streamURI's row (stat only).
func (s *Server) streamLibsID(streamURI string) string {
	var sig shadowDeckPerfSig
	setStreamLookup(&sig, s.shadow.dataRoot, s.shadow.mediaRoot, streamURI)
	return fmt.Sprint(sig.uriSTMID, sig.uriLibIDs)
}

// shadowFetchFor runs fetch for one copy. streamURI is set for a streamed track's first load: it waits as long as the
// source counts the track as analysing, and a copy that stopped waiting tries again once one of its own libraries
// changes (the source's Engine stores the row on this deck's stick when that stick is its library over Link).
func (s *Server) shadowFetchFor(key, sourceKey, sourceGen, streamURI string, fetch func(context.Context, *shadowCopy) (string, error)) {
	s.shadowFetchForStreamed(key, sourceKey, sourceGen, streamURI, streamURI != "", fetch)
}

func (s *Server) shadowFetchForStreamed(key, sourceKey, sourceGen, streamURI string, streamed bool, fetch func(context.Context, *shadowCopy) (string, error)) {
	s.shadow.fetchCalls.Add(1)
	sh := s.shadow
	c := sh.copies[key]
	if sh.busy[key] {
		return
	}
	if c != nil && c.terminal {
		newGen := sourceGen != "" && sourceGen != c.sourceGen
		newLoad := sourceKey != "" && c.sourceKey != "" && sourceKey != c.sourceKey
		newRow := false
		if streamURI != "" && !newGen && !newLoad && time.Since(c.libsAt) >= shadowStreamLibsEvery {
			c.libsAt = time.Now()
			newRow = s.streamLibsID(streamURI) != c.libsID
		}
		if !newGen && !newLoad && !newRow {
			return
		}
		c.terminal = false
		c.pendingFails = 0
		c.pendingSince = time.Time{}
		c.retry = time.Time{}
		c.err = ""
	}
	// A copy that failed is not asked for again on every compose (8 a second).
	if c != nil && time.Now().Before(c.retry) {
		return
	}
	if c == nil {
		c = &shadowCopy{}
		sh.copies[key] = c
	}
	if c.pendingSince.IsZero() {
		c.pendingSince = time.Now()
	}
	waitFor, maxFails := shadowPendingTimeout, shadowPendingMaxFails
	if streamed {
		waitFor, maxFails = shadowStreamPendingTimeout, shadowStreamPendingMaxFails
	}
	deadline := c.pendingSince.Add(waitFor)
	if c.pendingFails > 0 && !time.Now().Before(deadline) {
		// libsID stays the last attempt's: this call did not look for the row, so a row that landed during the last
		// backoff still reads as a change and wakes the copy (review 2026-11-29).
		c.err = "no analysis yet"
		c.terminal = true
		return
	}
	if streamURI != "" {
		c.libsID, c.libsAt = s.streamLibsID(streamURI), time.Now()
	}
	c.analysisDeadline = deadline
	c.sourceKey, c.sourceGen = sourceKey, sourceGen
	c.done.Store(0)
	c.total.Store(0)
	sh.busy[key] = true
	s.shadowCleanCopies(key)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), sh.copyTimeout)
		defer cancel()
		path, err := fetch(ctx, c)
		sh.mu.Lock()
		defer sh.mu.Unlock()
		delete(sh.busy, key)
		for k := range sh.copies {
			if k != key && !sh.busy[k] && time.Since(sh.used[k]) > 2*time.Minute {
				delete(sh.copies, k)
			}
		}
		if err != nil {
			var timeout net.Error
			switch {
			case errors.Is(err, errPerfPending):
				c.pendingFails++
				if c.pendingFails >= maxFails || !time.Now().Before(c.pendingSince.Add(waitFor)) {
					c.err = "no analysis yet"
					c.terminal = true
				} else {
					c.err = "" // transient initial wait while source finishes analysis
				}
			case errors.Is(err, errAnalysisUnavailable):
				c.pendingFails = 0
				c.pendingSince = time.Time{}
				c.err = "no analysis"
				c.terminal = true
			case errors.Is(err, errShadowUnavailable):
				c.pendingFails = 0
				c.pendingSince = time.Time{}
				c.err = "unavailable"
			case ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()): // ctx: a read cut off by the deadline fails with another error
				c.pendingFails = 0
				c.pendingSince = time.Time{}
				c.err = "timeout"
			case c.done.Load() > 0:
				c.pendingFails = 0
				c.pendingSince = time.Time{}
				c.err = "interrupted"
			default:
				c.pendingFails = 0
				c.pendingSince = time.Time{}
				c.err = "failed"
			}
			c.fails++
			if !c.terminal {
				c.retry = time.Now().Add(min(sh.copyRetry<<min(c.fails-1, 4), 15*sh.copyRetry))
			}
			c.done.Store(0)
			fmt.Fprintf(os.Stderr, "stream-sync: shadow deck copy %s: %v\n", key, err)
			return
		}
		delete(sh.copies, key)
		sh.files[key] = path
		s.shadowCleanCopies(key)
	}()
}

// Called with sh.mu held, before a download too: ENOSPC must not prevent cleanup.
func (s *Server) shadowCleanCopies(keep string) {
	sh := s.shadow
	// Keep copies wanted in the last 2 minutes and those still being fetched.
	for k, f := range sh.files {
		if k != keep && !sh.busy[k] && time.Since(sh.used[k]) > 2*time.Minute {
			os.Remove(f)
			os.Remove(f + ".perf")
			os.Remove(f + ".perf.rgb")
			os.Remove(f + ".perf.regrid")
			os.Remove(f + ".perf.regrid.run")
			os.Remove(f + ".analysis")
			for dir := filepath.Dir(f); dir != s.shadowDir() && strings.HasPrefix(dir, s.shadowDir()); dir = filepath.Dir(dir) {
				os.Remove(dir) // the copy's own directories, once empty
			}
			delete(sh.files, k)
			delete(sh.used, k)
			delete(sh.copyGens, k)
			delete(sh.copyGridGens, k)
			delete(sh.copyGridPending, k)
			delete(sh.copyGridNotifyRetry, k)
			delete(sh.copyGridTries, k)
			delete(sh.copyGridRetry, k)
			delete(sh.copyTrackIDs, f)
		}
	}
}

// shadowWake starts the beacon and peer polling while a shadow deck is in use;
// they stop 10 s after the last poll.
func (s *Server) shadowWake() {
	sh := s.shadow
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.polled = time.Now()
	if sh.running {
		return
	}
	// Retain older caches for an explicit rollback; starting display discovery
	// must not delete files from an earlier mode.
	sh.running = true
	sh.pausedFollow.Store(runningFeatureOn("shadow-paused-follow"))
	go s.shadowLoop()
}

func (s *Server) shadowLoop() {
	sh := s.shadow
	var conn *net.UDPConn
	if sh.beacon {
		conn = shadowBeacon()
	}
	if conn != nil {
		sh.mu.Lock()
		sh.conn = conn
		sh.mu.Unlock()
		defer func() {
			sh.mu.Lock()
			sh.conn = nil
			sh.mu.Unlock()
			conn.Close()
		}()
		go func() {
			b := make([]byte, 64<<10)
			for {
				n, addr, err := conn.ReadFromUDP(b)
				if err != nil {
					return
				}
				if !isLocalIP(addr.IP) {
					sh.handleUDP(conn, b[:n], addr, time.Now())
				}
			}
		}()
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for i := 0; ; i++ {
		select {
		case <-s.closed:
			sh.mu.Lock()
			sh.running = false
			ips, port := slices.Collect(maps.Keys(sh.peers)), cmp.Or(sh.pushPort, shadowBeaconPort)
			sh.mu.Unlock()
			if conn != nil {
				// Goodbye (no decks): the other player unloads its shadow decks at once.
				bye := []byte(shadowDecksMagic + "[]")
				conn.WriteToUDP(bye, &net.UDPAddr{IP: net.IPv4bcast, Port: port})
				for _, ip := range ips {
					conn.WriteToUDP(bye, &net.UDPAddr{IP: net.ParseIP(ip), Port: port})
				}
			}
			return
		case <-tick.C:
		}
		sh.mu.Lock()
		if time.Since(sh.polled) > 10*time.Second {
			sh.running = false
			sh.mu.Unlock()
			s.releaseShadowMemory()
			return
		}
		askPlayers := sh.lineAsking(time.Now())
		sh.mu.Unlock()
		if conn != nil {
			if i%8 == 0 {
				shadowSendBeacons(conn)
				if sh.askConsole.Load() {
					shadowSendAsk(conn)
				}
				if askPlayers {
					shadowSendAskPlayers(conn) // a console with a channel on Line: a player in the Stock layout with Share Decks answers
				}
			}
			now := time.Now()
			sh.mu.Lock()
			port := cmp.Or(sh.pushPort, shadowBeaconPort)
			var pingPeers []*udpEchoPeer
			for ip, seen := range sh.peers {
				if now.Sub(seen) >= shadowPeerSeenTimeout {
					continue
				}
				p := sh.ensureEchoPeerLocked(ip)
				samples, _, _ := unpackUDPRTT(p.rttState.Load())
				if i%8 == 0 || (samples < shadowUDPPingWarmupMax && int(p.pingTries.Load()) < shadowUDPPingWarmupMax) {
					pingPeers = append(pingPeers, p)
				}
			}
			sh.mu.Unlock()
			for _, p := range pingPeers {
				sh.sendUDPPingPeer(conn, p, port, time.Now())
			}
		}
		s.shadowPollPeers()
	}
}

// shadowSendBeacons sends the discovery beacon on the default route and from
// each broadcast-capable IPv4 interface (so eth0 is always discovered even when
// the default route is on wlan0).
func shadowSendBeacons(conn *net.UDPConn) {
	shadowBroadcast(conn, []byte("EngineX-shadow 1"), shadowBeaconPort)
}

// shadowBroadcast sends msg to port on the default route and on each broadcast-capable IPv4 interface.
func shadowBroadcast(conn *net.UDPConn, msg []byte, port int) {
	conn.WriteToUDP(msg, &net.UDPAddr{IP: net.IPv4bcast, Port: port})
	ifs, _ := net.Interfaces()
	for _, ifi := range ifs {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagBroadcast == 0 || ifi.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifi.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipn.IP.To4()
			mask := ipn.Mask
			if ip4 == nil || len(mask) != 4 {
				continue
			}
			bcast := net.IPv4(ip4[0]|^mask[0], ip4[1]|^mask[1], ip4[2]|^mask[2], ip4[3]|^mask[3])
			lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
				c.Control(func(fd uintptr) {
					_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1)
				})
				return nil
			}}
			if pc, err := lc.ListenPacket(context.Background(), "udp4", net.JoinHostPort(ip4.String(), "0")); err == nil {
				_, _ = pc.WriteTo(msg, &net.UDPAddr{IP: bcast, Port: port})
				pc.Close()
			}
		}
	}
}

// receive takes a datagram on the beacon port: a beacon or a peer's decks.
func (sh *shadowState) receive(b []byte, ip string, now time.Time) {
	_, _ = sh.receiveWithEcho(b, ip, now)
}

func (sh *shadowState) receiveWithEcho(b []byte, ip string, now time.Time) (coldPeer *udpEchoPeer, port int) {
	var decks []deckState
	beacon := string(b) == "EngineX-shadow 1"
	if !beacon {
		rest, ok := bytes.CutPrefix(b, []byte(shadowDecksMagic))
		if !ok || json.Unmarshal(rest, &decks) != nil {
			return nil, 0
		}
		if console, _ := splitConsole(decks); len(console) > 0 {
			return nil, 0 // a console's decks come by the pull of a player that asked, never as a peer's
		}
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.peers[ip] = now
	p := sh.ensureEchoPeerLocked(ip)
	if !beacon {
		sh.takePeer(ip, decks, now)
	}
	if p != nil && p.rttState.Load() == 0 && p.pingTries.Load() == 0 {
		return p, cmp.Or(sh.pushPort, shadowBeaconPort)
	}
	return nil, 0
}

func shadowBeacon() *net.UDPConn {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1)
			if serr == nil {
				serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
			}
		})
		return serr
	}}
	pc, err := lc.ListenPacket(context.Background(), "udp4", ":"+strconv.Itoa(shadowBeaconPort))
	if err != nil {
		fmt.Fprintf(os.Stderr, "stream-sync: shadow deck beacon: %v\n", err)
		return nil
	}
	return pc.(*net.UDPConn)
}

func isLocalIP(ip net.IP) bool {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return ip.IsLoopback()
}

// Peer requests go to the peer and nowhere else: its answer is used as it is, a redirect is not
// followed. peerFileClient has no timeout of its own: copies are bounded by their context.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

var (
	peerClient     = &http.Client{Timeout: 400 * time.Millisecond, CheckRedirect: noRedirect}
	peerFileClient = &http.Client{CheckRedirect: noRedirect}
)

const (
	shadowPeerDeckTimeout = 4 * time.Second // drop peer decks after 4s without updates (HTTP polls every 250ms, UDP beacons every 2s)
	shadowPeerSeenTimeout = 6 * time.Second // drop peer IP from poll/push list after 6s without UDP or HTTP contact
)

// prunePeers drops peers and their decks that have not sent an update within
// the timeout, waking any long polls if a peer deck was removed.
// Called with sh.mu held.
func (sh *shadowState) prunePeers(now time.Time) {
	changed := false
	for slot, p := range sh.peerDecks {
		if now.Sub(p.at) >= shadowPeerDeckTimeout {
			delete(sh.peerDecks, slot)
			changed = true
		}
	}
	for n, p := range sh.consoleDecks {
		if now.Sub(p.at) >= shadowPeerDeckTimeout {
			delete(sh.consoleDecks, n)
			changed = true
		}
	}
	if len(sh.consoleDecks) == 0 {
		sh.consoleIP = ""
	}
	var dropped map[string]bool
	for ip, seen := range sh.peers {
		if now.Sub(seen) >= shadowPeerSeenTimeout {
			delete(sh.peers, ip)
			delete(sh.peerSeq, ip)
			delete(sh.peerClock, ip)
			delete(sh.peerTaken, ip)
			if dropped == nil {
				dropped = map[string]bool{}
			}
			dropped[ip] = true
		}
	}
	for id, taken := range sh.peerTaken {
		if now.Sub(taken) >= shadowPeerSeenTimeout {
			delete(sh.peerTaken, id)
			delete(sh.peerSeq, id)
			delete(sh.peerClock, id)
		}
	}
	sh.pruneEchoPeersLocked(now, dropped)
	if changed {
		sh.ver++
		close(sh.notify)
		sh.notify = make(chan struct{})
	}
}

// shadowPollPeers reads the other EngineX players' decks.
func (s *Server) shadowPollPeers() {
	sh := s.shadow
	now := time.Now()
	sh.mu.Lock()
	sh.prunePeers(now)
	var ips []string
	for ip, seen := range sh.peers {
		if now.Sub(seen) < shadowPeerSeenTimeout {
			ips = append(ips, ip)
		}
	}
	port := sh.peerPort
	line := sh.lineAsking(now) // a console with a channel on Line: a pull a player with Share Decks answers, which an older unit ignores
	sh.mu.Unlock()
	if port == 0 {
		port = 8080
	}
	ask := sh.askConsole.Load() // the row Show Console: this pull is also an ask, which an older unit ignores
	for _, ip := range ips {
		u := "http://" + net.JoinHostPort(ip, strconv.Itoa(port)) + "/peer/decks"
		if ask {
			u += "?console=1"
		} else if line {
			u += "?line=1"
		}
		resp, err := peerClient.Get(u)
		if err != nil {
			continue
		}
		var body struct{ Decks []deckState }
		err = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body)
		resp.Body.Close()
		if err != nil {
			continue
		}
		now = time.Now()
		sh.mu.Lock()
		sh.peers[ip] = now
		sh.ensureEchoPeerLocked(ip)
		if console, others := splitConsole(body.Decks); len(console) > 0 {
			if ask {
				sh.takeConsole(ip, console, now)
			}
			sh.takePeer(ip, others, now)
		} else {
			sh.takePeer(ip, body.Decks, now)
		}
		sh.mu.Unlock()
	}
}
