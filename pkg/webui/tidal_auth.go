package webui

// Real TIDAL credentials live independently of Engine's shared gateway account.
// Engine may replace that account with local tokens when another source opens.
import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Cd1s/EngineX-OS/internal/migration"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

type tidalAuth struct {
	AccessToken  string `json:"accessToken,omitempty"`
	RefreshToken string `json:"refreshToken,omitempty"`
	UserID       any    `json:"userId,omitempty"`
	CountryCode  string `json:"countryCode,omitempty"`
	ClientID     string `json:"clientId,omitempty"`
}

type authLoadState int

const (
	authStoreMissing authLoadState = iota // tidal-auth.json confirmed absent (or no StateDir)
	authStoreLoaded                       // tidal-auth.json opened, read, and parsed cleanly as JSON
	authStoreError                        // tidal-auth.json exists or failed stat/open/read/JSON parse
)

func isSyntheticTidalToken(tok string) bool {
	switch strings.TrimSpace(tok) {
	case "", "enginex", "enginex-token", "enginex-refresh", migration.Token, migration.RefreshToken:
		return true
	}
	return false
}

func (g *tidalGateway) authPath() string {
	if g.s == nil || g.s.cfg.StateDir == "" {
		return ""
	}
	return filepath.Join(g.s.cfg.StateDir, "tidal-auth.json")
}

func (g *tidalGateway) uncertainPath() string {
	if g.s == nil || g.s.cfg.StateDir == "" {
		return ""
	}
	return filepath.Join(g.s.cfg.StateDir, "tidal-refresh-uncertain")
}

func refreshGrantDigest(refreshToken string) string {
	if isSyntheticTidalToken(refreshToken) {
		return ""
	}
	sum := sha256.Sum256([]byte(refreshToken))
	return hex.EncodeToString(sum[:])
}

