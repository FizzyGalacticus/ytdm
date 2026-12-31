package storage

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"
)

// CopyMode selects how data is moved into a destination that may already hold data.
type CopyMode string

const (
	// CopyMerge keeps the destination's own channels and videos and upserts the
	// source's by their YouTube and Patreon IDs. See MergeDatabase.
	CopyMerge CopyMode = "merge"
	// CopyReplace deletes everything in the destination and copies the source
	// verbatim, primary keys included. See CopyDatabase.
	CopyReplace CopyMode = "replace"
)

// ParseCopyMode accepts "merge" (the default when empty) or "replace".
func ParseCopyMode(s string) (CopyMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", string(CopyMerge):
		return CopyMerge, nil
	case string(CopyReplace):
		return CopyReplace, nil
	default:
		return "", fmt.Errorf("unknown copy mode %q (use merge or replace)", s)
	}
}

// Transfer moves src's data into dst using mode.
func Transfer(src, dst *Storage, mode CopyMode) (CopyResult, error) {
	if mode == CopyReplace {
		return CopyDatabase(src, dst, true)
	}
	return MergeDatabase(src, dst)
}

// statusRank orders a video's lifecycle. Merging never moves a video backwards, so the
// "never redownload a handled video" guarantee (see AddPrunedVideo) survives merging an
// older copy of the data over a newer one, in either direction.
var statusRank = map[string]int{"pending": 0, "downloaded": 1, "pruned": 2}

// MergeDatabase upserts every channel and video from src into dst, matching them by
// their YouTube and Patreon IDs, so it works whatever dst already holds. Channels and videos that
// exist only in dst are kept. For ones in both, src's settings, titles, and channel
// links win, except that a video's status never regresses (pending < downloaded <
// pruned). Channels or videos that src has linked together (a YouTube and a Patreon side)
// but dst holds separately are joined. A video is either channel-owned or individually tracked, never both; src's
// side wins. Everything runs in one dst transaction, so a failure changes nothing.
func MergeDatabase(src, dst *Storage) (CopyResult, error) {
	return mergeDatabase(src, dst, false)
}

// ReconcileInto is the conservative merge used to fold data written to a temporary
// fallback database back into the main one: rows that dst lacks are added, and a video
// dst already has only ever advances its status (pending < downloaded < pruned).
// Nothing dst already holds is overwritten or relinked.
func ReconcileInto(src, dst *Storage) (CopyResult, error) {
	return mergeDatabase(src, dst, true)
}

