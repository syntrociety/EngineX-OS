// Package prolink provides passive Pro DJ Link discovery/status and read-only
// access to players' media (nfs.go). It does not impersonate a CDJ or write to Rekordbox.
package prolink

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/rekordbox"
)

const magic = "Qspt1WmJOL"

// DeviceTimeout is the silence interval after which a player or rekordbox leaves the link.
const DeviceTimeout = 10 * time.Second

type BeatGridPoint struct {
	Beat   uint16  `json:"beat"`
	BPM    float64 `json:"bpm"`
	TimeMS uint32  `json:"time_ms"`
}

type Device struct {
	Address                  string `json:"address"`
	Name                     string `json:"name"`
	Number                   byte   `json:"number"`
	PacketType               byte   `json:"packet_type"`
	TrackID                  uint32 `json:"track_id,omitempty"`
	SourcePlayer, SourceSlot byte
	LastSeen                 time.Time `json:"last_seen"`
	BPM                      float64   `json:"bpm,omitempty"`
	Pitch                    float64   `json:"pitch,omitempty"`
	EffectiveBPM             float64   `json:"effective_bpm,omitempty"`
	Beat                     uint32    `json:"beat,omitempty"`
	BeatInBar                byte      `json:"beat_in_bar,omitempty"`
	PlayPositionMS           uint32    `json:"play_position_ms,omitempty"`
	PrecisePosition          bool      `json:"precise_position,omitempty"`
	lastPrecise              time.Time
	Playing                  bool            `json:"playing,omitempty"`
	OnAir                    bool            `json:"on_air,omitempty"`
	Master                   bool            `json:"master,omitempty"`
	Sync                     bool            `json:"sync,omitempty"`
	BPMSync                  bool            `json:"bpm_sync,omitempty"`
	MasterHandoff            byte            `json:"master_handoff,omitempty"`
	PlayState1               byte            `json:"play_state_1,omitempty"`
	BeatPhase                float64         `json:"beat_phase,omitempty"`
	Title                    string          `json:"title,omitempty"`
	Artist                   string          `json:"artist,omitempty"`
	DurationMS               uint32          `json:"duration_ms,omitempty"`
	Waveform                 [][3]byte       `json:"waveform,omitempty"`
	Beats                    []BeatGridPoint `json:"beats,omitempty"`
	fullBeats                []rekordbox.Beat
}

func phaseFromGrid(pos float64, count int, timeAt func(int) uint32, bpmAt func(int) float64) (float64, bool) {
	if count < 2 {
		return 0, false
	}
	t0 := float64(timeAt(0))
	tLast := float64(timeAt(count - 1))
	wrap := func(delta, step float64) (float64, bool) {
		if step <= 0 {
			return 0, false
		}
		p := math.Mod(delta, step) / step
		if p < 0 {
			p += 1.0
		}
		if p >= 1.0 {
			p = 0
		}
		return p, true
	}
	if pos < t0 {
		step := float64(timeAt(1)) - t0
		if b0 := bpmAt(0); b0 > 0 && (step <= 0 || step > 1.8*(60000.0/b0)) {
			step = 60000.0 / b0
		}
		return wrap(pos-t0, step)
	}
	if pos >= tLast {
		step := 0.0
		if bl := bpmAt(count - 1); bl > 0 {
			step = 60000.0 / bl
		} else {
			step = tLast - float64(timeAt(count-2))
		}
		return wrap(pos-tLast, step)
	}
	i := sort.Search(count, func(idx int) bool {
		return float64(timeAt(idx)) > pos
	}) - 1
	if i < 0 {
		i = 0
	}
	left := float64(timeAt(i))
	gap := float64(timeAt(i+1)) - left
	if gap <= 0 {
		return 0, true
	}
	if bi := bpmAt(i); bi > 0 && gap > 1.8*(60000.0/bi) {
		return wrap(pos-left, 60000.0/bi)
	}
	p := (pos - left) / gap
	if p < 0 {
		return 0, true
	}
	if p >= 1.0 {
		return 0, true
	}
	return p, true
}

