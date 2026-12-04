package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/installer/proto"
	"github.com/Cd1s/EngineX-OS/internal/installer/proto/azupdate"
	"github.com/Cd1s/EngineX-OS/internal/installer/usb"
)

// testUSB exchanges real protocol packets with the production clients.
type testUSB struct {
	info        usb.DeviceInfo
	dir, img    string
	responses   [][]byte
	payload     bytes.Buffer
	remaining   int64
	seq         uint32
	status      uint16
	calls       int
	opens       int
	closes      int
	polls       int
	appearAfter int
	openErr     error
	enumerate   func() []usb.DeviceInfo
	beforeFlash func(context.Context) error
}

func usbInfo(vid, pid uint16, product string, az bool) usb.DeviceInfo {
	it := usb.Interface{Class: 0xff, Subclass: 0x42, Protocol: 3,
		Endpoints: []usb.Endpoint{{Address: 0x81, Attributes: 2, MaxPacketSize: 512}, {Address: 1, Attributes: 2, MaxPacketSize: 512}}}
	if az {
		it.Subclass, it.Protocol = 0x61, 0x7a
	}
	return usb.DeviceInfo{ID: "fixture-device", VID: vid, PID: pid, Product: product, Interfaces: []usb.Interface{it}}
}

func (d *testUSB) Enumerate(context.Context) ([]usb.DeviceInfo, error) {
	d.polls++
	if d.enumerate != nil {
		return d.enumerate(), nil
	}
	if d.info.ID == "" || d.polls < d.appearAfter {
		return nil, nil
	}
	return []usb.DeviceInfo{d.info}, nil
}

func (d *testUSB) Open(_ context.Context, id usb.DeviceID, _, _ uint8) (usb.Device, error) {
	d.opens++
	if id != d.info.ID {
		return nil, errors.New("opened the wrong USB attachment")
	}
	if d.openErr != nil {
		return nil, d.openErr
	}
	return d, nil
}

func (d *testUSB) Info() usb.DeviceInfo                   { return d.info }
func (d *testUSB) Close() error                           { d.closes++; return nil }
func (d *testUSB) ClearHalt(context.Context, uint8) error { return nil }
func (d *testUSB) Control(context.Context, uint8, uint8, uint16, uint16, []byte) (int, error) {
	return 0, errors.New("unexpected control transfer")
}

func (d *testUSB) ReadBulk(ctx context.Context, _ uint8, b []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(d.responses) == 0 {
		return 0, errors.New("unexpected protocol read")
	}
	response := d.responses[0]
	d.responses = d.responses[1:]
	return copy(b, response), nil
}