func mergeDatabase(src, dst *Storage, keepExisting bool) (CopyResult, error) {
	var result CopyResult
	if err := checkSameSchema(src, dst); err != nil {
		return result, err
	}

	tables := map[string]tableRows{}
	for _, t := range copyTables {
		rows, err := readTable(src.db, t)
		if err != nil {
			return result, fmt.Errorf("reading source table %s: %w", t, err)
		}
		tables[t] = rows
	}

	tx, err := dst.db.Begin()
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	add := func(tc TableCopyCount) { result.Tables = append(result.Tables, tc) }

	// sources: seeded identically by migration 0001; only add ids dst lacks.
	srcSources := tables["sources"]
	sc := TableCopyCount{Table: "sources"}
	for _, row := range srcSources.rows {
		res, err := tx.Exec(insertSQL("sources", srcSources.cols)+` ON CONFLICT DO NOTHING`, row...)
		if err != nil {
			return result, fmt.Errorf("merging sources: %w", err)
		}
		sc.Rows++
		if n, _ := res.RowsAffected(); n > 0 {
			sc.Inserted++
		}
	}
	add(sc)

	channelMap, _, chCount, csCount, err := mergeEntities(tx, tables["channels"], tables["channel_sources"], "channel", keepExisting)
	if err != nil {
		return result, err
	}
	add(chCount)
	add(csCount)

	videoMap, existingVideos, vCount, vsCount, err := mergeEntities(tx, tables["videos"], tables["video_sources"], "video", keepExisting)
	if err != nil {
		return result, err
	}
	add(vCount)
	add(vsCount)
	// Identities can be dropped or kept back above; a video must still point at one it has.
	if _, err := tx.Exec(`UPDATE videos SET primary_source_id = (SELECT MIN(source_id) FROM video_sources WHERE video_id = videos.id)
		WHERE EXISTS (SELECT 1 FROM video_sources WHERE video_id = videos.id)
		AND NOT EXISTS (SELECT 1 FROM video_sources WHERE video_id = videos.id AND source_id = videos.primary_source_id)`); err != nil {
		return result, err
	}

	cv := tables["channel_videos"]
	cvCount := TableCopyCount{Table: "channel_videos"}
	for _, row := range cv.rows {
		dc, okC := channelMap[toInt64(row[cv.idx("channel_id")])]
		dv, okV := videoMap[toInt64(row[cv.idx("video_id")])]
		if !okC || !okV || (keepExisting && existingVideos[dv]) {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM individual_video_tracking WHERE video_id = ?`, dv); err != nil {
			return result, err
		}
		res, err := tx.Exec(`DELETE FROM channel_videos WHERE video_id = ?`, dv)
		if err != nil {
			return result, err
		}
		if _, err := tx.Exec(`INSERT INTO channel_videos (channel_id, video_id) VALUES (?, ?)`, dc, dv); err != nil {
			return result, fmt.Errorf("linking video: %w", err)
		}
		cvCount.Rows++
		if n, _ := res.RowsAffected(); n > 0 {
			cvCount.Updated++
		} else {
			cvCount.Inserted++
		}
	}
	add(cvCount)

	ivt := tables["individual_video_tracking"]
	ivtCount := TableCopyCount{Table: "individual_video_tracking"}
	for _, row := range ivt.rows {
		dv, ok := videoMap[toInt64(row[ivt.idx("video_id")])]
		if !ok || (keepExisting && existingVideos[dv]) {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM channel_videos WHERE video_id = ?`, dv); err != nil {
			return result, err
		}
		res, err := tx.Exec(`DELETE FROM individual_video_tracking WHERE video_id = ?`, dv)
		if err != nil {
			return result, err
		}
		values := append([]any(nil), row...)
		values[ivt.idx("video_id")] = dv
		if _, err := tx.Exec(insertSQL("individual_video_tracking", ivt.cols), values...); err != nil {
			return result, fmt.Errorf("tracking video: %w", err)
		}
		ivtCount.Rows++
		if n, _ := res.RowsAffected(); n > 0 {
			ivtCount.Updated++
		} else {
			ivtCount.Inserted++
		}
	}
	add(ivtCount)

	dr := tables["duplicate_reviews"]
	drCount := TableCopyCount{Table: "duplicate_reviews"}
	for _, row := range dr.rows {
		a, okA := videoMap[toInt64(row[dr.idx("video_id")])]
		b, okB := videoMap[toInt64(row[dr.idx("other_video_id")])]
		if !okA || !okB || a == b {
			continue
		}
		values := append([]any(nil), row...)
		values[dr.idx("video_id")], values[dr.idx("other_video_id")] = min(a, b), max(a, b)
		// An answer given on either side stands.
		res, err := tx.Exec(insertSQL("duplicate_reviews", dr.cols)+` ON CONFLICT (video_id, other_video_id) DO UPDATE
			SET status = excluded.status WHERE duplicate_reviews.status = 'open' AND excluded.status = 'dismissed'`, values...)
		if err != nil {
			return result, fmt.Errorf("merging duplicate reviews: %w", err)
		}
		drCount.Rows++
		if n, _ := res.RowsAffected(); n > 0 {
			drCount.Inserted++
		}
	}
	add(drCount)

	imf := tables["import_files"]
	imfCount := TableCopyCount{Table: "import_files"}
	for _, row := range imf.rows {
		dc, ok := channelMap[toInt64(row[imf.idx("channel_id")])]
		if !ok {
			continue
		}
		values := append([]any(nil), row...)
		values[imf.idx("channel_id")] = dc
		res, err := tx.Exec(insertSQL("import_files", imf.cols)+` ON CONFLICT (channel_id, name) DO UPDATE
			SET status = excluded.status WHERE import_files.status = 'open' AND excluded.status = 'ignored'`, values...)
		if err != nil {
			return result, fmt.Errorf("merging import files: %w", err)
		}
		imfCount.Rows++
		if n, _ := res.RowsAffected(); n > 0 {
			imfCount.Inserted++
		}
	}
	add(imfCount)

	// json_import_state: once either side imported the legacy file, it stays imported.
	js := tables["json_import_state"]
	jsCount := TableCopyCount{Table: "json_import_state"}
	for _, row := range js.rows {
		if toInt64(row[js.idx("imported")]) == 0 {
			continue
		}
		if _, err := tx.Exec(`UPDATE json_import_state SET imported = 1, imported_at = ?, source_path = ? WHERE id = 1 AND imported = 0`,
			row[js.idx("imported_at")], row[js.idx("source_path")]); err != nil {
			return result, err
		}
		jsCount.Rows++
	}
	add(jsCount)

	if err := tx.Commit(); err != nil {
		return result, err
	}
	dst.notify()
	return result, nil
}

