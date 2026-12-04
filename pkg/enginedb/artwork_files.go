package enginedb

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
)

// TrackArtwork is the cover Engine shows for the track at rel (Track.path) in the library mdb:
// its Engine Library/Artwork/<base64url(hash)>.jpg, else its AlbumArt picture. Without either,
// sum is the 20-byte hash Engine names the cover by (the browse table maps it to the rekordbox
// picture) and err is os.ErrNotExist. The library is only read.
func TrackArtwork(ctx context.Context, mdb, rel string) (pic, sum []byte, err error) {
	db, err := openReadOnly(mdb)
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()
	var blob []byte
	if err = db.QueryRowContext(ctx, `SELECT a.hash, a.albumArt FROM Track t JOIN AlbumArt a ON a.id = t.albumArtId WHERE t.path = ? ORDER BY t.id DESC LIMIT 1`, rel).Scan(&sum, &blob); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, os.ErrNotExist
		}
		return nil, nil, err
	}
	if len(sum) == 20 {
		if b, err := ReadArtworkFile(filepath.Join(filepath.Dir(filepath.Dir(mdb)), "Artwork", base64.RawURLEncoding.EncodeToString(sum)+".jpg")); err == nil {
			return b, sum, nil
		}
	}
	if len(blob) > 0 && len(blob) <= maxCoverFile && (isJPEG(blob) || isPNG(blob)) {
		return blob, sum, nil
	}
	if len(sum) != 20 {
		sum = nil
	}
	return nil, sum, os.ErrNotExist
}

// ReadArtworkFile reads a cover picture file: a regular JPEG or PNG within the size a cover may have.
func ReadArtworkFile(p string) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > maxArtworkFile {
		return nil, ErrBadFormat
	}
	b := make([]byte, st.Size())
	if _, err = f.ReadAt(b, 0); err != nil {
		return nil, err
	}
	if !isJPEG(b) && !isPNG(b) {
		return nil, ErrBadFormat
	}
	return b, nil
}

// maxArtworkFile is the largest cover file handed on as it is: a stock Engine library's cover is
// a small JPEG, and a larger picture costs Engine's decoder time on the deck (#250, #336 S11).
const maxArtworkFile = 1 << 20