func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func syncDir(dir string) error {
	df, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := df.Sync()
	closeErr := df.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

// Two lists of refresh grants, one SHA-256 digest per line, name the grants that are never
// sent again (#336 S10):
//   - tidal-refresh-uncertain, the in-flight marker: grants that were sent and whose answer
//     is not known. A grant is added before it is sent and leaves once the answer is known.
//   - tidal-refresh-spent: grants that TIDAL refused or replaced, and grants in flight when a pairing
//     replaced the login. Nothing is ever taken out of it.
//
// A grant on either list is never sent, imported into the store or restored there. A grant
// leaves both lists only on access renewal without rotation or when it never left the deck (a
// pre-connect failure, or a marker that could not be made durable).

func (g *tidalGateway) spentPath() string {
	if g.s == nil || g.s.cfg.StateDir == "" {
		return ""
	}
	return filepath.Join(g.s.cfg.StateDir, "tidal-refresh-spent")
}

// readGrantList returns the digests in the list at p. A missing list is empty. An
// unreadable, empty or corrupt one is an error, and callers fail closed on it.
func readGrantList(p string) (set []string, err error) {
	err = scanGrantList(p, func(d string) { set = append(set, d) })
	return set, err
}

// Scan every line, including those after a match, so a corrupt history fails closed.
func scanGrantList(p string, visit func(string)) error {
	if p == "" {
		return errors.New("TIDAL state directory unavailable")
	}
	f, err := os.Open(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	seen := false
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if !isSHA256Hex(line) {
			return errors.New("corrupt TIDAL grant list")
		}
		visit(line)
		seen = true
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if !seen {
		return errors.New("empty TIDAL grant list")
	}
	return nil
}

// writeGrantList replaces the list at p by set, durably (temp write + fsync + rename + dir
// fsync), or removes it when set is empty. renamed reports that the list on disk was
// replaced even though err says the change may not be durable.
func writeGrantList(p string, set []string, write func(string, []byte) error) (renamed bool, err error) {
	if p == "" {
		return false, errors.New("TIDAL state directory unavailable")
	}
	dir := filepath.Dir(p)
	if len(set) == 0 {
		if err := os.Remove(p); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return false, err
		}
		return true, syncDir(dir)
	}
	tmpName, _, err := stageTidalFile(p, []byte(strings.Join(set, "\n")+"\n"), write)
	if err != nil {
		return false, err
	}
	defer os.Remove(tmpName)
	if err := os.Rename(tmpName, p); err != nil {
		return false, err
	}
	return true, syncDir(dir)
}

func grantListHas(set []string, digest string) bool {
	for _, d := range set {
		if d == digest {
			return true
		}
	}
	return false
}

// neverSendLocked reports whether refreshToken is on either list. err is set when a list
// cannot be read; every caller then treats the grant as never to be sent. Caller holds
// authMu.
func (g *tidalGateway) neverSendLocked(refreshToken string) (bool, error) {
	digest := refreshGrantDigest(refreshToken)
	if digest == "" {
		return false, nil
	}
	if g.uncertainGrant == digest {
		return true, nil
	}
	for _, p := range []string{g.uncertainPath(), g.spentPath()} {
		found := false
		err := scanGrantList(p, func(d string) { found = found || d == digest })
		if err != nil || found {
			return found, err
		}
	}
	return false, nil
}

// Check a returned grant under the same lock that publishes the pairing or rotation.
func (g *tidalGateway) checkReturnedGrantLocked(refresh string) error {
	if blocked, err := g.neverSendLocked(refresh); blocked || err != nil {
		return fmt.Errorf("cannot accept returned TIDAL grant: %w", errTidalTransient)
	}
	return nil
}

// settleGrantLocked takes refreshToken's grant out of the in-flight marker, and nothing
// else. Only two outcomes do this: TIDAL kept the grant on renewal, or the request never left the deck.
// Caller holds authMu.
func (g *tidalGateway) settleGrantLocked(refreshToken string) {
	digest := refreshGrantDigest(refreshToken)
	if digest == "" {
		return
	}
	if g.uncertainGrant == digest {
		g.uncertainGrant = ""
	}
	set, err := readGrantList(g.uncertainPath())
	if err != nil || !grantListHas(set, digest) {
		return
	}
	rest := set[:0:0]
	for _, d := range set {
		if d != digest {
			rest = append(rest, d)
		}
	}
	_, _ = writeGrantList(g.uncertainPath(), rest, nil)
}

// spendGrantsLocked moves grants from the in-flight marker to the spent list: TIDAL has
// refused or replaced them, or a pairing replaced their login. digests
// nil moves every grant in the marker. A grant leaves the marker only once the spent list
// holds it durably. Caller holds authMu.
func (g *tidalGateway) spendGrantsLocked(digests []string) {
	inFlight, inErr := readGrantList(g.uncertainPath())
	if digests == nil {
		if inErr != nil {
			return // unreadable: the marker stays and keeps failing closed
		}
		digests = inFlight
		if g.uncertainGrant != "" {
			digests = append(digests, g.uncertainGrant)
		}
	}
	if len(digests) == 0 {
		return
	}
	spent, err := readGrantList(g.spentPath())
	if err != nil {
		return
	}
	added := false
	for _, d := range digests {
		if d != "" && !grantListHas(spent, d) {
			spent, added = append(spent, d), true
		}
	}
	if added {
		if _, err := writeGrantList(g.spentPath(), spent, g.persistAuth); err != nil {
			return
		}
	}
	if inErr != nil {
		return
	}
	rest := inFlight[:0:0]
	for _, d := range inFlight {
		if !grantListHas(digests, d) {
			rest = append(rest, d)
		}
	}
	if grantListHas(digests, g.uncertainGrant) {
		g.uncertainGrant = ""
	}
	if len(rest) != len(inFlight) {
		_, _ = writeGrantList(g.uncertainPath(), rest, nil)
	}
}

// clearUncertainIfGrant takes refreshToken's grant out of the in-flight marker because it
// never left the deck (a pre-connect failure on every attempt).
func (g *tidalGateway) clearUncertainIfGrant(refreshToken string) {
	g.authMu.Lock()
	defer g.authMu.Unlock()
	g.settleGrantLocked(refreshToken)
}

// spendGrant records that TIDAL answered for refreshToken without a stored rotation: it
// refused it, or the rotated pair could not be stored. The grant is never sent again.
func (g *tidalGateway) spendGrant(refreshToken string) {
	if digest := refreshGrantDigest(refreshToken); digest != "" {
		g.authMu.Lock()
		defer g.authMu.Unlock()
		g.spendGrantsLocked([]string{digest})
	}
}

// markRefreshUncertain durably adds this rotating refresh grant to the in-flight marker
// before it is sent, so subsequent requests (including after a mid-refresh crash or
// SIGKILL) suppress automatic resubmission without modifying tidal-auth.json. Callers must
// fail closed and avoid sending the grant upstream when this returns an error.
func (g *tidalGateway) markRefreshUncertain(refreshToken string) error {
	digest := refreshGrantDigest(refreshToken)
	if digest == "" {
		return errors.New("invalid TIDAL refresh token")
	}
	g.authMu.Lock()
	defer g.authMu.Unlock()
	p := g.uncertainPath()
	if p == "" {
		return errors.New("TIDAL state directory unavailable")
	}
	if g.persistUncertain != nil {
		if err := g.persistUncertain(p, digest); err != nil {
			return err
		}
		g.uncertainGrant = digest
		return nil
	}
	set, err := readGrantList(p)
	if err != nil {
		return err
	}
	if grantListHas(set, digest) {
		g.uncertainGrant = digest
		return nil
	}
	renamed, err := writeGrantList(p, append(set, digest), nil)
	if err != nil {
		if renamed {
			// Not durable, and the grant is not sent: it never left, so take it out again.
			if _, rerr := writeGrantList(p, set, nil); rerr != nil {
				g.uncertainGrant = digest
			}
		}
		return err
	}
	g.uncertainGrant = digest
	return nil
}

// isRefreshUncertain reports whether refreshToken must not be sent: a list names it, or a
// list cannot be read (fail closed).
func (g *tidalGateway) isRefreshUncertain(refreshToken string) bool {
	if refreshGrantDigest(refreshToken) == "" {
		return false
	}
	g.authMu.Lock()
	defer g.authMu.Unlock()
	never, err := g.neverSendLocked(refreshToken)
	return never || err != nil
}

// Caller holds authMu. Reuse the cached snapshot while tidal-auth.json is
// unchanged on disk so healthy bearer requests do not open or decode the file.
func (g *tidalGateway) readAuthState() (tidalAuth, authLoadState) {
	p := g.authPath()
	if p == "" {
		return tidalAuth{}, authStoreMissing
	}
	st, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		// A crash between the two steps of a store change leaves the login beside the path.
		if rerr := g.recoverRetiredAuthLocked(); rerr != nil {
			// It is still there, the only copy: the store is not empty, only unreadable.
			g.authCache = tidalAuth{}
			g.authInfo = nil
			g.authLoaded = false
			return tidalAuth{}, authStoreError
		}
		st, err = os.Stat(p)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			g.authCache = tidalAuth{}
			g.authInfo = nil
			g.authLoaded = true
			return tidalAuth{}, authStoreMissing
		}
		return tidalAuth{}, authStoreError
	}
	if g.authLoaded && g.authInfo != nil && os.SameFile(g.authInfo, st) && g.authInfo.Size() == st.Size() && g.authInfo.ModTime().Equal(st.ModTime()) {
		return g.authCache, authStoreLoaded
	}
	f, err := os.Open(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			g.authCache = tidalAuth{}
			g.authInfo = nil
			g.authLoaded = true
			return tidalAuth{}, authStoreMissing
		}
		g.authCache = tidalAuth{}
		g.authInfo = nil
		g.authLoaded = false
		return tidalAuth{}, authStoreError
	}
	defer f.Close()
	opened, statErr := f.Stat()
	b, readErr := io.ReadAll(io.LimitReader(f, 1<<20))
	if statErr != nil || readErr != nil {
		g.authCache = tidalAuth{}
		g.authInfo = nil
		g.authLoaded = false
		return tidalAuth{}, authStoreError
	}
	var a tidalAuth
	if json.Unmarshal(b, &a) != nil {
		g.authCache = tidalAuth{}
		g.authInfo = nil
		g.authLoaded = false
		return tidalAuth{}, authStoreError
	}
	g.authCache = a
	g.authInfo = opened
	g.authLoaded = true
	return a, authStoreLoaded
}

