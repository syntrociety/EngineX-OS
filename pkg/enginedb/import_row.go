package enginedb

import (
	"context"
	"database/sql"
	"errors"
)

// ImportRow is a row's performance data as it is now, and the Track fields write-back keeps its
// note by: what the bridge reads, inside one transaction, before it gives a row back its import
// stub (#318).
type ImportRow struct {
	Untouched             bool // trackData, beatData and overviewWaveFormData are NULL (the UI hook's SC_RBS_UNTOUCHED)
	Beats, QuickCues      []byte
	Loops                 []byte
	ActiveLoops           int64
	LastEditTime          int64
	Genre, Comment, Label string
}

// ImportRow reads the row of track id in the batch's transaction. ok is false when the library has
// no such track.
func (b *Batch) ImportRow(ctx context.Context, id int64) (row ImportRow, ok bool, err error) {
	var untouched int
	err = b.tx.QueryRowContext(ctx, `SELECT
		(p.trackData IS NULL AND p.beatData IS NULL AND p.overviewWaveFormData IS NULL),
		p.beatData, p.quickCues, p.loops, COALESCE(p.activeOnLoadLoops, 0),
		COALESCE(t.lastEditTime, 0), COALESCE(t.genre, ''), COALESCE(t.comment, ''), COALESCE(t.label, '')
		FROM Track t JOIN PerformanceData p ON p.trackId = t.id WHERE t.id = ?`, id).Scan(
		&untouched, &row.Beats, &row.QuickCues, &row.Loops, &row.ActiveLoops,
		&row.LastEditTime, &row.Genre, &row.Comment, &row.Label)
	if errors.Is(err, sql.ErrNoRows) {
		return ImportRow{}, false, nil
	}
	if err != nil {
		return ImportRow{}, false, err
	}
	row.Untouched = untouched != 0
	return row, true, nil
}
