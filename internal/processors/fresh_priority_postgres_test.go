package processors

import (
	"context"
	"testing"
	"time"

	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
)

func TestPostgresForKeyShareDoesNotBlockUnderScanForNoKeyUpdate(t *testing.T) {
	s, p, _ := fixture(t)
	s.cfg.Concurrency = 4
	svc := newService(t, "lock-check", []v1.Stage{v1.Classify}, func(j v1.Job) v1.Result { return result(j, "movie") })
	register(t, s, svc)
	seedTorrent(t, p, 0x01, "movie")
	seedTorrent(t, p, 0x02, "movie")
	n, err := s.Scan(testContext)
	require.NoError(t, err)
	require.Equal(t, 2, n)

	l1, err := s.Claim(testContext)
	require.NoError(t, err)
	require.NotNil(t, l1)
	l2, err := s.Claim(testContext)
	require.NoError(t, err)
	require.NotNil(t, l2)

	// Hold the exact lock Scan takes on processor_control while running worker
	// operations: Prepare, Status, Finish, and failPreparation must all proceed
	// without blocking on FOR NO KEY UPDATE.
	scanTx, err := p.Begin(testContext)
	require.NoError(t, err)
	defer rollback(scanTx)
	_, err = scanTx.Exec(testContext, `SELECT scan_after FROM processor_control WHERE singleton FOR NO KEY UPDATE`)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(testContext, 2*time.Second)
	defer cancel()

	_, err = s.Status(ctx)
	require.NoError(t, err, "Status must not block on Scan's FOR NO KEY UPDATE")

	j1, err := s.Prepare(ctx, *l1)
	require.NoError(t, err, "Prepare must not block on Scan's FOR NO KEY UPDATE")
	require.NoError(t, s.startAttempt(ctx, *l1))
	require.NoError(t, s.Finish(ctx, *l1, j1, result(j1, "movie"), true), "Finish must not block on Scan's FOR NO KEY UPDATE")

	require.NoError(t, s.failPreparation(ctx, *l2), "failPreparation must not block on Scan's FOR NO KEY UPDATE")
	require.NoError(t, scanTx.Rollback(testContext))

	// Control: an epoch-changing admin FOR UPDATE lock must still fence Status.
	adminTx, err := p.Begin(testContext)
	require.NoError(t, err)
	defer rollback(adminTx)
	_, err = adminTx.Exec(testContext, `SELECT epoch FROM processor_control WHERE singleton FOR UPDATE`)
	require.NoError(t, err)
	shortCtx, shortCancel := context.WithTimeout(testContext, 150*time.Millisecond)
	defer shortCancel()
	_, err = s.Status(shortCtx)
	require.Error(t, err, "admin FOR UPDATE lock must still fence FOR KEY SHARE readers")
}