func deviceBeatPhase(d Device) float64 {
	pos := float64(d.PlayPositionMS)
	if len(d.fullBeats) >= 2 {
		if p, ok := phaseFromGrid(pos, len(d.fullBeats), func(i int) uint32 { return d.fullBeats[i].TimeMS }, func(i int) float64 { return d.fullBeats[i].BPM }); ok {
			return p
		}
	}
	if len(d.Beats) >= 2 {
		if p, ok := phaseFromGrid(pos, len(d.Beats), func(i int) uint32 { return d.Beats[i].TimeMS }, func(i int) float64 { return d.Beats[i].BPM }); ok {
			return p
		}
	}
	// PlayPositionMS is in un-pitched track time, so divide by un-pitched BPM first.
	bpm := d.BPM
	if bpm <= 0 {
		bpm = d.EffectiveBPM
	}
	if bpm <= 0 {
		return 0
	}
	beatMS := 60000.0 / bpm
	p := math.Mod(pos, beatMS) / beatMS
	if p < 0 {
		p += 1.0
	}
	if p >= 1.0 {
		p = 0
	}
	return p
}

type DeckSyncInfo struct {
	MasterNumber  byte    `json:"master_number"`
	BPMDelta      float64 `json:"bpm_delta"`
	PhaseOffsetMS float64 `json:"phase_offset_ms"`
	PhasePct      float64 `json:"phase_pct"`
	BeatAligned   bool    `json:"beat_aligned"`
	SameTrack     bool    `json:"same_track"`
}

// IsRekordbox reports whether d is a computer running rekordbox rather than a player or a
// mixer: it names itself so, or has one of the device numbers 16-31 computers use.
func IsRekordbox(d Device) bool {
	return strings.HasPrefix(strings.ToLower(d.Name), "rekordbox") || d.Number >= 0x10 && d.Number < 0x20
}

// ParsePacket only accepts known packet shapes on their corresponding ports.
// Packet offsets follow Deep Symmetry's DJ Link protocol analysis.
func ParsePacket(b []byte, port int, remote net.IP) (Device, error) {
	d := Device{}
	if len(b) < 0x21 || string(b[:10]) != magic {
		return d, fmt.Errorf("prolink: invalid packet header")
	}
	d.PacketType = b[10]
	if remote != nil {
		d.Address = remote.String()
	}
	nameOffset := 11
	if port == 50000 {
		nameOffset = 12
	}
	name := b[nameOffset : nameOffset+20]
	if i := bytes.IndexByte(name, 0); i >= 0 {
		name = name[:i] // C string: bytes after the NUL are buffer garbage (#36)
	}
	d.Name = strings.TrimRight(string(name), " ")
	d.LastSeen = time.Now()
	switch {
	case port == 50000 && b[10] == 0x06:
		if len(b) < 0x36 {
			return d, fmt.Errorf("prolink: truncated announcement")
		}
		d.Number = b[0x24]
	case port == 50002 && b[10] == 0x29 && len(b) > 0x21:
		// rekordbox does not always send the 0x06 keepalive; its 0x29 is how a computer shows on
		// the link. A mixer's 0x29 is not read here.
		d.Number = b[0x21]
		if !IsRekordbox(d) {
			return d, fmt.Errorf("prolink: unsupported packet type/port")
		}
		// A mixer's status layout (dysentery): flag 0x20 at 0x27 is tempo master, so
		// a deck taking master asks the computer for it instead of claiming it beside it.
		d.Master = len(b) > 0x27 && b[0x27]&0x20 != 0
	case port == 50001 && b[10] == 0x0b:
		if len(b) < 0x3c {
			return d, fmt.Errorf("prolink: truncated absolute position packet")
		}
		d.Number = b[0x21]
		trackLen := binary.BigEndian.Uint32(b[0x24:0x28])
		if trackLen > 0 && trackLen != 0xffffffff {
			d.DurationMS = uint32(min(uint64(trackLen)*1000, math.MaxInt32)) // clamp: uint32 multiply would wrap
		}
		playhead := binary.BigEndian.Uint32(b[0x28:0x2c])
		if playhead != 0xffffffff {
			d.PlayPositionMS = playhead
			d.PrecisePosition = true
			d.lastPrecise = d.LastSeen
		}
		rawPitch := int32(binary.BigEndian.Uint32(b[0x2c:0x30]))
		d.Pitch = float64(rawPitch) / 100.0
		rawBPM := binary.BigEndian.Uint32(b[0x38:0x3c])
		if rawBPM > 0 && rawBPM != 0xffffffff {
			d.EffectiveBPM = float64(rawBPM) / 10.0
			if 1+d.Pitch/100 > 0 {
				d.BPM = d.EffectiveBPM / (1 + d.Pitch/100)
			}
		}
		d.BeatPhase = deviceBeatPhase(d)
	case port == 50001 && b[10] == 0x28:
		if len(b) < 0x60 {
			return d, fmt.Errorf("prolink: truncated beat packet")
		}
		d.Number = b[0x21]
		rawPitch := binary.BigEndian.Uint32(b[0x54:0x58])
		d.Pitch = (float64(rawPitch) - float64(0x100000)) / float64(0x100000) * 100
		rawBPM := binary.BigEndian.Uint16(b[0x5a:0x5c])
		if rawBPM > 0 && rawBPM != 0xffff {
			d.BPM = float64(rawBPM) / 100.0
			d.EffectiveBPM = d.BPM * (1 + d.Pitch/100)
		}
		if b[0x5c] >= 1 && b[0x5c] <= 4 {
			d.BeatInBar = b[0x5c]
		}
		d.Playing = true
	case port == 50002 && b[10] == 0x0a:
		if len(b) < 0xcc {
			return d, fmt.Errorf("prolink: truncated player status")
		}
		d.Number = b[0x21]
		d.SourcePlayer = b[0x28]
		d.SourceSlot = b[0x29]
		d.TrackID = binary.BigEndian.Uint32(b[0x2c:])
		d.PlayState1 = b[0x7b]
		d.Playing = b[0x89]&0x40 != 0 || len(b) < 0xd4 && (b[0x7b] == 3 || b[0x7b] == 4 || b[0x7b] == 9)
		d.Master = b[0x89]&0x20 != 0
		d.Sync = b[0x89]&0x10 != 0
		d.OnAir = b[0x89]&0x08 != 0
		d.BPMSync = b[0x89]&0x02 != 0
		rawPitch := binary.BigEndian.Uint32(b[0x8c:0x90])
		d.Pitch = (float64(rawPitch) - float64(0x100000)) / float64(0x100000) * 100
		rawBPM := binary.BigEndian.Uint16(b[0x92:0x94])
		if rawBPM > 0 && rawBPM != 0xffff {
			d.BPM = float64(rawBPM) / 100.0
			d.EffectiveBPM = d.BPM * (1 + d.Pitch/100)
		}
		d.MasterHandoff = b[0x9f]
		rawBeat := binary.BigEndian.Uint32(b[0xa0:0xa4])
		if rawBeat > 0 && rawBeat != 0xffffffff {
			d.Beat = rawBeat
		}
		if b[0xa6] >= 1 && b[0xa6] <= 4 {
			d.BeatInBar = b[0xa6]
		}
		// 0xb4 is not a timestamp (0xb7 is CDJ-3000 media presence).
		if d.Beat > 0 && d.BPM > 0 {
			d.PlayPositionMS = uint32(float64(d.Beat-1) * 60000.0 / d.BPM)
		}
		d.BeatPhase = deviceBeatPhase(d)
	default:
		return d, fmt.Errorf("prolink: unsupported packet type/port")
	}
	return d, nil
}

