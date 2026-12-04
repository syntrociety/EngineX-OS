package dbhealer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
)

func fixSchema(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
 CREATE INDEX IF NOT EXISTS index_PlaylistEntity_listId_nextEntityId ON PlaylistEntity(listId,nextEntityId);
 CREATE INDEX IF NOT EXISTS index_PlaylistEntity_trackId ON PlaylistEntity(trackId);
 DROP TRIGGER IF EXISTS trigger_before_delete_PlaylistEntity;
 CREATE TRIGGER trigger_before_delete_PlaylistEntity BEFORE DELETE ON PlaylistEntity BEGIN
 UPDATE PlaylistEntity SET nextEntityId=CASE WHEN OLD.nextEntityId=OLD.id THEN 0 ELSE OLD.nextEntityId END
 WHERE nextEntityId=OLD.id AND listId IS OLD.listId AND id<>OLD.id; END;
 DROP TRIGGER IF EXISTS trigger_PerformanceData_after_update_Track_timestamp;
 CREATE TRIGGER trigger_PerformanceData_after_update_Track_timestamp
 AFTER UPDATE OF trackData,overviewWaveFormData,beatData,quickCues,loops,activeOnLoadLoops ON PerformanceData
 BEGIN UPDATE Track SET lastEditTime=strftime('%s') WHERE id=NEW.trackId; END;`)
	return err
}

type link struct {
	id, group, next      int64
	title                string
	parentNull, nextNull bool
}

// order preserves each surviving chain, visits heads by ID, then breaks remaining
// cycles at their smallest ID. Each row appears exactly once, including orphans.
func order(nodes []link) []link {
	byID := make(map[int64]link, len(nodes))
	incoming := make(map[int64]bool, len(nodes))
	for _, n := range nodes {
		byID[n.id] = n
	}
	for _, n := range nodes {
		if _, ok := byID[n.next]; ok {
			incoming[n.next] = true
		}
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].id < nodes[j].id })
	out := make([]link, 0, len(nodes))
	seen := make(map[int64]bool, len(nodes))
	walk := func(id int64) {
		for !seen[id] {
			n, ok := byID[id]
			if !ok {
				break
			}
			seen[id] = true
			out = append(out, n)
			id = n.next
		}
	}
	for _, n := range nodes {
		if !incoming[n.id] {
			walk(n.id)
		}
	}
	for _, n := range nodes {
		walk(n.id)
	}
	return out
}

func HealPlaylistEntities(db *sql.DB) error {
	ctx := context.Background()
	return transactionContext(ctx, db, func(tx *sql.Tx) error {
		if err := fixSchema(ctx, tx); err != nil {
			return err
		}
		_, _, peFloor, err := healPlaylistEntityIntegrity(ctx, tx)
		if err != nil {
			return err
		}
		if _, err := healChains(ctx, tx, false); err != nil {
			return err
		}
		var floors map[string]int64
		if peFloor > 0 {
			floors = map[string]int64{"PlaylistEntity": peFloor}
		}
		return syncSqliteSequence(ctx, tx, floors)
	})
}

const uuidTrimCutset = " \t\n\r\v\f"

// healPlaylistEntityIntegrity removes orphaned PlaylistEntity rows whose listId
// no longer exists in Playlist, backfills missing databaseUuid only for provably
// local tracks, and deduplicates colliding known-source (listId, databaseUuid, trackId)
// rows while preserving first-occurrence playlist order and direct membership.
// When any PlaylistEntity row is deleted, preDeleteMaxID returns the highest live
// PlaylistEntity.id observed before deletion so syncSqliteSequence never lets
// lagging or missing counters reuse a retired ID.
// Healthy mounts exit via indexed pre-checks without materializing playlists.
func healPlaylistEntityIntegrity(ctx context.Context, tx *sql.Tx) (duplicates, orphans int, preDeleteMaxID int64, err error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, 0, err
	}
	var hasPlaylist int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM main.sqlite_master WHERE type='table' AND name='Playlist'").Scan(&hasPlaylist); err != nil {
		return 0, 0, 0, err
	}
	if hasPlaylist > 0 {
		var hasOrphans int
		if err := tx.QueryRowContext(ctx, `
			WITH RECURSIVE distinct_lists(lid) AS (
				SELECT MIN(listId) FROM PlaylistEntity WHERE listId IS NOT NULL
				UNION ALL
				SELECT (SELECT MIN(listId) FROM PlaylistEntity WHERE listId > lid)
				FROM distinct_lists
				WHERE lid IS NOT NULL
			)
			SELECT EXISTS(SELECT 1 FROM PlaylistEntity WHERE listId IS NULL)
				OR EXISTS(
					SELECT 1 FROM distinct_lists d
					WHERE d.lid IS NOT NULL
						AND NOT EXISTS (SELECT 1 FROM Playlist p WHERE p.id = d.lid)
				)`).Scan(&hasOrphans); err != nil {
			return 0, 0, 0, err
		}
		if hasOrphans != 0 {
			if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(id),0) FROM PlaylistEntity").Scan(&preDeleteMaxID); err != nil {
				return 0, 0, 0, err
			}
			res, err := tx.ExecContext(ctx, "DELETE FROM PlaylistEntity WHERE listId IS NULL OR listId NOT IN (SELECT id FROM Playlist)")
			if err != nil {
				return 0, 0, 0, err
			}
			if n, err := res.RowsAffected(); err == nil {
				orphans = int(n)
			}
		}
	}

	var infoUUID string
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(uuid,'') FROM Information LIMIT 1").Scan(&infoUUID); err != nil && err != sql.ErrNoRows {
		return 0, orphans, preDeleteMaxID, err
	}
	infoUUID = strings.Trim(infoUUID, uuidTrimCutset)

	// Cheap indexed pre-check over distinct listIds using C_NAME_UNIQUE_FOR_LIST
	// (listId, databaseUuid, trackId). Healthy playlists whose entries already carry
	// canonical infoUUID require only O(log N) boundary seeks and zero Track probes.
	dirtyRows, err := tx.QueryContext(ctx, `
		WITH RECURSIVE distinct_lists(lid) AS (
			SELECT MIN(listId) FROM PlaylistEntity WHERE listId IS NOT NULL
			UNION ALL
			SELECT (SELECT MIN(listId) FROM PlaylistEntity WHERE listId > lid)
			FROM distinct_lists
			WHERE lid IS NOT NULL
		)
		SELECT d.lid
		FROM distinct_lists d
		WHERE d.lid IS NOT NULL
			AND (
				(? <> '' AND EXISTS(
					SELECT 1 FROM PlaylistEntity pe
					WHERE pe.listId = d.lid AND pe.databaseUuid IS NULL AND pe.trackId > 0
						AND EXISTS(SELECT 1 FROM Track t WHERE t.id = pe.trackId)
				))
				OR EXISTS(
					SELECT 1 FROM PlaylistEntity pe
					WHERE pe.listId = d.lid AND pe.databaseUuid < ? AND pe.trackId > 0
						AND (
							(? <> '' AND trim(pe.databaseUuid, ' ' || char(9,10,11,12,13)) = '' AND EXISTS(SELECT 1 FROM Track t WHERE t.id = pe.trackId))
							OR (trim(pe.databaseUuid, ' ' || char(9,10,11,12,13)) <> '' AND pe.databaseUuid <> trim(pe.databaseUuid, ' ' || char(9,10,11,12,13)))
						)
				)
				OR EXISTS(
					SELECT 1 FROM PlaylistEntity pe
					WHERE pe.listId = d.lid AND pe.databaseUuid > ? AND pe.trackId > 0
						AND (
							(? <> '' AND trim(pe.databaseUuid, ' ' || char(9,10,11,12,13)) = '' AND EXISTS(SELECT 1 FROM Track t WHERE t.id = pe.trackId))
							OR (trim(pe.databaseUuid, ' ' || char(9,10,11,12,13)) <> '' AND pe.databaseUuid <> trim(pe.databaseUuid, ' ' || char(9,10,11,12,13)))
						)
				)
			)
		ORDER BY d.lid`, infoUUID, infoUUID, infoUUID, infoUUID, infoUUID)
	if err != nil {
		return 0, orphans, preDeleteMaxID, err
	}
	var dirtyListIDs []int64
	for dirtyRows.Next() {
		var lid int64
		if err := dirtyRows.Scan(&lid); err != nil {
			dirtyRows.Close()
			return 0, orphans, preDeleteMaxID, err
		}
		dirtyListIDs = append(dirtyListIDs, lid)
	}
	if err := dirtyRows.Err(); err != nil {
		dirtyRows.Close()
		return 0, orphans, preDeleteMaxID, err
	}
	dirtyRows.Close()
	if len(dirtyListIDs) == 0 {
		return 0, orphans, preDeleteMaxID, nil
	}

	type entityRow struct {
		id         int64
		trackID    int64
		dbUUID     string
		nextID     int64
		mr         sql.NullInt64
		localTrack bool
	}
	type dedupKey struct {
		listID  int64
		uuid    string
		trackID int64
	}
	type keptUpdate struct {
		id         int64
		dbUUID     string
		updateUUID bool
		mr         sql.NullInt64
		updateMR   bool
	}

	var toDelete []int64
	var toUpdate []keptUpdate
	for _, lid := range dirtyListIDs {
		if err := ctx.Err(); err != nil {
			return 0, orphans, preDeleteMaxID, err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT pe.id, COALESCE(pe.trackId,0), COALESCE(pe.databaseUuid,''),
				COALESCE(pe.nextEntityId,0), pe.membershipReference,
				CASE WHEN pe.trackId > 0 AND (pe.databaseUuid IS NULL OR trim(pe.databaseUuid, ' ' || char(9,10,11,12,13)) = '')
					THEN EXISTS(SELECT 1 FROM Track WHERE id=pe.trackId)
					ELSE 0 END
			FROM PlaylistEntity pe
			WHERE pe.listId = ?
			ORDER BY pe.id`, lid)
		if err != nil {
			return 0, orphans, preDeleteMaxID, err
		}
		var group []entityRow
		for rows.Next() {
			var e entityRow
			if err := rows.Scan(&e.id, &e.trackID, &e.dbUUID, &e.nextID, &e.mr, &e.localTrack); err != nil {
				rows.Close()
				return 0, orphans, preDeleteMaxID, err
			}
			group = append(group, e)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return 0, orphans, preDeleteMaxID, err
		}
		rows.Close()

		byID := make(map[int64]entityRow, len(group))
		links := make([]link, 0, len(group))
		for _, e := range group {
			byID[e.id] = e
			links = append(links, link{id: e.id, group: lid, next: e.nextID})
		}
		ordered := order(links)
		kept := map[dedupKey]int{}
		updates := make([]keptUpdate, 0, len(ordered))
		for _, l := range ordered {
			e := byID[l.id]
			if e.trackID <= 0 {
				continue
			}
			effUUID := strings.Trim(e.dbUUID, uuidTrimCutset)
			needsUUID := false
			if effUUID == "" {
				if infoUUID != "" && e.localTrack {
					effUUID = infoUUID
					needsUUID = true
				} else {
					// Unknown source (non-local track or absent Information.uuid):
					// preserve row, original NULL/blank databaseUuid, and chain position.
					continue
				}
			} else {
				needsUUID = effUUID != e.dbUUID
			}
			k := dedupKey{listID: lid, uuid: effUUID, trackID: e.trackID}
			if idx, exists := kept[k]; exists {
				// Always keep the first occurrence in playlist order and drop the later
				// duplicate before normalizing databaseUuid. Merge nullable membershipReference:
				// explicit direct (0) beats non-zero and NULL; explicit non-zero beats NULL;
				// (NULL, NULL) stays NULL.
				prev := &updates[idx]
				toDelete = append(toDelete, e.id)
				if e.mr.Valid {
					if !prev.mr.Valid || (e.mr.Int64 == 0 && prev.mr.Int64 != 0) {
						prev.mr = e.mr
						prev.updateMR = true
					}
				}
				continue
			}
			kept[k] = len(updates)
			updates = append(updates, keptUpdate{
				id:         e.id,
				dbUUID:     effUUID,
				updateUUID: needsUUID,
				mr:         e.mr,
			})
		}
		for _, u := range updates {
			if u.updateUUID || u.updateMR {
				toUpdate = append(toUpdate, u)
			}
		}
	}

	if len(toDelete) > 0 {
		var curMax int64
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(id),0) FROM PlaylistEntity").Scan(&curMax); err != nil {
			return duplicates, orphans, preDeleteMaxID, err
		}
		if curMax > preDeleteMaxID {
			preDeleteMaxID = curMax
		}
	}
	for _, id := range toDelete {
		if err := ctx.Err(); err != nil {
			return duplicates, orphans, preDeleteMaxID, err
		}
		res, err := tx.ExecContext(ctx, "DELETE FROM PlaylistEntity WHERE id=?", id)
		if err != nil {
			return duplicates, orphans, preDeleteMaxID, err
		}
		if n, err := res.RowsAffected(); err == nil {
			duplicates += int(n)
		}
	}
	for _, u := range toUpdate {
		if err := ctx.Err(); err != nil {
			return duplicates, orphans, preDeleteMaxID, err
		}
		if u.updateUUID && u.updateMR {
			if _, err := tx.ExecContext(ctx, "UPDATE PlaylistEntity SET databaseUuid=?, membershipReference=? WHERE id=?", u.dbUUID, u.mr, u.id); err != nil {
				return duplicates, orphans, preDeleteMaxID, err
			}
		} else if u.updateUUID {
			if _, err := tx.ExecContext(ctx, "UPDATE PlaylistEntity SET databaseUuid=? WHERE id=?", u.dbUUID, u.id); err != nil {
				return duplicates, orphans, preDeleteMaxID, err
			}
		} else if u.updateMR {
			if _, err := tx.ExecContext(ctx, "UPDATE PlaylistEntity SET membershipReference=? WHERE id=?", u.mr, u.id); err != nil {
				return duplicates, orphans, preDeleteMaxID, err
			}
		}
	}
	return duplicates, orphans, preDeleteMaxID, nil
}

