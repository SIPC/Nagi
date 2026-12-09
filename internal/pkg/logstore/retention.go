package logstore

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
)

// expireBatch bounds the sequence numbers one ExpireObject transaction covers.
const expireBatch = 20000

// ExpireObject expires an owner's history and atomically preserves the ordinary
// category pruning envelope. Checkpoints (including rate limits) are untouched.
// Freed pages stay in the file for new records, like the background cleanup
// (see reclaimPercent). Reclaiming here gave back every free page of the whole
// store under the gate: 17 s for 1 GiB of scattered pages, during which model
// reports hung and alert writes timed out.
//
// It only walks history it has not expired before: the end of the last walk is
// kept in log_meta, and the walk stops at the last record received before
// before. Walking the whole category each time read gigabytes on a large store
// (7 s with a cold cache), past the callers' deadlines. A long walk, such as
// the first one on an old store, is split into short steps; later calls do the
// rest.
func (s *Store) ExpireObject(ctx context.Context, category, object string, before time.Time) error {
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer func() { <-s.gate }()
	key := "expired:" + category + "/" + object
	var from int64
	var v string
	if err := s.db.QueryRowContext(ctx, `SELECT value FROM log_meta WHERE key=?`, key).Scan(&v); err == nil {
		from, _ = strconv.ParseInt(v, 10, 64)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	bound, err := s.lastReceivedBefore(ctx, before)
	if err != nil {
		return err
	}
	stop := time.Now().Add(cleanupStep)
	for from < bound {
		to := min(from+expireBatch, bound)
		next, err := s.expireRange(ctx, category, object, before, from, to, key)
		if err != nil {
			return err
		}
		if next < to || time.Now().After(stop) {
			return nil
		}
		from = next
	}
	return nil
}

// expireRange expires the object's records in (from, to] and returns how far
// the walk got: a record received at or after before (the clock went back)
// stops it there, so it is checked again next time instead of being skipped.
func (s *Store) expireRange(ctx context.Context, category, object string, before time.Time, from, to int64, key string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO log_pruned(category,first_seq,last_seq,count)
		SELECT category,min(seq),max(seq),count(*) FROM log_events WHERE category=? AND seq>? AND seq<=? AND object=? AND received_ns<? GROUP BY category
		ON CONFLICT(category) DO UPDATE SET first_seq=min(first_seq,excluded.first_seq),last_seq=max(last_seq,excluded.last_seq),count=count+excluded.count`, category, from, to, object, before.UnixNano())
	if err != nil {
		return 0, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM log_events WHERE category=? AND seq>? AND seq<=? AND object=? AND received_ns<?`, category, from, to, object, before.UnixNano()); err != nil {
		return 0, err
	}
	var kept sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT min(seq) FROM log_events WHERE category=? AND seq>? AND seq<=? AND object=?`, category, from, to, object).Scan(&kept); err != nil {
		return 0, err
	}
	next := to
	if kept.Valid {
		next = kept.Int64 - 1
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO log_meta(key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, strconv.FormatInt(next, 10)); err != nil {
		return 0, err
	}
	return next, tx.Commit()
}

// lastReceivedBefore finds the last sequence number received before t by
// binary search on the primary key: records are written in receive order.
func (s *Store) lastReceivedBefore(ctx context.Context, t time.Time) (int64, error) {
	var lo, hi int64 // everything up to lo was received before t; hi is the last seq
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name='log_events'),0)`).Scan(&hi); err != nil {
		return 0, err
	}
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		var seq, received int64
		err := s.db.QueryRowContext(ctx, `SELECT seq, received_ns FROM log_events WHERE seq>=? ORDER BY seq LIMIT 1`, mid).Scan(&seq, &received)
		// No record in [mid, hi] (deleted), or the first one is too new.
		if errors.Is(err, sql.ErrNoRows) || err == nil && (seq > hi || received >= t.UnixNano()) {
			hi = mid - 1
			continue
		}
		if err != nil {
			return 0, err
		}
		lo = seq
	}
	return lo, nil
}
