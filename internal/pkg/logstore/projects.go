package logstore

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
)

// log_projects indexes (project, seq, category) for records that name a project, so a
// project filter reads that project's records instead of every record of the
// window: 14.6 s for ten days back on a 3 GB store with a cold cache, all under
// the gate. It is a separate table, not an index on log_events: CREATE INDEX
// would hold the store for the whole build at startup (seconds on a large
// store), and an older version opening the store sees only an extra table and
// triggers it does not use. The category is kept beside the key so a project
// and category filter skips the project's other records without reading them.
//
// Triggers keep new and deleted records in step from the moment the table
// exists. Records written before it are added by a background backfill that
// walks seq downward in short steps under the gate, like the cleanup; its
// position is kept in log_meta, so it resumes after a restart. Until it has
// reached the start, queries below the position read log_events as before.
const projectSchema = `
	CREATE TABLE IF NOT EXISTS log_projects (project TEXT NOT NULL, seq INTEGER NOT NULL, category TEXT NOT NULL, PRIMARY KEY (project, seq)) WITHOUT ROWID;
	CREATE TRIGGER IF NOT EXISTS log_projects_insert AFTER INSERT ON log_events WHEN NEW.project != ''
		BEGIN INSERT OR IGNORE INTO log_projects(project, seq, category) VALUES (NEW.project, NEW.seq, NEW.category); END;
	CREATE TRIGGER IF NOT EXISTS log_projects_delete AFTER DELETE ON log_events WHEN OLD.project != ''
		BEGIN DELETE FROM log_projects WHERE project=OLD.project AND seq=OLD.seq; END;`

// projectsFrom is the log_meta key of the backfill position: every record at
// or above it is in log_projects. Absent means the table was just created and
// the position is the last seq at that time plus one.
const projectsFrom = "projects_from"

// projectBatch and minProjectBatch bound how many sequence numbers one
// backfill batch covers (see backfillStep).
const (
	projectBatch    = 20000
	minProjectBatch = 256
)

// indexProjects creates log_projects and its triggers in one transaction and
// records where the backfill starts. An older version opening the store keeps
// the table and triggers (it never drops them), so records it writes or
// deletes stay in step too.
func indexProjects(ctx context.Context, d *sql.DB) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, projectSchema); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO log_meta(key,value)
		VALUES (?, CAST(COALESCE((SELECT seq FROM sqlite_sequence WHERE name='log_events'),0)+1 AS TEXT))`, projectsFrom); err != nil {
		return err
	}
	return tx.Commit()
}

// projectsIndexedFrom returns the backfill position (see projectsFrom).
func (s *Store) projectsIndexedFrom(ctx context.Context) (int64, error) {
	var v string
	if err := s.db.QueryRowContext(ctx, `SELECT value FROM log_meta WHERE key=?`, projectsFrom).Scan(&v); err != nil {
		return 0, err
	}
	return strconv.ParseInt(v, 10, 64)
}

// backfillProjects adds older records to log_projects in short steps under
// the gate (backfillStep), pausing cleanupPause between them. Steps are kept
// short rather than the pause long: container output is written one line at
// a time, each waiting for the gate, so the gate is free between lines and
// a waiting writer is held up at most one step. With 150 ms steps a 157
// lines/s container fell to 2–48 lines/s for the 12 s backfill of a
// 1.5M-record store. It stops when the store closes and resumes from
// log_meta on the next open.
func (s *Store) backfillProjects() {
	for {
		done, err := s.backfillStep()
		if done || err != nil {
			return
		}
		time.Sleep(cleanupPause)
	}
}

// backfillStepTime bounds one backfill step under the gate.
const backfillStepTime = 20 * time.Millisecond

func (s *Store) backfillStep() (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute) // only for a stuck disk
	defer cancel()
	s.gate <- struct{}{}
	defer func() { <-s.gate }()
	if s.closed {
		return true, nil
	}
	stop := time.Now().Add(backfillStepTime)
	for {
		from, err := s.projectsIndexedFrom(ctx)
		if err != nil || from <= 1 {
			return true, err
		}
		// A batch is not interrupted, so it is sized to the time left in the
		// step from the last batch's time per sequence number (cold pages on
		// a slow disk take far longer than warm ones).
		batch := int64(projectBatch)
		if rate := s.backfillRate.Load(); rate > 0 {
			batch = min(batch, max(minProjectBatch, int64(time.Until(stop))/rate))
		}
		lo := max(1, from-batch)
		began := time.Now()
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return true, err
		}
		_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO log_projects(project, seq, category)
			SELECT project, seq, category FROM log_events WHERE seq>=? AND seq<? AND project!=''`, lo, from)
		if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE log_meta SET value=? WHERE key=?`, strconv.FormatInt(lo, 10), projectsFrom)
		}
		if err == nil {
			err = tx.Commit()
		}
		if err != nil {
			tx.Rollback()
			return true, err
		}
		s.backfillRate.Store(max(1, int64(time.Since(began))/(from-lo)))
		if time.Now().After(stop) {
			return lo <= 1, nil
		}
	}
}

// projectsIndexed reports whether every record naming a project is in
// log_projects: the backfill reached the start. Before that, project filters
// read log_events as before.
func (s *Store) projectsIndexed(ctx context.Context) (bool, error) {
	from, err := s.projectsIndexedFrom(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && from <= 1, err
}