func (g *tidalGateway) loadRealAuth() (tidalAuth, authLoadState) {
	g.authMu.Lock()
	defer g.authMu.Unlock()
	return g.readAuthState()
}

func (g *tidalGateway) realAuth() tidalAuth {
	a, _ := g.loadRealAuth()
	return a
}

func (g *tidalGateway) hasRealAuth() bool {
	a := g.realAuth()
	return !isSyntheticTidalToken(a.RefreshToken) || !isSyntheticTidalToken(a.AccessToken)
}

// clearRealAuth removes the login that is stored now: an explicit logout. It settles no
// grant, so the marker stays as it is.
func (g *tidalGateway) clearRealAuth() error {
	g.authMu.Lock()
	defer g.authMu.Unlock()
	gen := g.openAuthGenerationLocked()
	defer gen.close()
	_, err := g.removeAuthGenerationLocked(gen)
	return err
}

// clearAuthWithoutRefreshGrant removes the stored login when the generation that is there
// now holds no real refresh grant, so nothing can renew it. The check is made on the
// generation that is removed, not on one read earlier. It reports true when no login is
// stored afterwards, so the caller's "not logged in" stands. It reports false when the
// store holds another login by now (one that arrived before or while this removed the
// partial one), cannot be read, or could not be changed: a 401 then would log Engine out
// of a login that may work, so the caller answers 503.
func (g *tidalGateway) clearAuthWithoutRefreshGrant() bool {
	g.authMu.Lock()
	defer g.authMu.Unlock()
	gen := g.openAuthGenerationLocked()
	defer gen.close()
	if gen.state == authStoreMissing {
		return true
	}
	if gen.state != authStoreLoaded || !isSyntheticTidalToken(gen.auth.RefreshToken) {
		return false
	}
	removed, err := g.removeAuthGenerationLocked(gen)
	if err != nil || !removed {
		return false
	}
	_, err = os.Lstat(g.authPath())
	return errors.Is(err, os.ErrNotExist)
}

// removeAuthGenerationLocked removes gen. It reports false and removes nothing when the
// store is empty or holds another generation by now. The marker is not touched: only a
// caller that settled a grant takes it out. Caller holds authMu.
func (g *tidalGateway) removeAuthGenerationLocked(gen authGeneration) (bool, error) {
	if gen.state == authStoreMissing {
		g.authCache = tidalAuth{}
		g.authInfo = nil
		g.authLoaded = true
		return false, nil
	}
	applied, _, err := g.swapAuthGenerationLocked(gen, nil)
	if err != nil || !applied {
		return false, err
	}
	g.authCache = tidalAuth{}
	g.authInfo = nil
	g.authLoaded = true
	return true, nil
}

// clearRealAuthIfRefresh removes the stored login after TIDAL refused its refresh grant.
// It reports true when the store held exactly that grant, and false with a nil error when
// no refresh grant is stored at all: in both cases the refusal stands. When the store
// holds another grant by now, cannot be read, or is replaced while this looks at it, it
// removes nothing and returns errTidalGrantNotCurrent: only the generation that holds the
// refused grant is ever removed.
func (g *tidalGateway) clearRealAuthIfRefresh(refresh string) (bool, error) {
	g.authMu.Lock()
	defer g.authMu.Unlock()
	gen := g.openAuthGenerationLocked()
	defer gen.close()
	a, state := gen.auth, gen.state
	if state == authStoreError {
		return false, fmt.Errorf("TIDAL auth store unreadable: %w", errTidalGrantNotCurrent)
	}
	if state == authStoreLoaded && a.RefreshToken != refresh && !isSyntheticTidalToken(a.RefreshToken) {
		return false, errTidalGrantNotCurrent
	}
	if state != authStoreLoaded || a.RefreshToken != refresh {
		return false, nil
	}
	removed, err := g.removeAuthGenerationLocked(gen)
	if err != nil {
		return false, err
	}
	if !removed {
		// Another login took its place between the read and the removal.
		return false, errTidalGrantNotCurrent
	}
	if _, err := os.Lstat(g.authPath()); err == nil {
		// A login was installed while the refused one was being removed. The refused
		// one is gone, but a 401 now would log Engine out of the new one.
		return false, errTidalGrantNotCurrent
	}
	return true, nil
}

