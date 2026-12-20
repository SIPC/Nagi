package store

import (
	"context"
	"database/sql"
	"errors"
)

type HandoverBatch struct {
	ID        string
	CreatedAt int64
	Manifest  []byte
}

func (q *Queries) handoverTx(ctx context.Context, fn func(*Queries) error) error {
	db, ok := q.db.(interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	})
	if !ok {
		return errors.New("handover requires a database transaction")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(q.WithTx(tx)); err != nil {
		return err
	}
	return tx.Commit()
}

// Record the batch and its invite together. Review-only batches have no invite.
func (q *Queries) CreateHandoverBatch(ctx context.Context, b HandoverBatch, token string, expires int64) error {
	return q.handoverTx(ctx, func(tx *Queries) error {
		_, err := tx.db.ExecContext(ctx, `INSERT INTO handover_batches (id, token_hash, created_at, manifest)
VALUES (?, NULLIF(?, ''), ?, ?)`, b.ID, token, b.CreatedAt, b.Manifest)
		if err != nil || token == "" {
			return err
		}
		return tx.CreateInvite(ctx, CreateInviteParams{TokenHash: token, CreatedAt: b.CreatedAt, ExpiresAt: expires})
	})
}

func scanHandover(row interface{ Scan(...any) error }) (b HandoverBatch, err error) {
	err = row.Scan(&b.ID, &b.CreatedAt, &b.Manifest)
	return
}

func (q *Queries) ListHandoverBatches(ctx context.Context) ([]HandoverBatch, error) {
	rows, err := q.db.QueryContext(ctx, `SELECT id, created_at, manifest FROM handover_batches ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []HandoverBatch
	for rows.Next() {
		b, err := scanHandover(rows)
		if err != nil {
			return nil, err
		}
		all = append(all, b)
	}
	return all, rows.Err()
}

func (q *Queries) GetHandoverBatch(ctx context.Context, id string) (HandoverBatch, error) {
	return scanHandover(q.db.QueryRowContext(ctx, `SELECT id, created_at, manifest FROM handover_batches WHERE id = ?`, id))
}

func (q *Queries) HandoverByToken(ctx context.Context, token string) (HandoverBatch, error) {
	return scanHandover(q.db.QueryRowContext(ctx, `SELECT id, created_at, manifest FROM handover_batches WHERE token_hash = ?`, token))
}

func (q *Queries) HandoverByNode(ctx context.Context, nodeID string) (HandoverBatch, error) {
	return scanHandover(q.db.QueryRowContext(ctx, `SELECT b.id, b.created_at, b.manifest
FROM handover_batches b JOIN handover_nodes n ON n.batch_id = b.id WHERE n.node_id = ?`, nodeID))
}

func (q *Queries) HandoverProjectBatch(ctx context.Context, id string) (batchID string, err error) {
	err = q.db.QueryRowContext(ctx, `SELECT batch_id FROM handover_projects WHERE project_id = ?`, id).Scan(&batchID)
	return
}

func (q *Queries) HandoverNodeIsolated(ctx context.Context, id string) (bool, error) {
	var isolated int64
	err := q.db.QueryRowContext(ctx, `SELECT isolated FROM nodes WHERE id = ?`, id).Scan(&isolated)
	return isolated != 0, err
}

func (q *Queries) InsertHandoverLink(ctx context.Context, batch string, p InsertProjectLinkParams) error {
	return q.handoverTx(ctx, func(tx *Queries) error {
		for _, id := range []string{p.A, p.B} {
			owner, err := tx.HandoverProjectBatch(ctx, id)
			if err != nil {
				return err
			}
			if owner != batch {
				return errors.New("project is not owned by this handover batch")
			}
		}
		return tx.InsertProjectLink(ctx, p)
	})
}

// Stage a newly enrolled node with its isolation flag before it can connect.
// A rejected enrollment must not repurpose a node already owned by this panel.
func (q *Queries) StageHandoverNode(ctx context.Context, b string, n CreateNodeParams, isolated bool) error {
	return q.handoverTx(ctx, func(tx *Queries) error {
		_, err := tx.db.ExecContext(ctx, `INSERT INTO nodes (id, name, created_at, mesh_key, pending, isolated)
VALUES (?, ?, ?, ?, 1, ?)`, n.ID, n.Name, n.CreatedAt, n.MeshKey, isolated)
		if err != nil {
			return err
		}
		_, err = tx.db.ExecContext(ctx, `INSERT INTO handover_nodes (node_id, batch_id) VALUES (?, ?)`, n.ID, b)
		return err
	})
}

func (q *Queries) InsertHandoverProject(ctx context.Context, p InsertProjectParams, batchID string) error {
	return q.handoverTx(ctx, func(tx *Queries) error {
		if err := tx.InsertProject(ctx, p); err != nil {
			return err
		}
		if err := tx.SetProjectRebuiltAt(ctx, SetProjectRebuiltAtParams{ID: p.ID, RebuiltAt: p.CreatedAt}); err != nil {
			return err
		}
		_, err := tx.db.ExecContext(ctx, `INSERT INTO handover_projects (project_id, batch_id) VALUES (?, ?)`, p.ID, batchID)
		return err
	})
}

// HandoverHasInvite distinguishes legacy reconciliation from a prepared move.
func (q *Queries) HandoverHasInvite(ctx context.Context, id string) (bool, error) {
	var token sql.NullString
	err := q.db.QueryRowContext(ctx, `SELECT token_hash FROM handover_batches WHERE id = ?`, id).Scan(&token)
	return token.Valid, err
}