// captureSequenceFloors records pre-delete MAX(id) high-water marks for Engine's
// five target AUTOINCREMENT tables before a preHeal hook can remove rows.
func captureSequenceFloors(ctx context.Context, tx *sql.Tx) (map[string]int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	mrows, err := tx.QueryContext(ctx, `
		SELECT name, upper(COALESCE(sql,''))
		FROM main.sqlite_master
		WHERE type='table'
			AND name IN ('sqlite_sequence', 'PlaylistEntity', 'Playlist', 'Track', 'PreparelistEntity', 'AlbumArt')`)
	if err != nil {
		return nil, err
	}
	hasSeqTable := false
	var autoTables []string
	for mrows.Next() {
		var name, ddl string
		if err := mrows.Scan(&name, &ddl); err != nil {
			mrows.Close()
			return nil, err
		}
		if name == "sqlite_sequence" {
			hasSeqTable = true
		} else if strings.Contains(ddl, "AUTOINCREMENT") {
			autoTables = append(autoTables, name)
		}
	}
	if err := mrows.Err(); err != nil {
		mrows.Close()
		return nil, err
	}
	mrows.Close()
	if !hasSeqTable || len(autoTables) == 0 {
		return nil, nil
	}
	var floors map[string]int64
	for _, table := range autoTables {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cols, err := columns(ctx, tx, table)
		if err != nil {
			return nil, err
		}
		if selectColumn(cols, "id") == "" {
			continue
		}
		var maxID int64
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(id),0) FROM "+table).Scan(&maxID); err != nil {
			return nil, err
		}
		if maxID > 0 {
			if floors == nil {
				floors = make(map[string]int64, len(autoTables))
			}
			floors[table] = maxID
		}
	}
	return floors, nil
}