// ExtractANLZ extracts waveform columns, beat points and duration from a Rekordbox Analysis.
func ExtractANLZ(a *rekordbox.Analysis) (waveform [][3]byte, beats []BeatGridPoint, durationMS uint32) {
	if a == nil {
		return nil, nil, 0
	}
	if len(a.Beats) > 0 {
		durationMS = a.Beats[len(a.Beats)-1].TimeMS
		n := len(a.Beats)
		if n > 512 {
			n = 512
		}
		beats = make([]BeatGridPoint, n)
		for i := 0; i < n; i++ {
			beats[i] = BeatGridPoint{
				Beat:   a.Beats[i].Number,
				BPM:    a.Beats[i].BPM,
				TimeMS: a.Beats[i].TimeMS,
			}
		}
	}

	var wave *rekordbox.Waveform
	pri := map[string]int{"PWV7": 5, "PWV5": 4, "PWV4": 3, "PWV3": 2, "PWAV": 2, "PWV2": 2}
	for i := range a.Waveforms {
		w := &a.Waveforms[i]
		if len(w.Data) > 0 && w.EntryBytes > 0 && (wave == nil || pri[w.Tag] > pri[wave.Tag]) {
			wave = w
		}
	}
	if a.DurationMS > 0 && (wave == nil || wave.Tag != "PWV7" && wave.Tag != "PWV5" && wave.Tag != "PWV3") {
		durationMS = a.DurationMS
	}
	if wave != nil && int(wave.EntryBytes) <= len(wave.Data) {
		total := len(wave.Data) / int(wave.EntryBytes)
		if total <= 256 {
			waveform = make([][3]byte, total)
			for i := 0; i < total; i++ {
				waveform[i] = enginedb.WaveRGB(*wave, i)
			}
		} else {
			const bins = 256
			waveform = make([][3]byte, bins)
			for i := 0; i < bins; i++ {
				lo := i * total / bins
				hi := (i + 1) * total / bins
				if hi <= lo {
					hi = lo + 1
				}
				var peak [3]byte
				for j := lo; j < hi && j < total; j++ {
					col := enginedb.WaveRGB(*wave, j)
					if col[0] > peak[0] {
						peak[0] = col[0]
					}
					if col[1] > peak[1] {
						peak[1] = col[1]
					}
					if col[2] > peak[2] {
						peak[2] = col[2]
					}
				}
				waveform[i] = peak
			}
		}
	}
	return waveform, beats, durationMS
}