// mergeEntities upserts channels or videos (the core table) together with their
// per-source identity rows (channel_sources / video_sources), matching on (source_id,
// source_<kind>_id). An entity can have an identity per source, so all of its rows are
// matched together and it stays one entity. It returns a map from src primary keys to dst
// primary keys and the set of dst keys that already existed. With keepExisting, existing
// rows are left as they are, except that a video's status may advance and identities dst
// lacks are added.
func mergeEntities(tx *dbTx, core, sources tableRows, kind string, keepExisting bool) (map[int64]int64, map[int64]bool, TableCopyCount, TableCopyCount, error) {
	coreTable, sourcesTable := kind+"s", kind+"_sources"
	fk := kind + "_id"
	natural := "source_" + kind + "_id"
	coreCount := TableCopyCount{Table: coreTable}
	srcCount := TableCopyCount{Table: sourcesTable}
	pkMap := map[int64]int64{}
	existing := map[int64]bool{}
	inserted := map[int64]bool{}
	fail := func(err error) (map[int64]int64, map[int64]bool, TableCopyCount, TableCopyCount, error) {
		return nil, nil, coreCount, srcCount, err
	}

	identities := map[int64][][]any{}
	for _, row := range sources.rows {
		pk := toInt64(row[sources.idx(fk)])
		identities[pk] = append(identities[pk], row)
	}
	coreCols := without(core.cols, "id")
	srcUpdateCols := without(sources.cols, fk, "source_id", natural)

	for _, crow := range core.rows {
		srcPK := toInt64(crow[core.idx("id")])
		rows := identities[srcPK]
		if len(rows) == 0 {
			continue // nothing identifies it, so it can't be matched or shown
		}
		coreValues := pick(core, crow, coreCols)

		// Find the dst entities any of the identities already belong to.
		var matches []int64
		for _, srow := range rows {
			var pk int64
			err := tx.QueryRow(`SELECT `+fk+` FROM `+sourcesTable+` WHERE source_id = ? AND `+natural+` = ?`,
				srow[sources.idx("source_id")], srow[sources.idx(natural)]).Scan(&pk)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return fail(err)
			}
			if !slices.Contains(matches, pk) {
				matches = append(matches, pk)
			}
		}

		var dstPK int64
		if len(matches) == 0 {
			if err := tx.QueryRow(insertSQL(coreTable, coreCols)+` RETURNING id`, coreValues...).Scan(&dstPK); err != nil {
				return fail(fmt.Errorf("inserting %s: %w", kind, err))
			}
			inserted[dstPK] = true
			coreCount.Inserted++
		} else {
			dstPK = matches[0]
			if !inserted[dstPK] {
				existing[dstPK] = true
			}
			if keepExisting {
				if kind == "video" {
					advanced, err := advanceStatus(tx, dstPK, coreCols, coreValues)
					if err != nil {
						return fail(err)
					}
					if advanced {
						coreCount.Updated++
					}
				}
			} else {
				for _, other := range matches[1:] {
					if err := foldEntity(tx, kind, other, dstPK); err != nil {
						return fail(fmt.Errorf("joining %ss: %w", kind, err))
					}
				}
				if kind == "video" {
					if err := keepFurthestStatus(tx, dstPK, coreCols, coreValues); err != nil {
						return fail(err)
					}
				}
				if _, err := tx.Exec(updateSQL(coreTable, coreCols, "id = ?"), append(coreValues, dstPK)...); err != nil {
					return fail(fmt.Errorf("updating %s: %w", kind, err))
				}
				coreCount.Updated++
			}
		}
		coreCount.Rows++
		pkMap[srcPK] = dstPK

		for _, srow := range rows {
			srcCount.Rows++
			sourceID, naturalID := srow[sources.idx("source_id")], srow[sources.idx(natural)]
			var ownerPK int64
			err := tx.QueryRow(`SELECT `+fk+` FROM `+sourcesTable+` WHERE source_id = ? AND `+natural+` = ?`,
				sourceID, naturalID).Scan(&ownerPK)
			if err != nil && err != sql.ErrNoRows {
				return fail(err)
			}
			if err == nil {
				if keepExisting || len(srcUpdateCols) == 0 {
					continue
				}
				args := append(pick(sources, srow, srcUpdateCols), sourceID, naturalID)
				if _, err := tx.Exec(updateSQL(sourcesTable, srcUpdateCols, "source_id = ? AND "+natural+" = ?"), args...); err != nil {
					return fail(fmt.Errorf("updating %s: %w", sourcesTable, err))
				}
				srcCount.Updated++
				continue
			}

			// dst may identify the entity differently on this source, which only one can win.
			var taken bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM `+sourcesTable+` WHERE `+fk+` = ? AND source_id = ?)`,
				dstPK, sourceID).Scan(&taken); err != nil {
				return fail(err)
			}
			if taken {
				if keepExisting {
					continue
				}
				if _, err := tx.Exec(`DELETE FROM `+sourcesTable+` WHERE `+fk+` = ? AND source_id = ?`, dstPK, sourceID); err != nil {
					return fail(err)
				}
			}
			values := append([]any(nil), srow...)
			values[sources.idx(fk)] = dstPK
			if _, err := tx.Exec(insertSQL(sourcesTable, sources.cols), values...); err != nil {
				return fail(fmt.Errorf("inserting %s: %w", sourcesTable, err))
			}
			srcCount.Inserted++
		}
	}
	return pkMap, existing, coreCount, srcCount, nil
}

// foldEntity moves everything from one channel or video into another and deletes it. An
// identity the other already has for the same source is dropped.
func foldEntity(tx *dbTx, kind string, from, into int64) error {
	sourcesTable, fk := kind+"_sources", kind+"_id"
	if kind == "channel" {
		if _, err := tx.Exec(`UPDATE channel_videos SET channel_id = ? WHERE channel_id = ?`, into, from); err != nil {
			return err
		}
	} else {
		var status string
		var download sql.NullString
		var primary int64
		if err := tx.QueryRow(`SELECT status, download_date, primary_source_id FROM videos WHERE id = ?`, from).Scan(&status, &download, &primary); err != nil {
			return err
		}
		if _, err := advanceStatus(tx, into, []string{"status", "download_date", "primary_source_id"}, []any{status, nullToAny(download), primary}); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE `+sourcesTable+` SET `+fk+` = ? WHERE `+fk+` = ?
		AND source_id NOT IN (SELECT source_id FROM `+sourcesTable+` WHERE `+fk+` = ?)`, into, from, into); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM `+kind+`s WHERE id = ?`, from)
	return err
}

func nullToAny(s sql.NullString) any {
	if !s.Valid {
		return nil
	}
	return s.String
}

// advanceStatus moves the dst video to src's status when src's is further along, along with
// the source its files are named after.
func advanceStatus(tx *dbTx, dstPK int64, cols []string, values []any) (bool, error) {
	var dstStatus string
	if err := tx.QueryRow(`SELECT status FROM videos WHERE id = ?`, dstPK).Scan(&dstStatus); err != nil {
		return false, err
	}
	srcStatus, _ := values[indexOf(cols, "status")].(string)
	if statusRank[srcStatus] <= statusRank[dstStatus] {
		return false, nil
	}
	_, err := tx.Exec(`UPDATE videos SET status = ?, download_date = COALESCE(?, download_date), primary_source_id = ? WHERE id = ?`,
		srcStatus, values[indexOf(cols, "download_date")], values[indexOf(cols, "primary_source_id")], dstPK)
	return err == nil, err
}

// keepFurthestStatus rewrites values in place so an update never moves the dst video's
// status backwards, keeping dst's status, download date, and downloaded source when it is
// further along.
func keepFurthestStatus(tx *dbTx, dstPK int64, cols []string, values []any) error {
	var dstStatus string
	var dstDownload sql.NullString
	var dstPrimary int64
	if err := tx.QueryRow(`SELECT status, download_date, primary_source_id FROM videos WHERE id = ?`, dstPK).Scan(&dstStatus, &dstDownload, &dstPrimary); err != nil {
		return err
	}
	statusAt := indexOf(cols, "status")
	srcStatus, _ := values[statusAt].(string)
	if statusRank[dstStatus] <= statusRank[srcStatus] {
		return nil
	}
	values[statusAt] = dstStatus
	values[indexOf(cols, "primary_source_id")] = dstPrimary
	if dstDownload.Valid {
		values[indexOf(cols, "download_date")] = dstDownload.String
	}
	return nil
}

func checkSameSchema(src, dst *Storage) error {
	srcVersion, err := schemaVersion(src.db)
	if err != nil {
		return fmt.Errorf("reading source schema version: %w", err)
	}
	dstVersion, err := schemaVersion(dst.db)
	if err != nil {
		return fmt.Errorf("reading destination schema version: %w", err)
	}
	if srcVersion != dstVersion {
		return fmt.Errorf("schema versions differ (source %d, destination %d); open both with the same ytdm version", srcVersion, dstVersion)
	}
	return nil
}

// tableRows is a whole table read into memory, values normalized to int64, string, or
// nil (every column is INTEGER or TEXT on both backends).
type tableRows struct {
	cols []string
	rows [][]any
}

func (t tableRows) idx(col string) int {
	return indexOf(t.cols, col)
}

func readTable(db *dbConn, table string) (tableRows, error) {
	var t tableRows
	rows, err := db.Query(`SELECT * FROM ` + table)
	if err != nil {
		return t, err
	}
	defer rows.Close()
	if t.cols, err = rows.Columns(); err != nil {
		return t, err
	}
	for rows.Next() {
		values := make([]any, len(t.cols))
		ptrs := make([]any, len(t.cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return t, err
		}
		for i, v := range values {
			if b, ok := v.([]byte); ok {
				values[i] = string(b)
			}
		}
		t.rows = append(t.rows, values)
	}
	return t, rows.Err()
}

func insertSQL(table string, cols []string) string {
	placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(cols)), ", ")
	return fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s)`, table, strings.Join(cols, ", "), placeholders)
}

