package logstore

import (
	"context"
	"database/sql"
	"encoding/json"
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
// rest. A record received at or after before (the clock went back after it was
// written) does not hold the walk back: its sequence number is kept in log_meta
// and checked again on each call until it expires.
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
	if err := s.expireLater(ctx, category, object, before, key); err != nil {
		return err
	}
	bound, err := s.lastReceivedBefore(ctx, before)
	if err != nil {
		return err
	}
	stop := time.Now().Add(cleanupStep)
	for from < bound && time.Now().Before(stop) {
		to := min(from+expireBatch, bound)
		if err := s.expireRange(ctx, category, object, before, from, to, key); err != nil {
			return err
		}
		from = to
	}
	return nil
}

// maxLater bounds the records received "in the future" an owner remembers.
// Past it the oldest are forgotten and left to the capacity cleanup.
const maxLater = 1000

// laterKey holds the sequence numbers of records the walk passed although they
// were not expired yet, received at or after the cutoff of that walk.
func laterKey(key string) string { return key + ":later" }

func (s *Store) loadLater(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, key string) ([]int64, error) {
	var v string
	err := q.QueryRowContext(ctx, `SELECT value FROM log_meta WHERE key=?`, laterKey(key)).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var seqs []int64
	if err := json.Unmarshal([]byte(v), &seqs); err != nil {
		return nil, nil // unreadable: start over; the records stay until capacity cleanup
	}
	return seqs, nil
}

func saveLater(ctx context.Context, tx *sql.Tx, key string, seqs []int64) error {
	if len(seqs) > maxLater {
		seqs = seqs[len(seqs)-maxLater:]
	}
	b, _ := json.Marshal(seqs)
	_, err := tx.ExecContext(ctx, `INSERT INTO log_meta(key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, laterKey(key), string(b))
	return err
}

// expireLater expires the remembered records that are now older than before
// and forgets those that are gone.
func (s *Store) expireLater(ctx context.Context, category, object string, before time.Time, key string) error {
	seqs, err := s.loadLater(ctx, s.db, key)
	if err != nil || len(seqs) == 0 {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var keep []int64
	for _, seq := range seqs {
		var received int64
		err := tx.QueryRowContext(ctx, `SELECT received_ns FROM log_events WHERE seq=? AND category=? AND object=?`, seq, category, object).Scan(&received)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if received >= before.UnixNano() {
			keep = append(keep, seq)
			continue
		}
		if err := pruneSeqs(ctx, tx, category, `seq=?`, seq); err != nil {
			return err
		}
	}
	if err := saveLater(ctx, tx, key, keep); err != nil {
		return err
	}
	return tx.Commit()
}

// pruneSeqs deletes the matching records and adds them to the category's
// pruning envelope.
func pruneSeqs(ctx context.Context, tx *sql.Tx, category, where string, args ...any) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO log_pruned(category,first_seq,last_seq,count)
		SELECT category,min(seq),max(seq),count(*) FROM log_events WHERE category=? AND `+where+` GROUP BY category
		ON CONFLICT(category) DO UPDATE SET first_seq=min(first_seq,excluded.first_seq),last_seq=max(last_seq,excluded.last_seq),count=count+excluded.count`, append([]any{category}, args...)...)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM log_events WHERE category=? AND `+where, append([]any{category}, args...)...)
	return err
}

// expireRange expires the object's records in (from, to] that were received
// before before, remembers the ones that were not (see laterKey), and moves the
// walk to to.
func (s *Store) expireRange(ctx context.Context, category, object string, before time.Time, from, to int64, key string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := pruneSeqs(ctx, tx, category, `seq>? AND seq<=? AND object=? AND received_ns<?`, from, to, object, before.UnixNano()); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT seq FROM log_events WHERE category=? AND seq>? AND seq<=? AND object=? ORDER BY seq`, category, from, to, object)
	if err != nil {
		return err
	}
	var later []int64
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			rows.Close()
			return err
		}
		later = append(later, seq)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if len(later) > 0 {
		seqs, err := s.loadLater(ctx, tx, key)
		if err != nil {
			return err
		}
		if err := saveLater(ctx, tx, key, append(seqs, later...)); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO log_meta(key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, strconv.FormatInt(to, 10)); err != nil {
		return err
	}
	return tx.Commit()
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
