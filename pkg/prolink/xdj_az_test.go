package prolink

import (
	"encoding/binary"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
)

func xdjAZKeepalive(number byte, ip net.IP, mac []byte, model byte) []byte {
	b := make([]byte, 0x36)
	copy(b, magic)
	b[10] = 6
	copy(b[12:32], "XDJ-AZ")
	b[0x20], b[0x21] = 1, 2
	binary.BigEndian.PutUint16(b[0x22:], 0x36)
	b[0x24], b[0x25] = number, 1
	copy(b[0x26:], mac)
	copy(b[0x2c:], ip.To4())
	b[0x30], b[0x34], b[0x35] = 2, 1, model
	return b
}

func xdjAZStatus(number, srcPlayer, srcSlot byte, trackID uint32, playing bool) []byte {
	b := make([]byte, 0x200)
	copy(b, magic)
	b[10] = 0x0a
	copy(b[11:31], "XDJ-AZ")
	b[0x1f], b[0x20], b[0x21] = 1, 6, number
	binary.BigEndian.PutUint16(b[0x22:], uint16(len(b)-0x24))
	b[0x24], b[0x26] = number, 1
	b[0x28], b[0x29], b[0x2a] = srcPlayer, srcSlot, 1
	binary.BigEndian.PutUint32(b[0x2c:], trackID)
	copy(b[0x7c:0x80], "2.00")
	b[0x89] = 0x84
	if playing {
		b[0x27], b[0x7b] = 1, 3
		b[0x89] |= 0x40
	}
	binary.BigEndian.PutUint32(b[0x8c:], 0x100000)
	binary.BigEndian.PutUint16(b[0x92:], 12400)
	b[0x9f] = 0xff
	binary.BigEndian.PutUint32(b[0xa0:], 2)
	b[0xa6] = 2
	b[0xb6] = 1
	b[0xb7] = 2
	return b
}

