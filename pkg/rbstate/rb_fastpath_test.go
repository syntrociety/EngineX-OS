package rbstate

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestBrowseTagPreservedAcrossWriteBackBumpAndInvalidatedOnCommitOrExport(t *testing.T) {
	dir := t.TempDir()
	snap := New("uuid-1111")
	snap.Header.Format = Format
	snap.Header.Rules = Rules
	snap.Header.Mode = ModeOnDemand
	snap.Header.Commit = 7
	snap.Header.Applied = 1000
	snap.Header.Stamp = "stamp-a"
	snap.Tracks["contents/a.mp3"] = &Track{
		Key:          "contents/a.mp3",
		EngineID:     1,
		AnalysisPath: "/PIONEER/USBANLZ/P001/ANLZ0000.DAT",
		Synced:       []byte{1, 2, 3},
	}

	if err := SaveBrowseIndex(dir, snap); err != nil {
		t.Fatalf("SaveBrowseIndex: %v", err)
	}
	if !BrowseIndexMatches(dir, snap.Header) {
		t.Fatal("BrowseIndexMatches = false right after SaveBrowseIndex")
	}

	// Simulate noteWriteBackCtx pinning BrowseAt/BrowseStamp before advancing Applied/Stamp.
	wbHeader := snap.Header
	wbHeader.BrowseAt = wbHeader.Applied
	wbHeader.BrowseStamp = wbHeader.Stamp
	wbHeader.Applied = 2000
	wbHeader.Stamp = "stamp-b"
	if !BrowseIndexMatches(dir, wbHeader) {
		t.Fatalf("BrowseIndexMatches = false after write-back metadata bump: got %q", BrowseTag(wbHeader))
	}

	// A new commit clearing BrowseStamp must invalidate the browse index.
	commitHdr := wbHeader
	commitHdr.Commit = 8
	commitHdr.BrowseAt, commitHdr.BrowseStamp = 0, ""
	if BrowseIndexMatches(dir, commitHdr) {
		t.Fatal("BrowseIndexMatches accepted stale index after Commit bump")
	}

	// Changing Mode must also invalidate the browse index.
	modeHdr := wbHeader
	modeHdr.Mode = ModeFull
	if BrowseIndexMatches(dir, modeHdr) {
		t.Fatal("BrowseIndexMatches accepted index across Mode change")
	}
}

func TestComputeAllSettled(t *testing.T) {
	if ComputeAllSettled(nil) {
		t.Fatal("ComputeAllSettled(nil) = true, want false")
	}
	snap := New("uuid-2222")
	snap.Tracks["contents/native.mp3"] = &Track{Key: "contents/native.mp3", Native: true}
	snap.Tracks["contents/one.mp3"] = &Track{Key: "contents/one.mp3", Synced: []byte{9}}
	if !ComputeAllSettled(snap) {
		t.Fatal("ComputeAllSettled = false when all non-native tracks have Synced")
	}
	snap.Tracks["contents/two.mp3"] = &Track{Key: "contents/two.mp3"}
	if ComputeAllSettled(snap) {
		t.Fatal("ComputeAllSettled = true with unsettled track")
	}
}

func TestLoadBytesContextMatchesLoadReader(t *testing.T) {
	dir := t.TempDir()
	snap := New("uuid-bytes-1")
	snap.Header.Format = Format
	snap.Header.Rules = Rules
	snap.Header.Mode = ModeOnDemand
	snap.Header.Commit = 3
	snap.Header.Applied = 1234
	snap.Header.Stamp = "stamp-bytes"
	snap.Lists["l1"] = &List{Key: "l1", EngineID: 1, Hash: "list-hash-1"}
	snap.Tracks["contents/one.mp3"] = &Track{
		Key:          "contents/one.mp3",
		EngineID:     1,
		Rel:          "Contents/one.mp3",
		AnalysisPath: "/PIONEER/USBANLZ/P001/ANLZ0000.DAT",
		Synced:       []byte{4, 5, 6},
	}
	if err := snap.Save(dir); err != nil {
		t.Fatalf("Save: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, SnapshotName))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	gotBytes, err := LoadBytesContext(context.Background(), raw)
	if err != nil {
		t.Fatalf("LoadBytesContext: %v", err)
	}
	gotLoad, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(gotBytes, gotLoad) {
		t.Fatalf("LoadBytesContext mismatch vs Load:\ngot:  %+v\nwant: %+v", gotBytes, gotLoad)
	}
	if _, err := LoadBytesContext(context.Background(), raw[:len(raw)-2]); err == nil {
		t.Fatal("expected LoadBytesContext error on truncated snapshot")
	}
	corrupt := append([]byte(nil), raw...)
	corrupt[len(corrupt)-4] ^= 0xff
	if _, err := LoadBytesContext(context.Background(), corrupt); err == nil {
		t.Fatal("expected LoadBytesContext error on corrupt checksum")
	}
}