// syncSqliteSequence advances NULL, non-integer, lagging, or lower conflicting
// sqlite_sequence entries to at least max(highest_valid_seq, MAX(id), minFloors[table])
// for Engine's five target AUTOINCREMENT library tables without ever creating
// sqlite_sequence, touching unrelated tables, or lowering an existing higher counter.
// Empty tables are skipped only when they have no existing sqlite_sequence row and no
// positive pre-delete high-water floor from this transaction, so removing the last
// orphan or highest-ID duplicate never lets lagging or missing counters reuse a
// previously retired ID while preserving the healthy empty-table fast path.
func syncSqliteSequence(ctx context.Context, tx *sql.Tx, minFloors map[string]int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tables := []string{"PlaylistEntity", "Playlist", "Track", "PreparelistEntity", "AlbumArt"}
	mrows, err := tx.QueryContext(ctx, `
		SELECT name, upper(COALESCE(sql,''))
		FROM main.sqlite_master
		WHERE type='table'
			AND name IN ('sqlite_sequence', 'PlaylistEntity', 'Playlist', 'Track', 'PreparelistEntity', 'AlbumArt')`)
	if err != nil {
		return err
	}
	hasSeqTable := false
	autoTables := map[string]bool{}
	for mrows.Next() {
		var name, ddl string
		if err := mrows.Scan(&name, &ddl); err != nil {
			mrows.Close()
			return err
		}
		if name == "sqlite_sequence" {
			hasSeqTable = true
		} else if strings.Contains(ddl, "AUTOINCREMENT") {
			autoTables[name] = true
		}
	}
	if err := mrows.Err(); err != nil {
		mrows.Close()
		return err
	}
	mrows.Close()
	if !hasSeqTable || len(autoTables) == 0 {
		return nil
	}

	activeTables := make([]string, 0, len(tables))
	placeholders := make([]string, 0, len(tables))
	args := make([]any, 0, len(tables))
	for _, table := range tables {
		if autoTables[table] {
			activeTables = append(activeTables, table)
			placeholders = append(placeholders, "?")
			args = append(args, table)
		}
	}

	type seqState struct {
		present    bool
		hasInvalid bool
		hasValid   bool
		minSeq     int64
		maxSeq     int64
	}
	states := map[string]seqState{}
	// Filter strictly to the active target tables in SQL before scanning seq so
	// unrelated tables (e.g. Pack) with non-integer seq values are never touched.
	srows, err := tx.QueryContext(ctx,
		"SELECT name, CASE WHEN typeof(seq)='integer' THEN seq ELSE NULL END FROM main.sqlite_sequence WHERE name IN ("+strings.Join(placeholders, ",")+")",
		args...,
	)
	if err != nil {
		return err
	}
	for srows.Next() {
		var name string
		var seq sql.NullInt64
		if err := srows.Scan(&name, &seq); err != nil {
			srows.Close()
			return err
		}
		st := states[name]
		st.present = true
		if !seq.Valid {
			st.hasInvalid = true
		} else if !st.hasValid {
			st.hasValid = true
			st.minSeq = seq.Int64
			st.maxSeq = seq.Int64
		} else {
			if seq.Int64 < st.minSeq {
				st.minSeq = seq.Int64
			}
			if seq.Int64 > st.maxSeq {
				st.maxSeq = seq.Int64
			}
		}
		states[name] = st
	}
	if err := srows.Err(); err != nil {
		srows.Close()
		return err
	}
	srows.Close()

	for _, table := range activeTables {
		if err := ctx.Err(); err != nil {
			return err
		}
		var maxID int64
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(id),0) FROM "+table).Scan(&maxID); err != nil {
			return err
		}
		if floor := minFloors[table]; floor > maxID {
			maxID = floor
		}
		st := states[table]
		if maxID <= 0 && !st.present {
			continue
		}
		if !st.present {
			if _, err := tx.ExecContext(ctx, "INSERT INTO main.sqlite_sequence(name, seq) VALUES(?, ?)", table, maxID); err != nil {
				return err
			}
			continue
		}
		target := maxID
		if target < 0 {
			target = 0
		}
		if st.hasValid && st.maxSeq > target {
			target = st.maxSeq
		}
		if st.hasInvalid || !st.hasValid || st.minSeq < target {
			if _, err := tx.ExecContext(ctx,
				"UPDATE main.sqlite_sequence SET seq=? WHERE name=? AND (seq IS NULL OR typeof(seq)<>'integer' OR seq<?)",
				target, table, target,
			); err != nil {
				return err
			}
		}
	}
	return nil
}
func HealPlaylistTree(db *sql.DB) error {
	ctx := context.Background()
	return transactionContext(ctx, db, func(tx *sql.Tx) error {
		_, err := healChains(ctx, tx, true)
		if err != nil {
			return err
		}
		return materialize(ctx, tx)
	})
}