func TestPostgresFreshPendingPriorityAndHeadroomReservation(t *testing.T) {
	t.Run("fresh <24h pending claims full scan batch newest-first ahead of older pending and backfill", func(t *testing.T) {
		s, p, _ := fixture(t)
		svc := newService(t, "fresh-prio", []v1.Stage{v1.Classify}, func(j v1.Job) v1.Result { return result(j, "movie") })
		register(t, s, svc)

		// 4 old (>48h) pending rows + 4 backfill rows + 6 fresh (<24h) pending rows.
		var oldPending [][]byte
		for b := byte(0x01); b <= 0x04; b++ {
			h := seedTorrent(t, p, b, "movie")
			oldPending = append(oldPending, h)
			_, err := p.Exec(testContext, `UPDATE torrents SET created_at=now()-interval '48 hours' WHERE info_hash=$1;
 UPDATE processor_publication_pending SET enqueued_at=now()-interval '48 hours' WHERE info_hash=$1`, h)
			require.NoError(t, err)
		}
		for b := byte(0x11); b <= 0x14; b++ {
			h := seedTorrent(t, p, b, "movie")
			_, err := p.Exec(testContext, `UPDATE torrents SET created_at=now()-interval '72 hours' WHERE info_hash=$1;
 DELETE FROM processor_publication_pending WHERE info_hash=$1`, h)
			require.NoError(t, err)
		}
		var fresh [][]byte
		for i, b := range []byte{0x21, 0x22, 0x23, 0x24, 0x25, 0x26} {
			h := seedTorrent(t, p, b, "movie")
			fresh = append(fresh, h)
			_, err := p.Exec(testContext, `UPDATE processor_publication_pending SET enqueued_at=now()-$2*interval '1 minute' WHERE info_hash=$1`, h, 10-i)
			require.NoError(t, err)
		}

		// ScanBatch=6: with 6 fresh pending waiting, NO 50% cap applies — all 6
		// fresh pending rows are admitted in one scan, newest-first, before any
		// older pending or backfill row.
		s.cfg.ScanBatch = 6
		s.cfg.QueueCapacity = 100
		n, err := s.Scan(testContext)
		require.NoError(t, err)
		require.Equal(t, 6, n)

		var queued [][]byte
		require.NoError(t, p.QueryRow(testContext, `SELECT array_agg(info_hash ORDER BY info_hash) FROM processor_jobs`).Scan(&queued))
		require.Equal(t, fresh, queued, "all 6 fresh <24h rows must fill the full scan batch without a 50%% cap")

		// Verify newest-first ordering when ScanBatch is smaller than the fresh set.
		_, err = p.Exec(testContext, `DELETE FROM processor_jobs`)
		require.NoError(t, err)
		var fOld, fNew []byte
		fOld = seedTorrent(t, p, 0x31, "movie")
		fNew = seedTorrent(t, p, 0x32, "movie")
		_, err = p.Exec(testContext, `UPDATE processor_publication_pending SET enqueued_at=now()-interval '20 minutes' WHERE info_hash=$1;
 UPDATE processor_publication_pending SET enqueued_at=now()-interval '1 minute' WHERE info_hash=$2`, fOld, fNew)
		require.NoError(t, err)

		s.cfg.ScanBatch = 1
		n, err = s.Scan(testContext)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		var picked []byte
		require.NoError(t, p.QueryRow(testContext, `SELECT info_hash FROM processor_jobs`).Scan(&picked))
		require.Equal(t, fNew, picked, "newest fresh <24h pending row must be picked first")
		_ = oldPending
	})

	t.Run("backfill stops at QueueCapacity minus freshReserve while fresh <24h uses full capacity", func(t *testing.T) {
		s, p, _ := fixture(t)
		svc := newService(t, "headroom", []v1.Stage{v1.Classify}, func(j v1.Job) v1.Result { return result(j, "movie") })
		register(t, s, svc)

		// Seed 20 old backfill torrents (>48h, not in pending outbox).
		var backfill [][]byte
		for b := byte(0x01); b <= 20; b++ {
			h := seedTorrent(t, p, b, "movie")
			backfill = append(backfill, h)
			_, err := p.Exec(testContext, `UPDATE torrents SET created_at=now()-interval '72 hours' WHERE info_hash=$1`, h)
			require.NoError(t, err)
		}
		_, err := p.Exec(testContext, `DELETE FROM processor_publication_pending`)
		require.NoError(t, err)

		// QueueCapacity=16 => freshReserve=min(128,16/4)=4 => backfill ceiling=12.
		s.cfg.QueueCapacity = 16
		s.cfg.ScanBatch = 32
		n, err := s.Scan(testContext)
		require.NoError(t, err)
		require.Equal(t, 12, n, "backfill must stop at QueueCapacity - freshReserve (12)")

		// Record scan_after: must stop at the 12th backfill hash and stay intact on another Scan.
		var cursor1 []byte
		require.NoError(t, p.QueryRow(testContext, `SELECT scan_after FROM processor_control WHERE singleton`).Scan(&cursor1))
		require.Equal(t, backfill[11], cursor1, "scan_after must stop at last admitted backfill hash")

		// Another Scan with no fresh arrivals admits 0 and does NOT reset scan_after.
		n, err = s.Scan(testContext)
		require.NoError(t, err)
		require.Zero(t, n)
		var cursor2 []byte
		require.NoError(t, p.QueryRow(testContext, `SELECT scan_after FROM processor_control WHERE singleton`).Scan(&cursor2))
		require.Equal(t, cursor1, cursor2, "skipping backfill for headroom must not reset scan_after")

		// Now 4 fresh (<24h) releases arrive: they must immediately claim the 4 reserved slots.
		var fresh [][]byte
		for b := byte(0x81); b <= 0x84; b++ {
			fresh = append(fresh, seedTorrent(t, p, b, "movie"))
		}
		n, err = s.Scan(testContext)
		require.NoError(t, err)
		require.Equal(t, 4, n, "fresh <24h releases must use the reserved headroom up to full QueueCapacity")

		var freshQueued int
		require.NoError(t, p.QueryRow(testContext, `SELECT count(*) FROM processor_jobs WHERE info_hash=ANY($1)`, fresh).Scan(&freshQueued))
		require.Equal(t, 4, freshQueued)
	})
}
