package rekordbox

import (
	"bufio"
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var rekordboxMemoryColors = [8][3]byte{
	{255, 0, 127}, // 1 Pink
	{255, 0, 0},   // 2 Red
	{255, 127, 0}, // 3 Orange
	{255, 255, 0}, // 4 Yellow
	{0, 255, 0},   // 5 Green
	{0, 255, 255}, // 6 Aqua
	{0, 0, 255},   // 7 Blue
	{127, 0, 255}, // 8 Purple
}

// NearestMemoryColorID maps an RGB color to the closest 1-based index in
// rekordbox's 8-entry memory cue color table (1..8). Returns 0 if rgb is zero.
func NearestMemoryColorID(rgb [4]byte) byte {
	if rgb == [4]byte{} {
		return 0
	}
	best, distance := byte(1), int(^uint(0)>>1)
	for i, p := range rekordboxMemoryColors {
		d := 0
		for j := range p {
			delta := int(p[j]) - int(rgb[j+1])
			d += delta * delta
		}
		if d < distance {
			best, distance = byte(i+1), d
		}
	}
	return best
}

// NearestCueColorCode maps an RGB color to the closest 1-based index in
// rekordboxCuePalette (1..62). Returns 0 if rgb has no alpha/color set.
func NearestCueColorCode(rgb [4]byte) byte {
	if rgb == [4]byte{} {
		return 0
	}
	best, distance := byte(1), int(^uint(0)>>1)
	for i, p := range rekordboxCuePalette {
		d := 0
		for j := range p {
			delta := int(p[j]) - int(rgb[j+1])
			d += delta * delta
		}
		if d < distance {
			best, distance = byte(i+1), d
		}
	}
	return best
}

// UpdateOneLibraryCues updates the cue table in a rekordbox 7 OneLibrary
// database (SQLCipher 4 encrypted or plaintext SQLite) for the specified
// content_id -> cues map, writing the resulting database to dstPath.
func UpdateOneLibraryCues(ctx context.Context, dbPath string, updates map[uint32][]Cue, dstPath string) error {
	_, err := UpdateOneLibraryCuesKeys(ctx, dbPath, updates, dstPath, nil)
	return err
}

// GridUpdate describes a beat-grid write-back update for a OneLibrary content row.
type GridUpdate struct {
	BPM float64 // dominant beat-grid BPM; >0 updates bpmx100 when present
}

// UpdateTimes is where UpdateOneLibraryCuesKeys spent its time (#321 log line), plus the
// post-write cues/metadata/BPM read back from the already-decrypted working database so write-back
// can refresh snapshot RecordHash values without a second full decrypt and scan.
type UpdateTimes struct {
	Decrypt, Edit, Encrypt time.Duration
	WrittenCues            map[uint32][]Cue
	WrittenMetadata        map[uint32]Metadata
	WrittenBPM             map[uint32]float64
}

// UpdateOneLibraryCuesKeys is UpdateOneLibraryCues with the SQLCipher keys of kc: with the
// keys a caller already holds, the decrypt and the encrypt derive nothing (#321).
func UpdateOneLibraryCuesKeys(ctx context.Context, dbPath string, updates map[uint32][]Cue, dstPath string, kc *KeyCache) (UpdateTimes, error) {
	var tm UpdateTimes
	err := updateOneLibraryCues(ctx, dbPath, updates, dstPath, kc, &tm)
	return tm, err
}

func updateOneLibraryCues(ctx context.Context, dbPath string, updates map[uint32][]Cue, dstPath string, kc *KeyCache, tm *UpdateTimes) error {
	if len(updates) == 0 {
		return nil
	}
	return rewriteOneLibrary(ctx, dbPath, dstPath, kc, tm, func(plainPath string) error {
		return applyCueUpdatesSQLite(ctx, plainPath, updates)
	})
}

// UpdateOneLibraryMetadata updates editable track metadata in a rekordbox 7
// OneLibrary database (SQLCipher 4 encrypted or plaintext SQLite).
func UpdateOneLibraryMetadata(ctx context.Context, dbPath string, updates map[uint32]Metadata, dstPath string) error {
	if len(updates) == 0 {
		return nil
	}
	return rewriteOneLibrary(ctx, dbPath, dstPath, nil, &UpdateTimes{}, func(plainPath string) error {
		_, err := applyMetadataUpdatesSQLite(ctx, plainPath, updates)
		return err
	})
}

// UpdateOneLibraryEdits applies cue and metadata updates to one decrypted or
// copied SQLite working file before writing the final export.
func UpdateOneLibraryEdits(ctx context.Context, dbPath string, cues map[uint32][]Cue, metadata map[uint32]Metadata, dstPath string) error {
	_, err := UpdateOneLibraryEditsKeys(ctx, dbPath, cues, metadata, dstPath, nil)
	return err
}

// UpdateOneLibraryEditsKeys is UpdateOneLibraryEdits with the SQLCipher keys of kc, as
// UpdateOneLibraryCuesKeys (#321), and where it spent its time.
func UpdateOneLibraryEditsKeys(ctx context.Context, dbPath string, cues map[uint32][]Cue, metadata map[uint32]Metadata, dstPath string, kc *KeyCache) (UpdateTimes, error) {
	return UpdateOneLibraryAllKeys(ctx, dbPath, cues, metadata, nil, dstPath, kc)
}

func applyAllOneLibraryUpdates(ctx context.Context, plainPath string, cues map[uint32][]Cue, metadata map[uint32]Metadata, grids map[uint32]GridUpdate, tm *UpdateTimes) error {
	if len(cues) > 0 {
		if err := applyCueUpdatesSQLite(ctx, plainPath, cues); err != nil {
			return err
		}
		ids := make([]uint32, 0, len(cues))
		for id := range cues {
			ids = append(ids, id)
		}
		written, err := readSQLiteCuesForIDs(ctx, plainPath, ids)
		if err != nil {
			return err
		}
		tm.WrittenCues = written
	}
	if len(metadata) > 0 {
		written, err := applyMetadataUpdatesSQLite(ctx, plainPath, metadata)
		if err != nil {
			return err
		}
		tm.WrittenMetadata = written
	}
	if len(grids) > 0 {
		written, err := applyGridUpdatesSQLite(ctx, plainPath, grids)
		if err != nil {
			return err
		}
		tm.WrittenBPM = written
	}
	return nil
}

// UpdateOneLibraryAllKeys applies cue, metadata, and beat-grid change-tracking updates to one
// decrypted or copied SQLite working file before writing the final OneLibrary export.
func UpdateOneLibraryAllKeys(ctx context.Context, dbPath string, cues map[uint32][]Cue, metadata map[uint32]Metadata, grids map[uint32]GridUpdate, dstPath string, kc *KeyCache) (UpdateTimes, error) {
	var tm UpdateTimes
	if len(cues) == 0 && len(metadata) == 0 && len(grids) == 0 {
		return tm, nil
	}
	err := rewriteOneLibrary(ctx, dbPath, dstPath, kc, &tm, func(plainPath string) error {
		return applyAllOneLibraryUpdates(ctx, plainPath, cues, metadata, grids, &tm)
	})
	return tm, err
}

// PreparedOneLibrary holds one decrypted (or copied) temporary working copy of exportLibrary.db
// across candidate inspection and cue/metadata/grid write-back, avoiding a duplicate decrypt pass
// and enabling incremental ciphertext page copying.
type PreparedOneLibrary struct {
	dbPath    string
	encrypted bool
	plainPath string
	kc        *KeyCache
	prep      *sqlcipherPlainPrepared
}

// PrepareOneLibrary decrypts or copies dbPath once into oneLibraryTempDir so callers can query
// selected tracks and optionally rewrite updated pages without re-decrypting dbPath.
func PrepareOneLibrary(ctx context.Context, dbPath string, kc *KeyCache) (*PreparedOneLibrary, time.Duration, error) {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		abs = filepath.Clean(dbPath)
	}
	encrypted, err := isEncryptedSQLite(abs)
	if err != nil {
		return nil, 0, err
	}
	var plainPath string
	var prep *sqlcipherPlainPrepared
	var decDur time.Duration
	if encrypted {
		t0 := time.Now()
		plainPath, prep, err = decryptSQLCipher4ToTempPrepared(ctx, abs, []byte(oneLibraryPassphrase), kc)
		decDur = time.Since(t0)
		if err != nil {
			return nil, decDur, err
		}
	} else {
		plainPath, err = copyToOneLibraryTemp(abs)
		if err != nil {
			return nil, 0, err
		}
	}
	return &PreparedOneLibrary{
		dbPath:    abs,
		encrypted: encrypted,
		plainPath: plainPath,
		kc:        kc,
		prep:      prep,
	}, decDur, nil
}