// saveRealAuth stores a new login, the answer of a device-code pairing, as a whole: nothing
// of the login it replaces is merged into it. Grants still in flight belonged to the
// replaced login; they move to the spent list and are never sent again.
func (g *tidalGateway) saveRealAuth(in tidalAuth) error {
	g.authMu.Lock()
	defer g.authMu.Unlock()
	if err := g.checkReturnedGrantLocked(in.RefreshToken); err != nil {
		return err
	}
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 4; attempt++ {
		gen := g.openAuthGenerationLocked()
		applied, info, err := g.swapAuthGenerationLocked(gen, b)
		gen.close()
		if err != nil {
			return err
		}
		if applied {
			g.stampAuthCacheLocked(in, info)
			g.spendGrantsLocked(nil)
			return nil
		}
		// Another login arrived in between; the pairing replaces that one.
	}
	return fmt.Errorf("TIDAL auth store kept changing: %w", errTidalGrantNotCurrent)
}

// stampAuthCacheLocked stamps the cache from the file a store change wrote, not from
// whatever is at the path. Caller holds authMu.
func (g *tidalGateway) stampAuthCacheLocked(a tidalAuth, info os.FileInfo) {
	if info != nil {
		g.authCache = a
		g.authInfo = info
		g.authLoaded = true
	} else {
		g.authCache = tidalAuth{}
		g.authInfo = nil
		g.authLoaded = false
	}
}

// Only the login that submitted the grant may receive this access token.
func (g *tidalGateway) saveRefreshedAuth(orig string, in tidalAuth, hasReplacement bool) error {
	g.authMu.Lock()
	defer g.authMu.Unlock()
	if hasReplacement {
		// Even if publication fails, a replaced grant must never be seeded or sent again.
		defer g.spendGrantsLocked([]string{refreshGrantDigest(orig)})
		if isSyntheticTidalToken(in.RefreshToken) {
			return errTidalTransient
		}
		if err := g.checkReturnedGrantLocked(in.RefreshToken); err != nil {
			return err
		}
	}
	if isSyntheticTidalToken(in.AccessToken) {
		return errTidalTransient
	}
	if !hasReplacement {
		// An omitted or echoed grant remains reusable even if storing the new access token fails.
		defer g.settleGrantLocked(orig)
	}
	return g.updateRealAuthLocked(in, false, func(gen authGeneration) bool {
		return gen.state == authStoreLoaded && gen.auth.RefreshToken == orig
	})
}

// Captured Engine requests may fill missing credentials, but cannot overwrite a
// rotated token. Make that decision under authMu together with the disk update.
func (g *tidalGateway) updateRealAuth(in tidalAuth, fillOnly bool) error {
	g.authMu.Lock()
	defer g.authMu.Unlock()
	if fillOnly {
		// Every Engine request comes through here. The cached snapshot answers the
		// usual case, nothing to fill, without opening the file; only a merge that
		// writes opens the generation it then replaces.
		a, state := g.readAuthState()
		if state == authStoreError {
			return nil
		}
		if (isSyntheticTidalToken(in.AccessToken) || !isSyntheticTidalToken(a.AccessToken)) &&
			(isSyntheticTidalToken(in.RefreshToken) || !isSyntheticTidalToken(a.RefreshToken)) &&
			(in.ClientID == "" || a.ClientID != "") {
			return nil
		}
	}
	return g.updateRealAuthLocked(in, fillOnly, nil)
}

// updateRealAuthLocked merges in into the stored login. The merge is made on the
// generation that is then replaced; when the store is replaced from outside in between,
// the merge is made again on the new generation. current, when set, must hold for the
// generation that is replaced. Caller holds authMu.
func (g *tidalGateway) updateRealAuthLocked(in tidalAuth, fillOnly bool, current func(authGeneration) bool) error {
	for attempt := 0; attempt < 4; attempt++ {
		done, err := g.updateAuthGenerationLocked(in, fillOnly, current)
		if done || err != nil {
			return err
		}
	}
	return fmt.Errorf("TIDAL auth store kept changing: %w", errTidalGrantNotCurrent)
}

