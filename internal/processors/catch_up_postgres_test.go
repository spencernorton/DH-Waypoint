package processors

import (
	"testing"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/processingstate"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/stretchr/testify/require"
)

func TestCatchUpFindsOnlyTorrentsWithoutCurrentResults(t *testing.T) {
	s, p, _ := reviewerFixture(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := p.Exec(testContext, sql, args...)
		require.NoError(t, err)
	}
	due := func() int {
		t.Helper()
		tx, err := p.Begin(testContext)
		require.NoError(t, err)
		defer rollback(tx)
		plan, _, err := readPlan(testContext, tx, s.policy)
		require.NoError(t, err)
		hashes, next, err := s.catchUp(testContext, tx, plan, []byte{}, 10)
		require.NoError(t, err)
		require.Empty(t, next)
		return len(hashes)
	}
	h := seedTorrent(t, p, 0x31, "movie")
	require.Equal(t, 1, due(), "never processed")
	require.Equal(t, 1, scanned(t, s))
	run(t, s)
	require.Zero(t, due(), "processed")

	exec(`INSERT INTO processor_core_receipts(info_hash,source_digest,content_id,core_policy,processing_outcome,outcome,recorded_at)
 VALUES($1,$2,'synthetic','synthetic','completed','matched',now()-interval '1 day')
 ON CONFLICT(info_hash) DO UPDATE SET recorded_at=excluded.recorded_at`, h, make([]byte, 32))
	require.Zero(t, due(), "the core settled it before the processor did")
	exec(`UPDATE processor_core_receipts SET recorded_at=now()+interval '1 day' WHERE info_hash=$1`, h)
	require.Equal(t, 1, due(), "the core settled it again")
	exec(`DELETE FROM processor_core_receipts WHERE info_hash=$1`, h)

	settle := func(outcome string) {
		t.Helper()
		torrent := model.Torrent{InfoHash: protocol.MustNewInfoHash(h), Name: "Synthetic.Amber"}
		var id string
		require.NoError(t, p.QueryRow(testContext, `SELECT id FROM torrent_contents WHERE info_hash=$1`, h).Scan(&id))
		s.RecordCore(testContext, []processingstate.Receipt{{Torrent: torrent, ContentID: id, Outcome: outcome, Processing: "completed"}})
	}
	settle("completed_unmatched")
	require.Equal(t, 1, due(), "a first receipt")
	exec(`UPDATE processor_applications SET applied_at=clock_timestamp() WHERE info_hash=$1`, h)
	settle("completed_unmatched")
	require.Zero(t, due(), "the same receipt again")
	settle("matched")
	require.Equal(t, 1, due(), "another result")
	exec(`DELETE FROM processor_core_receipts WHERE info_hash=$1`, h)

	exec(`UPDATE processor_publication_sources SET revision=revision+1 WHERE info_hash=$1`, h)
	require.Equal(t, 1, due(), "the source moved on")
	exec(`UPDATE processor_publication_sources SET revision=revision-1 WHERE info_hash=$1`, h)
	require.Zero(t, due())
	exec(`DELETE FROM processor_publication_reviews WHERE info_hash=$1`, h)
	require.Equal(t, 1, due(), "the review is gone")
}

func TestCatchUpRestsBetweenLapsUntilThePlanChanges(t *testing.T) {
	s, p, _ := reviewerFixture(t)
	lose := func(n byte) {
		t.Helper()
		seedTorrent(t, p, n, "movie")
		_, err := p.Exec(testContext, `DELETE FROM processor_publication_pending`)
		require.NoError(t, err)
	}
	lose(0x41)
	require.Equal(t, 1, scanned(t, s), "the first lap finds lost work")
	lose(0x42)
	require.Zero(t, scanned(t, s), "the catalogue was just checked")
	s.lapRest = time.Now()
	require.Equal(t, 1, scanned(t, s), "the next lap")
	lose(0x43)
	require.Zero(t, scanned(t, s))
	_, err := p.Exec(testContext, `UPDATE processor_control SET epoch=epoch+1`)
	require.NoError(t, err)
	require.Equal(t, 3, scanned(t, s), "a new plan starts a lap at once")
}

func TestPrunedUnfinishedJobQueuesItsTorrentAgain(t *testing.T) {
	s, p, _ := reviewerFixture(t)
	failed, completed := seedTorrent(t, p, 0x51, "movie"), seedTorrent(t, p, 0x52, "movie")
	require.Equal(t, 2, scanned(t, s))
	for h, state := range map[*[]byte]string{&failed: "failed", &completed: "completed"} {
		_, err := p.Exec(testContext, `UPDATE processor_jobs SET state=$2,finished_at=now()-interval '30 days' WHERE info_hash=$1`, *h, state)
		require.NoError(t, err)
	}
	require.Equal(t, 0, reviewStateOf(t, p, failed).Pending)
	require.Equal(t, 1, scanned(t, s), "only the failed job is retried")
	require.Equal(t, 1, reviewStateOf(t, p, failed).Jobs)
	require.Equal(t, 0, reviewStateOf(t, p, completed).Jobs)
}