// MatchesPath reports whether p was prepared from dbPath.
func (p *PreparedOneLibrary) MatchesPath(dbPath string) bool {
	if p == nil || p.plainPath == "" {
		return false
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		abs = filepath.Clean(dbPath)
	}
	return abs == p.dbPath
}

// ReadTracksByID reads only the tracks in wantIDs (and their referenced lookups and cues) from p's
// working copy, returning an empty Library if wantIDs has no matching rows.
func (p *PreparedOneLibrary) ReadTracksByID(ctx context.Context, wantIDs map[uint32]bool) (*Library, error) {
	if p == nil || p.plainPath == "" {
		return nil, fmt.Errorf("onelibrary: prepared database is closed")
	}
	return readOneLibraryPlainTracksByID(ctx, p.plainPath, wantIDs)
}

// UpdateAndWrite applies cue, metadata, and grid updates to p's working copy and writes the
// resulting export database to dstPath, copying unchanged ciphertext pages verbatim when possible.
func (p *PreparedOneLibrary) UpdateAndWrite(ctx context.Context, cues map[uint32][]Cue, metadata map[uint32]Metadata, grids map[uint32]GridUpdate, dstPath string) (UpdateTimes, error) {
	var tm UpdateTimes
	if p == nil || p.plainPath == "" {
		return tm, fmt.Errorf("onelibrary: prepared database is closed")
	}
	t0 := time.Now()
	if err := applyAllOneLibraryUpdates(ctx, p.plainPath, cues, metadata, grids, &tm); err != nil {
		return tm, err
	}
	tm.Edit = time.Since(t0)
	if !p.encrypted {
		if err := copyFileTo(p.plainPath, dstPath); err != nil {
			return tm, err
		}
		return tm, nil
	}
	if err := writeEncryptedOneLibrary(ctx, p.plainPath, dstPath, p.prep.salt, p.kc, &tm, p.prep); err != nil {
		return tm, err
	}
	return tm, nil
}

