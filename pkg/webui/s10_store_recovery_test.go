package webui

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// #336 S10: a store change takes the file from the path before it puts the next one
// there. A crash between the two steps leaves the login beside the path; the next start
// puts it back, unless a newer login is at the path already.
func TestS10InterruptedStoreChangeIsFinishedAtStart(t *testing.T) {
	const (
		taken = `{"accessToken":"taken-access","refreshToken":"taken-refresh"}`
		newer = `{"accessToken":"newer-access","refreshToken":"newer-refresh"}`
	)
	for _, tc := range []struct {
		name, atPath, want string
	}{
		{"no-login-at-the-path", "", taken},
		{"a-newer-login-at-the-path", newer, newer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			f := filepath.Join(dir, "tidal-auth.json")
			if err := os.WriteFile(filepath.Join(dir, tidalAuthRetiredName), []byte(taken), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.atPath != "" {
				if err := os.WriteFile(f, []byte(tc.atPath), 0600); err != nil {
					t.Fatal(err)
				}
			}
			s := New(Config{StateDir: dir, UIDir: t.TempDir()}, nil)
			defer s.Close()
			if !s.tidal.hasRealAuth() {
				t.Error("the gateway reports no login")
			}
			// A store change, here a logout of a login without a refresh grant that does
			// not apply, also finishes the interrupted one.
			s.tidal.clearAuthWithoutRefreshGrant()
			if b, err := os.ReadFile(f); err != nil || string(b) != tc.want {
				t.Errorf("stored login %q (%v), want %q", b, err, tc.want)
			}
			if _, err := os.Lstat(filepath.Join(dir, tidalAuthRetiredName)); !os.IsNotExist(err) {
				t.Errorf("the retired file is still there: %v", err)
			}
		})
	}
}

// #336 S10: a login without a refresh grant is removed because nothing can renew it. That
// is decided on the generation that is removed: a full login installed after the partial
// one was read stays.
func TestS10PartialLoginIsRemovedOnlyAsTheGenerationRead(t *testing.T) {
	const fresh = `{"accessToken":"fresh-access","refreshToken":"fresh-refresh"}`
	for _, when := range []string{"opened", "decided", "taken", "never"} {
		t.Run(when, func(t *testing.T) {
			dir := t.TempDir()
			f := filepath.Join(dir, "tidal-auth.json")
			if err := os.WriteFile(f, []byte(`{"accessToken":"partial-access"}`), 0600); err != nil {
				t.Fatal(err)
			}
			s := New(Config{StateDir: dir, UIDir: t.TempDir()}, nil)
			defer s.Close()
			var installed atomic.Bool
			authStoreStepHook = func(step string) {
				if step == when && installed.CompareAndSwap(false, true) {
					tmp := filepath.Join(dir, "re-pair.tmp")
					if err := os.WriteFile(tmp, []byte(fresh), 0600); err != nil {
						t.Error(err)
					}
					if err := os.Rename(tmp, f); err != nil {
						t.Error(err)
					}
				}
			}
			defer func() { authStoreStepHook = nil }()
			s.tidal.clearAuthWithoutRefreshGrant()
			b, err := os.ReadFile(f)
			if when == "never" {
				if !os.IsNotExist(err) {
					t.Errorf("the partial login is still stored: %q %v", b, err)
				}
				return
			}
			if !installed.Load() {
				t.Fatalf("the store change never reached the step %q", when)
			}
			if err != nil || string(b) != fresh {
				t.Errorf("the fresh login was lost or changed: %q (%v)", b, err)
			}
			if a := s.tidal.realAuth(); a.RefreshToken != "fresh-refresh" {
				t.Errorf("the gateway's cached login %+v is not the stored one", a)
			}
		})
	}
}
