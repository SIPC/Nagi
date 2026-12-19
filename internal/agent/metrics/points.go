package metrics

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/SIPC/nagi/internal/agent/store/nodestore"
)

// Keep the old tables readable and let them expire normally. Rebuilding them
// would need a second copy at precisely the time the node is short of space.
func initPoints(ctx context.Context, d *sql.DB) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS metric_series(id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE)`); err != nil {
		return err
	}
	for _, kind := range []string{"raw", "m5"} {
		_, err := tx.ExecContext(ctx, fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS points_%[1]s(series INTEGER NOT NULL, ts INTEGER NOT NULL, value REAL NOT NULL, PRIMARY KEY(series,ts)) WITHOUT ROWID;
		CREATE INDEX IF NOT EXISTS points_%[1]s_ts ON points_%[1]s(ts);
		CREATE VIEW IF NOT EXISTS compact_%[1]s AS SELECT s.name AS series,p.ts,p.value FROM metric_series s JOIN points_%[1]s p ON p.series=s.id;
		CREATE TRIGGER IF NOT EXISTS insert_%[1]s INSTEAD OF INSERT ON compact_%[1]s BEGIN
			INSERT INTO metric_series(name) VALUES(NEW.series) ON CONFLICT(name) DO NOTHING;
			INSERT OR REPLACE INTO points_%[1]s VALUES((SELECT id FROM metric_series WHERE name=NEW.series),NEW.ts,NEW.value);
		END;
		CREATE TRIGGER IF NOT EXISTS forget_%[1]s AFTER DELETE ON points_%[1]s
		WHEN NOT EXISTS(SELECT 1 FROM points_%[1]s WHERE series=OLD.series) BEGIN
			DELETE FROM metric_series WHERE id=OLD.series AND NOT EXISTS(SELECT 1 FROM points_raw WHERE series=OLD.series) AND NOT EXISTS(SELECT 1 FROM points_m5 WHERE series=OLD.series);
		END;`, kind))
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Series names are indexed once. Start at the requested name, then seek into
// that series' time range, returning the reader between pages.
func readPoints(ctx context.Context, d *sql.DB, kind string, r seriesRange, from, to int64, add func(string, int64, float64)) error {
	name, start := r.from, from
	for {
		rows, err := d.QueryContext(ctx, `SELECT s.name,p.ts,p.value FROM metric_series s CROSS JOIN points_`+kind+` p
			WHERE s.name>=? AND s.name<? AND p.series=s.id AND p.ts>=CASE WHEN s.name=? THEN ? ELSE ? END AND p.ts<=?
			ORDER BY s.name,p.ts LIMIT 2048`, name, r.to, name, start, from, to)
		if err != nil {
			return err
		}
		n := 0
		for rows.Next() {
			var ts int64
			var v float64
			if err := rows.Scan(&name, &ts, &v); err != nil {
				rows.Close()
				return err
			}
			add(name, ts, v)
			start = ts + 1
			n++
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if n < 2048 {
			return nil
		}
	}
}

func (c *Collector) averages(ctx context.Context, from, to int64) ([]nodestore.AverageRawRow, error) {
	if !c.compact {
		return c.q.AverageRaw(ctx, nodestore.AverageRawParams{FromTs: from, ToTs: to})
	}
	// A five-minute window can straddle the upgrade. Count each key once.
	rows, err := c.db.QueryContext(ctx, `SELECT series,avg(value),count(*) FROM (
		SELECT series,ts,value FROM compact_raw WHERE ts>=?1 AND ts<?2 UNION ALL
		SELECT series,ts,value FROM metrics_raw m WHERE ts>=?1 AND ts<?2 AND NOT EXISTS
		(SELECT 1 FROM compact_raw p WHERE p.series=m.series AND p.ts=m.ts)
	) GROUP BY series`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []nodestore.AverageRawRow
	for rows.Next() {
		var a nodestore.AverageRawRow
		if err := rows.Scan(&a.Series, &a.Value, &a.Samples); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
