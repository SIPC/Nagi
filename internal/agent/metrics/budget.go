package metrics

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SIPC/nagi/internal/pkg/logstore"
)

// UseBudget enables quota-gated writes only to separated history. Until the
// destination is ready, the source remains queryable but never receives samples.
func (c *Collector) UseBudget(ctx context.Context, budget *logstore.Store, path string, separated bool) error {
	c.historyMu.Lock()
	defer c.historyMu.Unlock()
	c.budget = budget
	c.historyReadOnly = true
	if budget == nil {
		c.historyReadOnly = !separated
		return nil
	}
	if !separated {
		return nil // OpenHistory still accounts for both protected migration files.
	}
	if err := budget.ReplaceArchive(ctx, logstore.Archive{
		Name: path, Priority: 2, Size: func() (int64, error) { return logstore.FileBytes(path) },
		Trim: func(ctx context.Context) (bool, error) { return c.trimOldest(ctx, path) },
	}); err != nil {
		return err
	}
	c.historyReadOnly = false
	c.historyPath = path
	return nil
}

// trimBatch is how many of the oldest points one Trim removes at most. A
// writer past the hard line calls Trim under its write lock until usage is
// back under the line, so each call must make real progress: 256 points per
// call could not keep up once a node's chart history alone filled the quota.
// 2048 points take about 150 ms on a 25M-point history on a fast disk.
const trimBatch = 2048

// trimTarget is how long one background trim should take, and maxTrimSide
// bounds its block (maxTrimSide² ≈ trimBatch points). See trimBlock.
const (
	trimTarget  = 100 * time.Millisecond
	maxTrimSide = 45
)

// trimOldest deletes the oldest batch from whichever table holds the oldest
// point. Each table's oldest point comes from its ts index (two lookups),
// instead of sorting both tables, which took seconds on a large history.
//
// A writer past the hard line calls it under the journal lock and deletes
// trimBatch points. The background cleanup calls it without that lock; it
// deletes one trimBlock sized to trimTarget, waits for the history database
// at most trimWait and otherwise returns ErrArchiveBusy, so the cleanup
// retries later instead of waiting behind a long chart read or sample write.
func (c *Collector) trimOldest(ctx context.Context, path string) (bool, error) {
	background := logstore.BackgroundTrim(ctx)
	wait := ctx
	if background {
		// Wait at most trimWait for the history connection (a sample write may
		// hold it). Once held, the batch runs to completion: cancelling it would
		// roll it back and the cleanup would never progress.
		var cancel context.CancelFunc
		wait, cancel = context.WithTimeout(ctx, logstore.TrimWait(ctx, trimWait))
		defer cancel()
	}
	conn, err := c.db.Conn(wait)
	if err != nil {
		if background && ctx.Err() == nil {
			return false, logstore.ErrArchiveBusy
		}
		return false, err
	}
	defer conn.Close()
	// A chart read in progress keeps the WAL from being reset, so each delete
	// would grow it (about 1 MB per batch) and add to the quota it is meant to
	// free. Until the read finishes, the background cleanup waits and a writer
	// frees space elsewhere.
	if wal, err := logstore.FileBytes(path + "-wal"); err == nil && wal > busyWAL(path) {
		if err := logstore.CompactHistory(ctx, conn); err != nil {
			return false, err
		}
		if wal, err := logstore.FileBytes(path + "-wal"); err == nil && wal > busyWAL(path) {
			if background {
				return false, logstore.ErrArchiveBusy
			}
			return false, nil
		}
	}
	if !background {
		return deleteOldest(ctx, conn, 0)
	}
	// A block's cost follows the pages it dirties, about 2·side, so the side
	// follows the smoothed time per unit of side of earlier trims. A single
	// sample swings too much: a trim whose checkpoint finds nothing to write
	// is ten times faster than the next one. A cold start takes side 4.
	side := c.trimSide()
	began := time.Now()
	changed, err := deleteOldest(ctx, conn, side)
	if changed && err == nil {
		c.trimTook(time.Since(began), side)
	}
	return changed, err
}

// trimSide is the block side of the next background trim or expiry step.
func (c *Collector) trimSide() int {
	if rate := c.trimRate.Load(); rate > 0 {
		return int(min(maxTrimSide, max(4, int64(trimTarget)/rate)))
	}
	return 4
}

// trimTook smooths the time per unit of side a block of side took.
func (c *Collector) trimTook(took time.Duration, side int) {
	sample := int64(took) / int64(side)
	if old := c.trimRate.Load(); old > 0 {
		sample = (3*old + sample) / 4
	}
	c.trimRate.Store(sample)
}

// rawFloor is the newest raw history capacity trimming prefers over 5-minute
// points: alert windows and the charts' last hour read raw points.
const rawFloor = time.Hour

