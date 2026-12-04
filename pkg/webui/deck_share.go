package webui

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/1Password/srp"

	"github.com/Cd1s/EngineX-OS/pkg/providers"
)

const (
	deckShareGrantTTL            = 30 * time.Second
	deckShareChallengeTTL        = 30 * time.Second
	deckShareMaxGrants           = 8
	deckShareMaxChallenges       = 16
	deckShareMaxChallengesPerIP  = 4
	deckShareMaxBundle           = 2 << 20 // 2 MiB
	deckShareMaxEncryptedPayload = 4 << 20 // 4 MiB
	deckShareUndoFile            = "deck-share-undo.json"
	deckShareSoundCloudAppCopied = "soundcloud (app settings)"
	// An app-settings-only copy met a deck that has its own SoundCloud login.
	deckShareSoundCloudAppKept = "soundcloud app settings (this deck keeps its own SoundCloud login)"
)

type deckShareDeezer struct {
	UserID string `json:"userId,omitempty"`
	ARL    string `json:"arl,omitempty"`
}

type deckShareNetease struct {
	UserID int64  `json:"userId"`
	Cookie string `json:"cookie"`
}

type deckShareSpotify struct {
	Token    *providers.Token `json:"token,omitempty"`
	ClientID string           `json:"clientId,omitempty"`
	Links    json.RawMessage  `json:"links,omitempty"`
}

type deckShareAMHelper struct {
	providers.AppleMusicHelperConfig
	TokenCleared bool `json:"tokenCleared,omitempty"`
}

type deckShareAppleMusic struct {
	Owner  *providers.AppleMusicOwner `json:"owner,omitempty"`
	Helper *deckShareAMHelper         `json:"helper,omitempty"`
}

type deckShareSoundCloud struct {
	UserID   int64  `json:"userId,omitempty"`
	Username string `json:"username,omitempty"`
	ClientID string `json:"clientId,omitempty"`
	Secret   string `json:"secret,omitempty"`
	Token    string `json:"token,omitempty"`
	AppOnly  bool   `json:"appOnly,omitempty"`
}

type deckShareServers struct {
	Slot   *providers.NASConfig `json:"slot,omitempty"`
	Name   string               `json:"name,omitempty"`
	WebDAV []savedServer        `json:"webdav,omitempty"`
	SMB    []savedServer        `json:"smb,omitempty"`
}

type deckShareBundle struct {
	Version    int                  `json:"version"`
	Board      string               `json:"board,omitempty"`
	Deezer     *deckShareDeezer     `json:"deezer,omitempty"`
	Netease    *deckShareNetease    `json:"netease,omitempty"`
	Spotify    *deckShareSpotify    `json:"spotify,omitempty"`
	AppleMusic *deckShareAppleMusic `json:"applemusic,omitempty"`
	SoundCloud *deckShareSoundCloud `json:"soundcloud,omitempty"`
	WebDAVOn   *bool                `json:"webdavOn,omitempty"`
	NASOn      *bool                `json:"nasOn,omitempty"`
	Servers    *deckShareServers    `json:"servers,omitempty"`
	Skipped    []string             `json:"skipped,omitempty"`
}

// deckShareSummary carries non-secret display names only (never tokens, URLs, or passwords).
type deckShareSummary struct {
	Peer    string   `json:"peer"`
	Board   string   `json:"board,omitempty"`
	Copied  []string `json:"copied"`
	WebDAV  []string `json:"webdav,omitempty"`
	NAS     []string `json:"nas,omitempty"`
	Skipped []string `json:"skipped,omitempty"`
}

// deckShareChallenge is the source deck's half-finished key exchange with one peer.
type deckShareChallenge struct {
	ID        string
	Peer      string
	State     *srp.SRP // the source side of the exchange; used once, by the request
	Salt      []byte
	ServerPub []byte
	CreatedAt time.Time
	Expires   time.Time
}

type deckShareGrant struct {
	Bearer     string
	Peer       string
	Expires    time.Time
	Nonce      []byte
	Ciphertext []byte
}

func deckSharePrefsHash(settings uiSettings) string {
	b, _ := json.Marshal(settings)
	var values map[string]json.RawMessage
	_ = json.Unmarshal(b, &values)
	for _, k := range []string{"scope", "sources", "webdav", "nas", "loggedIn", "webdavOn", "nasOn", "linkedServers"} {
		delete(values, k)
	}
	norm, _ := json.Marshal(struct {
		Prefs        map[string]json.RawMessage `json:"prefs"`
		WebDAVSwitch string                     `json:"webdavSwitch"`
		NASSwitch    string                     `json:"nasSwitch"`
	}{
		Prefs:        values,
		WebDAVSwitch: settings.WebDAVSwitch,
		NASSwitch:    settings.NASSwitch,
	})
	return sha256HexBytes(norm)
}