func (d *testUSB) WriteBulk(ctx context.Context, _ uint8, b []byte) (int, error) {
	if d.info.VID == 0x1cc5 || (d.info.VID == 0x15e4 && d.info.PID == 0xd014) {
		if d.remaining > 0 {
			d.payload.Write(b)
			d.remaining -= int64(len(b))
		} else if len(b) == 0 {
			d.calls++
			if err := os.WriteFile(d.img, d.payload.Bytes(), 0o600); err != nil {
				return 0, err
			}
			d.azReply(azupdate.StatusWritten)
		} else {
			d.seq = binary.LittleEndian.Uint32(b[16:20])
			d.remaining = int64(binary.LittleEndian.Uint64(b[8:16]))
			status := d.status
			if status == 0 {
				status = azupdate.StatusReady
			}
			d.azReply(status)
		}
		return len(b), nil
	}
	if d.remaining > 0 {
		d.payload.Write(b)
		d.remaining -= int64(len(b))
		if d.remaining == 0 {
			d.responses = append(d.responses, []byte("OKAY"))
		}
		return len(b), nil
	}
	command := string(b)
	call := strings.Replace(command, ":", " ", 1)
	if strings.HasPrefix(command, "flash:") {
		call += " native-image"
	}
	f, err := os.OpenFile(filepath.Join(d.dir, "calls.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	fmt.Fprintln(f, call)
	f.Close()
	reply := "OKAY"
	switch {
	case command == "getvar:product":
		product, _ := os.ReadFile(filepath.Join(d.dir, "product"))
		if len(product) == 0 {
			reply = "FAILVariable not implemented"
		} else {
			reply += string(product)
		}
	case command == "getvar:partition-size:data":
		if fileExists(filepath.Join(d.dir, "nodata")) {
			reply = "FAILGetVar Variable Not found"
		} else {
			reply += "0x4000000"
		}
	case command == "getvar:partition-size:userdata":
		reply += "0x4000000"
	case command == "getvar:partition-type:data":
		if fileExists(filepath.Join(d.dir, "rawdata")) {
			reply += "raw"
		} else {
			reply += "ext4"
		}
	case command == "getvar:max-download-size":
		reply += "0x20000000"
	case strings.HasPrefix(command, "download:"):
		d.remaining, _ = strconv.ParseInt(strings.TrimPrefix(command, "download:"), 16, 64)
		d.payload.Reset()
		reply = fmt.Sprintf("DATA%08x", d.remaining)
	case strings.HasPrefix(command, "flash:"):
		if d.beforeFlash != nil {
			if err := d.beforeFlash(ctx); err != nil {
				return 0, err
			}
		}
		if err := os.WriteFile(filepath.Join(d.dir, "flashed-"+strings.TrimPrefix(command, "flash:")+".img"), d.payload.Bytes(), 0o600); err != nil {
			return 0, err
		}
	}
	d.responses = append(d.responses, []byte(reply))
	return len(b), nil
}

func (d *testUSB) azReply(status uint16) {
	b := make([]byte, azupdate.ReplySize)
	copy(b, azupdate.ReplyMagic)
	binary.LittleEndian.PutUint32(b[4:8], azupdate.CmdWritePart)
	binary.LittleEndian.PutUint32(b[16:20], d.seq)
	binary.LittleEndian.PutUint16(b[20:22], status)
	binary.LittleEndian.PutUint16(b[22:24], uint16(len(b)))
	d.responses = append(d.responses, b)
}

type fbShim struct {
	Bin *testUSB
	Dir string
}

func newFastboot(t *testing.T, product string, hasData bool) fbShim {
	t.Helper()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "product"), []byte(product), 0o600)
	if !hasData {
		os.WriteFile(filepath.Join(dir, "nodata"), nil, 0o600)
	}
	return fbShim{Bin: &testUSB{info: usbInfo(0x18d1, 0x4ee0, product, false), dir: dir}, Dir: dir}
}

func (f fbShim) Calls() []string {
	b, _ := os.ReadFile(filepath.Join(f.Dir, "calls.log"))
	return strings.FieldsFunc(strings.TrimSpace(string(b)), func(r rune) bool { return r == '\n' })
}

func (f fbShim) Flashed() []string {
	var out []string
	for _, call := range f.Calls() {
		if strings.HasPrefix(call, "flash ") {
			out = append(out, call)
		}
	}
	return out
}

func TestNativeUSBSelection(t *testing.T) {
	saved := goos
	goos = "linux"
	t.Cleanup(func() { goos = saved })
	deck := usbInfo(0x18d1, 0x4ee0, "SC LIVE 4", false)
	normal := usbInfo(0x15e4, 0xd012, "SC LIVE 4", false)
	normal.Interfaces[0].Class = 1
	for _, tc := range []struct {
		name      string
		devices   []usb.DeviceInfo
		ambiguous bool
	}{
		{"none", nil, false},
		{"normal-mode", []usb.DeviceInfo{normal}, false},
		{"rockchip-loader", []usb.DeviceInfo{usbInfo(0x2207, 0x320a, "Rockchip", false)}, false},
		{"two-decks", []usb.DeviceInfo{deck, deck}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &testUSB{enumerate: func() []usb.DeviceInfo { return tc.devices }}
			o := testOpts(t)
			o.USB = d
			o.defaults()
			found, err := tryUSB(ctxT(t), o, "")
			if found != tc.ambiguous || (err != nil) != tc.ambiguous || d.opens != 0 {
				t.Fatalf("found=%t err=%v opens=%d", found, err, d.opens)
			}
		})
	}
}

func TestWindowsLoaderSetupDoesNotFlash(t *testing.T) {
	saved := goos
	goos = "windows"
	t.Cleanup(func() { goos = saved })
	for _, pid := range []uint16{0x320a, 0x350b} {
		d := &testUSB{info: usbInfo(0x2207, pid, "Rockchip", false), dir: t.TempDir()}
		o := testOpts(t)
		o.USB = d
		o.defaults()
		found, err := tryUSB(ctxT(t), o, "")
		if !found || err == nil || !strings.Contains(err.Error(), "writes remain disabled") || d.opens != 1 || d.closes != 1 {
			t.Fatalf("loader %04x: found=%t err=%v opens=%d closes=%d", pid, found, err, d.opens, d.closes)
		}
		if _, err := os.Stat(filepath.Join(d.dir, "calls.log")); !os.IsNotExist(err) {
			t.Fatal("sent a protocol command to the loader")
		}
	}
}

