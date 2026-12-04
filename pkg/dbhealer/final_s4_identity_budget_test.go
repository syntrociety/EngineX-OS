package dbhealer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFinalS4EqualHeaderDifferentLibrary(t *testing.T) {
	m, live := seedVerifiedS4Library(t, 30, 4)
	original := finalS4Read(t, live)
	mount := func() {
		t.Helper()
		ctx := context.Background()
		r, err := HealMountWithOptions(ctx, m, MountOptions{DataOnly: true, DeferSnapshot: true})
		if err != nil || !r.Healthy {
			t.Fatalf("deferred mount: %v", err)
		}
		PublishMountSnapshot(ctx, m, &r)
	}
	editS4DB(t, live, "UPDATE Information SET uuid='review-A'")
	mount()
	_, a, err := verifySnapshot(m)
	if err != nil || a.UUID != "review-A" {
		t.Fatalf("A setup: %v, %q", err, a.UUID)
	}
	finalS4Write(t, live, original)
	editS4DB(t, live, "UPDATE Information SET uuid='review-B'")
	size, counter, good, err := readSQLiteHeader(live)
	if err != nil || !good || size != a.Size || counter != a.ChangeCounter {
		t.Fatalf("setup needs equal signatures: size %d/%d counter %d/%d", size, a.Size, counter, a.ChangeCounter)
	}
	mount()
	_, latest, err := verifySnapshot(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(live, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := HealMountDataOnly(m, 0); err != nil {
		return
	}
	conn, err := Open(live, true)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var id string
	if err := conn.QueryRow("SELECT uuid FROM Information").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if id != "review-B" {
		t.Fatalf("same header on two healthy libraries: saved=%s, recovered=%s, want review-B", latest.UUID, id)
	}
}

func TestFinalS4CancelDuringReserveRebuild(t *testing.T) {
	m := t.TempDir()
	dir := filepath.Join(m, "Engine Library", "Database2")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(dir, "m.db")
	if err := os.Rename(reserve12Library(t), live); err != nil {
		t.Fatal(err)
	}
	editS4DB(t, live, "CREATE TABLE ReviewBytes(b BLOB)",
		"WITH RECURSIVE s(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM s WHERE x<1536) INSERT INTO ReviewBytes SELECT zeroblob(16384) FROM s")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	observed := make(chan bool, 1)
	done := make(chan struct{})
	go func() {
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-done:
				observed <- false
				return
			case <-tick.C:
				if _, err := os.Stat(live + ".reserve-rebuild"); err == nil {
					cancel()
					observed <- true
					return
				}
			}
		}
	}()
	_, healErr := HealMountDataOnlyContext(ctx, m, 0)
	close(done)
	if !<-observed {
		t.Fatal("fixture did not observe the active reserve rebuild")
	}
	r, ok, err := Reserve(live)
	if err != nil || !ok {
		t.Fatalf("reserve check: %v", err)
	}
	if r != 12 {
		t.Fatalf("cancelled during rebuild, live reserve changed from 12 to %d, returned %v", r, healErr)
	}
}
