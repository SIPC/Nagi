package logstore

import (
	"context"
	"time"

	"github.com/SIPC/nagi/internal/pkg/diskspace"
)

// Pause ordinary ingestion before it competes with recovery. The final
// emergency margin is off limits even to audit and security events.
func (s *Store) admits(p int, reserve int64) bool {
	if reserve == 0 {
		return true
	}
	total, free := s.statSpace(s.path)
	floor := max(int64(2*GiB), total/20)
	if p == 4 {
		floor = 256 << 20
	}
	return total <= 0 || free-reserve >= floor
}

func automaticBudget(total int64) int64 {
	if total <= 0 {
		return 5 * GiB
	}
	return min(10*GiB, max(GiB/2, total/20))
}

// Space is a snapshot of the shared budget. Reusable pages are already
// included in Journal, and Journal (including WAL/SHM) is included in Total.
type Space struct {
	Budget, Total, Journal, Reusable int64
	Automatic                        bool
}

func (s *Store) Space(ctx context.Context) (Space, error) {
	if err := s.lock(ctx); err != nil {
		return Space{}, err
	}
	defer func() { <-s.gate }()
	u := Space{Budget: s.budget, Automatic: s.automatic}
	var err error
	if u.Total, err = s.diskBytes(); err != nil {
		return u, err
	}
	if u.Journal, err = FileBytes(s.path); err != nil {
		return u, err
	}
	u.Reusable, err = s.freeBytes(ctx)
	return u, err
}

func (s *Store) freeBytes(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT freelist_count * page_size FROM pragma_freelist_count, pragma_page_size`).Scan(&n)
	return n, err
}

// Only return already free pages. Never use filesystem pressure as permission
// to expire live history. Keep some slack so normal ingestion can reuse pages.
func (s *Store) watchSpace(ctx context.Context) {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	var pressure bool
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		total, free := diskspace.Stat(s.path)
		pressure = underPressure(total, free, pressure)
		if err := s.lock(ctx); err != nil {
			return
		}
		if s.closed {
			<-s.gate
			return
		}
		// Moving pages needs temporary WAL headroom even for incremental vacuum.
		var err error
		if pressure && free >= 64<<20 {
			err = s.reclaimSlack(ctx)
		}
		<-s.gate
		if err != nil && ctx.Err() == nil {
			s.NoteWriteFailure(System, 1, 0, err)
		}
	}
}

func underPressure(total, free int64, active bool) bool {
	return total > 0 && (free <= total*15/100 || active && free < total/5)
}

func (s *Store) reclaimSlack(ctx context.Context) error {
	n, err := s.freeBytes(ctx)
	if err != nil || n < 16<<20 {
		return err
	}
	return s.compact(context.WithValue(ctx, backgroundTrim{}, time.Now().Add(compactStep)))
}
