package webui

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/Cd1s/EngineX-OS/pkg/providers"
)

// Undo of copied logins.
//
// The journal (deck-share-undo.json) says, for every service and server a copy
// changed, which account or address the copy put there and what this deck had in
// its place before. Copies add to it until one undo takes them all back.
//
// Undo decides by identity, never by file bytes. A service whose login still
// belongs to the copied account goes back to what the deck had before, also when
// the service has renewed its token since. A service the DJ has logged in to with
// another account, or logged out of, is left alone and named in the reply. Servers
// work the same way with their address and credentials as the identity.
//
// A pull writes what it is about to touch into deck-share-pending.json first and
// removes that file when it is done. A pull cut off by a power loss is rolled back
// from it at the next start, before anything else reads the logins. The journal is
// never part of that file and is never read with the settings size limit.

const (
	deckShareJournalVersion = 2 // 77048943 and bedace2d wrote journals without a version
	deckSharePendingFile    = "deck-share-pending.json"
	deckShareMaxFile        = 4 << 20 // any file a bundle (2 MiB) can have written fits
	deckSharePresent        = "already on this deck"
	deckShareSCProvider     = "soundcloud"
)

var (
	errDeckShareOldJournal = errors.New("this login copy was made by an earlier test build and cannot be undone; log out of the copied services by hand")
	errDeckSharePending    = errors.New("an earlier login copy did not finish and could not be rolled back")
)

type deckShareJournal struct {
	Version   int                            `json:"version"`
	Providers map[string]*deckShareLoginUndo `json:"providers,omitempty"`
	Slot      *deckShareSlotUndo             `json:"slot,omitempty"`
	Servers   []deckShareServerUndo          `json:"servers,omitempty"`
	UI        deckShareUIUndo                `json:"ui"`
}

// deckShareLoginUndo is one service: the account the copy brought and the files
// this deck had before it.
type deckShareLoginUndo struct {
	Label   string                      `json:"label"`
	Account string                      `json:"account"`
	Files   map[string]copyFileSnapshot `json:"files"`
	BPM     *deckShareBPMKeys           `json:"bpm,omitempty"`
}

// deckShareBPMKeys are SoundCloud's three values in the BPM settings, which hold
// other services' keys too and are therefore never put back as a file.
type deckShareBPMKeys struct{ ClientID, Secret, Token string }

// deckShareSlotUndo is the old single-server slot of nas.json.
type deckShareSlotUndo struct {
	Kind    string              `json:"kind"`
	Name    string              `json:"name"`
	Applied string              `json:"applied"`
	Config  providers.NASConfig `json:"config"`
	WasName string              `json:"wasName,omitempty"`
}

// deckShareServerUndo is one server of the WebDAV or NAS list. Before is nil when
// the copy added it.
type deckShareServerUndo struct {
	Kind    string       `json:"kind"`
	Root    string       `json:"root"`
	Name    string       `json:"name"`
	Applied string       `json:"applied"`
	Before  *savedServer `json:"before,omitempty"`
}

// deckShareUIUndo is what copies set in settings.conf: the sources and the two
// server switches they turned on. The whole file is kept only to put it back byte
// for byte when nothing but the copies has touched it (deckShareSettingsExactLocked).
type deckShareUIUndo struct {
	Changed          bool             `json:"changed,omitempty"`
	SettingsBefore   copyFileSnapshot `json:"settingsBefore"`
	SettingsAfterSHA string           `json:"settingsAfterSha,omitempty"`
	AfterPrefsHash   string           `json:"afterPrefsHash,omitempty"`
	AfterSources     []string         `json:"afterSources,omitempty"`
	AfterCopyMarker  string           `json:"afterCopyMarker,omitempty"`
	AddedSources     []string         `json:"addedSources,omitempty"`
	WebDAVChanged    bool             `json:"webdavChanged,omitempty"`
	PrevWebDAVSwitch string           `json:"prevWebdavSwitch,omitempty"`
	NASChanged       bool             `json:"nasChanged,omitempty"`
	PrevNASSwitch    string           `json:"prevNasSwitch,omitempty"`
}