// Close removes the temporary plaintext working copy owned by p.
func (p *PreparedOneLibrary) Close() error {
	if p == nil || p.plainPath == "" {
		return nil
	}
	err := os.Remove(p.plainPath)
	p.plainPath = ""
	p.prep = nil
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func writeEncryptedOneLibrary(ctx context.Context, plainPath, dstPath string, salt []byte, kc *KeyCache, tm *UpdateTimes, prep *sqlcipherPlainPrepared) error {
	in, err := os.Open(plainPath)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		_ = out.Close()
		if !ok {
			_ = os.Remove(dstPath)
		}
	}()
	t0 := time.Now()
	defer func() { tm.Encrypt = time.Since(t0) }()
	bw := bufio.NewWriterSize(out, 64*1024)
	if err := encryptSQLCipher4Incremental(ctx, io.LimitReader(in, st.Size()), st.Size(), bw, salt, []byte(oneLibraryPassphrase), kc, prep); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	// The directory first, then the file: the allocation of its clusters reaches the disk before
	// the entry that names them (#321 review R4b; as bridge's staged copies).
	if d, err := os.Open(filepath.Dir(out.Name())); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}

// rewriteOneLibrary decrypts (or copies) the export at dbPath, applies apply to the plain
// copy and writes the result to dstPath, with the keys of kc (nil: derived) and its times in tm.
func rewriteOneLibrary(ctx context.Context, dbPath, dstPath string, kc *KeyCache, tm *UpdateTimes, apply func(string) error) error {
	encrypted, err := isEncryptedSQLite(dbPath)
	if err != nil {
		return err
	}

	var salt []byte
	plainPath := dbPath
	if encrypted {
		salt, err = ReadSQLCipherSalt(dbPath)
		if err != nil {
			return err
		}
		t0 := time.Now()
		plainPath, err = decryptSQLCipher4ToTempKeys(ctx, dbPath, []byte(oneLibraryPassphrase), kc)
		if err != nil {
			return err
		}
		tm.Decrypt = time.Since(t0)
		defer os.Remove(plainPath)
	} else {
		// Work on a temp copy so dbPath is never mutated in place.
		tmpPlain, err := copyToOneLibraryTemp(dbPath)
		if err != nil {
			return err
		}
		defer os.Remove(tmpPlain)
		plainPath = tmpPlain
	}

	t0 := time.Now()
	if err := apply(plainPath); err != nil {
		return err
	}
	tm.Edit = time.Since(t0)

	if !encrypted {
		return copyFileTo(plainPath, dstPath)
	}
	return writeEncryptedOneLibrary(ctx, plainPath, dstPath, salt, kc, tm, nil)
}