func (s *Server) currentCopyMarkerLocked() string {
	dir := s.copyDir()
	h := sha256.New()
	for _, name := range []string{"undo.json", "operation.json"} {
		h.Write([]byte(name))
		h.Write([]byte{0})
		if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			h.Write([]byte{1})
			h.Write(b)
		} else {
			h.Write([]byte{0})
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Server) spotifyTokenFilePath() string {
	if s.cfg.SpotifyTokenPath != "" {
		return s.cfg.SpotifyTokenPath
	}
	if s.cfg.StateDir == "" {
		return ""
	}
	return filepath.Join(s.cfg.StateDir, "spotify-token.json")
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return false
	}
	h := strings.ToLower(strings.Trim(u.Hostname(), "[]"))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

func isSoundCloudAppOnly(sc *deckShareSoundCloud) bool {
	if sc == nil {
		return false
	}
	return sc.AppOnly || (sc.Token == "" && sc.UserID == 0 && sc.Username == "")
}

func (s *Server) hasSoundCloudOAuthUser() bool {
	if s.soundCloudAuth != nil && s.soundCloudAuth.HasUser() {
		return true
	}
	if s.cfg.StateDir == "" {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(s.cfg.StateDir, "soundcloud-token.json"))
	if err != nil {
		return false
	}
	// The file also caches the app's own token (access_token, refresh_token): that
	// is the app, not somebody's login.
	var tok struct {
		UserAccess  string `json:"user_access_token"`
		UserRefresh string `json:"user_refresh_token"`
	}
	if json.Unmarshal(raw, &tok) != nil {
		return false
	}
	return tok.UserAccess != "" || tok.UserRefresh != ""
}

// exportDeckShareBundle snapshots Deck A's shareable logins and servers.
// Single-use rotating refresh tokens (Beatport, real TIDAL, SoundCloud OAuth user
// refresh) and device-bound Spotify librespot credentials are never exported.
func (s *Server) exportDeckShareBundle() (deckShareBundle, deckShareSummary, error) {
	b := deckShareBundle{Version: 1, Board: s.board}
	var sum deckShareSummary
	sum.Board = s.board
	sum.Copied = []string{}

	if s.cfg.StateDir != "" {
		// 1. Deezer
		if dz := s.savedDeezerOwner(); dz.UserID != "" || dz.ARL != "" {
			b.Deezer = &deckShareDeezer{UserID: dz.UserID, ARL: dz.ARL}
			sum.Copied = append(sum.Copied, "deezer")
		}

		// 2. NetEase
		if raw, err := os.ReadFile(filepath.Join(s.cfg.StateDir, "netease-owner.json")); err == nil {
			var ne struct {
				Cookie string `json:"Cookie"`
				UserID int64  `json:"UserID"`
			}
			if json.Unmarshal(raw, &ne) == nil && ne.Cookie != "" && ne.UserID > 0 {
				b.Netease = &deckShareNetease{UserID: ne.UserID, Cookie: ne.Cookie}
				sum.Copied = append(sum.Copied, "netease")
			}
		}

		// 3. Spotify (OAuth token + optional custom client ID + public links; never librespot/device-id)
		var sp deckShareSpotify
		if spPath := s.spotifyTokenFilePath(); spPath != "" {
			if raw, err := os.ReadFile(spPath); err == nil {
				var tok providers.Token
				if json.Unmarshal(raw, &tok) == nil && (tok.AccessToken != "" || tok.RefreshToken != "") {
					tok.LoginID = "" // this deck's own mark; the receiving deck sets its own
					sp.Token = &tok
				}
			}
		}
		if raw, err := os.ReadFile(s.spotifyClientPath()); err == nil {
			if cid := strings.TrimSpace(string(raw)); spotifyClientIDRe.MatchString(cid) {
				sp.ClientID = cid
			}
		}
		if raw, err := os.ReadFile(filepath.Join(s.cfg.StateDir, "spotify-links.json")); err == nil {
			var links []json.RawMessage
			if json.Unmarshal(raw, &links) == nil && len(links) > 0 {
				sp.Links = json.RawMessage(bytes.TrimSpace(raw))
			}
		}
		if sp.Token != nil || len(sp.Links) > 0 {
			b.Spotify = &sp
			sum.Copied = append(sum.Copied, "spotify")
		} else if _, err := os.Stat(filepath.Join(s.cfg.StateDir, "spotify-librespot.json")); err == nil {
			b.Skipped = append(b.Skipped, "spotify (device-bound librespot login cannot move without OAuth)")
		}

		// 4. Apple Music (EngineX owner + reachable non-loopback helper)
		var am deckShareAppleMusic
		if s.appleMusic != nil {
			owner := s.appleMusic.Owner()
			if owner.UserToken != "" || len(owner.Links) > 0 {
				am.Owner = &owner
			}
			cfg := s.appleMusic.HelperConfig()
			if cfg.URL != "" && !isLoopbackURL(cfg.URL) {
				am.Helper = &deckShareAMHelper{AppleMusicHelperConfig: cfg, TokenCleared: s.appleMusicHelperTokenCleared}
			}
		}
		if am.Owner != nil || am.Helper != nil {
			b.AppleMusic = &am
			sum.Copied = append(sum.Copied, "applemusic")
		}

		// 5. SoundCloud (safe subset: static token or public profile; OAuth-only exports only app settings, never user identity or rotating refresh)
		var scOwner soundCloudOwner
		if raw, err := os.ReadFile(s.soundCloudOwnerPath()); err == nil {
			_ = json.Unmarshal(raw, &scOwner)
		}
		if s.cfg.BPM != nil {
			keys := s.cfg.BPM.Config()
			if scOwner.ClientID == "" {
				scOwner.ClientID = keys.SoundCloudClientID
			}
			if scOwner.Secret == "" {
				scOwner.Secret = keys.SoundCloudSecret
			}
			if scOwner.Token == "" {
				scOwner.Token = keys.SoundCloudToken
			}
		}
		hasOAuthUser := s.hasSoundCloudOAuthUser()
		if hasOAuthUser && scOwner.Token == "" {
			b.Skipped = append(b.Skipped, "soundcloud oauth token (single-use rotating refresh token)")
			if scOwner.ClientID != "" || scOwner.Secret != "" {
				b.SoundCloud = &deckShareSoundCloud{
					ClientID: scOwner.ClientID,
					Secret:   scOwner.Secret,
					AppOnly:  true,
				}
				sum.Copied = append(sum.Copied, deckShareSoundCloudAppCopied)
			}
		} else if scOwner.Token != "" || scOwner.UserID != 0 || scOwner.Username != "" {
			b.SoundCloud = &deckShareSoundCloud{
				UserID:   scOwner.UserID,
				Username: scOwner.Username,
				ClientID: scOwner.ClientID,
				Secret:   scOwner.Secret,
				Token:    scOwner.Token,
			}
			sum.Copied = append(sum.Copied, "soundcloud")
			if hasOAuthUser {
				b.Skipped = append(b.Skipped, "soundcloud oauth token (single-use rotating refresh token)")
			}
		} else if scOwner.ClientID != "" || scOwner.Secret != "" {
			b.SoundCloud = &deckShareSoundCloud{
				ClientID: scOwner.ClientID,
				Secret:   scOwner.Secret,
				AppOnly:  true,
			}
			sum.Copied = append(sum.Copied, deckShareSoundCloudAppCopied)
		}
	}

	// 6. Services that cannot be shared safely
	if s.beatport != nil && s.beatport.Ready() {
		b.Skipped = append(b.Skipped, "beatport (single-use rotating refresh token)")
	}
	if s.tidal != nil && s.tidal.hasRealAuth() {
		b.Skipped = append(b.Skipped, "tidal (single-use rotating refresh token)")
	}

	// 7. WebDAV and NAS servers (nas.json)
	s.uiMu.Lock()
	ui := s.loadUI()
	nf, nasErr := s.readNASFileLocked()
	s.uiMu.Unlock()
	if nasErr == nil {
		wdOn := serversOn(kindWebDAV, ui, nf)
		nasOn := serversOn(kindNAS, ui, nf)
		var srv deckShareServers
		hasSrv := false
		if slotNamed(nf.NASConfig) && nasConfigReady(nf.NASConfig) {
			includeSlot := true
			if k, ok := kindOfProvider(nf.Protocol); ok {
				includeSlot = (k == kindWebDAV && wdOn) || (k == kindNAS && nasOn)
			}
			if includeSlot {
				cfgCopy := nf.NASConfig
				srv.Slot = &cfgCopy
				srv.Name = nf.Name
				hasSrv = true
				name := strings.TrimSpace(nf.Name)
				if name == "" {
					name = serverHost(nf.URL)
				}
				if nf.Protocol == webdavScope {
					sum.WebDAV = append(sum.WebDAV, name)
				} else {
					sum.NAS = append(sum.NAS, name)
				}
			}
		}
		if wdOn {
			for _, v := range nf.WebDAV {
				cfg := providers.NASConfig{Protocol: "webdav", URL: v.URL, Username: v.Username, Password: v.Password, Enabled: v.Enabled}
				if nasConfigReady(cfg) {
					srv.WebDAV = append(srv.WebDAV, v)
					hasSrv = true
					name := strings.TrimSpace(v.Name)
					if name == "" {
						name = serverHost(v.URL)
					}
					sum.WebDAV = append(sum.WebDAV, name)
				}
			}
		}
		if nasOn {
			for _, v := range nf.SMB {
				cfg := providers.NASConfig{Protocol: "smb", URL: v.URL, Username: v.Username, Password: v.Password, Enabled: v.Enabled}
				if nasConfigReady(cfg) {
					srv.SMB = append(srv.SMB, v)
					hasSrv = true
					name := strings.TrimSpace(v.Name)
					if name == "" {
						name = serverHost(v.URL)
					}
					sum.NAS = append(sum.NAS, name)
				}
			}
		}
		if hasSrv {
			b.Servers = &srv
			b.WebDAVOn = &wdOn
			b.NASOn = &nasOn
		}
	}

	sum.Skipped = slices.Clone(b.Skipped)
	return b, sum, nil
}

// ---- Source endpoints on Deck A ----

func (s *Server) handlePeerDeckShareChallenge(w http.ResponseWriter, r *http.Request) {
	if !s.isVerifiedLinkPeer(r) {
		fail(w, http.StatusForbidden, errors.New("verified EngineX Link peers only"))
		return
	}
	if s.isAuthLocked(r) {
		fail(w, http.StatusTooManyRequests, errAuthLocked)
		return
	}
	peer := copyRemoteIP(r)
	if peer == "" {
		fail(w, http.StatusBadRequest, errors.New("unknown peer address"))
		return
	}

	var in struct {
		Version int `json:"version"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || dec.Decode(new(any)) != io.EOF || in.Version != deckShareProtocol {
		fail(w, http.StatusBadRequest, errors.New("invalid deck share challenge"))
		return
	}

	// The reply holds the salt and this deck's SRP public value. Neither lets the
	// peer test a guess of the code; see deck_share_pake.go.
	state, salt, serverPub, err := s.deckShareSourceHello()
	if err != nil {
		fail(w, http.StatusInternalServerError, errors.New("key exchange unavailable"))
		return
	}
	var idBytes [16]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		fail(w, http.StatusInternalServerError, errors.New("challenge unavailable"))
		return
	}
	challengeID := hex.EncodeToString(idBytes[:])
	now := time.Now()
	ch := deckShareChallenge{
		ID:        challengeID,
		Peer:      peer,
		State:     state,
		Salt:      salt,
		ServerPub: serverPub,
		CreatedAt: now,
		Expires:   now.Add(deckShareChallengeTTL),
	}

	s.shareMu.Lock()
	if s.shareChallenges == nil {
		s.shareChallenges = map[string]deckShareChallenge{}
	}
	peerCount := 0
	oldestPeerID := ""
	var oldestPeerTime time.Time
	for id, existing := range s.shareChallenges {
		if now.After(existing.Expires) {
			delete(s.shareChallenges, id)
			continue
		}
		if existing.Peer == peer {
			peerCount++
			if oldestPeerID == "" || existing.CreatedAt.Before(oldestPeerTime) {
				oldestPeerID = id
				oldestPeerTime = existing.CreatedAt
			}
		}
	}
	if peerCount >= deckShareMaxChallengesPerIP && oldestPeerID != "" {
		delete(s.shareChallenges, oldestPeerID)
	}
	if len(s.shareChallenges) >= deckShareMaxChallenges {
		s.shareMu.Unlock()
		fail(w, http.StatusConflict, errors.New("another deck share request is pending"))
		return
	}
	s.shareChallenges[challengeID] = ch
	s.shareMu.Unlock()

	respond(w, map[string]any{
		"version":     deckShareProtocol,
		"challengeId": challengeID,
		"salt":        base64.StdEncoding.EncodeToString(ch.Salt),
		"serverPub":   base64.StdEncoding.EncodeToString(ch.ServerPub),
		"board":       s.board,
	})
}

func (s *Server) handlePeerDeckShareRequest(w http.ResponseWriter, r *http.Request) {
	if !s.isVerifiedLinkPeer(r) {
		fail(w, http.StatusForbidden, errors.New("verified EngineX Link peers only"))
		return
	}
	var in struct {
		ChallengeID string `json:"challengeId"`
		Token       string `json:"token"`
		ClientPub   string `json:"clientPub"`
		ClientProof string `json:"clientProof"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || dec.Decode(new(any)) != io.EOF {
		fail(w, http.StatusBadRequest, errors.New("invalid deck share request"))
		return
	}
	if !isHexString(in.ChallengeID, 32) {
		fail(w, http.StatusBadRequest, errors.New("invalid deck share challenge"))
		return
	}
	if !isHexString(in.Token, 32) {
		fail(w, http.StatusBadRequest, errors.New("invalid transfer token"))
		return
	}
	if !isHexString(in.ClientProof, 64) {
		fail(w, http.StatusBadRequest, errors.New("invalid peer authentication"))
		return
	}
	gotClientProof, err := hex.DecodeString(in.ClientProof)
	if err != nil || len(gotClientProof) != 32 {
		fail(w, http.StatusBadRequest, errors.New("invalid peer authentication"))
		return
	}
	clientPub, err := base64.StdEncoding.DecodeString(in.ClientPub)
	if err != nil || len(clientPub) != deckShareSRPBytes {
		fail(w, http.StatusBadRequest, errors.New("invalid peer key"))
		return
	}

	peer := copyRemoteIP(r)
	if peer == "" {
		fail(w, http.StatusBadRequest, errors.New("unknown peer address"))
		return
	}

	now := time.Now()
	s.shareMu.Lock()
	ch, ok := s.shareChallenges[in.ChallengeID]
	if ok && ch.Peer == peer && !now.After(ch.Expires) {
		delete(s.shareChallenges, in.ChallengeID)
	} else {
		ok = false
	}
	s.shareMu.Unlock()
	if !ok {
		fail(w, http.StatusUnauthorized, errors.New("invalid or expired deck share challenge"))
		return
	}

	if s.isAuthLocked(r) {
		fail(w, http.StatusTooManyRequests, errAuthLocked)
		return
	}

	// One challenge, one guess: the challenge is gone, and a wrong proof or an
	// unusable public value counts towards the lockout like a wrong code.
	keys, kerr := deckShareSourceKeys(ch.State, ch.ID, ch.Salt, clientPub, ch.ServerPub)
	authOK, locked := s.tryAuthCheck(r, func() bool {
		return kerr == nil && subtle.ConstantTimeCompare(gotClientProof, keys.clientProof(in.Token)) == 1
	})
	if locked {
		fail(w, http.StatusTooManyRequests, errAuthLocked)
		return
	}
	if !authOK {
		fail(w, http.StatusUnauthorized, errors.New("invalid access code"))
		return
	}

	bundle, _, err := s.exportDeckShareBundle()
	if err != nil {
		fail(w, http.StatusInternalServerError, errors.New("could not prepare login bundle"))
		return
	}
	plain, err := json.Marshal(bundle)
	if err != nil || len(plain) > deckShareMaxBundle {
		fail(w, http.StatusInternalServerError, errors.New("could not encode login bundle"))
		return
	}
	block, err := aes.NewCipher(keys.bundleEncKey)
	if err != nil {
		fail(w, http.StatusInternalServerError, errors.New("could not encrypt login bundle"))
		return
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		fail(w, http.StatusInternalServerError, errors.New("could not encrypt login bundle"))
		return
	}
	aeadNonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(aeadNonce); err != nil {
		fail(w, http.StatusInternalServerError, errors.New("could not encrypt login bundle"))
		return
	}
	ciphertext := gcm.Seal(nil, aeadNonce, plain, keys.bundleAAD(in.Token))
	bearer := keys.transferBearer(in.Token)
	serverProof := hex.EncodeToString(keys.serverProof(in.Token))

	now = time.Now()
	s.shareMu.Lock()
	if s.shareGrants == nil {
		s.shareGrants = map[string]deckShareGrant{}
	}
	for tok, g := range s.shareGrants {
		if now.After(g.Expires) {
			delete(s.shareGrants, tok)
		}
	}
	if len(s.shareGrants) >= deckShareMaxGrants {
		s.shareMu.Unlock()
		fail(w, http.StatusConflict, errors.New("another deck share transfer is pending"))
		return
	}
	s.shareGrants[bearer] = deckShareGrant{
		Bearer:     bearer,
		Peer:       peer,
		Expires:    now.Add(deckShareGrantTTL),
		Nonce:      aeadNonce,
		Ciphertext: ciphertext,
	}
	s.shareMu.Unlock()
	respond(w, map[string]any{"ok": true, "serverProof": serverProof})
}

func (s *Server) handlePeerDeckShareTransfer(w http.ResponseWriter, r *http.Request) {
	if !s.isVerifiedLinkPeer(r) {
		fail(w, http.StatusForbidden, errors.New("verified EngineX Link peers only"))
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "DeckShare ")
	peer := copyRemoteIP(r)
	now := time.Now()

	s.shareMu.Lock()
	var matched *deckShareGrant
	for tok, g := range s.shareGrants {
		if now.After(g.Expires) {
			delete(s.shareGrants, tok)
			continue
		}
		if g.Peer == peer && subtle.ConstantTimeCompare([]byte(token), []byte(g.Bearer)) == 1 {
			cp := g
			matched = &cp
			delete(s.shareGrants, tok) // single-use
			break
		}
	}
	s.shareMu.Unlock()

	if matched == nil {
		fail(w, http.StatusUnauthorized, errors.New("deck share transfer grant required"))
		return
	}
	respond(w, map[string]any{
		"version":    deckShareProtocol,
		"nonce":      base64.StdEncoding.EncodeToString(matched.Nonce),
		"ciphertext": base64.StdEncoding.EncodeToString(matched.Ciphertext),
	})
}

// ---- Receiver endpoints & apply/undo on Deck B ----

func (s *Server) deckShareBundleFilePaths(b deckShareBundle) []string {
	var paths []string
	if s.cfg.StateDir != "" {
		if b.Deezer != nil {
			paths = append(paths, s.deezerOwnerPath())
		}
		if b.Netease != nil {
			paths = append(paths, filepath.Join(s.cfg.StateDir, "netease-owner.json"))
		}
		if b.Spotify != nil {
			paths = append(paths, s.spotifyClientPath(), filepath.Join(s.cfg.StateDir, "spotify-links.json"))
			if spPath := s.spotifyTokenFilePath(); spPath != "" && !slices.Contains(paths, spPath) {
				paths = append(paths, spPath)
			}
		}
		if b.AppleMusic != nil {
			paths = append(paths,
				filepath.Join(s.cfg.StateDir, "applemusic-owner.json"),
				filepath.Join(s.cfg.StateDir, "applemusic-owner.json.forgot"),
				s.appleMusicHelperPath(),
			)
		}
		if b.SoundCloud != nil {
			paths = append(paths, s.soundCloudOwnerPath())
			if !isSoundCloudAppOnly(b.SoundCloud) {
				paths = append(paths, filepath.Join(s.cfg.StateDir, "soundcloud-token.json"))
			}
		}
	}
	if b.Servers != nil {
		paths = append(paths, s.nasConfigPath())
	}
	return paths
}

func (s *Server) validateDeckShareBundle(b deckShareBundle) error {
	if b.Version != 1 {
		return errors.New("unsupported deck share bundle version")
	}
	if b.Deezer != nil && b.Deezer.UserID == "" && b.Deezer.ARL == "" {
		return errors.New("invalid deezer login in bundle")
	}
	if b.Netease != nil && (b.Netease.Cookie == "" || b.Netease.UserID <= 0) {
		return errors.New("invalid netease login in bundle")
	}
	if b.Spotify != nil {
		if b.Spotify.ClientID != "" && !spotifyClientIDRe.MatchString(b.Spotify.ClientID) {
			return errors.New("invalid spotify client ID in bundle")
		}
		if b.Spotify.Token != nil && b.Spotify.Token.AccessToken == "" && b.Spotify.Token.RefreshToken == "" {
			return errors.New("invalid spotify token in bundle")
		}
		if len(b.Spotify.Links) > 0 && !json.Valid(b.Spotify.Links) {
			return errors.New("invalid spotify links in bundle")
		}
	}
	if b.AppleMusic != nil {
		if b.AppleMusic.Owner != nil {
			sf := strings.ToLower(strings.TrimSpace(b.AppleMusic.Owner.Storefront))
			if sf != "" && (len(sf) != 2 || sf[0] < 'a' || sf[0] > 'z' || sf[1] < 'a' || sf[1] > 'z') {
				return errors.New("invalid apple music storefront in bundle")
			}
			if b.AppleMusic.Owner.UserToken == "" && len(b.AppleMusic.Owner.Links) == 0 {
				return errors.New("invalid apple music owner in bundle")
			}
		}
		if b.AppleMusic.Helper != nil {
			if !validAppleMusicHelperURL(b.AppleMusic.Helper.URL) || !validAppleMusicHelperURL(b.AppleMusic.Helper.LoginURL) {
				return errors.New("invalid apple music helper URL in bundle")
			}
		}
	}
	if b.SoundCloud != nil {
		if b.SoundCloud.AppOnly {
			if b.SoundCloud.UserID != 0 || b.SoundCloud.Username != "" || b.SoundCloud.Token != "" || (b.SoundCloud.ClientID == "" && b.SoundCloud.Secret == "") {
				return errors.New("invalid soundcloud app settings in bundle")
			}
		} else if b.SoundCloud.UserID == 0 && b.SoundCloud.Username == "" && b.SoundCloud.Token == "" && b.SoundCloud.ClientID == "" && b.SoundCloud.Secret == "" {
			return errors.New("invalid soundcloud login in bundle")
		}
	}
	if b.Servers != nil {
		if b.Servers.Slot != nil && b.Servers.Slot.URL != "" {
			p := strings.ToLower(strings.TrimSpace(b.Servers.Slot.Protocol))
			if !isNASProvider(p) || validateNASURL(b.Servers.Slot.URL) != nil {
				return errors.New("invalid slot server URL in bundle")
			}
		}
		for _, v := range b.Servers.WebDAV {
			if validServerURL(kindWebDAV, v.URL) != nil {
				return errors.New("invalid WebDAV server URL in bundle")
			}
		}
		for _, v := range b.Servers.SMB {
			if validServerURL(kindNAS, v.URL) != nil {
				return errors.New("invalid NAS server URL in bundle")
			}
		}
	}
	return nil
}

// copyOperationInFlightLocked reports whether a #205 settings copy or undo is active.
// Caller holds s.copyMu.
func (s *Server) copyOperationInFlightLocked() bool {
	var op copyRecord
	if err := s.readCopyJSON("operation.json", &op); err != nil {
		return false
	}
	_ = s.expireCopy(&op)
	switch op.Phase {
	case "restart", "undo-restart", "restore", "load", "usb-load":
		return true
	default:
		return false
	}
}

func (s *Server) deckShareStatus(w http.ResponseWriter, r *http.Request) {
	s.probeDeckSharePeers()
	// undo is also on for a journal of an earlier build and for a pull that was cut
	// off: pressing it says so, or rolls the pull back.
	j, exists := s.readDeckShareJournal()
	var lastCopy *deckShareSummary
	if j != nil {
		sum := deckShareJournalSummary(j)
		lastCopy = &sum
	}
	respond(w, map[string]any{
		"peers":    s.sharePeers(),
		"undo":     exists || s.deckSharePullPending(),
		"lastCopy": lastCopy,
	})
}

func (s *Server) deckShareControl(w http.ResponseWriter, r *http.Request) {
	if origin := r.Header.Get("Origin"); origin != "" && origin != "null" {
		u, err := url.Parse(origin)
		if err != nil || u.Host != r.Host {
			fail(w, http.StatusForbidden, errors.New("same-origin request required"))
			return
		}
	}
	var in struct {
		Action string `json:"action"`
		Peer   string `json:"peer"`
		Code   string `json:"code"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16384)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || dec.Decode(new(any)) != io.EOF {
		fail(w, http.StatusBadRequest, errors.New("invalid deck share request"))
		return
	}
	switch in.Action {
	case "pull":
		summary, status, hasUndo, err := s.pullDeckShare(in.Peer, in.Code)
		if err != nil {
			fail(w, status, err)
			return
		}
		respond(w, map[string]any{"ok": true, "summary": summary, "undo": hasUndo})
	case "undo":
		kept, restored, err := s.undoDeckShare()
		if err != nil {
			fail(w, http.StatusConflict, err)
			return
		}
		// kept: logins and servers that are no longer what a copy put there (the DJ
		// logged in to another account, or changed the server) and were left alone.
		out := map[string]any{"ok": true, "restored": restored, "undo": false}
		if len(kept) > 0 {
			out["kept"] = kept
		}
		respond(w, out)
	default:
		fail(w, http.StatusBadRequest, errors.New("unknown deck share action"))
	}
}

func deckShareRequestError(status int) error {
	switch status {
	case http.StatusUnauthorized:
		return errors.New("invalid access code")
	case http.StatusTooManyRequests:
		return errAuthLocked
	case http.StatusForbidden:
		return errors.New("source deck refused peer request")
	case http.StatusConflict:
		return errors.New("another deck share transfer is pending")
	case http.StatusBadRequest:
		return errors.New("invalid deck share request")
	default:
		return fmt.Errorf("source deck refused code (%d)", status)
	}
}

func (s *Server) pullDeckShare(peer, code string) (deckShareSummary, int, bool, error) {
	peer = strings.TrimSpace(peer)
	peers := s.sharePeers()
	if peer == "" && len(peers) == 1 {
		peer = peers[0]
	}
	if peer == "" || !slices.Contains(peers, peer) || !s.isLocalSubnetIP(peer) {
		return deckShareSummary{}, http.StatusBadRequest, false, errors.New("select a discovered EngineX peer deck")
	}
	normCode := normalizeAccessCode(code)
	if normCode == "" {
		return deckShareSummary{}, http.StatusBadRequest, false, errors.New("enter the other deck's access code")
	}

	// Nothing in this first request depends on the code.
	peerClient := s.peerHTTPClient(8 * time.Second)
	chReqBody, _ := json.Marshal(map[string]int{"version": deckShareProtocol})
	chResp, err := peerClient.Post(s.sharePeerURL(peer, "/peer/deck-share/challenge"), "application/json", bytes.NewReader(chReqBody))
	if err != nil {
		return deckShareSummary{}, http.StatusBadGateway, false, errors.New("could not reach source deck")
	}
	defer chResp.Body.Close()
	if chResp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(chResp.Body, 4096))
		return deckShareSummary{}, chResp.StatusCode, false, deckShareRequestError(chResp.StatusCode)
	}
	var chWire struct {
		Version     int    `json:"version"`
		ChallengeID string `json:"challengeId"`
		Salt        string `json:"salt"`
		ServerPub   string `json:"serverPub"`
		Board       string `json:"board"`
	}
	if err := json.NewDecoder(io.LimitReader(chResp.Body, 16<<10)).Decode(&chWire); err != nil ||
		chWire.Version != deckShareProtocol || !isHexString(chWire.ChallengeID, 32) {
		return deckShareSummary{}, http.StatusBadGateway, false, errors.New("invalid deck share challenge from peer")
	}
	salt, err := base64.StdEncoding.DecodeString(chWire.Salt)
	if err != nil || len(salt) != deckShareSaltBytes {
		return deckShareSummary{}, http.StatusBadGateway, false, errors.New("invalid deck share challenge from peer")
	}
	serverPubBytes, err := base64.StdEncoding.DecodeString(chWire.ServerPub)
	if err != nil || len(serverPubBytes) != deckShareSRPBytes {
		return deckShareSummary{}, http.StatusBadGateway, false, errors.New("invalid deck share challenge from peer")
	}

	// SRP-6a: what goes back is this deck's public value and a proof made with the
	// session key. A peer that does not know the code can test the one guess it
	// committed to in serverPub against the proof, and no other (deck_share_pake.go).
	clientPub, keys, err := deckShareReceiverKeys(normCode, chWire.ChallengeID, salt, serverPubBytes)
	if err != nil {
		return deckShareSummary{}, http.StatusBadGateway, false, errors.New("invalid deck share challenge from peer")
	}

	var tokenNonce [16]byte
	if _, err := rand.Read(tokenNonce[:]); err != nil {
		return deckShareSummary{}, http.StatusInternalServerError, false, errors.New("token generation failed")
	}
	token := hex.EncodeToString(tokenNonce[:])

	reqBody, _ := json.Marshal(map[string]string{
		"challengeId": chWire.ChallengeID,
		"token":       token,
		"clientPub":   base64.StdEncoding.EncodeToString(clientPub),
		"clientProof": hex.EncodeToString(keys.clientProof(token)),
	})
	reqResp, err := peerClient.Post(s.sharePeerURL(peer, "/peer/deck-share/request"), "application/json", bytes.NewReader(reqBody))
	if err != nil {
		return deckShareSummary{}, http.StatusBadGateway, false, errors.New("could not reach source deck")
	}
	defer reqResp.Body.Close()
	if reqResp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(reqResp.Body, 4096))
		return deckShareSummary{}, reqResp.StatusCode, false, deckShareRequestError(reqResp.StatusCode)
	}
	var reqWire struct {
		OK          bool   `json:"ok"`
		ServerProof string `json:"serverProof"`
	}
	if err := json.NewDecoder(io.LimitReader(reqResp.Body, 16<<10)).Decode(&reqWire); err != nil || !reqWire.OK || !isHexString(reqWire.ServerProof, 64) {
		return deckShareSummary{}, http.StatusBadGateway, false, errors.New("source deck authentication failed")
	}
	gotServerProof, err := hex.DecodeString(reqWire.ServerProof)
	if err != nil || subtle.ConstantTimeCompare(gotServerProof, keys.serverProof(token)) != 1 {
		return deckShareSummary{}, http.StatusBadGateway, false, errors.New("source deck authentication failed")
	}

	tReq, err := http.NewRequest(http.MethodGet, s.sharePeerURL(peer, "/peer/deck-share/transfer"), nil)
	if err != nil {
		return deckShareSummary{}, http.StatusInternalServerError, false, errors.New("transfer request invalid")
	}
	tReq.Header.Set("Authorization", "DeckShare "+keys.transferBearer(token))
	tResp, err := peerClient.Do(tReq)
	if err != nil {
		return deckShareSummary{}, http.StatusBadGateway, false, errors.New("could not fetch shared logins from source deck")
	}
	defer tResp.Body.Close()
	if tResp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(tResp.Body, 4096))
		return deckShareSummary{}, tResp.StatusCode, false, fmt.Errorf("deck share transfer refused (%d)", tResp.StatusCode)
	}

	var env struct {
		Version    int    `json:"version"`
		Nonce      string `json:"nonce"`
		Ciphertext string `json:"ciphertext"`
	}
	envDec := json.NewDecoder(io.LimitReader(tResp.Body, deckShareMaxEncryptedPayload+1))
	envDec.DisallowUnknownFields()
	if err := envDec.Decode(&env); err != nil || envDec.Decode(new(any)) != io.EOF || env.Version != deckShareProtocol {
		return deckShareSummary{}, http.StatusBadGateway, false, errors.New("invalid deck share bundle from peer")
	}
	aeadNonce, err := base64.StdEncoding.DecodeString(env.Nonce)
	if err != nil {
		return deckShareSummary{}, http.StatusBadGateway, false, errors.New("invalid deck share bundle from peer")
	}
	ciphertext, err := base64.StdEncoding.DecodeString(env.Ciphertext)
	if err != nil {
		return deckShareSummary{}, http.StatusBadGateway, false, errors.New("invalid deck share bundle from peer")
	}
	block, err := aes.NewCipher(keys.bundleEncKey)
	if err != nil {
		return deckShareSummary{}, http.StatusInternalServerError, false, errors.New("could not decrypt login bundle")
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || len(aeadNonce) != gcm.NonceSize() {
		return deckShareSummary{}, http.StatusBadGateway, false, errors.New("invalid deck share bundle from peer")
	}
	plain, err := gcm.Open(nil, aeadNonce, ciphertext, keys.bundleAAD(token))
	if err != nil || len(plain) > deckShareMaxBundle {
		return deckShareSummary{}, http.StatusBadGateway, false, errors.New("source deck authentication failed")
	}

	var bundle deckShareBundle
	dec := json.NewDecoder(bytes.NewReader(plain))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&bundle); err != nil || dec.Decode(new(any)) != io.EOF {
		return deckShareSummary{}, http.StatusBadGateway, false, errors.New("invalid deck share bundle from peer")
	}
	if err := s.validateDeckShareBundle(bundle); err != nil {
		return deckShareSummary{}, http.StatusBadGateway, false, err
	}

	s.shareApplyMu.Lock()
	defer s.shareApplyMu.Unlock()
	s.copyMu.Lock()
	defer s.copyMu.Unlock()
	if s.copyOperationInFlightLocked() {
		return deckShareSummary{}, http.StatusConflict, false, errors.New("a settings copy is currently in progress")
	}
	recovered, err := s.recoverDeckSharePull()
	if err != nil {
		return deckShareSummary{}, http.StatusConflict, false, errDeckSharePending
	}

	// From here to the removal of the pending file, a power cut is rolled back at
	// the next start (deck_share_undo.go).
	before, err := s.deckShareBeforePull(bundle)
	if err != nil {
		_ = os.Remove(s.deckSharePendingPath())
		return deckShareSummary{}, http.StatusInternalServerError, false, errors.New("could not snapshot local state")
	}
	failed := func(msg string) (deckShareSummary, int, bool, error) {
		if s.rollbackDeckSharePull(before.deckSharePending) == nil {
			_ = os.Remove(s.deckSharePendingPath())
		}
		s.reloadAfterDeckShare(before.nas, nil)
		return deckShareSummary{}, http.StatusInternalServerError, false, errors.New(msg)
	}
	summary, uiUndo, touched, err := s.applyDeckShareBundle(peer, bundle, before.spotifyTag)
	if err != nil {
		return failed("could not apply copied logins")
	}
	s.uiMu.Lock()
	changed, err := s.deckShareRecordLocked(before, &summary, uiUndo, touched)
	s.uiMu.Unlock()
	if err != nil {
		return failed("could not save undo journal")
	}
	_ = os.Remove(s.deckSharePendingPath())

	if changed || recovered {
		var copiedProviders []string
		for _, svc := range summary.Copied {
			if slices.Contains(uiServices, svc) {
				copiedProviders = append(copiedProviders, svc)
			}
		}
		s.reloadAfterDeckShare(before.nas, copiedProviders)
	}
	_, hasUndo := s.readDeckShareJournal()
	return summary, http.StatusOK, hasUndo, nil
}

// applyDeckShareBundle writes the bundle's logins and servers. A login is written
// also when this deck already has it: deckShareRecordLocked then finds its files
// unchanged and reports it as already here.
func (s *Server) applyDeckShareBundle(peer string, b deckShareBundle, spotifyTag string) (deckShareSummary, deckShareUIUndo, []string, error) {
	sum := deckShareSummary{
		Peer:    peer,
		Board:   b.Board,
		Copied:  []string{},
		Skipped: slices.Clone(b.Skipped),
	}
	var uiUndo deckShareUIUndo
	var touched []string
	markTouched := func(p string) {
		if p != "" && !slices.Contains(touched, p) {
			touched = append(touched, p)
		}
	}

	if s.cfg.StateDir != "" {
		if err := os.MkdirAll(s.cfg.StateDir, 0o700); err != nil {
			return sum, uiUndo, touched, err
		}
		if b.Deezer != nil {
			p := s.deezerOwnerPath()
			if err := providers.SaveJSON(p, deezerOwner{UserID: b.Deezer.UserID, ARL: b.Deezer.ARL}); err != nil {
				return sum, uiUndo, touched, err
			}
			markTouched(p)
			sum.Copied = append(sum.Copied, "deezer")
		}
		if b.Netease != nil {
			p := filepath.Join(s.cfg.StateDir, "netease-owner.json")
			if err := providers.SaveJSON(p, struct {
				Cookie string
				UserID int64
			}{b.Netease.Cookie, b.Netease.UserID}); err != nil {
				return sum, uiUndo, touched, err
			}
			markTouched(p)
			sum.Copied = append(sum.Copied, "netease")
		}
		if b.Spotify != nil {
			if b.Spotify.ClientID != "" {
				p := s.spotifyClientPath()
				if err := restoreCopyFile(p, copyFileSnapshot{Present: true, Mode: 0o600, Bytes: []byte(b.Spotify.ClientID + "\n")}); err != nil {
					return sum, uiUndo, touched, err
				}
				markTouched(p)
			} else if b.Spotify.Token != nil && b.Spotify.Token.ClientID == providers.SpotifyBuiltinClientID {
				p := s.spotifyClientPath()
				if _, err := os.Stat(p); err == nil {
					_ = os.Remove(p)
					markTouched(p)
				}
			}
			if b.Spotify.Token != nil {
				if p := s.spotifyTokenFilePath(); p != "" {
					// The token names no account: the mark is how undo knows this
					// login again after Spotify renewed it (deckShareAccounts).
					tok := *b.Spotify.Token
					tok.LoginID = spotifyTag
					if err := providers.SaveJSON(p, tok); err != nil {
						return sum, uiUndo, touched, err
					}
					markTouched(p)
				}
			}
			if len(b.Spotify.Links) > 0 {
				p := filepath.Join(s.cfg.StateDir, "spotify-links.json")
				if err := restoreCopyFile(p, copyFileSnapshot{Present: true, Mode: 0o600, Bytes: b.Spotify.Links}); err != nil {
					return sum, uiUndo, touched, err
				}
				markTouched(p)
			}
			sum.Copied = append(sum.Copied, "spotify")
		}
		if b.AppleMusic != nil {
			forgotPath := filepath.Join(s.cfg.StateDir, "applemusic-owner.json.forgot")
			if _, err := os.Stat(forgotPath); err == nil {
				_ = os.Remove(forgotPath)
				markTouched(forgotPath)
			}
			if b.AppleMusic.Owner != nil {
				p := filepath.Join(s.cfg.StateDir, "applemusic-owner.json")
				if err := providers.SaveJSON(p, b.AppleMusic.Owner); err != nil {
					return sum, uiUndo, touched, err
				}
				markTouched(p)
			}
			if b.AppleMusic.Helper != nil {
				cfg := appleMusicHelperSettings{
					AppleMusicHelperConfig: b.AppleMusic.Helper.AppleMusicHelperConfig,
					TokenCleared:           b.AppleMusic.Helper.TokenCleared,
				}
				p := s.appleMusicHelperPath()
				if err := providers.SaveJSON(p, cfg); err != nil {
					return sum, uiUndo, touched, err
				}
				markTouched(p)
			}
			sum.Copied = append(sum.Copied, "applemusic")
		}
		if b.SoundCloud != nil {
			ownerPath := s.soundCloudOwnerPath()
			if isSoundCloudAppOnly(b.SoundCloud) && s.hasSoundCloudOAuthUser() {
				// This deck is logged in to SoundCloud and renews that login with its
				// own app credentials (SoundCloudAuth.UserToken). Another deck's app
				// credentials would be refused at the next renewal and the login
				// dropped, so neither the login nor the credentials are touched.
				sum.Skipped = append(sum.Skipped, deckShareSoundCloudAppKept)
			} else if isSoundCloudAppOnly(b.SoundCloud) {
				var curOwner soundCloudOwner
				if raw, err := os.ReadFile(ownerPath); err == nil {
					_ = json.Unmarshal(raw, &curOwner)
				}
				if b.SoundCloud.ClientID != "" {
					curOwner.ClientID = b.SoundCloud.ClientID
				}
				if b.SoundCloud.Secret != "" {
					curOwner.Secret = b.SoundCloud.Secret
				}
				if err := providers.SaveJSON(ownerPath, curOwner); err != nil {
					return sum, uiUndo, touched, err
				}
				markTouched(ownerPath)
				if s.cfg.BPM != nil {
					if err := s.cfg.BPM.UpdateConfig(func(keys *providers.BPMConfig) {
						if b.SoundCloud.ClientID != "" {
							keys.SoundCloudClientID = b.SoundCloud.ClientID
						}
						if b.SoundCloud.Secret != "" {
							keys.SoundCloudSecret = b.SoundCloud.Secret
						}
					}); err != nil {
						return sum, uiUndo, touched, err
					}
				}
				sum.Copied = append(sum.Copied, deckShareSoundCloudAppCopied)
			} else {
				if err := providers.SaveJSON(ownerPath, soundCloudOwner{
					UserID:   b.SoundCloud.UserID,
					Username: b.SoundCloud.Username,
					ClientID: b.SoundCloud.ClientID,
					Secret:   b.SoundCloud.Secret,
					Token:    b.SoundCloud.Token,
				}); err != nil {
					return sum, uiUndo, touched, err
				}
				markTouched(ownerPath)
				tokPath := filepath.Join(s.cfg.StateDir, "soundcloud-token.json")
				if _, err := os.Stat(tokPath); err == nil {
					_ = os.Remove(tokPath)
					markTouched(tokPath)
				}
				if s.soundCloudAuth != nil {
					s.soundCloudAuth.Reload()
				}
				if s.cfg.BPM != nil {
					if err := s.cfg.BPM.UpdateConfig(func(keys *providers.BPMConfig) {
						keys.SoundCloudClientID = b.SoundCloud.ClientID
						keys.SoundCloudSecret = b.SoundCloud.Secret
						keys.SoundCloudToken = b.SoundCloud.Token
					}); err != nil {
						return sum, uiUndo, touched, err
					}
				}
				sum.Copied = append(sum.Copied, "soundcloud")
			}
		}
	}

	s.uiMu.Lock()
	defer s.uiMu.Unlock()
	switchOn := map[string]bool{}
	if b.Servers != nil {
		oldNAS, err := s.readNASFileLocked()
		if err != nil {
			return sum, uiUndo, touched, err
		}
		f := oldNAS
		f.WebDAV, f.SMB = slices.Clone(f.WebDAV), slices.Clone(f.SMB)
		nasChanged := false
		here := map[string][]string{} // servers this deck already has, by kind
		// A server this deck already has, with the same address, name and
		// credentials, is left alone: it is not reported as copied and nas.json is
		// not rewritten for it.
		mergeList := func(k serverKind, incoming []savedServer, outNames *[]string) {
			dst := f.list(k)
			for _, srv := range incoming {
				name := strings.TrimSpace(srv.Name)
				if name == "" {
					name = serverHost(srv.URL)
				}
				root := serverRoot(k, srv.URL)
				saved, present := false, false
				if f.Protocol == k.protocol && serverRoot(k, f.URL) == root {
					before := [3]string{f.Username, f.Password, f.Name}
					wasOn := f.Enabled
					f.Username, f.Password, f.Enabled = srv.Username, srv.Password, true
					if srv.Name != "" {
						f.Name = srv.Name
					}
					saved = !wasOn || before != [3]string{f.Username, f.Password, f.Name}
					present = !saved
				} else if idx := slices.IndexFunc(*dst, func(cur savedServer) bool { return serverRoot(k, cur.URL) == root }); idx >= 0 {
					before := (*dst)[idx]
					(*dst)[idx].Name, (*dst)[idx].URL, (*dst)[idx].Username, (*dst)[idx].Password, (*dst)[idx].Enabled = srv.Name, srv.URL, srv.Username, srv.Password, true
					saved = (*dst)[idx] != before
					present = !saved
				} else if len(serverEntries(k, f)) < maxServers {
					srv.ID = newServerID()
					srv.Enabled = true
					*dst = append(*dst, srv)
					saved = true
				} else {
					sum.Skipped = append(sum.Skipped, fmt.Sprintf("%s (%s server limit reached)", name, k.scope))
				}
				if saved {
					nasChanged = true
					*outNames = append(*outNames, name)
				}
				if present {
					here[k.scope] = append(here[k.scope], name)
				}
			}
		}
		if b.Servers.Slot != nil {
			slotCfg := *b.Servers.Slot
			slotCfg.Enabled = true
			name := strings.TrimSpace(b.Servers.Name)
			if name == "" {
				name = serverHost(slotCfg.URL)
			}
			if f.NASConfig == slotCfg && f.Name == b.Servers.Name {
				if slotCfg.Protocol == webdavScope {
					here[webdavScope] = append(here[webdavScope], name)
				} else {
					here[nasScope] = append(here[nasScope], name)
				}
			} else if !slotNamed(f.NASConfig) || nasTarget(f.NASConfig) == nasTarget(slotCfg) {
				f.NASConfig = slotCfg
				f.Name = b.Servers.Name
				nasChanged = true
				if slotCfg.Protocol == webdavScope {
					sum.WebDAV = append(sum.WebDAV, name)
				} else {
					sum.NAS = append(sum.NAS, name)
				}
			} else if k, ok := kindOfProvider(slotCfg.Protocol); ok {
				out := &sum.NAS
				if k == kindWebDAV {
					out = &sum.WebDAV
				}
				mergeList(k, []savedServer{{Name: b.Servers.Name, URL: slotCfg.URL, Username: slotCfg.Username, Password: slotCfg.Password, Enabled: true}}, out)
			} else {
				// Leave B's occupied slot intact; a legacy Plex/Subsonic slot cannot share the list.
				sum.Skipped = append(sum.Skipped, fmt.Sprintf("%s (%s slot already occupied)", name, slotCfg.Protocol))
			}
		}
		mergeList(kindWebDAV, b.Servers.WebDAV, &sum.WebDAV)
		mergeList(kindNAS, b.Servers.SMB, &sum.NAS)

		if nasChanged {
			if err := s.saveNASFileLocked(&f); err != nil {
				return sum, uiUndo, touched, err
			}
			markTouched(s.nasConfigPath())
			s.resetNASIfMoved(oldNAS.NASConfig)
		}
		// A server that is already here still gets its source: with the kind
		// switched off on this deck the copy switches it on, as it does for a
		// server it adds.
		cur := s.loadUI()
		for _, k := range serverKinds {
			note := deckSharePresent
			if len(here[k.scope]) > 0 && !serversOn(k, cur, f) {
				switchOn[k.scope] = true
				note += ", " + map[string]string{webdavScope: "WebDAV", nasScope: "NAS"}[k.scope] + " switched on"
			}
			for _, name := range here[k.scope] {
				sum.Skipped = append(sum.Skipped, fmt.Sprintf("%s (%s)", name, note))
			}
		}
	}

	ui := s.loadUI()
	uiChanged := false
	for _, svc := range sum.Copied {
		if slices.Contains(uiServices, svc) && !slices.Contains(ui.Sources, svc) {
			ui.Sources = append(ui.Sources, svc)
			uiUndo.AddedSources = append(uiUndo.AddedSources, svc)
			uiChanged = true
		}
	}
	if uiChanged && len(ui.Sources) > 1 {
		ordered := make([]string, 0, len(ui.Sources))
		for _, svc := range uiServices {
			if slices.Contains(ui.Sources, svc) {
				ordered = append(ordered, svc)
			}
		}
		if !slices.Equal(ordered, ui.Sources) {
			ui.Sources = ordered
			uiChanged = true
		}
	}
	if (len(sum.WebDAV) > 0 && ui.WebDAVSwitch != "1") || switchOn[webdavScope] {
		uiUndo.WebDAVChanged = true
		uiUndo.PrevWebDAVSwitch = ui.WebDAVSwitch
		ui.WebDAVSwitch = "1"
		uiChanged = true
	}
	if (len(sum.NAS) > 0 && ui.NASSwitch != "1") || switchOn[nasScope] {
		uiUndo.NASChanged = true
		uiUndo.PrevNASSwitch = ui.NASSwitch
		ui.NASSwitch = "1"
		uiChanged = true
	}
	if uiChanged {
		if err := s.saveUI(ui); err != nil {
			return sum, uiUndo, touched, err
		}
		uiUndo.Changed = true
	}
	return sum, uiUndo, touched, nil
}

func (s *Server) reloadAfterDeckShare(oldNAS nasFile, copiedProviders []string) {
	if s.appleMusic != nil {
		_ = s.appleMusic.Reload()
		s.loadAppleMusicHelper()
	}
	if s.soundCloudAuth != nil {
		s.soundCloudAuth.Reload()
	}

	// Reload live owner sessions cleanly.
	sharedSet := map[string]bool{"deezer": true, "netease": true, "spotify": true, "soundcloud": true, "applemusic": true}
	var toClose []interface{ Close() }
	s.mu.Lock()
	for id, sess := range s.sessions {
		if !sess.Guest && sharedSet[sess.Provider] {
			if p, ok := sess.p.(interface{ Close() }); ok {
				toClose = append(toClose, p)
			}
			delete(s.sessions, id)
		}
	}
	for _, prov := range copiedProviders {
		delete(s.ownerDeleted, prov)
	}
	s.mu.Unlock()
	for _, p := range toClose {
		p.Close()
	}

	if s.tidal != nil {
		_ = s.tidal.sources()
		s.tidal.browse.clear()
		s.tidal.searches.clear()
	}

	s.uiMu.Lock()
	nowNAS := s.loadNASFileLocked()
	s.forgetServersLocked(oldNAS, nowNAS)
	s.resetNASIfMoved(oldNAS.NASConfig)
	v := s.loadUI()
	s.applyShadowFlags(v)
	s.setPeerLocalTargets(s.localEnabledTargetHashesLocked(v, nowNAS))
	s.uiMu.Unlock()
	s.peerServers.dirty.Store(true)
	s.notifySharePeers()
}