// Reproduces an SC6000 linked to an XDJ-AZ with the USB plugged ONLY into the
// XDJ-AZ (no local drive on the SC6000). With AllowLinkOnly, the SC6000 still
// joins Pro DJ Link (0x06 keepalives + 0x0a status advertising no local media
// and modern b6/0x64 compatibility), receives unicast XDJ-AZ status packets,
// resolves ANLZ waveforms over XDJ-AZ's NFS, and upgrades/downgrades cleanly
// via Rebind when a local USB is inserted and removed.
func TestExportLinkOnlyWithXDJAZWithoutLocalUSB(t *testing.T) {
	oldMounts := mountedExports
	var localRoots []string
	mountedExports = func() []string { return slices.Clone(localRoots) }
	t.Cleanup(func() { mountedExports = oldMounts })

	azUSB := t.TempDir()
	testfixture.Export(t, azUSB)
	azNFS := &NFSServer{Root: azUSB}
	if err := azNFS.Listen("127.63.0.42:0"); err != nil {
		t.Fatal(err)
	}
	defer azNFS.Close()

	azIP := net.IPv4(127, 63, 0, 42)
	azMAC := []byte{0x02, 0xaa, 0x00, 0x00, 0x00, 0x42}
	azAnnounceSink, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 63, 0, 43), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer azAnnounceSink.Close()
	azStatusSock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: azIP, Port: 50002})
	if err != nil {
		t.Skip("status port 50002 unavailable:", err)
	}
	defer azStatusSock.Close()

	observed := make(chan Device, 32)
	cacheDir := t.TempDir()
	e := NewExporter(ExportConfig{
		AllowLinkOnly: true,
		IP:            net.IPv4(127, 63, 0, 41),
		MAC:           net.HardwareAddr{2, 0, 0, 0, 0, 41},
		DBAddr:        "127.63.0.41:0",
		PortmapAddr:   "127.63.0.41:0",
		DiscoveryAddr: "127.63.0.41:0",
		StatusAddr:    "127.63.0.41:0",
		AnnounceAddr:  azAnnounceSink.LocalAddr().String(),
		BeatAddr:      "127.63.0.41:0",
		ProbeDuration: 25 * time.Millisecond,
		MediaCache:    &MediaCache{Dir: cacheDir, Portmap: azNFS.PortmapPort()},
		Observe: func(d Device) {
			select {
			case observed <- d:
			default:
			}
		},
	})
	defer e.Close()

	if err := e.SetEnabled(true); err != nil {
		t.Fatalf("link-only export failed without local USB: %v", err)
	}
	e.SetDeck(ExportDeck{Number: 1, BPM: 124}, ExportDeck{Number: 1, BPM: 124}, ExportDeck{Number: 3, BPM: 124})
	st := e.Status()
	if !st.Enabled || st.Root != "" || st.DBAddress != "" || st.PortmapPort != 0 {
		t.Fatalf("expected link-only status without NFS/DB, got %+v", st)
	}

	discAddr, err := net.ResolveUDPAddr("udp4", st.DiscoveryAddress)
	if err != nil {
		t.Fatal(err)
	}
	statusAddr, err := net.ResolveUDPAddr("udp4", st.StatusAddress)
	if err != nil {
		t.Fatal(err)
	}
	// XDJ-AZ announces players 1 and 2 from the same IP/MAC.
	for _, n := range []byte{1, 2} {
		if _, err := azStatusSock.WriteToUDP(xdjAZKeepalive(n, azIP, azMAC, 0x64), discAddr); err != nil {
			t.Fatal(err)
		}
	}

	// Wait for SC6000 to claim a non-conflicting player number (3, avoiding AZ's 1 and 2)
	// and broadcast a CDJ-3000-compatible 0x06 keepalive.
	var gotKeep []byte
	buf := make([]byte, 2048)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_ = azAnnounceSink.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		n, _, rerr := azAnnounceSink.ReadFromUDP(buf)
		if rerr != nil {
			continue
		}
		if n == 0x36 && buf[10] == 6 && buf[0x24] == 3 {
			gotKeep = append([]byte(nil), buf[:n]...)
			break
		}
	}
	if len(gotKeep) == 0 {
		t.Fatalf("no keepalive received for player 3 (status=%+v)", e.Status())
	}
	if gotKeep[0x35] != 0x64 {
		t.Fatalf("keepalive model code = %#x, want 0x64", gotKeep[0x35])
	}

	// XDJ-AZ now recognizes the SC6000 and unicasts 0x0a status packets (first
	// Player 2 loaded from Player 1 USB slot 3, then also with an unexposed
	// internal SourcePlayer=4 to exercise the all-in-one XDJ-* IP fallback).
	if _, err := azStatusSock.WriteToUDP(xdjAZStatus(2, 1, 3, 1, true), statusAddr); err != nil {
		t.Fatal(err)
	}
	var sawWave bool
	for until := time.Now().Add(2 * time.Second); time.Now().Before(until) && !sawWave; {
		select {
		case d := <-observed:
			if d.Name == "XDJ-AZ" && d.Number == 2 && d.TrackID == 1 && len(d.Waveform) > 0 && d.Title != "" {
				sawWave = true
			}
		case <-time.After(100 * time.Millisecond):
			_, _ = azStatusSock.WriteToUDP(xdjAZStatus(2, 1, 3, 1, true), statusAddr)
		}
	}
	if !sawWave {
		t.Fatal("link-only SC6000 did not observe XDJ-AZ status + ANLZ waveform")
	}

	// Verify the SC6000 sends modern 0x0a status back to XDJ-AZ (b6=1, fw>=3.30)
	// while advertising NO local USB media (6f=4, 75=0, b7=0), and no 0x06 media packet.
	var gotStatus []byte
	for until := time.Now().Add(2 * time.Second); time.Now().Before(until); {
		_ = azStatusSock.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		n, _, rerr := azStatusSock.ReadFromUDP(buf)
		if rerr != nil {
			continue
		}
		if n >= 0x11c && buf[10] == 0x0a {
			gotStatus = append([]byte(nil), buf[:n]...)
			break
		}
		if n >= 0xc0 && buf[10] == 6 {
			t.Fatal("link-only mode must not send unsolicited mediaPacket")
		}
	}
	if len(gotStatus) == 0 {
		t.Fatal("no 0x0a status packet sent to XDJ-AZ in link-only mode")
	}
	if gotStatus[0x21] != 3 || gotStatus[0xb6] != 1 || string(gotStatus[0x7c:0x80]) < "3.30" {
		t.Fatalf("unexpected status compatibility bytes: player=%d b6=%d fw=%q", gotStatus[0x21], gotStatus[0xb6], gotStatus[0x7c:0x80])
	}
	if gotStatus[0x6f] != 4 || gotStatus[0x75] != 0 || gotStatus[0xb7] != 0 {
		t.Fatalf("link-only status advertised local media: 6f=%d 75=%d b7=%d", gotStatus[0x6f], gotStatus[0x75], gotStatus[0xb7])
	}

	// Unexposed internal SourcePlayer=4 on XDJ-AZ still resolves over XDJ-AZ's own IP.
	if _, err := azStatusSock.WriteToUDP(xdjAZStatus(1, 4, 3, 1, true), statusAddr); err != nil {
		t.Fatal(err)
	}
	sawInternal := false
	for until := time.Now().Add(2 * time.Second); time.Now().Before(until) && !sawInternal; {
		select {
		case d := <-observed:
			if d.Name == "XDJ-AZ" && d.Number == 1 && d.SourcePlayer == 4 && len(d.Waveform) > 0 {
				sawInternal = true
			}
		case <-time.After(100 * time.Millisecond):
			_, _ = azStatusSock.WriteToUDP(xdjAZStatus(1, 4, 3, 1, true), statusAddr)
		}
	}
	if !sawInternal {
		t.Fatal("XDJ-AZ unexposed internal SourcePlayer did not fall back to XDJ-AZ IP")
	}

	// Plugging a local USB into the SC6000 upgrades smoothly on Rebind() to full export.
	localUSB := t.TempDir()
	testfixture.Export(t, localUSB)
	localRoots = []string{localUSB}
	if err := e.Rebind(); err != nil {
		t.Fatalf("Rebind upgrade to USB failed: %v", err)
	}
	st = e.Status()
	if !st.Enabled || st.Root != localUSB || st.DBAddress == "" || st.PortmapPort == 0 {
		t.Fatalf("expected upgraded USB export status, got %+v", st)
	}

	// Removing the local USB downgrades cleanly back to link-only instead of stopping Pro DJ Link.
	localRoots = nil
	if err := e.Rebind(); err != nil {
		t.Fatalf("Rebind downgrade to link-only failed: %v", err)
	}
	st = e.Status()
	if !st.Enabled || st.Root != "" || st.DBAddress != "" || st.PortmapPort != 0 {
		t.Fatalf("expected downgraded link-only status after USB removal, got %+v", st)
	}
}