func applyCueUpdatesSQLite(ctx context.Context, plainPath string, updates map[uint32][]Cue) error {
	u := url.URL{Scheme: "file", Path: plainPath}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	if _, err := db.ExecContext(ctx, `PRAGMA journal_mode=DELETE;`); err != nil {
		return fmt.Errorf("onelibrary: set journal_mode: %w", err)
	}

	cols, err := cueTableColumns(ctx, db)
	if err != nil {
		return err
	}
	exactCueCols, err := sqliteTableColumns(ctx, db, "cue")
	if err != nil {
		return err
	}
	contentCols, _ := tableColumns(ctx, db, "content")
	hasBeatLoop := cols["beatloopnumerator"] && cols["beatloopdenominator"]
	has150FPS := cols["in150framepersec"] && cols["out150framepersec"]

	colNames := []string{"content_id", "kind", "colorTableIndex", "cueComment", "isActiveLoop"}
	if hasBeatLoop {
		colNames = append(colNames, "beatLoopNumerator", "beatLoopDenominator")
	}
	colNames = append(colNames, "inUsec", "outUsec")
	if has150FPS {
		colNames = append(colNames, "in150FramePerSec", "out150FramePerSec")
	}
	// Populate OneLibrary MPEG/block seek anchor columns with 0 instead of NULL when present.
	var zeroCols []string
	for _, name := range []string{
		"inMpegFrameNumber", "outMpegFrameNumber",
		"inMpegAbs", "outMpegAbs",
		"inDecodingStartFramePosition", "outDecodingStartFramePosition",
		"inFileOffsetInBlock", "OutFileOffsetInBlock",
		"inNumberOfSampleInBlock", "outNumberOfSampleInBlock",
	} {
		if actual := exactCueCols[normalized(name)]; actual != "" {
			zeroCols = append(zeroCols, quoteSQLiteIdentifier(actual))
		}
	}
	colNames = append(colNames, zeroCols...)
	placeholders := make([]string, len(colNames))
	for i := range placeholders {
		placeholders[i] = "?"
	}
	insertSQL := fmt.Sprintf("INSERT INTO cue(%s) VALUES(%s)", strings.Join(colNames, ", "), strings.Join(placeholders, ", "))

	var contentSets []string
	if contentCols["hasmodified"] {
		contentSets = append(contentSets, "hasModified = 1")
	}
	if contentCols["cueupdatecount"] {
		contentSets = append(contentSets, "cueUpdateCount = COALESCE(cueUpdateCount, 0) + 1")
	}
	contentUpdateSQL := ""
	if len(contentSets) > 0 && contentCols["content_id"] {
		contentUpdateSQL = "UPDATE content SET " + strings.Join(contentSets, ", ") + " WHERE content_id = ?"
	}

	contentIDs := make([]uint32, 0, len(updates))
	for id := range updates {
		contentIDs = append(contentIDs, id)
	}
	sort.Slice(contentIDs, func(i, j int) bool { return contentIDs[i] < contentIDs[j] })

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, contentID := range contentIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM cue WHERE content_id = ?`, contentID); err != nil {
			return fmt.Errorf("onelibrary: delete cues for %d: %w", contentID, err)
		}
		cues := make([]Cue, len(updates[contentID]))
		copy(cues, updates[contentID])
		sort.SliceStable(cues, func(i, j int) bool {
			if cues[i].HotCue != cues[j].HotCue {
				return cues[i].HotCue < cues[j].HotCue
			}
			if cues[i].TimeMS != cues[j].TimeMS {
				return cues[i].TimeMS < cues[j].TimeMS
			}
			if cues[i].Loop != cues[j].Loop {
				return !cues[i].Loop
			}
			return cues[i].EndMS < cues[j].EndMS
		})
		for _, c := range cues {
			var colorIdx int
			if c.HotCue == 0 {
				colorIdx = int(c.ColorID)
				if colorIdx == 0 && c.Color != [4]byte{} {
					colorIdx = int(NearestMemoryColorID(c.Color))
				}
				if colorIdx > 8 {
					colorIdx = 0
				}
			} else {
				colorIdx = int(c.ColorCode)
				if colorIdx == 0 && c.Color != [4]byte{} {
					colorIdx = int(NearestCueColorCode(c.Color))
				}
			}
			active := 0
			if c.Loop && c.Active {
				active = 1
			}
			inUsec := int64(c.TimeMS) * 1000
			outUsec := int64(-1)
			in150 := (int64(c.TimeMS)*150 + 500) / 1000
			out150 := int64(-1)
			if c.Loop && c.EndMS > c.TimeMS {
				outUsec = int64(c.EndMS) * 1000
				out150 = (int64(c.EndMS)*150 + 500) / 1000
			}
			args := []any{contentID, c.HotCue, colorIdx, c.Name, active}
			if hasBeatLoop {
				args = append(args, c.LoopNumerator, c.LoopDenominator)
			}
			args = append(args, inUsec, outUsec)
			if has150FPS {
				args = append(args, in150, out150)
			}
			for range zeroCols {
				args = append(args, 0)
			}
			if _, err := tx.ExecContext(ctx, insertSQL, args...); err != nil {
				return fmt.Errorf("onelibrary: insert cue for %d: %w", contentID, err)
			}
		}
		if contentUpdateSQL != "" {
			if _, err := tx.ExecContext(ctx, contentUpdateSQL, contentID); err != nil {
				return fmt.Errorf("onelibrary: update content change tracking for %d: %w", contentID, err)
			}
		}
	}
	return tx.Commit()
}

func applyMetadataUpdatesSQLite(ctx context.Context, plainPath string, updates map[uint32]Metadata) (map[uint32]Metadata, error) {
	u := url.URL{Scheme: "file", Path: plainPath}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `PRAGMA journal_mode=DELETE;`); err != nil {
		return nil, fmt.Errorf("onelibrary: set journal_mode: %w", err)
	}

	contentTable, err := findSQLiteTable(ctx, db, "content", "djmdcontent", "track")
	if err != nil {
		return nil, fmt.Errorf("onelibrary: content table: %w", err)
	}
	contentCols, err := sqliteTableColumns(ctx, db, contentTable)
	if err != nil {
		return nil, err
	}
	idCol := firstSQLiteColumn(contentCols, "content_id", "id", "track_id")
	if idCol == "" {
		return nil, fmt.Errorf("onelibrary: content table has no id column")
	}
	genreIDCol := firstSQLiteColumn(contentCols, "genre_id")
	labelIDCol := firstSQLiteColumn(contentCols, "label_id")
	genreCol := firstSQLiteColumn(contentCols, "genre")
	labelCol := firstSQLiteColumn(contentCols, "label")
	commentCol := firstSQLiteColumn(contentCols, "djcomment", "commnt", "comment")
	if commentCol == "" && genreIDCol == "" && labelIDCol == "" && genreCol == "" && labelCol == "" {
		return nil, fmt.Errorf("onelibrary: content table has no editable metadata columns")
	}
	genreTable, _ := findSQLiteTable(ctx, db, "genre", "djmdgenre")
	labelTable, _ := findSQLiteTable(ctx, db, "label", "djmdlabel")

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	written := make(map[uint32]Metadata, len(updates))
	for contentID, m := range updates {
		sets := []string{}
		args := []any{}
		var applied Metadata
		if commentCol != "" {
			sets = append(sets, quoteSQLiteIdentifier(commentCol)+"=?")
			args = append(args, m.Comment)
			applied.Comment = m.Comment
		}
		if genreIDCol != "" {
			var value any
			if m.Genre != "" {
				if genreTable == "" {
					return nil, fmt.Errorf("onelibrary: genre table missing")
				}
				id, err := lookupSQLiteID(ctx, tx, genreTable, m.Genre)
				if err != nil {
					return nil, err
				}
				value = id
			}
			sets = append(sets, quoteSQLiteIdentifier(genreIDCol)+"=?")
			args = append(args, value)
			applied.Genre = m.Genre
		} else if genreCol != "" {
			sets = append(sets, quoteSQLiteIdentifier(genreCol)+"=?")
			args = append(args, m.Genre)
			applied.Genre = m.Genre
		}
		if labelIDCol != "" {
			var value any
			if m.Label != "" {
				if labelTable == "" {
					return nil, fmt.Errorf("onelibrary: label table missing")
				}
				id, err := lookupSQLiteID(ctx, tx, labelTable, m.Label)
				if err != nil {
					return nil, err
				}
				value = id
			}
			sets = append(sets, quoteSQLiteIdentifier(labelIDCol)+"=?")
			args = append(args, value)
			applied.Label = m.Label
		} else if labelCol != "" {
			sets = append(sets, quoteSQLiteIdentifier(labelCol)+"=?")
			args = append(args, m.Label)
			applied.Label = m.Label
		}
		if len(sets) == 0 {
			continue
		}
		args = append(args, contentID)
		q := `UPDATE ` + quoteSQLiteIdentifier(contentTable) + ` SET ` + strings.Join(sets, ", ") + ` WHERE ` + quoteSQLiteIdentifier(idCol) + `=?`
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return nil, fmt.Errorf("onelibrary: update metadata for %d: %w", contentID, err)
		}
		written[contentID] = applied
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return written, nil
}

func applyGridUpdatesSQLite(ctx context.Context, plainPath string, updates map[uint32]GridUpdate) (map[uint32]float64, error) {
	u := url.URL{Scheme: "file", Path: plainPath}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `PRAGMA journal_mode=DELETE;`); err != nil {
		return nil, fmt.Errorf("onelibrary: set journal_mode: %w", err)
	}

	contentTable, err := findSQLiteTable(ctx, db, "content", "djmdcontent", "track")
	if err != nil {
		return nil, fmt.Errorf("onelibrary: content table: %w", err)
	}
	contentCols, err := sqliteTableColumns(ctx, db, contentTable)
	if err != nil {
		return nil, err
	}
	idCol := firstSQLiteColumn(contentCols, "content_id", "id", "track_id")
	if idCol == "" {
		return nil, fmt.Errorf("onelibrary: content table has no id column")
	}
	hasModifiedCol := firstSQLiteColumn(contentCols, "hasmodified")
	analysisUpdCol := firstSQLiteColumn(contentCols, "analysisdataupdatecount")
	bpmX100Col := firstSQLiteColumn(contentCols, "bpmx100")

	contentIDs := make([]uint32, 0, len(updates))
	for id := range updates {
		contentIDs = append(contentIDs, id)
	}
	sort.Slice(contentIDs, func(i, j int) bool { return contentIDs[i] < contentIDs[j] })

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	written := make(map[uint32]float64, len(updates))
	for _, contentID := range contentIDs {
		g := updates[contentID]
		var sets []string
		var args []any
		if hasModifiedCol != "" {
			sets = append(sets, quoteSQLiteIdentifier(hasModifiedCol)+" = 1")
		}
		if analysisUpdCol != "" {
			qCol := quoteSQLiteIdentifier(analysisUpdCol)
			sets = append(sets, qCol+" = COALESCE("+qCol+", 0) + 1")
		}
		if bpmX100Col != "" && g.BPM > 0 && !math.IsNaN(g.BPM) && !math.IsInf(g.BPM, 0) {
			bpm100 := int64(math.Round(g.BPM * 100))
			if bpm100 > 0 && bpm100 <= math.MaxUint16 {
				sets = append(sets, quoteSQLiteIdentifier(bpmX100Col)+" = ?")
				args = append(args, bpm100)
				written[contentID] = float64(bpm100) / 100
			}
		}
		if len(sets) == 0 {
			continue
		}
		args = append(args, contentID)
		q := `UPDATE ` + quoteSQLiteIdentifier(contentTable) + ` SET ` + strings.Join(sets, ", ") + ` WHERE ` + quoteSQLiteIdentifier(idCol) + ` = ?`
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return nil, fmt.Errorf("onelibrary: update grid tracking for %d: %w", contentID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return written, nil
}

// readSQLiteCuesForIDs reads back only the updated content_id cue rows from the already-decrypted
// working database using the exact parseSQLiteCue + Analysis.mergeCue rules of ReadSQLite.
func readSQLiteCuesForIDs(ctx context.Context, plainPath string, ids []uint32) (map[uint32][]Cue, error) {
	out := make(map[uint32][]Cue, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	u := url.URL{Scheme: "file", Path: plainPath, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	cueTable, err := findSQLiteTable(ctx, db, "cue", "djmdcue")
	if err != nil || cueTable == "" {
		return out, nil
	}
	p, err := buildSQLProjection(ctx, db, cueTable, cueColumnGroups)
	if err != nil {
		return nil, err
	}
	if _, ok := p.index["content_id"]; !ok {
		return out, nil
	}
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = fmt.Sprintf("%d", id)
	}
	filter := `content_id IN (` + strings.Join(parts, ",") + `)`
	if p.where == "" {
		p.where = ` WHERE ` + filter
	} else {
		p.where += ` AND ` + filter
	}
	type indexedCue struct {
		id  int64
		seq int
		cue Cue
	}
	byContent := make(map[uint32][]indexedCue, len(ids))
	seq := -1
	if err := p.each(ctx, db, func(values []driver.Value) {
		seq++
		r := sqlDriverRecord{values: values, index: p.index}
		cid := r.num("content_id")
		if cid == 0 {
			return
		}
		c, ok := parseSQLiteCue(r)
		if !ok {
			return
		}
		cueID, _ := r.sint("cue_id", "id")
		byContent[cid] = append(byContent[cid], indexedCue{id: cueID, seq: seq, cue: c})
	}); err != nil {
		return nil, err
	}
	for _, cid := range ids {
		items := byContent[cid]
		if len(items) == 0 {
			out[cid] = nil
			continue
		}
		sort.SliceStable(items, func(a, b int) bool {
			if items[a].id != items[b].id {
				return items[a].id < items[b].id
			}
			return items[a].seq < items[b].seq
		})
		var merged Analysis
		for _, item := range items {
			merged.mergeCue(item.cue)
		}
		out[cid] = merged.Cues
	}
	return out, nil
}

func findSQLiteTable(ctx context.Context, db *sql.DB, names ...string) (string, error) {
	want := map[string]bool{}
	for _, name := range names {
		want[normalized(name)] = true
	}
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return "", err
		}
		if want[normalized(name)] {
			return name, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return "", sql.ErrNoRows
}

func sqliteTableColumns(ctx context.Context, db *sql.DB, table string) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, fmt.Errorf("onelibrary: inspect %s: %w", table, err)
	}
	defer rows.Close()
	cols := map[string]string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols[normalized(name)] = name
	}
	return cols, rows.Err()
}

func firstSQLiteColumn(cols map[string]string, names ...string) string {
	for _, name := range names {
		if col := cols[normalized(name)]; col != "" {
			return col
		}
	}
	return ""
}

func quoteSQLiteIdentifier(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func lookupSQLiteID(ctx context.Context, tx *sql.Tx, table, name string) (int64, error) {
	cols, err := sqliteTableColumnsTx(ctx, tx, table)
	if err != nil {
		return 0, err
	}
	idCol := firstSQLiteColumn(cols, "genre_id", "label_id", "id")
	nameCol := firstSQLiteColumn(cols, "name", "title")
	if idCol == "" || nameCol == "" {
		return 0, fmt.Errorf("onelibrary: lookup table %s has no id/name columns", table)
	}
	var id int64
	q := `SELECT ` + quoteSQLiteIdentifier(idCol) + ` FROM ` + quoteSQLiteIdentifier(table) + ` WHERE ` + quoteSQLiteIdentifier(nameCol) + `=? LIMIT 1`
	if err := tx.QueryRowContext(ctx, q, name).Scan(&id); err == nil {
		return id, nil
	} else if err != sql.ErrNoRows {
		return 0, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(`+quoteSQLiteIdentifier(idCol)+`),0)+1 FROM `+quoteSQLiteIdentifier(table)).Scan(&id); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO `+quoteSQLiteIdentifier(table)+` (`+quoteSQLiteIdentifier(idCol)+`, `+quoteSQLiteIdentifier(nameCol)+`) VALUES (?, ?)`, id, name); err != nil {
		return 0, fmt.Errorf("onelibrary: insert lookup %s: %w", table, err)
	}
	return id, nil
}

func sqliteTableColumnsTx(ctx context.Context, tx *sql.Tx, table string) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols[normalized(name)] = name
	}
	return cols, rows.Err()
}

func tableColumns(ctx context.Context, db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return nil, fmt.Errorf("onelibrary: inspect %s table: %w", table, err)
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[strings.ToLower(name)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return cols, nil
}

func cueTableColumns(ctx context.Context, db *sql.DB) (map[string]bool, error) {
	cols, err := tableColumns(ctx, db, "cue")
	if err != nil {
		return nil, err
	}
	if !cols["content_id"] || !cols["kind"] || !cols["inusec"] {
		return nil, fmt.Errorf("onelibrary: unexpected cue table schema")
	}
	return cols, nil
}

func copyToOneLibraryTemp(srcPath string) (string, error) {
	dir := oneLibraryTempDir()
	if err := prepareOneLibraryTempDir(dir); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, fmt.Sprintf("%s%d-*.db", oneLibraryTempPrefix, os.Getpid()))
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	_ = tmp.Close()
	if err := copyFileTo(srcPath, tmpName); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	return tmpName, nil
}

func copyFileTo(srcPath, dstPath string) error {
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		_ = out.Close()
		if !ok {
			_ = os.Remove(dstPath)
		}
	}()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	// The directory first, then the file: the allocation of its clusters reaches the disk before
	// the entry that names them (#321 review R4b; as bridge's staged copies).
	if d, err := os.Open(filepath.Dir(out.Name())); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}