func updateSQL(table string, cols []string, where string) string {
	sets := make([]string, len(cols))
	for i, c := range cols {
		sets[i] = c + " = ?"
	}
	return fmt.Sprintf(`UPDATE %s SET %s WHERE %s`, table, strings.Join(sets, ", "), where)
}

func indexOf(cols []string, col string) int {
	for i, c := range cols {
		if c == col {
			return i
		}
	}
	return -1
}

func without(cols []string, drop ...string) []string {
	var out []string
	for _, c := range cols {
		if indexOf(drop, c) < 0 {
			out = append(out, c)
		}
	}
	return out
}

func pick(t tableRows, row []any, cols []string) []any {
	out := make([]any, len(cols))
	for i, c := range cols {
		out[i] = row[t.idx(c)]
	}
	return out
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case string:
		var i int64
		fmt.Sscan(n, &i)
		return i
	}
	return 0
}

// oldBackendGrace is how long a replaced backend stays open after MigrateTo, so reads
// that started before the switch can finish.
var oldBackendGrace = 2 * time.Minute

// MigrateTo moves this live Storage onto another database: it opens target, stops all
// writes, transfers the data with mode, then switches every future query to target.
// Callers keep using the same *Storage. If anything fails, nothing is switched and the
// current database is untouched.
//
// beforeSwitch, when non-nil, runs after the data is safely in target but before the
// switch (e.g. to record target as the database to open on the next start); if it
// fails, nothing is switched.
func (s *Storage) MigrateTo(target Options, mode CopyMode, beforeSwitch func() error) (CopyResult, error) {
	dst, err := Open(target)
	if err != nil {
		return CopyResult{}, fmt.Errorf("opening target: %w", err)
	}
	switched := false
	defer func() {
		if !switched {
			dst.Close()
		}
	}()

	// Hold the write lock for the whole copy: the source can't change underneath it,
	// and writers that queue up meanwhile land on the new database once released.
	s.db.writeMu.Lock()
	defer s.db.writeMu.Unlock()

	result, err := Transfer(s, dst, mode)
	if err != nil {
		return result, err
	}
	if beforeSwitch != nil {
		if err := beforeSwitch(); err != nil {
			return result, err
		}
	}

	old := s.db.cur.Swap(dst.db.backend())
	switched = true
	time.AfterFunc(oldBackendGrace, func() { old.db.Close() })
	s.notify()
	return result, nil
}

// IsEmpty reports whether the database tracks no channels and no videos.
func (s *Storage) IsEmpty() (bool, error) {
	var n int64
	err := s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM channels) + (SELECT COUNT(*) FROM videos)`).Scan(&n)
	return n == 0, err
}
