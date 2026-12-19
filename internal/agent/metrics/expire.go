package metrics

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/SIPC/nagi/internal/pkg/logstore"
)

// Retention: raw points (every 10 s) for keepRaw, 5-minute points for keepM5,
// also when the shared log budget accounts for the history. v0.37.0 to v0.37.7
// left expiry to the budget alone: raw points filled it within days and the
// budget then evicted the oldest points of both tables, so charts kept 1 to
// 3.4 days instead of 30 (LA-001, WRT-Pro, 裸金属 in December 2026). After an
// upgrade the first pass deletes that backlog, several GB on a large node, in
// the same short blocks as the capacity cleanup (trimBlock).
const (
	// expirePause separates two expiry steps of a backlog. A step holds the
	// history database's only read-write connection for about trimTarget and
	// never the journal lock, so sample writes and capacity trims wait at
	// most one step, and the disk gets as much idle time as the steps take.
	expirePause = trimTarget
	// expireBusy is the wait while a chart read keeps the WAL from being
	// reset (see busyWAL): deleting then would only grow the WAL.
	expireBusy = time.Second
	// expireEvery is how often expiry looks again once nothing is expired.
	expireEvery = time.Minute
)

// runExpiry deletes expired points one step at a time until none are left,
// then looks again every expireEvery.
func (c *Collector) runExpiry(ctx context.Context) {
	for {
		wait := expireEvery
		more, err := c.expire(ctx, time.Now())
		switch {
		case errors.Is(err, errHistoryBusy):
			wait = expireBusy
		case err != nil:
			if ctx.Err() != nil {
				return
			}
			c.log.Debug("清理过期监控历史失败", "err", err)
		case more:
			wait = expirePause
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

var errHistoryBusy = errors.New("图表读取进行中，稍后再清理过期监控历史")

// expire runs one step: it deletes one block of expired points, raw points
// first, and gives the freed pages back to the disk. It reports whether it
// deleted anything, that is whether another step may find more.
func (c *Collector) expire(ctx context.Context, now time.Time) (bool, error) {
	c.historyMu.RLock()
	defer c.historyMu.RUnlock()
	// Without the budget, maintain still expires by time; during the migration
	// both copies are kept until verification.
	if c.budget == nil || c.historyReadOnly || c.historyLegacy != nil || c.historyPath == "" {
		return false, nil
	}
	conn, err := c.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	if wal, err := logstore.FileBytes(c.historyPath + "-wal"); err == nil && wal > busyWAL(c.historyPath) {
		if err := logstore.CompactHistory(ctx, conn); err != nil {
			return false, err
		}
		if wal, err := logstore.FileBytes(c.historyPath + "-wal"); err == nil && wal > busyWAL(c.historyPath) {
			return false, errHistoryBusy
		}
	}
	for _, t := range []struct {
		table string
		keep  time.Duration
	}{{"metrics_raw", keepRaw}, {"points_raw", keepRaw}, {"metrics_m5", keepM5}, {"points_m5", keepM5}} {
		var oldest sql.NullInt64
		if err := conn.QueryRowContext(ctx, `SELECT min(ts) FROM `+t.table).Scan(&oldest); err != nil {
			return false, err
		}
		cutoff := now.Add(-t.keep).Unix()
		if !oldest.Valid || oldest.Int64 >= cutoff {
			continue
		}
		side := c.trimSide()
		began := time.Now()
		if err := trimBlock(ctx, conn, t.table, oldest.Int64, side, cutoff); err != nil {
			return false, err
		}
		// Within the step: the budget counts the file, not its free pages.
		if err := logstore.CompactHistory(ctx, conn); err != nil {
			return false, err
		}
		c.trimTook(time.Since(began), side)
		return true, nil
	}
	return false, nil
}