func TestNativeUSBRefusesLANBoardMismatch(t *testing.T) {
	bundle := buildBundle(t, "SCLIVE4", "5.3.0.5")
	fb := newFastboot(t, "jp21", true)
	o := testOpts(t)
	o.USB, o.Bundle = fb.Bin, bundle.Path
	o.defaults()
	found, err := tryUSB(ctxT(t), o, "jp20")
	if !found || err == nil || !strings.Contains(err.Error(), "LAN board and selected USB deck disagree") {
		t.Fatalf("found=%t err=%v", found, err)
	}
	if flashed := fb.Flashed(); len(flashed) != 0 {
		t.Fatalf("flashed despite LAN/USB mismatch: %v", flashed)
	}
}

func TestWindowsNativeDriverHint(t *testing.T) {
	oldOS := goos
	goos = "windows"
	t.Cleanup(func() { goos = oldOS })
	o := testOpts(t)
	o.ListUSB = func(context.Context) string {
		return usbLine(usbInfo(0x15e4, 0x303f, "Numark MIXSTREAM PRO PLUS", false))
	}
	o.defaults()
	diagnoseUSB(ctxT(t), o)
	out := o.Out.(*bytes.Buffer).String()
	if !strings.Contains(out, "WinUSB") || !strings.Contains(out, "Firmware Update Mode") {
		t.Fatal(out)
	}
	for _, obsolete := range []string{"WSL", "Zadig", "Android Bootloader"} {
		if strings.Contains(out, obsolete) {
			t.Errorf("obsolete native instruction %s: %s", obsolete, out)
		}
	}
}

type observingReader struct {
	text  string
	read  int
	onGet func()
}

func (r *observingReader) Read(p []byte) (int, error) {
	if r.onGet != nil {
		r.onGet()
		r.onGet = nil
	}
	if r.read >= len(r.text) {
		return 0, io.EOF
	}
	n := copy(p, r.text[r.read:])
	r.read += n
	return n, nil
}

// persistentAZUSB models an AZ04 deck that keeps its USB protocol session state
// across Open/Close calls (unlike a full deck power cycle).
type persistentAZUSB struct {
	*testUSB
	darwinEnum        bool // Enumerate omits Endpoints until Open, matching Darwin IOKit.
	failOpenCount     int
	noPartitionRounds int
	failReadyReadAt   int
	readyReadErr      error
	failWriteAfter    int64
	writeErr          error

	written   int64
	maxChunk  int
	seqs      []uint32
	roundIdx  int
	inPartIdx int
}

func (p *persistentAZUSB) Enumerate(ctx context.Context) ([]usb.DeviceInfo, error) {
	devs, err := p.testUSB.Enumerate(ctx)
	if err != nil || !p.darwinEnum {
		return devs, err
	}
	out := make([]usb.DeviceInfo, len(devs))
	for i, d := range devs {
		copyInfo := d
		copyInfo.Interfaces = make([]usb.Interface, len(d.Interfaces))
		for j, it := range d.Interfaces {
			copyIf := it
			copyIf.Endpoints = nil
			copyInfo.Interfaces[j] = copyIf
		}
		out[i] = copyInfo
	}
	return out, nil
}

func (p *persistentAZUSB) Open(ctx context.Context, id usb.DeviceID, num, alt uint8) (usb.Device, error) {
	p.opens++
	if id != p.info.ID {
		return nil, errors.New("opened the wrong USB attachment")
	}
	if p.opens <= p.failOpenCount {
		return nil, &usb.Error{Op: "open", Kind: usb.Disconnected, Err: errors.New("transient pre-write interface drop")}
	}
	return p, nil
}

func (p *persistentAZUSB) ReadBulk(ctx context.Context, ep uint8, b []byte) (int, error) {
	if p.failReadyReadAt > 0 {
		p.failReadyReadAt--
		if p.failReadyReadAt == 0 && p.readyReadErr != nil {
			return 0, p.readyReadErr
		}
	}
	return p.testUSB.ReadBulk(ctx, ep, b)
}