type Snapshot struct {
	UpdatedAt    time.Time               `json:"updatedAt"`
	Devices      []Device                `json:"devices"`
	Decks        map[string]Device       `json:"decks"`
	MasterDevice *Device                 `json:"master_device,omitempty"`
	SyncStatus   map[string]DeckSyncInfo `json:"sync_status,omitempty"`
}

// ComputeDeckSync calculates cross-brand master/sync phase offset, BPM delta,
// alignment flag and same-track identification.
func ComputeDeckSync(d, master Device) DeckSyncInfo {
	effBPM := master.EffectiveBPM
	if effBPM <= 0 {
		effBPM = master.BPM
	}
	if effBPM <= 0 {
		return DeckSyncInfo{MasterNumber: master.Number}
	}
	masterBeatMS := 60000.0 / effBPM
	bpmDelta := d.EffectiveBPM - master.EffectiveBPM
	dPhase := d.BeatPhase
	if dPhase == 0 && d.PlayPositionMS > 0 {
		dPhase = deviceBeatPhase(d)
	}
	mPhase := master.BeatPhase
	if mPhase == 0 && master.PlayPositionMS > 0 {
		mPhase = deviceBeatPhase(master)
	}

	phaseOffsetMS := (dPhase - mPhase) * masterBeatMS
	for phaseOffsetMS > masterBeatMS/2 {
		phaseOffsetMS -= masterBeatMS
	}
	for phaseOffsetMS < -masterBeatMS/2 {
		phaseOffsetMS += masterBeatMS
	}
	phasePct := (phaseOffsetMS / masterBeatMS) * 100.0

	beatAligned := math.Abs(phaseOffsetMS) <= 15.0 && math.Abs(bpmDelta) <= 0.05
	sameTrack := (d.TrackID != 0 && d.TrackID == master.TrackID && d.SourcePlayer == master.SourcePlayer && d.SourceSlot == master.SourceSlot) || (d.Title != "" && d.Title == master.Title)

	return DeckSyncInfo{
		MasterNumber:  master.Number,
		BPMDelta:      bpmDelta,
		PhaseOffsetMS: phaseOffsetMS,
		PhasePct:      phasePct,
		BeatAligned:   beatAligned,
		SameTrack:     sameTrack,
	}
}

// BuildSnapshot filters active devices and populates standard decks map.
func BuildSnapshot(devices []Device) Snapshot {
	now := time.Now()
	active := make([]Device, 0, len(devices))
	var masterDev *Device
	for _, d := range devices {
		if d.LastSeen.IsZero() || now.Sub(d.LastSeen) <= DeviceTimeout {
			d.BeatPhase = deviceBeatPhase(d)
			active = append(active, d)
			if d.Master && masterDev == nil {
				dCopy := d
				masterDev = &dCopy
			}
		}
	}
	decks := make(map[string]Device)
	for _, d := range active {
		if d.Number >= 1 && d.Number <= 4 {
			decks[strconv.Itoa(int(d.Number))] = d
		}
	}
	if _, ok3 := decks["3"]; !ok3 {
		if d1, ok1 := decks["1"]; ok1 {
			decks["3"] = d1
		}
	}
	if _, ok4 := decks["4"]; !ok4 {
		if d2, ok2 := decks["2"]; ok2 {
			decks["4"] = d2
		}
	}
	var syncStatus map[string]DeckSyncInfo
	if masterDev != nil {
		syncStatus = make(map[string]DeckSyncInfo)
		for _, d := range active {
			if d.Number >= 1 && d.Number <= 4 {
				syncStatus[strconv.Itoa(int(d.Number))] = ComputeDeckSync(d, *masterDev)
			}
		}
	}
	return Snapshot{
		UpdatedAt:    now,
		Devices:      active,
		Decks:        decks,
		MasterDevice: masterDev,
		SyncStatus:   syncStatus,
	}
}

const maxDevices = 64

type cachedTrack struct {
	analysis   *rekordbox.Analysis
	title      string
	artist     string
	waveform   [][3]byte
	beats      []BeatGridPoint
	durationMS uint32
}

