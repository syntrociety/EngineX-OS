package webui

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// The stored TIDAL login is one file, tidal-auth.json, and more than one writer replaces
// it: the gateway (a rotated pair, a filled-in field, a logout after a refused grant) and
// the documented re-pair path, which installs a fresh file from outside by rename. The
// gateway's mutex does not reach that second writer, so every change the gateway makes is
// a change of one generation of the file: the one it opened and read. A generation it did
// not read is never removed and never overwritten (#336 S10).
//
// The change is made of atomic steps only. The file at the path is taken by rename and
// compared with the generation that is still open. If it is that generation, it is
// retired and the next one, if any, is linked into place. If it is another file, a login
// that arrived in between, it is linked back unless an even newer one is already there.
// link(2) never replaces a file, so no step can lose a login the gateway has not seen.
// While the gateway holds authMu the path can be empty for a moment; a start-up that
// finds the retired file and no login puts it back.

// tidalAuthRetiredName is where the file taken from the path waits while it is compared.
const tidalAuthRetiredName = ".tidal-auth.retired"

// authStoreStepHook, when a test sets it, is called at the named points of a store change
// so that the test can replace the credential file exactly there. Nil in production.
var authStoreStepHook func(step string)

func authStoreStep(step string) {
	if authStoreStepHook != nil {
		authStoreStepHook(step)
	}
}

// linkAuthFile and readAuthCopy are os.Link and os.ReadFile; a test replaces them to make
// one call fail with an I/O error.
var (
	linkAuthFile = os.Link
	readAuthCopy = os.ReadFile
)

// authGeneration is one generation of the credential file: the file the gateway opened
// and what it read from it. The descriptor stays open until the decision made on it is
// applied, so a later file that reuses the inode number cannot be taken for it.
type authGeneration struct {
	f     *os.File    // nil when no file was at the path or it could not be opened
	info  os.FileInfo // of f
	auth  tidalAuth
	state authLoadState
}

func (gen *authGeneration) close() {
	if gen.f != nil {
		_ = gen.f.Close()
	}
}

// recoverRetiredAuthLocked finishes a store change that a crash interrupted between the
// take and the put. A copy is put back only when it can be read and its grant is on
// neither never-send list. A copy that cannot be read, or whose grant cannot be checked
// because a list cannot be read, stays beside the path and the error is returned: the store
// then reads as unreadable and requests answer 503. A copy whose grant is never to be sent
// again is removed. Caller holds authMu.
func (g *tidalGateway) recoverRetiredAuthLocked() error {
	p := g.authPath()
	if p == "" {
		return nil
	}
	retired := filepath.Join(filepath.Dir(p), tidalAuthRetiredName)
	if _, err := os.Lstat(retired); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if _, err := os.Lstat(p); err == nil {
		// A newer login is at the path: the copy is superseded.
		_ = os.Remove(retired)
		_ = syncDir(filepath.Dir(p))
		return nil
	}
	b, err := readAuthCopy(retired)
	if err != nil {
		return err
	}
	var a tidalAuth
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	if !isSyntheticTidalToken(a.RefreshToken) {
		never, err := g.neverSendLocked(a.RefreshToken)
		if err != nil {
			return err
		}
		if never {
			if err := os.Remove(retired); err != nil {
				return err
			}
			_ = syncDir(filepath.Dir(p))
			return nil
		}
	}
	return putBackAuth(retired, p)
}

// putBackAuth returns the file taken to retired to the path p. link never replaces: a
// login already at the path is newer and stays, and the taken one is superseded. The
// taken file is removed only then or once it is at the path; on any other link error it
// may be the only copy of a login, so it stays where it is and the error is returned.
func putBackAuth(retired, p string) error {
	if err := linkAuthFile(retired, p); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	_ = os.Remove(retired)
	_ = syncDir(filepath.Dir(p))
	return nil
}