func (g *tidalGateway) updateAuthGenerationLocked(in tidalAuth, fillOnly bool, current func(authGeneration) bool) (done bool, err error) {
	gen := g.openAuthGenerationLocked()
	defer gen.close()
	if current != nil && !current(gen) {
		return true, errTidalGrantNotCurrent
	}
	a, state := gen.auth, gen.state
	if fillOnly {
		if state == authStoreError {
			// Do not clobber an unreadable/transiently failing store with captured tokens.
			return true, nil
		}
		if !isSyntheticTidalToken(a.AccessToken) {
			in.AccessToken = ""
		}
		if !isSyntheticTidalToken(a.RefreshToken) {
			in.RefreshToken = ""
		}
		if a.ClientID != "" {
			in.ClientID = ""
		}
		if !isSyntheticTidalToken(in.RefreshToken) {
			// A grant the marker names is never taken in from Engine's request.
			if never, mErr := g.neverSendLocked(in.RefreshToken); never || mErr != nil {
				in.RefreshToken = ""
			}
		}
		if isSyntheticTidalToken(in.AccessToken) && isSyntheticTidalToken(in.RefreshToken) && in.ClientID == "" {
			return true, nil
		}
	}
	if !isSyntheticTidalToken(in.AccessToken) {
		a.AccessToken = in.AccessToken
	}
	if !isSyntheticTidalToken(in.RefreshToken) {
		a.RefreshToken = in.RefreshToken
	}
	if in.UserID != nil {
		a.UserID = in.UserID
	}
	if in.CountryCode != "" {
		a.CountryCode = in.CountryCode
	}
	if in.ClientID != "" {
		a.ClientID = in.ClientID
	}
	if g.authPath() == "" {
		return true, errors.New("TIDAL state directory unavailable")
	}
	b, err := json.Marshal(a)
	if err != nil {
		return true, err
	}
	applied, info, err := g.swapAuthGenerationLocked(gen, b)
	if !applied {
		// On an error the store is as it was. Without one, another generation is at
		// the path by now and the merge is made again on that one.
		return err != nil, err
	}
	g.stampAuthCacheLocked(a, info)
	return true, err
}

var (
	errTidalAuthInvalid = errors.New("TIDAL login expired")
	errTidalTransient   = errors.New("temporary TIDAL connection error")
	// errTidalGrantNotCurrent: TIDAL answered for a refresh grant (it refused it, or it
	// rotated it), but by then the store holds another grant (a new pairing, or a rotation
	// another request finished), is empty or cannot be read. The answer says nothing about
	// the login in use, so the store stays as it is and the request gets the temporary
	// 503, never the 401 that logs Engine out.
	errTidalGrantNotCurrent = fmt.Errorf("the TIDAL grant is not the stored login: %w", errTidalTransient)
)

const tidalRetryBackoff = 150 * time.Millisecond

func tidalNotLoggedIn(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	io.WriteString(w, `{"status":401,"subStatus":6001,"userMessage":"Not logged in"}`)
}

func tidalTemporarilyUnavailable(w http.ResponseWriter) {
	log.Print("stream-sync: TIDAL refresh temporarily unavailable, keeping session")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	io.WriteString(w, `{"status":503,"userMessage":"Temporary TIDAL connection error"}`)
}

// isTidalSessionLogout401 reports whether a TIDAL 401 response body will drive
// Engine's TidalAPI::handleErrors into StreamingLogoutEvent -> onLoggedOut ->
// unloadFromProvider (subStatus 6001, 6002, 11001, 11002, 11003, 11101, or
// absent/empty). Observable non-zero subStatuses outside that set (such as
// 4005 track restrictions on GET) do not log out the session and pass through
// untouched; HTTP HEAD carries no response body (RFC 9110 §9.3.2), so its
// empty body is conservatively treated as a session error to keep the session.
func isTidalSessionLogout401(body []byte) bool {
	if len(bytes.TrimSpace(body)) == 0 {
		return true
	}
	var v struct {
		SubStatus int `json:"subStatus"`
	}
	if json.Unmarshal(body, &v) != nil || v.SubStatus == 0 {
		return true
	}
	switch v.SubStatus {
	case 6001, 6002, 11001, 11002, 11003, 11101:
		return true
	}
	return false
}

// Mark a failed attempt safe only if no connection was assigned for HTTP transmission.
var errTidalNotSent = errors.New("TIDAL request was not sent")

type tidalGrantTransport struct{ http.RoundTripper }

func (t tidalGrantTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	var acquiring, assigned atomic.Bool
	trace := &httptrace.ClientTrace{
		GetConn:      func(string) { acquiring.Store(true) },
		GotConn:      func(httptrace.GotConnInfo) { assigned.Store(true) },
		WroteHeaders: func() { assigned.Store(true) },
		WroteRequest: func(httptrace.WroteRequestInfo) { assigned.Store(true) },
	}
	resp, err := t.RoundTripper.RoundTrip(r.WithContext(httptrace.WithClientTrace(r.Context(), trace)))
	if err != nil && !assigned.Load() {
		var dns *net.DNSError
		var op *net.OpError
		if acquiring.Load() || errors.As(err, &dns) || (errors.As(err, &op) && op.Op == "dial") {
			return resp, errors.Join(errTidalNotSent, err)
		}
	}
	return resp, err
}

func isTransientUpstreamStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func parseOAuthErrorCode(body []byte) string {
	var v struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &v) != nil {
		return ""
	}
	return strings.TrimSpace(v.Error)
}

// knownSafeOAuthErrorLabel maps an upstream OAuth error code to a fixed,
// credential-free diagnostic label so raw response bytes are never logged.
func knownSafeOAuthErrorLabel(code string) string {
	switch code {
	case "invalid_client", "unauthorized_client", "invalid_request",
		"unsupported_grant_type", "invalid_scope",
		"temporarily_unavailable", "server_error":
		return code
	default:
		return "unrecognized"
	}
}