type Discovery struct {
	mu         sync.RWMutex
	devices    map[string]Device
	anlzRoot   string
	resolver   func(Device) (*rekordbox.Analysis, string, string)
	trackCache map[string]cachedTrack
	trackKeys  []string
	resolving  map[string]chan struct{}
	media      *MediaCache
	// ignoreLocal drops packets this machine sent itself (rb-bridge next to the
	// deck's own export would otherwise copy the deck's stick onto itself).
	ignoreLocal bool
	local       localAddrs
}

// SetIgnoreLocal makes Listen ignore packets from this machine's own addresses.
func (d *Discovery) SetIgnoreLocal(on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ignoreLocal = on
}

// localAddrs caches this machine's IPv4 addresses for ten seconds.
type localAddrs struct {
	mu   sync.Mutex
	at   time.Time
	list []net.IP
}

func (l *localAddrs) has(ip net.IP) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Since(l.at) > 10*time.Second {
		l.at, l.list = time.Now(), nil
		addrs, _ := net.InterfaceAddrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				l.list = append(l.list, n.IP)
			}
		}
	}
	for _, own := range l.list {
		if own.Equal(ip) {
			return true
		}
	}
	return false
}

// SetMediaCache reads tracks from the hosting player over the network first (#59).
func (d *Discovery) SetMediaCache(m *MediaCache) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.media = m
}

// hostIP runs with the mutex held: the address of player number n.
func (d *Discovery) hostIP(n byte) net.IP {
	var host string
	for _, dev := range d.devices {
		if dev.Number == n && dev.Address != "" && (host == "" || dev.Address < host) {
			host = dev.Address
		}
	}
	if host != "" {
		return net.ParseIP(host)
	}
	return nil
}

func NewDiscovery() *Discovery {
	return &Discovery{
		devices:    map[string]Device{},
		trackCache: map[string]cachedTrack{},
	}
}

func (d *Discovery) SetANLZRoot(root string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.anlzRoot = root
}

func (d *Discovery) SetResolver(fn func(Device) (*rekordbox.Analysis, string, string)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.resolver = fn
}

// CachedAnalysis returns the current track's immutable analysis, never resolving
// media or fetching audio. The full device identity prevents a delayed display
// request from borrowing analysis from a newly loaded track or another player.
// Callers must not modify the returned analysis.
func (d *Discovery) CachedAnalysis(dev Device) (*rekordbox.Analysis, string, string) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	current, ok := d.devices[fmt.Sprintf("%s/%d", dev.Address, dev.Number)]
	if !ok || dev.TrackID == 0 || current.TrackID != dev.TrackID || current.SourcePlayer != dev.SourcePlayer || current.SourceSlot != dev.SourceSlot {
		return nil, "", ""
	}
	host := net.ParseIP(dev.Address)
	if dev.SourcePlayer != dev.Number {
		host = d.hostIP(dev.SourcePlayer)
		if host == nil && strings.HasPrefix(strings.ToUpper(dev.Name), "XDJ-") {
			host = net.ParseIP(dev.Address)
		}
	}
	if d.media != nil {
		return d.media.CachedAnalysis(dev, host)
	}
	c := d.trackCache[fmt.Sprintf("%s:%d:%d:%d", host, dev.SourcePlayer, dev.SourceSlot, dev.TrackID)]
	return c.analysis, c.title, c.artist
}