func healChains(ctx context.Context, tx *sql.Tx, tree bool) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	table, groupCol, nextCol := "PlaylistEntity", "listId", "nextEntityId"
	if tree {
		table, groupCol, nextCol = "Playlist", "parentListId", "nextListId"
	}
	query := fmt.Sprintf("SELECT id, COALESCE(%s,0), COALESCE(%s,0)", groupCol, nextCol)
	query += ", " + nextCol + " IS NULL"
	if tree {
		query += ", COALESCE(title,''), parentListId IS NULL"
	}
	query += " FROM " + table + " ORDER BY id"
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return 0, err
	}
	var all []link
	for rows.Next() {
		var n link
		var e error
		if tree {
			e = rows.Scan(&n.id, &n.group, &n.next, &n.nextNull, &n.title, &n.parentNull)
		} else {
			e = rows.Scan(&n.id, &n.group, &n.next, &n.nextNull)
		}
		if e != nil {
			rows.Close()
			return 0, e
		}
		all = append(all, n)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	// Break parent cycles and dangling parents too, before building paths. A
	// temporary NULL next value avoids UNIQUE(parentListId,nextListId) collisions.
	changedParents := make(map[int64]bool)
	if tree {
		parents := map[int64]int64{}
		for _, n := range all {
			parents[n.id] = n.group
		}
		done := map[int64]bool{}
		for _, n := range all {
			path := map[int64]bool{}
			id := n.id
			for id != 0 && !done[id] {
				if path[id] {
					parents[id] = 0
					changedParents[id] = true
					break
				}
				path[id] = true
				p, ok := parents[id]
				if !ok {
					break
				}
				if p != 0 {
					if _, ok = parents[p]; !ok {
						parents[id] = 0
						changedParents[id] = true
						break
					}
				}
				id = p
			}
			for id := range path {
				done[id] = true
			}
		}
		for i := range all {
			all[i].group = parents[all[i].id]
		}
	}
	groups := map[int64][]link{}
	for _, n := range all {
		groups[n.group] = append(groups[n.group], n)
	}
	var changes []link
	keys := make([]int64, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	for _, k := range keys {
		seq := order(groups[k])
		for i, n := range seq {
			next := int64(0)
			if i+1 < len(seq) {
				next = seq[i+1].id
			}
			if next != n.next || n.nextNull || changedParents[n.id] {
				n.next = next
				changes = append(changes, n)
			}
		}
	}
	if len(changes) == 0 {
		return 0, nil
	}
	if tree {
		// Clear every sibling pointer before assigning new parents or links. NULL is
		// temporary and stays invisible outside this transaction.
		if _, err = tx.ExecContext(ctx, "UPDATE Playlist SET nextListId=NULL"); err != nil {
			return 0, err
		}
		// The stock parent-persistence trigger traverses the entire recursive
		// ancestry view. Suspend it while parent cycles are being broken.
		var parentTrigger string
		if len(changedParents) > 0 {
			err = tx.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE type='trigger' AND name='trigger_after_update_isPersistParent'").Scan(&parentTrigger)
			if err != nil && err != sql.ErrNoRows {
				return 0, err
			}
			if _, err = tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS trigger_after_update_isPersistParent"); err != nil {
				return 0, err
			}
		}
		for _, n := range all {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if changedParents[n.id] {
				title := n.title
				// Preserve every node when an orphan's title collides at the root.
				for suffix := 0; ; suffix++ {
					var count int
					if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM Playlist WHERE parentListId=0 AND title=? AND id<>?", title, n.id).Scan(&count); err != nil {
						return 0, err
					}
					if count == 0 {
						break
					}
					title = fmt.Sprintf("%s [recovered %d-%d]", n.title, n.id, suffix)
				}
				if _, err = tx.ExecContext(ctx, "UPDATE Playlist SET parentListId=0,title=? WHERE id=?", title, n.id); err != nil {
					return 0, err
				}
			}
		}
		if parentTrigger != "" {
			if _, err = tx.ExecContext(ctx, parentTrigger); err != nil {
				return 0, err
			}
		}
		for _, k := range keys {
			seq := order(groups[k])
			for i, n := range seq {
				if err := ctx.Err(); err != nil {
					return 0, err
				}
				next := int64(0)
				if i+1 < len(seq) {
					next = seq[i+1].id
				}
				if _, err = tx.ExecContext(ctx, "UPDATE Playlist SET nextListId=? WHERE id=?", next, n.id); err != nil {
					return 0, err
				}
			}
		}
	} else {
		for _, n := range changes {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if _, err = tx.ExecContext(ctx, "UPDATE PlaylistEntity SET nextEntityId=? WHERE id=?", n.next, n.id); err != nil {
				return 0, err
			}
		}
	}
	return len(changes), nil
}