func logNonRevocationOAuthError(statusCode int, oauthErr string) {
	label := knownSafeOAuthErrorLabel(oauthErr)
	switch label {
	case "invalid_client", "unauthorized_client", "invalid_request", "unsupported_grant_type", "invalid_scope":
		log.Printf("stream-sync: TIDAL OAuth client/request error (%s, HTTP %d), keeping session", label, statusCode)
	default:
		log.Printf("stream-sync: TIDAL token endpoint returned non-revocation HTTP %d (%s), keeping session", statusCode, label)
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// Capture only the Engine streaming boundary, never console credentials. Keep
// the form body intact for ReverseProxy and reject unbounded token requests.
func (g *tidalGateway) captureAuth(r *http.Request, clean string) (url.Values, error) {
	form := url.Values{}
	if strings.HasSuffix(clean, "/oauth2/token") && r.Method == http.MethodPost {
		b, err := io.ReadAll(io.LimitReader(r.Body, 65537))
		if err != nil || len(b) > 65536 {
			return nil, errors.New("invalid TIDAL token request")
		}
		r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(b))
		r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
		form, err = url.ParseQuery(string(b))
		if err != nil {
			return nil, errors.New("invalid TIDAL token request")
		}
	}
	a := tidalAuth{RefreshToken: form.Get("refresh_token"), ClientID: form.Get("client_id")}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		a.AccessToken = strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	}
	if !isSyntheticTidalToken(a.AccessToken) || !isSyntheticTidalToken(a.RefreshToken) {
		if err := g.updateRealAuth(a, true); err != nil {
			return nil, errors.New("could not save TIDAL login")
		}
	}
	return form, nil
}

// Device pairing has no bearer token yet. Every other real-TIDAL request must
// carry real credentials or recover them from the independent owner store.
func (g *tidalGateway) prepareRealAuth(w http.ResponseWriter, r *http.Request, clean string, form url.Values) bool {
	deviceGrant := form.Get("grant_type") == "urn:ietf:params:oauth:grant-type:device_code"
	if strings.HasSuffix(clean, "/oauth2/device_authorization") || (strings.HasSuffix(clean, "/oauth2/token") && deviceGrant) {
		// A leftover local bearer is never part of a device pairing request.
		if isSyntheticTidalToken(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) {
			r.Header.Del("Authorization")
		}
		return true
	}
	if strings.HasSuffix(clean, "/oauth2/token") {
		if form.Get("grant_type") == "refresh_token" {
			a, state := g.loadRealAuth()
			if state == authStoreError {
				tidalTemporarilyUnavailable(w)
				return false
			}
			if isSyntheticTidalToken(a.RefreshToken) {
				if state == authStoreLoaded && !g.clearAuthWithoutRefreshGrant() {
					// Another login is stored by now: not a logout.
					tidalTemporarilyUnavailable(w)
					return false
				}
				tidalNotLoggedIn(w)
				return false
			}
			if g.isRefreshUncertain(a.RefreshToken) {
				tidalTemporarilyUnavailable(w)
				return false
			}
			form.Set("refresh_token", a.RefreshToken)
			if form.Get("client_id") == "" && a.ClientID != "" {
				form.Set("client_id", a.ClientID)
			}
			body := form.Encode()
			r.Body = io.NopCloser(strings.NewReader(body))
			r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil }
			r.ContentLength = int64(len(body))
		}
		if form.Has("refresh_token") && isSyntheticTidalToken(form.Get("refresh_token")) {
			tidalNotLoggedIn(w)
			return false
		}
		// OAuth grants authenticate with their form/client credentials. A local
		// bearer must not cause a second refresh before a rotating-token grant.
		if isSyntheticTidalToken(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) {
			r.Header.Del("Authorization")
		}
		return true
	}
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(h, "Bearer ") || !strings.HasSuffix(clean, "/oauth2/token") {
		bearer := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
		a, state := g.loadRealAuth()
		if state == authStoreError {
			if isSyntheticTidalToken(bearer) {
				tidalTemporarilyUnavailable(w)
				return false
			}
			return true
		}
		if isSyntheticTidalToken(bearer) {
			if isSyntheticTidalToken(a.AccessToken) {
				var err error
				a, err = g.refreshRealAuth(r.Context(), a.AccessToken)
				if err != nil {
					if errors.Is(err, errTidalAuthInvalid) {
						tidalNotLoggedIn(w)
					} else {
						tidalTemporarilyUnavailable(w)
					}
					return false
				}
			}
			r.Header.Set("Authorization", "Bearer "+a.AccessToken)
		} else if !isSyntheticTidalToken(a.AccessToken) && a.AccessToken != bearer {
			// Engine keeps its pre-rotation access token in memory after gateway-side
			// refresh; upgrade outgoing requests to the current rotated token so later
			// expiries refresh cleanly instead of passing a 401 back to Engine.
			r.Header.Set("Authorization", "Bearer "+a.AccessToken)
		}
	}
	return true
}

// tidalDeviceCodeGrant is the grant type of a device-code pairing, the only answer that
// is stored as a new login.
const tidalDeviceCodeGrant = "urn:ietf:params:oauth:grant-type:device_code"