// openAuthGenerationLocked opens the generation that is at the path now. Caller holds
// authMu and closes the result.
func (g *tidalGateway) openAuthGenerationLocked() authGeneration {
	p := g.authPath()
	if p == "" {
		return authGeneration{state: authStoreMissing}
	}
	if err := g.recoverRetiredAuthLocked(); err != nil {
		return authGeneration{state: authStoreError}
	}
	f, err := os.Open(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return authGeneration{state: authStoreMissing}
		}
		return authGeneration{state: authStoreError}
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return authGeneration{state: authStoreError}
	}
	authStoreStep("opened")
	gen := authGeneration{f: f, info: info, state: authStoreError}
	b, readErr := io.ReadAll(io.LimitReader(f, 1<<20))
	var a tidalAuth
	if readErr == nil && json.Unmarshal(b, &a) == nil {
		gen.auth, gen.state = a, authStoreLoaded
	}
	return gen
}

// stageTidalFile writes and syncs a private file before the caller links or renames it.
func stageTidalFile(path string, data []byte, write func(string, []byte) error) (string, os.FileInfo, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", nil, err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return "", nil, err
	}
	if write != nil {
		err = write(f.Name(), data)
	} else {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	var info os.FileInfo
	if err == nil {
		info, err = f.Stat()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", nil, err
	}
	return f.Name(), info, nil
}

// swapAuthGenerationLocked makes next the stored login in place of gen, or removes gen
// when next is nil. It applies only while the file at the path is still gen (or the path
// is still empty when gen found none). When another generation is there by now it changes
// nothing and returns applied=false. info describes the file it stored. Caller holds
// authMu.
func (g *tidalGateway) swapAuthGenerationLocked(gen authGeneration, next []byte) (applied bool, info os.FileInfo, err error) {
	p := g.authPath()
	if p == "" {
		return false, nil, errors.New("TIDAL state directory unavailable")
	}
	if gen.f == nil && gen.state != authStoreMissing {
		// Something is at the path that could not be opened: it was not read, so it stays.
		return false, nil, errors.New("TIDAL auth store unreadable")
	}
	if gen.f != nil && !gen.info.Mode().IsRegular() {
		return false, nil, errors.New("TIDAL auth store is not a regular file")
	}
	dir := filepath.Dir(p)
	tmpName := ""
	if next != nil {
		tmpName, info, err = stageTidalFile(p, next, g.persistAuth)
		if err != nil {
			return false, nil, err
		}
		defer os.Remove(tmpName)
	}
	// put stores next at the empty path. It reports false when a file is there already.
	put := func() (bool, os.FileInfo, error) {
		if err := linkAuthFile(tmpName, p); err != nil {
			if errors.Is(err, os.ErrExist) {
				return false, nil, nil
			}
			return false, nil, err
		}
		return true, info, nil
	}
	if g.s != nil {
		end := g.s.beginUIMutation()
		defer func() { end(applied) }()
	}
	authStoreStep("decided")

	if gen.f == nil {
		// The store was empty when it was read.
		if next == nil {
			_, statErr := os.Lstat(p)
			return errors.Is(statErr, os.ErrNotExist), nil, nil
		}
		ok, st, err := put()
		if err != nil || !ok {
			return false, nil, err
		}
		return true, st, syncDir(dir)
	}

	retired := filepath.Join(dir, tidalAuthRetiredName)
	if err := os.Rename(p, retired); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil, nil // gen is gone already
		}
		return false, nil, err
	}
	authStoreStep("taken")
	taken, statErr := os.Lstat(retired)
	if statErr != nil || !os.SameFile(taken, gen.info) {
		// Not the generation that was read: a login installed after it was opened.
		if err := putBackAuth(retired, p); err != nil {
			return false, nil, err // it waits beside the path; the next read puts it back
		}
		return false, nil, nil
	}
	if next == nil {
		if err := os.Remove(retired); err != nil {
			_ = putBackAuth(retired, p)
			return false, nil, err
		}
		_ = syncDir(dir)
		return true, nil, nil
	}
	ok, st, err := put()
	if err != nil {
		_ = putBackAuth(retired, p)
		return false, nil, err
	}
	// Whether next was stored or a newer login got there first, gen is superseded.
	_ = os.Remove(retired)
	if serr := syncDir(dir); serr != nil && ok {
		return true, st, serr
	}
	return ok, st, nil
}