func materialize(ctx context.Context, tx *sql.Tx) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Preserve the stock view as a correctness fallback while edits have dirtied
	// the cache. Existing Engine queries transparently use the fast snapshot.
	var originalCount int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='view' AND name='GuardianOriginalPlaylistPath'").Scan(&originalCount); err != nil {
		return err
	}
	if originalCount == 0 {
		var ddl string
		if err := tx.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE type='view' AND name='PlaylistPath'").Scan(&ddl); err != nil {
			return err
		}
		upper := strings.ToUpper(ddl)
		nameIdx := strings.Index(upper, "PLAYLISTPATH")
		as := -1
		if nameIdx >= 0 {
			rest := upper[nameIdx+len("PLAYLISTPATH"):]
			if rel := strings.Index(rest, "AS"); rel >= 0 {
				as = nameIdx + len("PLAYLISTPATH") + rel
			}
		}
		if as < 0 {
			return fmt.Errorf("unsupported PlaylistPath definition")
		}
		if _, err := tx.ExecContext(ctx, "CREATE VIEW GuardianOriginalPlaylistPath AS "+ddl[as+2:]); err != nil {
			return err
		}
	}
	// Dirty tracking is O(1) for Engine's own edits; refresh at the next guardian
	// pass. Reads retain a consistent snapshot between refreshes.
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS GuardianCacheState(id INTEGER PRIMARY KEY CHECK(id=1),dirty INTEGER NOT NULL);
 INSERT OR IGNORE INTO GuardianCacheState VALUES(1,1);
 CREATE TABLE IF NOT EXISTS MaterializedPlaylistPath(id INTEGER PRIMARY KEY,parentListId INTEGER,nextListId INTEGER,position INTEGER,path TEXT);
 CREATE INDEX IF NOT EXISTS index_MaterializedPlaylistPath_parent_position ON MaterializedPlaylistPath(parentListId,position);`); err != nil {
		return err
	}
	// Preserve the vendor depth-descending, chain-tail-first position order.
	// Build paths once instead of running an ancestry subquery for every row.
	var liveDDL string
	err := tx.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE type='view' AND name='GuardianLivePlaylistPath'").Scan(&liveDDL)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	// NULL-terminated chains have no vendor OrderedList row: their distance
	// stays NULL. Equal ranks follow the captured parent/next covering index.
	if !strings.Contains(liveDDL, "p.depth DESC,r.distance,r.parentListId,r.nextListId,p.id") {
		if _, err = tx.ExecContext(ctx, `DROP VIEW IF EXISTS GuardianLivePlaylistPath;
 CREATE VIEW GuardianLivePlaylistPath AS
 WITH RECURSIVE ReverseOrder(id,parentListId,nextListId,title,distance) AS (
   SELECT id,parentListId,nextListId,title,
     CASE WHEN nextListId IS NULL THEN NULL ELSE 0 END FROM Playlist WHERE nextListId=0 OR nextListId IS NULL
   UNION ALL
   SELECT p.id,p.parentListId,p.nextListId,p.title,r.distance+1
   FROM Playlist p JOIN ReverseOrder r ON p.nextListId=r.id AND COALESCE(p.parentListId,0)=COALESCE(r.parentListId,0)
 ), Paths(id,path,depth) AS (
   SELECT id,CASE WHEN title IS NULL THEN '' ELSE title||';' END,1 FROM ReverseOrder WHERE COALESCE(parentListId,0)=0
   UNION ALL
   SELECT c.id,p.path||CASE WHEN c.title IS NULL THEN '' ELSE c.title||';' END,p.depth+1
   FROM ReverseOrder c JOIN Paths p ON c.parentListId=p.id
 ) SELECT p.id,NULLIF(p.path,'') AS path,
   ROW_NUMBER() OVER(ORDER BY p.depth DESC,r.distance,r.parentListId,r.nextListId,p.id) AS position
 FROM Paths p JOIN ReverseOrder r ON r.id=p.id;
 UPDATE GuardianCacheState SET dirty=1 WHERE id=1;`); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DROP VIEW IF EXISTS PlaylistPath;
 CREATE VIEW PlaylistPath AS
 SELECT id,path,position FROM MaterializedPlaylistPath WHERE (SELECT dirty FROM GuardianCacheState WHERE id=1)=0
 UNION ALL
 SELECT id,path,position FROM GuardianLivePlaylistPath WHERE (SELECT dirty FROM GuardianCacheState WHERE id=1)<>0;`); err != nil {
		return err
	}
	for _, event := range []string{"INSERT", "UPDATE", "DELETE"} {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS guardian_playlist_%s AFTER %s ON Playlist BEGIN UPDATE GuardianCacheState SET dirty=1 WHERE id=1; END`, strings.ToLower(event), event)); err != nil {
			return err
		}
	}
	var dirty int
	if err := tx.QueryRowContext(ctx, "SELECT dirty FROM GuardianCacheState WHERE id=1").Scan(&dirty); err != nil {
		return err
	}
	if dirty == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM MaterializedPlaylistPath;
 INSERT INTO MaterializedPlaylistPath(id,parentListId,nextListId,position,path)
 SELECT p.id,COALESCE(p.parentListId,0),COALESCE(p.nextListId,0),v.position,v.path
 FROM Playlist p JOIN GuardianLivePlaylistPath v ON v.id=p.id;`); err != nil {
		return err
	}
	var total, cached int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM Playlist),(SELECT count(*) FROM MaterializedPlaylistPath)`).Scan(&total, &cached); err != nil {
		return err
	}
	if total != cached {
		return fmt.Errorf("playlist tree is not rooted: %d of %d cached", cached, total)
	}
	_, err = tx.ExecContext(ctx, "UPDATE GuardianCacheState SET dirty=0 WHERE id=1")
	return err
}

// HealPlaylistPersistence repairs unambiguous broken playlist parent
// persistence invariants in main-library databases (#336 S15, OLD DATA).
//
// Automatic mount repair promotes only non-persisted ancestor folders
// (isPersisted=0/NULL) that sit above an active persisted descendant
// (isPersisted!=0), restoring isPersisted=1 top-down to match stock Engine
// triggers without modifying isExplicitlyExported or promoting unrelated
// demoted siblings. It never promotes an ambiguous all-0/0 library (such as a
// sole intentionally demoted playlist) and never touches mixed-flag stock
// folder demotions (e.g. trigger_after_update_isPersistChild producing 0/0,
// 0/0, 0/1 with or without a live 1/1 sibling) or history databases (hm.db).
//
// On healthy and demoted libraries the check queries only Playlist — scanning
// at most O(N_playlists) rows (plus integer PRIMARY KEY parent lookups for
// non-root active rows) and avoiding PlaylistEntity and Track completely.
func HealPlaylistPersistence(db *sql.DB) (int, error) {
	return HealPlaylistPersistenceContext(context.Background(), db)
}

// HealPlaylistPersistenceContext runs HealPlaylistPersistence under ctx.
func HealPlaylistPersistenceContext(ctx context.Context, db *sql.DB) (int, error) {
	var fixed int
	err := transactionContext(ctx, db, func(tx *sql.Tx) error {
		var e error
		fixed, e = healPlaylistPersistence(ctx, tx, false)
		return e
	})
	return fixed, err
}

// RecoverStrippedPlaylists explicitly recovers an Engine DJ Desktop 5.0.0 Sync
// Manager export whose main-library Playlist rows all had isPersisted and
// isExplicitlyExported stripped to 0/NULL (#336 S15, OLD DATA).
//
// Because an all-0/0 library is indistinguishable on disk from a DJ
// intentionally demoting their last remaining playlist, this recovery runs
// only when explicitly requested by the user (MountOptions.RecoverStrippedPlaylists,
// engine-guardian --recover-playlists, or a one-shot
// <mount>/Engine Library/Database2/.recover-playlists marker file).
//
// The initial guard scans Playlist in O(N_playlists) worst case (stopping on
// the first positive flag when any row is flagged, scanning all N_playlists
// rows when the only flagged row is last or every row is 0/0) and avoids
// joining PlaylistEntity or Track whenever any positive flag is present. Only
// when every Playlist row in a main (non-history) library is 0/NULL does it
// INNER JOIN Playlist and Track to promote locally populated playlists (whose
// databaseUuid matches Information.uuid or is empty) and their ancestor
// folders top-down to 1/1; empty deleted tombstones, foreign-drive stubs,
// orphan tracks, and NULL/dangling listId entities are never promoted. If the
// library already carries any positive flag, it falls back to repairing only
// unambiguous broken parent invariants.
func RecoverStrippedPlaylists(db *sql.DB) (int, error) {
	return RecoverStrippedPlaylistsContext(context.Background(), db)
}

// RecoverStrippedPlaylistsContext runs RecoverStrippedPlaylists under ctx.
func RecoverStrippedPlaylistsContext(ctx context.Context, db *sql.DB) (int, error) {
	var fixed int
	err := transactionContext(ctx, db, func(tx *sql.Tx) error {
		var e error
		fixed, e = healPlaylistPersistence(ctx, tx, true)
		return e
	})
	return fixed, err
}

const (
	// brokenParentExistsQuery checks strictly on Playlist whether any active
	// (isPersisted != 0) non-root row sits under a non-persisted parent.
	// Worst-case cost is bounded by Playlist rows (O(N_playlists) scans with
	// integer PRIMARY KEY parent lookups) and never joins PlaylistEntity/Track.
	brokenParentExistsQuery = `SELECT EXISTS(
		SELECT 1
		FROM Playlist c
		INNER JOIN Playlist p ON p.id = c.parentListId
		WHERE COALESCE(c.parentListId, 0) <> 0
		  AND COALESCE(c.isPersisted, 0) <> 0
		  AND COALESCE(p.isPersisted, 0) = 0
	)`

	// strippedGuardQuery checks strictly on Playlist whether any row exists and
	// whether any row carries a positive persistence/export flag. Worst-case
	// cost is O(N_playlists) rows when the only flagged row is last or all rows
	// are 0/0, while still avoiding PlaylistEntity/Track joins whenever a flag
	// is present.
	strippedGuardQuery = `SELECT
		EXISTS(SELECT 1 FROM Playlist),
		EXISTS(SELECT 1 FROM Playlist WHERE COALESCE(isPersisted, 0) <> 0 OR COALESCE(isExplicitlyExported, 0) <> 0)`
)

func healPlaylistPersistence(ctx context.Context, tx *sql.Tx, recoverStripped bool) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cols, err := columns(ctx, tx, "Playlist")
	if err != nil {
		return 0, err
	}
	if _, ok := cols["ispersisted"]; !ok {
		return 0, nil
	}
	if _, ok := cols["isexplicitlyexported"]; !ok {
		return 0, nil
	}

	if recoverStripped {
		var hasAny, hasFlagged bool
		if err := tx.QueryRowContext(ctx, strippedGuardQuery).Scan(&hasAny, &hasFlagged); err != nil {
			return 0, err
		}
		if !hasAny {
			return 0, nil
		}
		if !hasFlagged {
			return recoverAllZeroPlaylistsTx(ctx, tx)
		}
	}

	return healBrokenPlaylistParentsTx(ctx, tx)
}

func healBrokenPlaylistParentsTx(ctx context.Context, tx *sql.Tx) (int, error) {
	var hasBrokenParent bool
	if err := tx.QueryRowContext(ctx, brokenParentExistsQuery).Scan(&hasBrokenParent); err != nil {
		return 0, err
	}
	if !hasBrokenParent {
		return 0, nil
	}

	// S15 applies strictly to main libraries (m.db), never history databases
	// (hm.db), even if Heal or HealPlaylistPersistence is invoked directly.
	hasHistory, err := mainTableExists(ctx, tx, "Historylist")
	if err != nil {
		return 0, err
	}
	if hasHistory {
		return 0, nil
	}

	rows, err := tx.QueryContext(ctx, "SELECT id, COALESCE(parentListId, 0), COALESCE(isPersisted, 0) FROM Playlist ORDER BY id")
	if err != nil {
		return 0, err
	}
	parent := make(map[int64]int64)
	persisted := make(map[int64]bool)
	var active []int64
	for rows.Next() {
		var id, parentID int64
		var p int
		if err := rows.Scan(&id, &parentID, &p); err != nil {
			rows.Close()
			return 0, err
		}
		parent[id] = parentID
		if p != 0 {
			persisted[id] = true
			active = append(active, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	toHeal := make(map[int64]bool)
	for _, id := range active {
		seen := map[int64]bool{id: true}
		for cur := parent[id]; cur != 0 && !seen[cur]; cur = parent[cur] {
			seen[cur] = true
			if _, ok := parent[cur]; !ok {
				break
			}
			if !persisted[cur] {
				toHeal[cur] = true
			}
		}
	}
	if len(toHeal) == 0 {
		return 0, nil
	}

	ids := sortTopDownByDepth(toHeal, parent)
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE Playlist SET isPersisted=1 WHERE id=?", id); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

func recoverAllZeroPlaylistsTx(ctx context.Context, tx *sql.Tx) (int, error) {
	// S15 applies strictly to main libraries (m.db), never history databases
	// (hm.db), even if RecoverStrippedPlaylists is invoked directly.
	hasHistory, err := mainTableExists(ctx, tx, "Historylist")
	if err != nil {
		return 0, err
	}
	if hasHistory {
		return 0, nil
	}

	var localUUID string
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(uuid, '') FROM Information LIMIT 1").Scan(&localUUID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}

	rows, err := tx.QueryContext(ctx, "SELECT id, COALESCE(parentListId, 0) FROM Playlist ORDER BY id")
	if err != nil {
		return 0, err
	}
	parent := make(map[int64]int64)
	for rows.Next() {
		var id, parentID int64
		if err := rows.Scan(&id, &parentID); err != nil {
			rows.Close()
			return 0, err
		}
		parent[id] = parentID
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	if len(parent) == 0 {
		return 0, nil
	}

	// INNER JOIN Playlist excludes PlaylistEntity.listId IS NULL and dangling
	// list references before scanning int64 IDs; INNER JOIN Track excludes
	// orphan memberships pointing to nonexistent tracks.
	popRows, err := tx.QueryContext(ctx, `SELECT DISTINCT p.id
		FROM PlaylistEntity pe
		INNER JOIN Playlist p ON p.id = pe.listId
		INNER JOIN Track t ON t.id = pe.trackId
		WHERE COALESCE(pe.databaseUuid, '') = '' OR pe.databaseUuid = ?`, localUUID)
	if err != nil {
		return 0, err
	}
	populated := make([]int64, 0)
	toHeal := make(map[int64]bool)
	for popRows.Next() {
		var listID int64
		if err := popRows.Scan(&listID); err != nil {
			popRows.Close()
			return 0, err
		}
		if !toHeal[listID] {
			toHeal[listID] = true
			populated = append(populated, listID)
		}
	}
	if err := popRows.Err(); err != nil {
		popRows.Close()
		return 0, err
	}
	popRows.Close()
	if len(toHeal) == 0 {
		return 0, nil
	}

	// Promote every ancestor folder of each populated playlist before issuing
	// any UPDATE so stock trigger_after_update_isPersistParent does not flip
	// ancestor rows before both flags are restored top-down.
	for _, id := range populated {
		seen := map[int64]bool{id: true}
		for cur := parent[id]; cur != 0 && !seen[cur]; cur = parent[cur] {
			seen[cur] = true
			if _, ok := parent[cur]; !ok {
				break
			}
			toHeal[cur] = true
		}
	}

	ids := sortTopDownByDepth(toHeal, parent)
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE Playlist SET isPersisted=1, isExplicitlyExported=1 WHERE id=?", id); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

func sortTopDownByDepth(toHeal map[int64]bool, parent map[int64]int64) []int64 {
	depth := make(map[int64]int, len(toHeal))
	ids := make([]int64, 0, len(toHeal))
	for id := range toHeal {
		ids = append(ids, id)
		d := 0
		seen := map[int64]bool{id: true}
		for cur := parent[id]; cur != 0 && !seen[cur]; cur = parent[cur] {
			seen[cur] = true
			if _, ok := parent[cur]; !ok {
				break
			}
			d++
		}
		depth[id] = d
	}
	sort.Slice(ids, func(i, j int) bool {
		if depth[ids[i]] != depth[ids[j]] {
			return depth[ids[i]] < depth[ids[j]]
		}
		return ids[i] < ids[j]
	})
	return ids
}