func defaultResolveWithRoot(anlzRoot string, device Device) (*rekordbox.Analysis, string, string) {
	if anlzRoot == "" || device.TrackID == 0 {
		return nil, "", ""
	}
	var title, artist, anlzRelPath string
	pdbPaths := []string{
		filepath.Join(anlzRoot, "PIONEER", "rekordbox", "export.pdb"),
		filepath.Join(anlzRoot, ".PIONEER", "rekordbox", "export.pdb"),
		filepath.Join(anlzRoot, "rekordbox", "export.pdb"),
	}
	for _, pdbPath := range pdbPaths {
		if lib, err := rekordbox.ReadPDB(pdbPath); err == nil && lib != nil {
			for _, trk := range lib.Tracks {
				if trk.ID == device.TrackID {
					title = trk.Title
					artist = trk.Artist
					anlzRelPath = trk.AnalysisPath
					break
				}
			}
			if anlzRelPath != "" || title != "" {
				break
			}
		}
	}
	if anlzRelPath == "" {
		dbPaths := []string{
			filepath.Join(anlzRoot, "PIONEER", "rekordbox", "exportLibrary.db"),
			filepath.Join(anlzRoot, ".PIONEER", "rekordbox", "exportLibrary.db"),
			filepath.Join(anlzRoot, "PIONEER", "rekordbox", "exportOneLibrary.db"),
			filepath.Join(anlzRoot, ".PIONEER", "rekordbox", "exportOneLibrary.db"),
			filepath.Join(anlzRoot, "rekordbox", "exportLibrary.db"),
		}
		for _, dbPath := range dbPaths {
			if lib, err := rekordbox.ReadSQLite(context.Background(), dbPath, nil); err == nil && lib != nil {
				for _, trk := range lib.Tracks {
					if trk.ID == device.TrackID {
						title = trk.Title
						artist = trk.Artist
						anlzRelPath = trk.AnalysisPath
						break
					}
				}
				if anlzRelPath != "" || title != "" {
					break
				}
			}
		}
	}

	if anlzRelPath == "" {
		return nil, title, artist
	}
	rel := filepath.Clean(strings.TrimPrefix(filepath.FromSlash(anlzRelPath), string(filepath.Separator)))
	if !filepath.IsLocal(rel) {
		return nil, title, artist
	}
	base := filepath.Join(anlzRoot, strings.TrimSuffix(rel, filepath.Ext(rel)))

	var merged *rekordbox.Analysis
	exts := []string{".DAT", ".EXT", ".2EX", ".dat", ".ext", ".2ex"}
	for _, ext := range exts {
		filePath := base + ext
		if a, err := rekordbox.ReadAnalysis(filePath); err == nil && a != nil {
			if merged == nil {
				merged = a
			} else {
				merged.Merge(a)
			}
		}
	}

	return merged, title, artist
}

func (d *Discovery) defaultResolve(device Device) (*rekordbox.Analysis, string, string) {
	return defaultResolveWithRoot(d.anlzRoot, device)
}