func (g *tidalGateway) tokenResponse(resp *http.Response, grantType, refresh, clientID string) (oauthErr string, saved bool, err error) {
	b, readErr := io.ReadAll(io.LimitReader(resp.Body, 1048577))
	resp.Body.Close()
	if readErr != nil || len(b) > 1048576 {
		return "", false, errors.New("invalid TIDAL token response")
	}
	resp.Body = io.NopCloser(bytes.NewReader(b))
	if resp.StatusCode == http.StatusOK {
		var v struct {
			Access  string          `json:"access_token"`
			Refresh json.RawMessage `json:"refresh_token"`
			User    struct {
				ID      any    `json:"userId"`
				Country string `json:"countryCode"`
			} `json:"user"`
		}
		decoded := json.Unmarshal(b, &v) == nil
		var replacement string
		if v.Refresh != nil && json.Unmarshal(v.Refresh, &replacement) != nil {
			decoded = false
		}
		pair := tidalAuth{AccessToken: v.Access, RefreshToken: replacement, UserID: v.User.ID, CountryCode: v.User.Country, ClientID: clientID}
		switch {
		case grantType == "refresh_token" && !isSyntheticTidalToken(refresh):
			if !decoded {
				if v.Refresh != nil {
					g.spendGrant(refresh)
				}
				return "", false, errTidalTransient
			}
			err = g.saveRefreshedAuth(refresh, pair, v.Refresh != nil && replacement != refresh)
		case grantType == tidalDeviceCodeGrant && decoded && (!isSyntheticTidalToken(v.Access) || !isSyntheticTidalToken(replacement)):
			err = g.saveRealAuth(pair)
		default:
			return "", false, nil
		}
		return "", err == nil, err
	}
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized {
		oauthErr = parseOAuthErrorCode(b)
		if oauthErr == "invalid_grant" && !isSyntheticTidalToken(refresh) {
			_, err := g.clearRealAuthIfRefresh(refresh)
			g.spendGrant(refresh)
			return oauthErr, false, err
		}
		return oauthErr, false, nil
	}
	return "", false, nil
}

func (g *tidalGateway) tidalTransport() http.RoundTripper {
	if g.s != nil && g.s.cfg.HTTP != nil && g.s.cfg.HTTP.Transport != nil {
		return g.s.cfg.HTTP.Transport
	}
	return http.DefaultTransport
}

func (g *tidalGateway) refreshRealAuth(ctx context.Context, failedAccessToken string) (tidalAuth, error) {
	g.refreshMu.Lock()
	defer g.refreshMu.Unlock()
	a, state := g.loadRealAuth()
	if state == authStoreError {
		return tidalAuth{}, fmt.Errorf("TIDAL auth store unreadable: %w", errTidalTransient)
	}
	if !isSyntheticTidalToken(a.AccessToken) && a.AccessToken != failedAccessToken {
		return a, nil // another request already rotated the failed credentials
	}
	if isSyntheticTidalToken(a.RefreshToken) {
		if state == authStoreLoaded && !g.clearAuthWithoutRefreshGrant() {
			return tidalAuth{}, fmt.Errorf("the TIDAL login without a refresh grant is not the one stored now: %w", errTidalTransient)
		}
		return tidalAuth{}, fmt.Errorf("no TIDAL refresh token: %w", errTidalAuthInvalid)
	}
	if g.isRefreshUncertain(a.RefreshToken) {
		return tidalAuth{}, fmt.Errorf("TIDAL refresh outcome uncertain: %w", errTidalTransient)
	}
	origRefresh := a.RefreshToken
	base := g.s.cfg.TidalAuthURL
	if base == "" {
		base = "https://auth.tidal.com"
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {origRefresh}}
	if a.ClientID != "" {
		form.Set("client_id", a.ClientID)
	}
	encoded := form.Encode()
	endpoint := strings.TrimRight(base, "/") + "/v1/oauth2/token"
	if _, err := url.Parse(endpoint); err != nil {
		return tidalAuth{}, fmt.Errorf("invalid TIDAL auth endpoint: %w", errTidalTransient)
	}
	// Durably persist the in-flight/uncertain marker BEFORE transmitting the
	// rotating grant so a mid-refresh crash or SIGKILL cannot replay a consumed
	// grant on restart. Fail closed if persistence fails.
	if err := g.markRefreshUncertain(origRefresh); err != nil {
		log.Print("stream-sync: could not persist TIDAL refresh marker")
		return tidalAuth{}, fmt.Errorf("could not persist TIDAL refresh marker: %w", errTidalTransient)
	}
	client := &http.Client{
		Transport: tidalGrantTransport{g.tidalTransport()},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	const maxAttempts = 3
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 && !sleepContext(ctx, tidalRetryBackoff*time.Duration(attempt)) {
			// Only reached after prior pre-connect error(s); grant never reached upstream.
			g.clearUncertainIfGrant(origRefresh)
			return tidalAuth{}, fmt.Errorf("could not refresh TIDAL login: %w", errTidalTransient)
		}
		// Not cancelled with the caller: TIDAL may replace the grant, so the answer
		// must be stored even if Engine gave up waiting.
		// Bound the attempt here so http.Client preserves the transport's pre-send error.
		attemptCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		req, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, endpoint, strings.NewReader(encoded))
		if err != nil {
			cancel()
			g.clearUncertainIfGrant(origRefresh)
			return tidalAuth{}, fmt.Errorf("could not build TIDAL refresh request: %w", errTidalTransient)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			if errors.Is(err, errTidalNotSent) {
				if attempt+1 < maxAttempts {
					continue
				}
				// Confirmed pre-connect failure on every attempt: grant never reached upstream.
				g.clearUncertainIfGrant(origRefresh)
				return tidalAuth{}, fmt.Errorf("could not refresh TIDAL login: %w", errTidalTransient)
			}
			// Ambiguous/post-send transport error: keep the pre-request marker.
			return tidalAuth{}, fmt.Errorf("could not refresh TIDAL login: %w", errTidalTransient)
		}
		oauthErr, saved, tokErr := g.tokenResponse(resp, "refresh_token", origRefresh, a.ClientID)
		resp.Body.Close()
		cancel()
		if tokErr != nil {
			// Unreadable answers stay in flight. Unstored rotations are spent.
			return tidalAuth{}, fmt.Errorf("TIDAL token response error: %w", errTidalTransient)
		}
		if resp.StatusCode == http.StatusOK {
			if !saved {
				// The answer did not publish a usable login.
				return tidalAuth{}, fmt.Errorf("no TIDAL access token: %w", errTidalTransient)
			}
			a, state = g.loadRealAuth()
			if state != authStoreLoaded || isSyntheticTidalToken(a.AccessToken) {
				if state == authStoreLoaded && a.RefreshToken == origRefresh {
					_ = g.markRefreshUncertain(origRefresh)
				}
				return tidalAuth{}, fmt.Errorf("no TIDAL access token: %w", errTidalTransient)
			}
			// Confirmed safe outcome: the refreshed login is stored.
			return a, nil
		}
		// Once a rotating refresh_token request reaches upstream, never replay it
		// on any HTTP response (including 429/502/503/504): an intermediary may
		// have lost a successful rotation, and a second attempt would return
		// invalid_grant and erase the stored credentials.
		if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized {
			if oauthErr == "invalid_grant" {
				// Confirmed revocation: tokenResponse removed the login that held the grant
				// and moved the grant to the spent list.
				return tidalAuth{}, fmt.Errorf("TIDAL login expired: %w", errTidalAuthInvalid)
			}
			// Unconfirmed OAuth error: keep the pre-request marker and credentials.
			logNonRevocationOAuthError(resp.StatusCode, oauthErr)
			return tidalAuth{}, fmt.Errorf("TIDAL auth error HTTP %d: %w", resp.StatusCode, errTidalTransient)
		}
		// Ambiguous HTTP status (429/5xx/etc.): keep the pre-request marker and credentials.
		return tidalAuth{}, fmt.Errorf("TIDAL refresh failed with HTTP %d: %w", resp.StatusCode, errTidalTransient)
	}
	g.clearUncertainIfGrant(origRefresh)
	return tidalAuth{}, fmt.Errorf("could not refresh TIDAL login: %w", errTidalTransient)
}