// deleteOldest deletes one batch of the oldest points and reclaims their space:
// the trimBatch oldest points, or with side > 0 one trimBlock.
//
// Raw points go first while they are older than rawFloor and already
// averaged into 5-minute points: 30 of them make one 5-minute point, and
// the charts read 5-minute points beyond 24 hours. Up to v0.37.7 the oldest
// point of either table went first, so raw points, which fill most of the
// quota, took the 5-minute history down to the same few days.
func deleteOldest(ctx context.Context, conn *sql.Conn, side int) (bool, error) {
	var raw, m5, m5End, compactRaw, compactM5, compactEnd sql.NullInt64
	if err := conn.QueryRowContext(ctx, `SELECT (SELECT min(ts) FROM metrics_raw), (SELECT min(ts) FROM metrics_m5), (SELECT max(ts) FROM metrics_m5),
		(SELECT min(ts) FROM points_raw), (SELECT min(ts) FROM points_m5), (SELECT max(ts) FROM points_m5)`).Scan(&raw, &m5, &m5End, &compactRaw, &compactM5, &compactEnd); err != nil {
		return false, err
	}
	rawTable, m5Table := "metrics_raw", "metrics_m5"
	if compactRaw.Valid && (!raw.Valid || compactRaw.Int64 < raw.Int64) {
		rawTable, raw = "points_raw", compactRaw
	}
	if compactM5.Valid && (!m5.Valid || compactM5.Int64 < m5.Int64) {
		m5Table, m5 = "points_m5", compactM5
	}
	if compactEnd.Valid && (!m5End.Valid || compactEnd.Int64 > m5End.Int64) {
		m5End = compactEnd
	}
	table, oldest := "", int64(0)
	switch {
	case raw.Valid && m5End.Valid && raw.Int64 < min(m5End.Int64+int64(bucket/time.Second), time.Now().Add(-rawFloor).Unix()):
		table, oldest = rawTable, raw.Int64
	case raw.Valid && (!m5.Valid || raw.Int64 < m5.Int64):
		table, oldest = rawTable, raw.Int64
	case m5.Valid:
		table, oldest = m5Table, m5.Int64
	default:
		return false, nil
	}
	if side > 0 {
		if err := trimBlock(ctx, conn, table, oldest, side, 0); err != nil {
			return false, err
		}
	} else if _, err := conn.ExecContext(ctx, `DELETE FROM `+table+` WHERE (series,ts) IN (SELECT series,ts FROM `+table+` ORDER BY ts LIMIT ?)`, trimBatch); err != nil {
		return false, err
	}
	if err := logstore.CompactHistory(ctx, conn); err != nil {
		return false, err
	}
	return true, nil
}

// trimBlock deletes, for up to side of the series that hold the oldest
// timestamp, their points older than the side-th distinct timestamp.
//
// Deleting the trimBatch oldest points touches every series: the points are
// ordered by (series, ts), so each of them sits on its own page, and on
// LA-001's class of disk (200 IOPS) the checkpoint after one such trim wrote
// about 800 pages back in a 3 s burst. A journal commit (alert state, Docker
// event positions) queued behind that burst on the same disk took as long,
// although the trim no longer held the journal gate. Smaller batches of the
// oldest points shorten the burst but cost about one page write per point.
// A block of side series × side timestamps dirties about side pages of the
// table and side pages of the ts index for side² points, so the burst stays
// short and each page written still deletes many points. Later calls take
// the next series at the same oldest timestamp until it is gone.
//
// A non-zero cutoff (expiry) keeps points at or after it.
func trimBlock(ctx context.Context, conn *sql.Conn, table string, oldest int64, side int, cutoff int64) error {
	end := oldest
	for range side {
		var next sql.NullInt64
		if err := conn.QueryRowContext(ctx, `SELECT min(ts) FROM `+table+` WHERE ts > ?`, end).Scan(&next); err != nil {
			return err
		}
		if !next.Valid {
			end++
			break
		}
		end = next.Int64
	}
	if cutoff != 0 {
		end = min(end, cutoff)
	}
	rows, err := conn.QueryContext(ctx, `SELECT series FROM `+table+` WHERE ts = ? ORDER BY series LIMIT ?`, oldest, side)
	if err != nil {
		return err
	}
	var args []any
	for rows.Next() {
		var series string
		if err := rows.Scan(&series); err != nil {
			rows.Close()
			return err
		}
		args = append(args, series)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `DELETE FROM `+table+` WHERE series IN (?`+strings.Repeat(`,?`, len(args)-1)+`) AND ts < ?`, append(args, end)...)
	return err
}

// busyWAL is the WAL size above which trimming waits for chart reads to finish:
// 1/64 of the history, at most 32 MiB.
func busyWAL(path string) int64 {
	var n int64
	if st, err := os.Stat(path); err == nil {
		n = st.Size()
	}
	return min(32<<20, max(1<<20, n/64))
}

// trimWait bounds how long the background cleanup waits, holding the journal
// lock, for the history connection.
const trimWait = 500 * time.Millisecond

// closer closes the chart read connection along with history.
func (c *Collector) closer(history *sql.DB) func() error {
	return func() error {
		c.CloseReader()
		return history.Close()
	}
}

// CloseReader closes the chart read connection; the next read reopens it.
func (c *Collector) CloseReader() {
	c.readerMu.Lock()
	defer c.readerMu.Unlock()
	if c.reader != nil {
		c.reader.Close()
		c.reader, c.readerFor = nil, nil
	}
}

// read returns the connection chart reads use: a separate read-only connection
// to the separated history, so reads never wait behind sample writes or
// cleanup on the single read-write connection (SQLite WAL readers do not block
// the writer). Before separation, and if it cannot be opened, it is c.db.
// The caller holds historyMu.
func (c *Collector) read() *sql.DB {
	c.readerMu.Lock()
	defer c.readerMu.Unlock()
	if c.readerFor == c.db && c.reader != nil {
		return c.reader
	}
	if c.reader != nil {
		c.reader.Close()
		c.reader = nil
	}
	c.readerFor = c.db
	var seq int
	var name, path string
	if c.historyReadOnly || c.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &path) != nil || filepath.Base(path) != "metrics.db" {
		return c.db
	}
	q := url.Values{"mode": {"ro"}, "_pragma": {"query_only(1)", "busy_timeout(5000)"}}
	r, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?"+q.Encode())
	if err != nil {
		return c.db
	}
	r.SetMaxOpenConns(2)
	if err := r.Ping(); err != nil {
		r.Close()
		return c.db
	}
	c.reader = r
	return r
}