// deckSharePending is deck-share-pending.json: everything a pull may write, as it
// was when the pull began. Journal is the digest of the journal at that moment: the
// journal is the last thing a pull writes, so one that differs means the pull was
// complete and only this file was left to remove.
type deckSharePending struct {
	Version  int                         `json:"version"`
	Journal  string                      `json:"journal,omitempty"`
	Files    map[string]copyFileSnapshot `json:"files"`
	Settings copyFileSnapshot            `json:"settings"`
	BPM      *deckShareBPMKeys           `json:"bpm,omitempty"`
}

// deckShareBefore is this deck as a pull finds it.
type deckShareBefore struct {
	deckSharePending
	nas        nasFile
	accounts   map[string][]string
	journal    *deckShareJournal
	exact      bool   // settings.conf is still as the copies left it
	spotifyTag string // deckShareSpotifyTag
}

func (s *Server) deckShareUndoPath() string {
	return filepath.Join(s.copyDir(), deckShareUndoFile)
}

func (s *Server) deckSharePendingPath() string {
	return filepath.Join(s.copyDir(), deckSharePendingFile)
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// deckShareFP is a short fingerprint of values that are compared and never shown.
func deckShareFP(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// snapshotDeckShareFile is snapshotCopyFile for the login files: they are not
// settings, and one of them (Spotify's links) can be larger than a settings file.
func snapshotDeckShareFile(path string) (copyFileSnapshot, error) {
	i, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return copyFileSnapshot{}, nil
	}
	if err != nil {
		return copyFileSnapshot{}, err
	}
	if !i.Mode().IsRegular() || i.Size() > deckShareMaxFile {
		return copyFileSnapshot{}, errors.New("login file is not a regular file under 4 MiB")
	}
	b, err := os.ReadFile(path)
	return copyFileSnapshot{Present: true, Mode: i.Mode().Perm(), Bytes: b}, err
}

func restoreDeckSharePaths(snaps map[string]copyFileSnapshot) error {
	var errs []error
	for p, snap := range snaps {
		if err := restoreCopyFile(p, snap); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// deckShareUndoGroup names the service a login file belongs to.
func (s *Server) deckShareUndoGroup(p string) string {
	state := func(name string) string { return filepath.Join(s.cfg.StateDir, name) }
	switch p {
	case s.deezerOwnerPath():
		return "deezer"
	case state("netease-owner.json"):
		return "netease"
	case s.spotifyClientPath(), s.spotifyTokenFilePath(), state("spotify-links.json"):
		return "spotify"
	case state("applemusic-owner.json"), state("applemusic-owner.json.forgot"), s.appleMusicHelperPath():
		return "applemusic"
	case s.soundCloudOwnerPath(), state("soundcloud-token.json"):
		return deckShareSCProvider
	}
	return ""
}

// deckShareAccounts names the account behind a service's saved login on this deck,
// the strongest name first. It is empty when there is no login.
//
//   - Deezer, NetEase, SoundCloud: the account's ID in the owner file.
//   - Spotify: its token names no account. A copied login carries a LoginID that
//     survives renewals (providers.Token); a login the DJ makes has none. A copy of
//     public links without a login is known by the links.
//   - Apple Music: no account name either. The media user token stands for the
//     account; nothing renews it in the background, only a new login changes it.
//   - SoundCloud also has an "app" name, for a copy of app settings alone.
func (s *Server) deckShareAccounts(provider string) []string {
	read := func(path string, v any) bool {
		raw, err := os.ReadFile(path)
		return err == nil && json.Unmarshal(raw, v) == nil
	}
	state := func(name string) string { return filepath.Join(s.cfg.StateDir, name) }
	var out []string
	add := func(kind, v string) {
		if v != "" {
			out = append(out, kind+":"+v)
		}
	}
	secret := func(kind string, parts ...string) {
		if strings.Join(parts, "") != "" {
			add(kind, deckShareFP(parts...))
		}
	}
	switch provider {
	case "deezer":
		var o deezerOwner
		if read(s.deezerOwnerPath(), &o) {
			add("id", o.UserID)
			secret("key", o.ARL)
		}
	case "netease":
		var o struct{ UserID int64 }
		if read(state("netease-owner.json"), &o) && o.UserID > 0 {
			add("id", fmt.Sprint(o.UserID))
		}
	case "spotify":
		var t providers.Token
		if p := s.spotifyTokenFilePath(); p != "" && read(p, &t) {
			add("login", t.LoginID)
		}
		// A copy of public links alone has no login: the links stand for it.
		if raw, err := os.ReadFile(state("spotify-links.json")); err == nil {
			secret("links", string(raw))
		}
	case "applemusic":
		var o providers.AppleMusicOwner
		if read(state("applemusic-owner.json"), &o) {
			secret("key", o.UserToken)
			if o.UserToken == "" {
				links := slices.Clone(o.Links)
				sort.Strings(links)
				secret("links", links...)
			}
		}
		var h appleMusicHelperSettings
		if len(out) == 0 && read(s.appleMusicHelperPath(), &h) {
			secret("helper", h.URL, h.Token)
		}
	case deckShareSCProvider:
		var o soundCloudOwner
		if read(s.soundCloudOwnerPath(), &o) {
			if o.UserID != 0 {
				add("id", fmt.Sprint(o.UserID))
			}
			add("name", o.Username)
			secret("key", o.Token)
			secret("app", o.ClientID, o.Secret)
		}
	}
	return out
}

func (s *Server) deckShareBPM() *deckShareBPMKeys {
	if s.cfg.BPM == nil {
		return nil
	}
	c := s.cfg.BPM.Config()
	return &deckShareBPMKeys{c.SoundCloudClientID, c.SoundCloudSecret, c.SoundCloudToken}
}

func (s *Server) restoreDeckShareBPM(k *deckShareBPMKeys) error {
	if k == nil || s.cfg.BPM == nil {
		return nil
	}
	return s.cfg.BPM.UpdateConfig(func(c *providers.BPMConfig) {
		c.SoundCloudClientID, c.SoundCloudSecret, c.SoundCloudToken = k.ClientID, k.Secret, k.Token
	})
}

func slotFP(f nasFile) string {
	return deckShareFP(f.Protocol, f.URL, f.Username, f.Password, f.Token)
}

func serverFP(v savedServer) string { return deckShareFP(v.URL, v.Username, v.Password) }

func serverKindOf(scope string) serverKind {
	if scope == webdavScope {
		return kindWebDAV
	}
	return kindNAS
}

// readDeckShareJournal returns the journal. exists without a journal means a file
// this build does not use: one from an earlier build, or one that does not parse.
func (s *Server) readDeckShareJournal() (j *deckShareJournal, exists bool) {
	raw, err := os.ReadFile(s.deckShareUndoPath())
	if err != nil {
		return nil, false
	}
	j = &deckShareJournal{}
	if json.Unmarshal(raw, j) != nil || j.Version != deckShareJournalVersion {
		return nil, true
	}
	return j, true
}

func (s *Server) writeDeckShareJSON(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.copyDir(), 0o700); err != nil {
		return err
	}
	return restoreCopyFile(path, copyFileSnapshot{Present: true, Mode: 0o600, Bytes: raw})
}

func (s *Server) deckShareJournalDigest() string {
	raw, err := os.ReadFile(s.deckShareUndoPath())
	if err != nil {
		return ""
	}
	return sha256HexBytes(raw)
}

// deckSharePullPending reports a pull that was cut off and is not rolled back yet.
func (s *Server) deckSharePullPending() bool {
	_, err := os.Stat(s.deckSharePendingPath())
	return err == nil
}

// rollbackDeckSharePull puts back everything a pull may have written.
func (s *Server) rollbackDeckSharePull(p deckSharePending) error {
	s.uiMu.Lock()
	defer s.uiMu.Unlock()
	return errors.Join(
		restoreDeckSharePaths(p.Files),
		restoreCopyFile(filepath.Join(s.uiDir(), "settings.conf"), p.Settings),
		s.restoreDeckShareBPM(p.BPM),
	)
}

// recoverDeckSharePull rolls back a pull that never finished. It runs when the
// server starts and before every pull and undo. A pending file this build cannot
// read restores nothing and is removed.
func (s *Server) recoverDeckSharePull() (recovered bool, err error) {
	raw, err := os.ReadFile(s.deckSharePendingPath())
	if err != nil {
		return false, nil
	}
	var p deckSharePending
	if json.Unmarshal(raw, &p) == nil && p.Version == deckShareJournalVersion && p.Journal == s.deckShareJournalDigest() {
		if err := s.rollbackDeckSharePull(p); err != nil {
			return false, err
		}
		recovered = true
	}
	if err := os.Remove(s.deckSharePendingPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return recovered, err
	}
	return recovered, nil
}

// deckShareSettingsExactLocked reports that settings.conf is as the last copy left
// it, apart from the scope and what a settings copy (#205) records for itself: then,
// and only then, undo may put the file from before the copies back whole.
func (s *Server) deckShareSettingsExactLocked(u deckShareUIUndo) bool {
	cur, err := snapshotCopyFile(filepath.Join(s.uiDir(), "settings.conf"))
	if err != nil || !cur.Present {
		return false
	}
	if u.SettingsAfterSHA != "" && sha256HexBytes(cur.Bytes) == u.SettingsAfterSHA {
		return true
	}
	ui := s.loadUI()
	return u.AfterPrefsHash != "" && deckSharePrefsHash(ui) == u.AfterPrefsHash &&
		slices.Equal(ui.Sources, u.AfterSources) && s.currentCopyMarkerLocked() == u.AfterCopyMarker
}

// deckShareSpotifyTag is the LoginID for a Spotify login about to be copied: the
// one already on this deck when that login is the one an earlier copy brought, so
// that copying it again changes nothing; a new one otherwise.
func (s *Server) deckShareSpotifyTag(j *deckShareJournal) string {
	if j != nil && j.Providers["spotify"] != nil {
		if was := j.Providers["spotify"].Account; strings.HasPrefix(was, "login:") && slices.Contains(s.deckShareAccounts("spotify"), was) {
			return strings.TrimPrefix(was, "login:")
		}
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// deckShareBeforePull records this deck as the pull finds it and writes the
// pending file. Caller holds copyMu.
func (s *Server) deckShareBeforePull(b deckShareBundle) (deckShareBefore, error) {
	s.uiMu.Lock()
	defer s.uiMu.Unlock()
	before := deckShareBefore{accounts: map[string][]string{}}
	before.Version = deckShareJournalVersion
	before.Files = map[string]copyFileSnapshot{}
	for _, p := range s.deckShareBundleFilePaths(b) {
		snap, err := snapshotDeckShareFile(p)
		if err != nil {
			return before, err
		}
		before.Files[p] = snap
	}
	var err error
	if before.Settings, err = snapshotCopyFile(filepath.Join(s.uiDir(), "settings.conf")); err != nil {
		return before, err
	}
	if before.nas, err = s.readNASFileLocked(); err != nil {
		return before, err
	}
	before.BPM = s.deckShareBPM()
	for _, svc := range uiServices {
		before.accounts[svc] = s.deckShareAccounts(svc)
	}
	before.journal, _ = s.readDeckShareJournal()
	before.Journal = s.deckShareJournalDigest()
	before.exact = before.journal != nil && s.deckShareSettingsExactLocked(before.journal.UI)
	before.spotifyTag = s.deckShareSpotifyTag(before.journal)
	return before, s.writeDeckShareJSON(s.deckSharePendingPath(), before.deckSharePending)
}

// deckShareRecordLocked enters what a pull changed into the journal and takes out
// of the summary what it did not change. A login whose files are what they were is
// already on this deck, not copied. It reports whether anything changed; the
// journal is written only then. Caller holds uiMu.
func (s *Server) deckShareRecordLocked(before deckShareBefore, sum *deckShareSummary, ui deckShareUIUndo, touched []string) (bool, error) {
	j := before.journal
	if j == nil {
		j = &deckShareJournal{Version: deckShareJournalVersion}
	}
	if j.Providers == nil {
		j.Providers = map[string]*deckShareLoginUndo{}
	}
	changed := false

	written := map[string][]string{}
	for _, p := range touched {
		now, err := snapshotDeckShareFile(p)
		if err != nil {
			return false, err
		}
		was, known := before.Files[p]
		if !known {
			return false, errors.New("a login file was written without a snapshot")
		}
		if was.Present != now.Present || string(was.Bytes) != string(now.Bytes) {
			g := s.deckShareUndoGroup(p)
			written[g] = append(written[g], p)
		}
	}
	bpmNow := s.deckShareBPM()
	bpmChanged := bpmNow != nil && before.BPM != nil && *bpmNow != *before.BPM

	copied := []string{}
	for _, label := range sum.Copied {
		prov := label
		if label == deckShareSoundCloudAppCopied {
			prov = deckShareSCProvider
		}
		if len(written[prov]) == 0 && !(prov == deckShareSCProvider && bpmChanged) {
			note := deckSharePresent
			if slices.Contains(ui.AddedSources, prov) {
				note += ", source switched on"
			}
			sum.Skipped = append(sum.Skipped, fmt.Sprintf("%s (%s)", label, note))
			continue
		}
		copied = append(copied, label)
		// The files from before the copies stay as long as the account an earlier
		// copy brought is the one being replaced or refreshed now.
		e := j.Providers[prov]
		if e == nil || e.Account == "" || !slices.Contains(before.accounts[prov], e.Account) {
			e = &deckShareLoginUndo{Files: map[string]copyFileSnapshot{}}
			if prov == deckShareSCProvider {
				e.BPM = before.BPM
			}
		}
		for _, p := range written[prov] {
			if _, ok := e.Files[p]; !ok {
				e.Files[p] = before.Files[p]
			}
		}
		e.Label, e.Account = label, ""
		for _, name := range s.deckShareAccounts(prov) {
			if (label == deckShareSoundCloudAppCopied) == strings.HasPrefix(name, "app:") {
				e.Account = name
				break
			}
		}
		j.Providers[prov] = e
		changed = true
	}
	sum.Copied = copied

	now, err := s.readNASFileLocked()
	if err != nil {
		return false, err
	}
	if before.nas.NASConfig != now.NASConfig || before.nas.Name != now.Name {
		if j.Slot == nil || j.Slot.Applied != slotFP(before.nas) {
			j.Slot = &deckShareSlotUndo{Config: before.nas.NASConfig, WasName: before.nas.Name}
		}
		j.Slot.Kind, j.Slot.Applied, j.Slot.Name = nasScope, slotFP(now), strings.TrimSpace(now.Name)
		if now.Protocol == webdavScope {
			j.Slot.Kind = webdavScope
		}
		if j.Slot.Name == "" {
			j.Slot.Name = serverHost(now.URL)
		}
		changed = true
	}
	for _, k := range serverKinds {
		was := *before.nas.list(k)
		for _, cur := range *now.list(k) {
			root := serverRoot(k, cur.URL)
			entry := deckShareServerUndo{Kind: k.scope, Root: root, Applied: serverFP(cur), Name: strings.TrimSpace(cur.Name)}
			if entry.Name == "" {
				entry.Name = serverHost(cur.URL)
			}
			if i := slices.IndexFunc(was, func(v savedServer) bool { return serverRoot(k, v.URL) == root }); i >= 0 {
				if was[i] == cur {
					continue
				}
				prev := was[i]
				entry.Before = &prev
			}
			at := slices.IndexFunc(j.Servers, func(e deckShareServerUndo) bool { return e.Kind == k.scope && e.Root == root })
			if at < 0 {
				j.Servers = append(j.Servers, entry)
			} else {
				// Still the server an earlier copy wrote: what was there before that
				// copy stays the thing to go back to.
				if entry.Before != nil && j.Servers[at].Applied == serverFP(*entry.Before) {
					entry.Before = j.Servers[at].Before
				}
				j.Servers[at] = entry
			}
			changed = true
		}
	}

	if ui.Changed {
		if !j.UI.Changed {
			j.UI = deckShareUIUndo{Changed: true, SettingsBefore: before.Settings}
			before.exact = true
		}
		for _, svc := range ui.AddedSources {
			if !slices.Contains(j.UI.AddedSources, svc) {
				j.UI.AddedSources = append(j.UI.AddedSources, svc)
			}
		}
		if ui.WebDAVChanged && !j.UI.WebDAVChanged {
			j.UI.WebDAVChanged, j.UI.PrevWebDAVSwitch = true, ui.PrevWebDAVSwitch
		}
		if ui.NASChanged && !j.UI.NASChanged {
			j.UI.NASChanged, j.UI.PrevNASSwitch = true, ui.PrevNASSwitch
		}
		changed = true
	}
	if !changed {
		return false, nil
	}
	// The whole-file restore of settings.conf stays possible only while nothing but
	// copies has changed the file since the first of them.
	j.UI.SettingsAfterSHA, j.UI.AfterPrefsHash, j.UI.AfterSources, j.UI.AfterCopyMarker = "", "", nil, ""
	if j.UI.Changed && before.exact {
		if cur, err := snapshotCopyFile(filepath.Join(s.uiDir(), "settings.conf")); err == nil && cur.Present {
			j.UI.SettingsAfterSHA = sha256HexBytes(cur.Bytes)
		}
		after := s.loadUI()
		j.UI.AfterPrefsHash = deckSharePrefsHash(after)
		j.UI.AfterSources = slices.Clone(after.Sources)
		j.UI.AfterCopyMarker = s.currentCopyMarkerLocked()
	} else {
		j.UI.SettingsBefore = copyFileSnapshot{}
	}
	return true, s.writeDeckShareJSON(s.deckShareUndoPath(), j)
}

// deckShareJournalSummary lists what an undo would take back, for the prompt.
func deckShareJournalSummary(j *deckShareJournal) deckShareSummary {
	sum := deckShareSummary{Copied: []string{}}
	for _, svc := range uiServices {
		if e := j.Providers[svc]; e != nil {
			sum.Copied = append(sum.Copied, e.Label)
		}
	}
	name := func(kind, n string) {
		if kind == webdavScope {
			sum.WebDAV = append(sum.WebDAV, n)
		} else {
			sum.NAS = append(sum.NAS, n)
		}
	}
	if j.Slot != nil {
		name(j.Slot.Kind, j.Slot.Name)
	}
	for _, e := range j.Servers {
		name(e.Kind, e.Name)
	}
	return sum
}

// undoDeckShare takes the copied logins and servers back. kept names what was left
// alone because it is no longer what a copy put there; restored reports whether
// anything went back.
func (s *Server) undoDeckShare() (kept []string, restored bool, err error) {
	s.shareApplyMu.Lock()
	defer s.shareApplyMu.Unlock()
	s.copyMu.Lock()
	defer s.copyMu.Unlock()
	if s.copyOperationInFlightLocked() {
		return nil, false, errors.New("a settings copy is currently in progress")
	}
	recovered, err := s.recoverDeckSharePull()
	if err != nil {
		return nil, false, errDeckSharePending
	}
	j, exists := s.readDeckShareJournal()
	if j == nil {
		switch {
		case exists:
			// Never used to restore anything: its snapshots are whole files from
			// before everything the DJ has done since.
			_ = os.Remove(s.deckShareUndoPath())
			err = errDeckShareOldJournal
		case !recovered:
			err = errors.New("no copied logins to undo")
		}
		if recovered {
			s.uiMu.Lock()
			cur := s.loadNASFileLocked()
			s.uiMu.Unlock()
			s.reloadAfterDeckShare(cur, nil)
		}
		return nil, recovered, err
	}
	kept, restored, oldNAS, err := s.undoDeckShareLocked(j)
	if err != nil {
		return nil, false, err
	}
	s.reloadAfterDeckShare(oldNAS, nil)
	return kept, restored, nil
}

// undoDeckShareLocked reads and writes the login files, nas.json, settings.conf and
// the journal. Caller holds copyMu.
func (s *Server) undoDeckShareLocked(j *deckShareJournal) (kept []string, restored bool, oldNAS nasFile, err error) {
	s.uiMu.Lock()
	defer s.uiMu.Unlock()
	if oldNAS, err = s.readNASFileLocked(); err != nil {
		return nil, false, oldNAS, err
	}

	// Logins: by account.
	files := map[string]copyFileSnapshot{}
	var bpm *deckShareBPMKeys
	keptSource := map[string]bool{}
	for _, prov := range slices.Sorted(maps.Keys(j.Providers)) {
		e := j.Providers[prov]
		if e.Account == "" || !slices.Contains(s.deckShareAccounts(prov), e.Account) {
			kept, keptSource[prov] = append(kept, e.Label), true
			continue
		}
		maps.Copy(files, e.Files)
		if e.BPM != nil {
			bpm = e.BPM
		}
		restored = true
	}

	// Servers: by address and credentials. One the DJ removed is nothing to undo.
	f := oldNAS
	f.WebDAV, f.SMB = slices.Clone(f.WebDAV), slices.Clone(f.SMB)
	keptKind := map[string]bool{}
	nasChanged := false
	if sl := j.Slot; sl != nil {
		switch {
		case slotFP(f) == sl.Applied:
			f.NASConfig, f.Name, nasChanged = sl.Config, sl.WasName, true
		case slotNamed(f.NASConfig):
			kept, keptKind[sl.Kind] = append(kept, sl.Name), true
		}
	}
	for _, e := range j.Servers {
		k := serverKindOf(e.Kind)
		list := f.list(k)
		i := slices.IndexFunc(*list, func(v savedServer) bool { return serverRoot(k, v.URL) == e.Root })
		switch {
		case i < 0:
		case serverFP((*list)[i]) != e.Applied:
			kept, keptKind[e.Kind] = append(kept, e.Name), true
		case e.Before != nil:
			(*list)[i], nasChanged = *e.Before, true
		default:
			*list, nasChanged = slices.Delete(*list, i, i+1), true
		}
	}

	// settings.conf: the sources and switches the copies turned on, less what
	// belongs to something that was kept.
	if j.UI.Changed {
		settingsPath := filepath.Join(s.uiDir(), "settings.conf")
		ui := s.loadUI()
		var drop []string
		for _, svc := range j.UI.AddedSources {
			if !keptSource[svc] && slices.Contains(ui.Sources, svc) {
				drop = append(drop, svc)
			}
		}
		webdavBack := j.UI.WebDAVChanged && !keptKind[webdavScope] && ui.WebDAVSwitch == "1"
		nasBack := j.UI.NASChanged && !keptKind[nasScope] && ui.NASSwitch == "1"
		switch {
		case len(kept) == 0 && s.deckShareSettingsExactLocked(j.UI):
			if err = restoreCopyFile(settingsPath, j.UI.SettingsBefore); err != nil {
				return nil, false, oldNAS, err
			}
			restored = true
		case len(drop) > 0 || webdavBack || nasBack:
			ui.Sources = slices.DeleteFunc(ui.Sources, func(svc string) bool { return slices.Contains(drop, svc) })
			if slices.Contains(drop, ui.Scope) {
				ui.Scope = ""
			}
			if webdavBack {
				ui.WebDAVSwitch = j.UI.PrevWebDAVSwitch
				if strings.HasPrefix(ui.Scope, "webdav:") {
					ui.Scope = ""
				}
			}
			if nasBack {
				ui.NASSwitch = j.UI.PrevNASSwitch
				if ui.Scope == nasScope || strings.HasPrefix(ui.Scope, "nas:") {
					ui.Scope = ""
				}
			}
			if err = s.saveUI(ui); err != nil {
				return nil, false, oldNAS, err
			}
			restored = true
		}
	}

	if err = errors.Join(restoreDeckSharePaths(files), s.restoreDeckShareBPM(bpm)); err != nil {
		return nil, false, oldNAS, err
	}
	if nasChanged {
		if err = s.saveNASFileLocked(&f); err != nil {
			return nil, false, oldNAS, err
		}
		restored = true
	}
	if err = os.Remove(s.deckShareUndoPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, false, oldNAS, err
	}
	return kept, restored, oldNAS, nil
}