// Engine 5.3.0 writes a provider-name map whose values are encoded JSON strings.
// Also accept an object value from older account writers. Never modify this file:
// Engine owns it and may store an opaque Profile/SSO session there.
func (g *tidalGateway) streamingTidalAccount() map[string]json.RawMessage {
	p := g.s.cfg.StreamingAccountsPath
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 1<<20 {
		return nil
	}
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(st, opened) {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return nil
	}
	latest, err := f.Stat()
	if err != nil || latest.Size() > 1<<20 {
		return nil
	}
	var accounts map[string]json.RawMessage
	if json.Unmarshal(b, &accounts) != nil {
		return nil
	}
	raw := accounts["TIDAL"]
	var encoded string
	if json.Unmarshal(raw, &encoded) == nil {
		raw = json.RawMessage(encoded)
	}
	var account map[string]json.RawMessage
	if json.Unmarshal(raw, &account) != nil {
		return nil
	}
	return account
}

func (g *tidalGateway) seedFromStreamingAccounts() {
	// Only seed a missing store; existing credentials are authoritative. A login that an
	// interrupted store change left beside the path is put back first: it is the stored
	// one, newer than Engine's account (#336 S10).
	p := g.authPath()
	if p == "" {
		return
	}
	g.authMu.Lock()
	recoverErr := g.recoverRetiredAuthLocked()
	_, err := os.Lstat(p)
	g.authMu.Unlock()
	if recoverErr != nil || !errors.Is(err, os.ErrNotExist) {
		return
	}
	account := g.streamingTidalAccount()
	b, _ := json.Marshal(account)
	var a tidalAuth
	if json.Unmarshal(b, &a) != nil {
		return
	}
	if !isSyntheticTidalToken(a.AccessToken) || !isSyntheticTidalToken(a.RefreshToken) {
		g.authMu.Lock()
		defer g.authMu.Unlock()
		if never, mErr := g.neverSendLocked(a.RefreshToken); never || mErr != nil {
			// Engine's account holds a grant whose outcome is not settled (TIDAL may have
			// refused or rotated it before a crash): it is never imported. The marker
			// stays; the seed settles nothing.
			return
		}
		// The seed goes only into a store that is still empty when it is written.
		err := g.updateRealAuthLocked(a, false, func(gen authGeneration) bool { return gen.state == authStoreMissing })
		if err != nil && !errors.Is(err, errTidalGrantNotCurrent) {
			// Do not include account contents or tokens in diagnostics.
			log.Print("stream-sync: could not seed TIDAL login from Engine account")
		}
	}
}

func (g *tidalGateway) hasSyntheticStreamingAccount() bool {
	account := g.streamingTidalAccount()
	found := false
	for key, raw := range account {
		var value string
		switch key {
		case "accessToken", "refreshToken":
			if json.Unmarshal(raw, &value) != nil || !isSyntheticTidalToken(value) {
				return false
			}
			found = found || strings.TrimSpace(value) != ""
		case "provider", "providerType":
			if json.Unmarshal(raw, &value) != nil || value != "TIDAL" {
				return false
			}
		default:
			// Extra Profile/SSO data is not evidence of a disposable placeholder.
			return false
		}
	}
	return found
}

func (g *tidalGateway) isSyntheticAccountOnly() bool {
	return !g.hasRealAuth() && g.hasSyntheticStreamingAccount()
}