// Verifies 6-player numbering (5 and 6) on modern XDJ-AZ / CDJ-3000 networks
// when players 1..4 are occupied, while keeping the 1..4 cap whenever a legacy
// 4-player device (model code 0x00) is present.
func TestExportSixPlayerNumbersWithXDJAZAndLegacyGuard(t *testing.T) {
	now := time.Now()
	azIP := net.IPv4(192, 168, 1, 50)
	sc2IP := net.IPv4(192, 168, 1, 52)

	// 1. XDJ-AZ occupies 1..4 -> SC6000 #1 picks 6.
	r1 := &exportRun{
		probed:   true,
		linkOnly: true,
		decks:    []ExportDeck{{Number: 1}, {Number: 3}},
		peers: map[string]exportPeer{
			"az/1": {number: 1, name: "XDJ-AZ", seen: now, ip: azIP, sixPlayer: true},
			"az/2": {number: 2, name: "XDJ-AZ", seen: now, ip: azIP, sixPlayer: true},
			"az/3": {number: 3, name: "XDJ-AZ", seen: now, ip: azIP, sixPlayer: true},
			"az/4": {number: 4, name: "XDJ-AZ", seen: now, ip: azIP, sixPlayer: true},
		},
	}
	r1.chooseLocked(now)
	if r1.player != 6 || !slices.Equal(r1.players, []byte{6}) {
		t.Fatalf("SC6000 #1 with XDJ-AZ 1..4: player=%d players=%v, want 6", r1.player, r1.players)
	}

	// 2. SC6000 #2 sees XDJ-AZ 1..4 + SC6000 #1 on 6 -> picks 5.
	r2 := &exportRun{
		probed:   true,
		linkOnly: true,
		decks:    []ExportDeck{{Number: 2}, {Number: 4}},
		peers: map[string]exportPeer{
			"az/1":  {number: 1, name: "XDJ-AZ", seen: now, ip: azIP, sixPlayer: true},
			"az/2":  {number: 2, name: "XDJ-AZ", seen: now, ip: azIP, sixPlayer: true},
			"az/3":  {number: 3, name: "XDJ-AZ", seen: now, ip: azIP, sixPlayer: true},
			"az/4":  {number: 4, name: "XDJ-AZ", seen: now, ip: azIP, sixPlayer: true},
			"sc1/6": {number: 6, name: exportName, seen: now, ip: sc2IP, sixPlayer: true},
		},
	}
	r2.chooseLocked(now)
	if r2.player != 5 || !slices.Equal(r2.players, []byte{5}) {
		t.Fatalf("SC6000 #2 with XDJ-AZ 1..4 + SC6000 #1 on 6: player=%d players=%v, want 5", r2.player, r2.players)
	}

	// 3. XDJ-AZ holds 1,2 and sibling SC6000 holds 3,4 -> second SC6000 picks 6.
	r3 := &exportRun{
		probed:   true,
		linkOnly: true,
		decks:    []ExportDeck{{Number: 1}, {Number: 2}},
		peers: map[string]exportPeer{
			"az/1":  {number: 1, name: "XDJ-AZ", seen: now, ip: azIP, sixPlayer: true},
			"az/2":  {number: 2, name: "XDJ-AZ", seen: now, ip: azIP, sixPlayer: true},
			"sc1/3": {number: 3, name: exportName, seen: now, ip: sc2IP, sixPlayer: true},
			"sc1/4": {number: 4, name: exportName, seen: now, ip: sc2IP, sixPlayer: true},
		},
	}
	r3.chooseLocked(now)
	if r3.player != 6 || !slices.Equal(r3.players, []byte{6}) {
		t.Fatalf("SC6000 with XDJ-AZ 1..2 + peer 3..4: player=%d players=%v, want 6", r3.player, r3.players)
	}

	// 4. Legacy NXS2 peer present among 1..4 -> must NOT claim 5 or 6.
	rLegacy := &exportRun{
		probed:  true,
		mounted: true,
		peers: map[string]exportPeer{
			"nxs/1": {number: 1, name: "CDJ-2000NXS2", seen: now, ip: azIP, sixPlayer: false},
			"cdj/2": {number: 2, name: "CDJ-3000", seen: now, ip: azIP, sixPlayer: true},
			"cdj/3": {number: 3, name: "CDJ-3000", seen: now, ip: azIP, sixPlayer: true},
			"cdj/4": {number: 4, name: "CDJ-3000", seen: now, ip: azIP, sixPlayer: true},
		},
	}
	rLegacy.chooseLocked(now)
	if rLegacy.player != 0 || len(rLegacy.players) != 0 {
		t.Fatalf("legacy 4-player network must stay silent when 1..4 full: player=%d players=%v", rLegacy.player, rLegacy.players)
	}

	// 5. If previously on 6 and a legacy peer joins while 4 is free, move down to 4.
	rMove := &exportRun{
		probed:  true,
		mounted: true,
		player:  6,
		players: []byte{6},
		peers: map[string]exportPeer{
			"nxs/1": {number: 1, name: "CDJ-2000NXS2", seen: now, ip: azIP, sixPlayer: false},
			"cdj/2": {number: 2, name: "CDJ-3000", seen: now, ip: azIP, sixPlayer: true},
			"cdj/3": {number: 3, name: "CDJ-3000", seen: now, ip: azIP, sixPlayer: true},
		},
	}
	rMove.chooseLocked(now)
	if rMove.player != 4 || !slices.Equal(rMove.players, []byte{4}) {
		t.Fatalf("expected migration from 6 down to 4 on legacy peer join: player=%d players=%v", rMove.player, rMove.players)
	}

	// 6. peerSupportsSix recognizes XDJ-AZ even if byte 0x35 were 0, CDJ-3000, and non-zero model codes.
	if !peerSupportsSix("XDJ-AZ", xdjAZKeepalive(1, azIP, []byte{2, 0, 0, 0, 0, 1}, 0x00)) {
		t.Fatal("XDJ-AZ must be recognized as 6-player capable")
	}
	if peerSupportsSix("CDJ-2000NXS2", make([]byte, 0x36)) {
		t.Fatal("legacy CDJ-2000NXS2 with 0x35=0 must not be marked 6-player capable")
	}
}