func (p *persistentAZUSB) WriteBulk(ctx context.Context, ep uint8, b []byte) (int, error) {
	if p.remaining > 0 {
		if len(b) > p.maxChunk {
			p.maxChunk = len(b)
		}
		if p.writeErr != nil && p.written >= p.failWriteAfter {
			return 0, p.writeErr
		}
		n, err := p.testUSB.WriteBulk(ctx, ep, b)
		p.written += int64(n)
		return n, err
	}
	if len(b) == 0 {
		return p.testUSB.WriteBulk(ctx, ep, b)
	}
	p.seqs = append(p.seqs, binary.LittleEndian.Uint32(b[16:20]))
	p.testUSB.status = azupdate.StatusReady
	if p.roundIdx < p.noPartitionRounds {
		p.testUSB.status = azupdate.StatusNoEntry
		n, err := p.testUSB.WriteBulk(ctx, ep, b)
		p.remaining = 0
		p.inPartIdx++
		if p.inPartIdx == 2 {
			p.inPartIdx = 0
			p.roundIdx++
		}
		return n, err
	}
	return p.testUSB.WriteBulk(ctx, ep, b)
}

func TestAZ04USBDeferredOpenSafeRetryAndNoWriteReplay(t *testing.T) {
	need(t, "python3", "mke2fs", "debugfs", "e2fsck")
	origSettle, origReconnect := azRetrySettle, azReconnectWait
	azRetrySettle, azReconnectWait = time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { azRetrySettle, azReconnectWait = origSettle, origReconnect })

	b := buildBundle(t, "SYSTEMONE", "5.3.0.5")

	// 1. Darwin-style deferred Open (Endpoints absent in Enumerate until Open), r1 seq=1 and 256 KiB chunks.
	base := &testUSB{info: usbInfo(0x1cc5, 0x2027, "SYSTEM ONE", true), img: filepath.Join(t.TempDir(), "flashed.img")}
	deck := &persistentAZUSB{testUSB: base, darwinEnum: true}
	o := testOpts(t)
	useRelease(o, releaseServer(t, b, "", nil))
	o.USB = deck
	opensAtPrompt := -1
	o.Yes, o.In = false, &observingReader{
		text: "yes\n5.4.0\n",
		onGet: func() {
			opensAtPrompt = base.opens
		},
	}
	if err := run(ctxT(t), o); err != nil {
		t.Fatalf("Darwin-style deferred open failed: err=%v\n%s", err, o.Out)
	}
	if opensAtPrompt != 0 {
		t.Fatalf("USB interface was opened before confirmation prompt completed (opensAtPrompt=%d)", opensAtPrompt)
	}
	if base.opens != 1 || base.calls != 1 {
		t.Fatalf("opens=%d calls=%d, want 1 open and 1 write", base.opens, base.calls)
	}
	if len(deck.seqs) != 1 || deck.seqs[0] != 1 {
		t.Fatalf("expected r1 initial seq=[1], got %v", deck.seqs)
	}
	if deck.maxChunk != azupdate.DefaultChunkSize || azupdate.DefaultChunkSize != 256*1024 {
		t.Fatalf("maxChunk=%d DefaultChunkSize=%d, want 256 KiB", deck.maxChunk, azupdate.DefaultChunkSize)
	}
	sh(t, "e2fsck", "-fn", base.img)

	// 2. Safe pre-write retries only: openUSB transient drop (seq=1) -> ErrNoPartition (seq=1,2) -> seq=3 succeeds.
	basePre := &testUSB{info: usbInfo(0x1cc5, 0x2027, "SYSTEM ONE", true), img: filepath.Join(t.TempDir(), "pre-retry.img")}
	preRetry := &persistentAZUSB{testUSB: basePre, failOpenCount: 1, noPartitionRounds: 1}
	oPre := testOpts(t)
	useRelease(oPre, releaseServer(t, b, "", nil))
	oPre.USB = preRetry
	if err := run(ctxT(t), oPre); err != nil {
		t.Fatalf("safe pre-write retries failed: %v\n%s", err, oPre.Out)
	}
	if basePre.opens != 3 || basePre.calls != 1 {
		t.Fatalf("pre-write retries opens=%d calls=%d, want 3 and 1", basePre.opens, basePre.calls)
	}
	wantSeqs := []uint32{1, 2, 3}
	if len(preRetry.seqs) != len(wantSeqs) || preRetry.seqs[0] != 1 || preRetry.seqs[1] != 2 || preRetry.seqs[2] != 3 {
		t.Fatalf("seqs=%v, want %v", preRetry.seqs, wantSeqs)
	}
	sh(t, "e2fsck", "-fn", basePre.img)

	// 3. Mid-write disconnect (MayHaveWritten=true, IOKit 0xe00002eb) NEVER replays into persistent session.
	baseDrop := &testUSB{info: usbInfo(0x1cc5, 0x2027, "SYSTEM ONE", true), img: filepath.Join(t.TempDir(), "never-drop.img")}
	dropDeck := &persistentAZUSB{
		testUSB:        baseDrop,
		failWriteAfter: 6 << 20,
		writeErr:       &usb.Error{Op: "transfer", Kind: usb.Disconnected, MayHaveWritten: true, Err: errors.New("IOKit status 0xe00002eb")},
	}
	oDrop := testOpts(t)
	useRelease(oDrop, releaseServer(t, b, "", nil))
	oDrop.USB = dropDeck
	err := run(ctxT(t), oDrop)
	if err == nil || !proto.IsOutcomeUnknown(err) {
		t.Fatalf("expected OutcomeUnknown on mid-write disconnect, got %v", err)
	}
	if baseDrop.opens != 1 || baseDrop.calls != 0 || len(dropDeck.seqs) != 1 {
		t.Fatalf("must never replay MayHaveWritten disconnect: opens=%d calls=%d seqs=%v", baseDrop.opens, baseDrop.calls, dropDeck.seqs)
	}
	outDrop := oDrop.Out.(*bytes.Buffer).String()
	for _, want := range []string{"Firmware Update Mode", "data-rated USB cable", "from the start"} {
		if !strings.Contains(err.Error(), want) && !strings.Contains(outDrop, want) {
			t.Fatalf("missing %q in guidance err=%v out=%s", want, err, outDrop)
		}
	}

	// 4. Mid-write bulk timeout NEVER retries.
	baseTO := &testUSB{info: usbInfo(0x1cc5, 0x2027, "SYSTEM ONE", true), img: filepath.Join(t.TempDir(), "never-to.img")}
	toDeck := &persistentAZUSB{
		testUSB:        baseTO,
		failWriteAfter: 2 << 20,
		writeErr:       &usb.Error{Op: "transfer", Kind: usb.Timeout, MayHaveWritten: true, Err: context.DeadlineExceeded},
	}
	oTO := testOpts(t)
	useRelease(oTO, releaseServer(t, b, "", nil))
	oTO.USB = toDeck
	err = run(ctxT(t), oTO)
	if err == nil || !proto.IsOutcomeUnknown(err) {
		t.Fatalf("expected OutcomeUnknown on bulk timeout, got %v", err)
	}
	if baseTO.opens != 1 || baseTO.calls != 0 || len(toDeck.seqs) != 1 {
		t.Fatalf("must never retry timeout: opens=%d calls=%d seqs=%v", baseTO.opens, baseTO.calls, toDeck.seqs)
	}
	if out := oTO.Out.(*bytes.Buffer).String(); !strings.Contains(out, "Firmware Update Mode") || !strings.Contains(out, "data-rated USB cable") {
		t.Fatalf("expected recovery guidance after timeout, got:\n%s", out)
	}

	// 5. Ready-reply timeout after deck entered StatusReady NEVER replays into persistent deck stream.
	baseReadyTO := &testUSB{info: usbInfo(0x1cc5, 0x2027, "SYSTEM ONE", true), img: filepath.Join(t.TempDir(), "never-ready-to.img")}
	readyTODeck := &persistentAZUSB{
		testUSB:         baseReadyTO,
		failReadyReadAt: 1,
		readyReadErr:    &usb.Error{Op: "transfer", Kind: usb.Timeout, MayHaveWritten: false, Err: context.DeadlineExceeded},
	}
	oReadyTO := testOpts(t)
	useRelease(oReadyTO, releaseServer(t, b, "", nil))
	oReadyTO.USB = readyTODeck
	err = run(ctxT(t), oReadyTO)
	if err == nil {
		t.Fatal("expected ready-reply timeout failure")
	}
	if baseReadyTO.opens != 1 || baseReadyTO.calls != 0 || baseReadyTO.payload.Len() != 0 || len(readyTODeck.seqs) != 1 {
		t.Fatalf("ready-reply timeout must never retry or inject headers: opens=%d calls=%d payload=%d seqs=%v",
			baseReadyTO.opens, baseReadyTO.calls, baseReadyTO.payload.Len(), readyTODeck.seqs)
	}
}