func (d *Discovery) Observe(device Device) Device {
	d.mu.Lock()
	if d.devices == nil {
		d.devices = map[string]Device{}
	}
	now := time.Now()
	d.prune(now)
	if device.LastSeen.IsZero() {
		device.LastSeen = now
	}
	key := fmt.Sprintf("%s/%d", device.Address, device.Number)
	// Spoofed UDP must not grow the table without bound; a real network has a
	// handful of players and mixers (#36).
	if _, ok := d.devices[key]; !ok && len(d.devices) >= maxDevices {
		d.mu.Unlock()
		return device
	}
	if old, ok := d.devices[key]; ok {
		if device.PacketType == 0x28 {
			// Beat packets carry tempo/bar phase, not status flags or track position.
			device.Master, device.Sync, device.OnAir = old.Master, old.Sync, old.OnAir
			device.Beat, device.PlayPositionMS = old.Beat, old.PlayPositionMS
			device.PrecisePosition, device.lastPrecise = old.PrecisePosition, old.lastPrecise
		}
		if device.PacketType == 6 || device.PacketType == 0x28 || device.PacketType == 0x0b {
			if device.TrackID == 0 {
				device.TrackID = old.TrackID
			}
			if device.SourcePlayer == 0 {
				device.SourcePlayer = old.SourcePlayer
			}
			if device.SourceSlot == 0 {
				device.SourceSlot = old.SourceSlot
			}
			if len(device.Waveform) == 0 {
				device.Waveform = old.Waveform
			}
			if len(device.Beats) == 0 {
				device.Beats = old.Beats
			}
			if len(device.fullBeats) == 0 {
				device.fullBeats = old.fullBeats
			}
			if device.Title == "" {
				device.Title = old.Title
			}
			if device.Artist == "" {
				device.Artist = old.Artist
			}
			if device.DurationMS == 0 {
				device.DurationMS = old.DurationMS
			}
		}
		if device.PacketType == 0x0b {
			device.Master, device.Sync, device.OnAir = old.Master, old.Sync, old.OnAir
			if device.Beat == 0 {
				device.Beat = old.Beat
			}
			if device.BeatInBar == 0 {
				device.BeatInBar = old.BeatInBar
			}
			if !device.Playing {
				device.Playing = old.Playing
			}
			if !device.Sync {
				device.Sync = old.Sync
			}
			if old.BPM > 0 {
				device.BPM = old.BPM
			}
			if device.EffectiveBPM == 0 {
				device.EffectiveBPM = old.EffectiveBPM
			}
			if !device.PrecisePosition {
				device.PlayPositionMS = old.PlayPositionMS
				device.PrecisePosition = old.PrecisePosition
				device.lastPrecise = old.lastPrecise
			} else {
				device.lastPrecise = device.LastSeen
			}
		}
		if device.PacketType != 0x0b && old.PrecisePosition && now.Sub(old.lastPrecise) <= time.Second && (device.TrackID == 0 || old.TrackID == 0 || device.TrackID == old.TrackID) {
			device.PlayPositionMS = old.PlayPositionMS
			device.PrecisePosition = true
			device.lastPrecise = old.lastPrecise
		}
		if device.PacketType == 6 {
			if device.BPM == 0 {
				device.BPM = old.BPM
			}
			if device.Pitch == 0 {
				device.Pitch = old.Pitch
			}
			if device.EffectiveBPM == 0 {
				device.EffectiveBPM = old.EffectiveBPM
			}
			if device.Beat == 0 {
				device.Beat = old.Beat
			}
			if device.BeatInBar == 0 {
				device.BeatInBar = old.BeatInBar
			}
			if device.PlayPositionMS == 0 {
				device.PlayPositionMS = old.PlayPositionMS
			}
			if !device.Playing {
				device.Playing = old.Playing
			}
			if !device.OnAir {
				device.OnAir = old.OnAir
			}
			if !device.Master {
				device.Master = old.Master
			}
			if !device.Sync {
				device.Sync = old.Sync
			}
		}
	}

	var (
		needsResolve bool
		resolver     func(Device) (*rekordbox.Analysis, string, string)
		anlzRoot     string
		cacheKey     string
		media        *MediaCache
		host         net.IP
	)
	if device.TrackID != 0 && (len(device.Waveform) == 0 || len(device.Beats) == 0 || device.Title == "") {
		// The media's host is in the key: a player number can name another device for
		// a while (two players claiming it, a swapped player), and its track 1 is a
		// different song. A player's own drive is on the player itself.
		host = net.ParseIP(device.Address)
		if device.SourcePlayer != device.Number {
			host = d.hostIP(device.SourcePlayer)
			if host == nil && strings.HasPrefix(strings.ToUpper(device.Name), "XDJ-") {
				host = net.ParseIP(device.Address)
			}
		}
		cacheKey = fmt.Sprintf("%s:%d:%d:%d", host, device.SourcePlayer, device.SourceSlot, device.TrackID)
		mediaOn := d.media.allowed()
		if mediaOn {
			cacheKey += ":" + d.media.MediaIdentity(device, host)
		}
		// Only full status packets need to probe for a replacement medium. Beat,
		// keepalive and 30ms position packets reuse the matching local generation.
		if cached, ok := d.trackCache[cacheKey]; ok && (!mediaOn || device.PacketType != 0x0a) {
			if len(device.Waveform) == 0 {
				device.Waveform = cached.waveform
			}
			if len(device.Beats) == 0 {
				device.Beats = cached.beats
			}
			if len(device.fullBeats) == 0 && cached.analysis != nil {
				device.fullBeats = cached.analysis.Beats
			}
			if device.DurationMS == 0 {
				device.DurationMS = cached.durationMS
			}
			if device.Title == "" {
				device.Title = cached.title
			}
			if device.Artist == "" {
				device.Artist = cached.artist
			}
		} else if d.resolver != nil || d.anlzRoot != "" || d.media != nil {
			needsResolve = true
			resolver = d.resolver
			anlzRoot = d.anlzRoot
			// Remote media (#59): look the host up now, fetch over NFS with the lock released.
			media = d.media
		}
	}

	if needsResolve {
		flightKey := fmt.Sprintf("%s:%d:%d:%d", host, device.SourcePlayer, device.SourceSlot, device.TrackID)
		if d.resolving == nil {
			d.resolving = make(map[string]chan struct{})
		}
		if wait, inflight := d.resolving[flightKey]; inflight {
			d.mu.Unlock()
			<-wait
			d.mu.Lock()
			if media.allowed() {
				cacheKey = fmt.Sprintf("%s:%d:%d:%d:%s", host, device.SourcePlayer, device.SourceSlot, device.TrackID, media.MediaIdentity(device, host))
			}
			if cached, ok := d.trackCache[cacheKey]; ok {
				if len(device.Waveform) == 0 {
					device.Waveform = cached.waveform
				}
				if len(device.Beats) == 0 {
					device.Beats = cached.beats
				}
				if len(device.fullBeats) == 0 && cached.analysis != nil {
					device.fullBeats = cached.analysis.Beats
				}
				if device.DurationMS == 0 {
					device.DurationMS = cached.durationMS
				}
				if device.Title == "" {
					device.Title = cached.title
				}
				if device.Artist == "" {
					device.Artist = cached.artist
				}
			}
		} else {
			wait := make(chan struct{})
			d.resolving[flightKey] = wait
			d.mu.Unlock()

			var anlz *rekordbox.Analysis
			var title, artist string
			if resolver != nil {
				anlz, title, artist = resolver(device)
			} else {
				if media != nil {
					anlz, title, artist = media.resolve(device, host)
				}
				if anlz == nil && title == "" && anlzRoot != "" {
					anlz, title, artist = defaultResolveWithRoot(anlzRoot, device)
				}
			}
			var wf [][3]byte
			var bts []BeatGridPoint
			var dur uint32
			if anlz != nil {
				wf, bts, dur = ExtractANLZ(anlz)
			}
			if media.allowed() {
				cacheKey = fmt.Sprintf("%s:%d:%d:%d:%s", host, device.SourcePlayer, device.SourceSlot, device.TrackID, media.MediaIdentity(device, host))
			}
			entry := cachedTrack{
				analysis:   anlz,
				title:      title,
				artist:     artist,
				waveform:   wf,
				beats:      bts,
				durationMS: dur,
			}

			d.mu.Lock()
			delete(d.resolving, flightKey)
			close(wait)
			if d.trackCache == nil {
				d.trackCache = make(map[string]cachedTrack)
			}
			if _, exists := d.trackCache[cacheKey]; !exists {
				if len(d.trackCache) >= 64 && len(d.trackKeys) > 0 {
					evict := d.trackKeys[0]
					d.trackKeys = d.trackKeys[1:]
					delete(d.trackCache, evict)
				}
				d.trackCache[cacheKey] = entry
				d.trackKeys = append(d.trackKeys, cacheKey)
			}
			d.trackCache[cacheKey] = entry
			if len(device.Waveform) == 0 {
				device.Waveform = wf
			}
			if len(device.Beats) == 0 {
				device.Beats = bts
			}
			if len(device.fullBeats) == 0 && anlz != nil {
				device.fullBeats = anlz.Beats
			}
			if device.DurationMS == 0 {
				device.DurationMS = dur
			}
			if device.Title == "" {
				device.Title = title
			}
			if device.Artist == "" {
				device.Artist = artist
			}
		}
	}

	if !device.PrecisePosition && device.Beat > 0 {
		idx := int(device.Beat - 1)
		if idx < len(device.fullBeats) {
			device.PlayPositionMS = device.fullBeats[idx].TimeMS
		} else if idx < len(device.Beats) {
			device.PlayPositionMS = device.Beats[idx].TimeMS
		}
	}
	device.BeatPhase = deviceBeatPhase(device)

	d.devices[key] = device
	d.mu.Unlock()
	return device
}

