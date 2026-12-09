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
// It only walks history it has not walked before: the end of the last walk is
// kept in log_meta. Walking the whole category each time read gigabytes on a
// large store (7 s with a cold cache), past the callers' deadlines. A long
// walk, such as the first one on an old store, is split into short steps;
// later calls do the rest. The owner's records the walk passes that are not
// expired yet (recent ones, or ones received while the clock ran ahead) are
// kept by sequence number in log_meta and checked on each call until they
// expire, so the owner must keep fewer than maxLater records within its
// retention (model reports: at most 12 attempts a day, two records each).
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
	later, err := s.expireLater(ctx, category, object, before, key)
	if err != nil {
		return err
	}
	// Walk to the last record, not to the last one received before before:
	// receive times follow sequence numbers only while the clock does, and a
	// stretch written while it ran ahead stopped a search for that bound short
	// of everything after it. Records the walk passes that are not expired yet
	// are remembered instead.
	var bound int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name='log_events'),0)`).Scan(&bound); err != nil {
		return err
	}
	stop := time.Now().Add(cleanupStep)
	for from < bound && time.Now().Before(stop) {
		to := min(from+expireBatch, bound)
		if later, err = s.expireRange(ctx, category, object, before, from, to, key, later); err != nil {
			return err
		}
		from = to
	}
	return nil
}

// maxLater bounds the unexpired records an owner remembers (about 70 KB): the
// recent ones, which every walk passes, plus any received while the clock ran
// ahead. Past it the oldest are forgotten and left to the capacity cleanup.
const maxLater = 10000

// laterKey holds the sequence numbers of records the walk passed although they
// were not expired yet: received at or after the cutoff of that walk.
func laterKey(key string) string { return key + ":later" }

func (s *Store) loadLater(ctx context.Context, key string) ([]int64, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM log_meta WHERE key=?`, laterKey(key)).Scan(&v)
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
	b, _ := json.Marshal(seqs)
	_, err := tx.ExecContext(ctx, `INSERT INTO log_meta(key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, laterKey(key), string(b))
	return err
}

// expireLater expires the remembered records that are now older than before,
// forgets those that are gone, and returns the ones still kept.
func (s *Store) expireLater(ctx context.Context, category, object string, before time.Time, key string) ([]int64, error) {
	seqs, err := s.loadLater(ctx, key)
	if err != nil || len(seqs) == 0 {
		return nil, err
	}
	list, _ := json.Marshal(seqs)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := pruneSeqs(ctx, tx, category, `seq IN (SELECT value FROM json_each(?)) AND object=? AND received_ns<?`, string(list), object, before.UnixNano()); err != nil {
		return nil, err
	}
	keep, err := objectSeqs(ctx, tx, category, `seq IN (SELECT value FROM json_each(?)) AND object=?`, string(list), object)
	if err != nil {
		return nil, err
	}
	if len(keep) != len(seqs) {
		if err := saveLater(ctx, tx, key, keep); err != nil {
			return nil, err
		}
	}
	return keep, tx.Commit()
}

// objectSeqs lists the sequence numbers of the category's records matching where.
func objectSeqs(ctx context.Context, tx *sql.Tx, category, where string, args ...any) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT seq FROM log_events WHERE category=? AND `+where+` ORDER BY seq`, append([]any{category}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			return nil, err
		}
		out = append(out, seq)
	}
	return out, rows.Err()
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
// before before, adds the ones that were not to later (see laterKey), and
// moves the walk to to. It returns the new later.
func (s *Store) expireRange(ctx context.Context, category, object string, before time.Time, from, to int64, key string, later []int64) ([]int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := pruneSeqs(ctx, tx, category, `seq>? AND seq<=? AND object=? AND received_ns<?`, from, to, object, before.UnixNano()); err != nil {
		return nil, err
	}
	kept, err := objectSeqs(ctx, tx, category, `seq>? AND seq<=? AND object=?`, from, to, object)
	if err != nil {
		return nil, err
	}
	if len(kept) > 0 {
		later = append(later, kept...)
		if len(later) > maxLater {
			later = later[len(later)-maxLater:]
		}
		if err := saveLater(ctx, tx, key, later); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO log_meta(key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, strconv.FormatInt(to, 10)); err != nil {
		return nil, err
	}
	return later, tx.Commit()
}