func (d *Discovery) Devices(now time.Time) []Device {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.prune(now)
	var out []Device
	for _, v := range d.devices {
		if now.Sub(v.LastSeen) <= DeviceTimeout {
			out = append(out, v)
		}
	}
	return out
}

// prune runs while the discovery mutex is held.
func (d *Discovery) prune(now time.Time) {
	for key, device := range d.devices {
		if now.Sub(device.LastSeen) > DeviceTimeout {
			delete(d.devices, key)
		}
	}
}

// Listen listens to discovery, beat, and status broadcasts on the selected interface
// address, with bounded reads and context cancellation. No network writes occur.
func (d *Discovery) Listen(ctx context.Context, address net.IP, notify func(Device)) error {
	var conns []*net.UDPConn
	host := ""
	if address != nil {
		host = address.String()
	}
	for _, port := range []int{50000, 50001, 50002} {
		c, e := listenLinkUDP(net.JoinHostPort(host, strconv.Itoa(port)), false)
		if e != nil {
			if port == 50001 {
				continue
			}
			for _, old := range conns {
				old.Close()
			}
			return e
		}
		conns = append(conns, c)
	}
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	errs := make(chan error, len(conns))
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Add(1)
		go func(c *net.UDPConn) {
			defer wg.Done()
			b := make([]byte, 2048)
			for {
				n, addr, e := c.ReadFromUDP(b)
				if ctx.Err() != nil {
					return
				}
				if e != nil {
					errs <- e
					return
				}
				device, e := ParsePacket(b[:n], c.LocalAddr().(*net.UDPAddr).Port, addr.IP)
				if e != nil {
					continue
				}
				d.mu.RLock()
				ignore := d.ignoreLocal
				d.mu.RUnlock()
				if ignore && (d.local.has(addr.IP) || d.local.has(net.ParseIP(device.Address))) {
					continue
				}
				device = d.Observe(device)
				if notify != nil {
					notify(device)
				}
			}
		}(c)
	}
	var err error
	select {
	case <-ctx.Done():
		err = ctx.Err()
	case err = <-errs:
	}
	for _, c := range conns {
		c.Close()
	}
	wg.Wait()
	return err
}
