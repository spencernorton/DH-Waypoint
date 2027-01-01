package processors

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// vrRow is a stored review without its evaluation time.
type vrRow struct {
	Revision, Execution, Safety, Policy, Core, MMGL int64
	Identity, Reason, JobID, Contract, Audience     string
	Approved                                        bool
	Family, Kind                                    *string
}

func vrRead(t *testing.T, p *pgxpool.Pool, h []byte, processor string) (x vrRow, evaluated time.Time) {
	t.Helper()
	require.NoError(t, p.QueryRow(testContext, `SELECT source_revision,execution_generation,safety_generation,policy_generation,core_generation,mmgl_generation,
 processor_identity::text,reason,job_id,policy_contract,audience,approved,approved_family,approved_content_type,evaluated_at
 FROM processor_publication_reviews WHERE info_hash=$1 AND processor_id=$2`, h, processor).
		Scan(&x.Revision, &x.Execution, &x.Safety, &x.Policy, &x.Core, &x.MMGL, &x.Identity, &x.Reason, &x.JobID, &x.Contract, &x.Audience,
			&x.Approved, &x.Family, &x.Kind, &evaluated))
	return x, evaluated
}

// vrCount records each committed row-level evaluation. It stands in for an
// expensive BEFORE trigger, so the tests count work instead of timing it.
func vrCount(t *testing.T, p *pgxpool.Pool) {
	t.Helper()
	_, err := p.Exec(testContext, `CREATE TABLE synthetic_review_evaluations(id bigserial PRIMARY KEY,call text NOT NULL);
 CREATE FUNCTION synthetic_count_review() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
  INSERT INTO synthetic_review_evaluations(call) VALUES(TG_OP||' '||NEW.job_id); RETURN NEW; END $$;
 CREATE TRIGGER synthetic_count_review BEFORE INSERT OR UPDATE ON processor_publication_reviews
 FOR EACH ROW EXECUTE FUNCTION synthetic_count_review();`)
	require.NoError(t, err)
}

func vrCalls(t *testing.T, p *pgxpool.Pool) (calls []string) {
	t.Helper()
	require.NoError(t, p.QueryRow(testContext, `SELECT COALESCE(array_agg(call ORDER BY id),'{}') FROM synthetic_review_evaluations`).Scan(&calls))
	return calls
}

// vrQueue renames the release, which queues it for another review.
func vrQueue(t *testing.T, s *Store, p *pgxpool.Pool, h []byte, name string) {
	t.Helper()
	_, err := p.Exec(testContext, `UPDATE torrents SET name=$2 WHERE info_hash=$1`, h, name)
	require.NoError(t, err)
	require.Equal(t, 1, scanned(t, s))
}

func vrRevision(t *testing.T, p *pgxpool.Pool, h []byte) (revision int64) {
	t.Helper()
	require.NoError(t, p.QueryRow(testContext, `SELECT revision FROM processor_publication_sources WHERE info_hash=$1`, h).Scan(&revision))
	return revision
}

func TestPostgresVideoReviewEvaluatesOncePerApproval(t *testing.T) {
	for _, kind := range []string{"movie", "tv_show"} {
		t.Run(kind, func(t *testing.T) {
			s, p, svc := reviewerFixture(t)
			requireReviewer(t, s, svc)
			vrCount(t, p)
			h := seedTorrent(t, p, 230, kind)
			require.Equal(t, 1, scanned(t, s))
			run(t, s)
			first, _ := vrRead(t, p, h, svc.identity.ID)
			require.True(t, first.Approved)
			assert.Equal(t, []string{"INSERT " + first.JobID}, vrCalls(t, p), "a first approval is evaluated once")

			// Age every stored field but the approval itself, and add the same
			// stale review for another processor and for another release.
			neighbour := append([]byte{231}, h[1:]...)
			_, err := p.Exec(testContext, `UPDATE processor_publication_reviews SET source_revision=0,execution_generation=0,safety_generation=0,
 policy_generation=0,core_generation=0,mmgl_generation=0,processor_identity=processor_identity||'{"version":"0.9.0"}',reason='synthetic-stale',
 job_id=repeat('0',64),policy_contract='synthetic-retired-contract',approved_family=NULL,approved_content_type=NULL,audience='member_only',
 evaluated_at='2001-01-01Z' WHERE info_hash=$1`, h)
			require.NoError(t, err)
			_, err = p.Exec(testContext, `INSERT INTO processor_publication_reviews(info_hash,processor_id,source_revision,execution_generation,processor_identity,approved,reason,job_id,policy_contract)
 SELECT o.info_hash,o.processor_id,r.source_revision,r.execution_generation,r.processor_identity,r.approved,r.reason,r.job_id,r.policy_contract
 FROM processor_publication_reviews r CROSS JOIN (VALUES($1::bytea,'synthetic-other'),($2::bytea,$3::text)) o(info_hash,processor_id)
 WHERE r.info_hash=$1 AND r.processor_id=$3`, h, neighbour, svc.identity.ID)
			require.NoError(t, err)
			otherProcessor, otherProcessorAt := vrRead(t, p, h, "synthetic-other")
			otherRelease, otherReleaseAt := vrRead(t, p, neighbour, svc.identity.ID)
			_, err = p.Exec(testContext, `TRUNCATE synthetic_review_evaluations`)
			require.NoError(t, err)

			vrQueue(t, s, p, h, "Synthetic.Cobalt.2024.1080p.WEB-DL.H264-GROUP.mkv")
			run(t, s)
			got, at := vrRead(t, p, h, svc.identity.ID)
			require.NotEqual(t, first.JobID, got.JobID)
			require.Greater(t, got.Revision, first.Revision)
			family := FamilyVideo
			want := first
			want.JobID, want.Revision = got.JobID, vrRevision(t, p, h)
			want.Reason, want.Contract, want.Audience = "approved", serving.PublicationReviewPolicy, string(serving.AudiencePublic)
			want.Family, want.Kind = &family, &kind
			require.Equal(t, want, got, "the latest review replaces every stale field")
			require.Greater(t, at.Year(), 2001)
			var applied string
			require.NoError(t, p.QueryRow(testContext, `SELECT job_id FROM processor_applications WHERE info_hash=$1`, h).Scan(&applied))
			require.Equal(t, applied, got.JobID)

			x, xAt := vrRead(t, p, h, "synthetic-other")
			require.Equal(t, otherProcessor, x, "another processor's review is untouched")
			require.Equal(t, otherProcessorAt, xAt)
			x, xAt = vrRead(t, p, neighbour, svc.identity.ID)
			require.Equal(t, otherRelease, x, "another release's review is untouched")
			require.Equal(t, otherReleaseAt, xAt)

			assert.Equal(t, []string{"UPDATE " + got.JobID}, vrCalls(t, p), "a repeated approval is evaluated once")
		})
	}
}

func TestPostgresVideoReviewRefusalInvalidatesApproval(t *testing.T) {
	s, p, svc := reviewerFixture(t)
	requireReviewer(t, s, svc)
	h := seedTorrent(t, p, 232, "movie")
	require.Equal(t, 1, scanned(t, s))
	run(t, s)
	first, _ := vrRead(t, p, h, svc.identity.ID)
	require.True(t, first.Approved)

	vrQueue(t, s, p, h, "Synthetic.Amber.2024.exe")
	run(t, s)
	got, _ := vrRead(t, p, h, svc.identity.ID)
	require.False(t, got.Approved)
	require.Equal(t, "unsafe_media_payload", got.Reason)
	require.NotEqual(t, first.JobID, got.JobID)
	require.Equal(t, vrRevision(t, p, h), got.Revision)
}

// A repeated review that fails in the database reports that error and leaves
// the earlier review and application as they were.
func TestPostgresVideoReviewFailureRollsBack(t *testing.T) {
	s, p, svc := reviewerFixture(t)
	requireReviewer(t, s, svc)
	h := seedTorrent(t, p, 233, "tv_show")
	require.Equal(t, 1, scanned(t, s))
	run(t, s)
	first, firstAt := vrRead(t, p, h, svc.identity.ID)
	require.True(t, first.Approved)
	vrCount(t, p)
	_, err := p.Exec(testContext, `CREATE FUNCTION synthetic_fail_review() RETURNS trigger
 LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic review failure'; END $$;
 CREATE TRIGGER synthetic_fail_review BEFORE INSERT OR UPDATE ON processor_publication_reviews
 FOR EACH ROW EXECUTE FUNCTION synthetic_fail_review();`)
	require.NoError(t, err)

	vrQueue(t, s, p, h, "Synthetic.Cobalt.2024.1080p.WEB-DL.H264-GROUP.mkv")
	_, err = s.RunOne(testContext)
	require.ErrorContains(t, err, "synthetic review failure")
	got, at := vrRead(t, p, h, svc.identity.ID)
	require.Equal(t, first, got)
	require.Equal(t, firstAt, at)
	require.Empty(t, vrCalls(t, p), "the failed evaluation is rolled back")
	var applied string
	require.NoError(t, p.QueryRow(testContext, `SELECT job_id FROM processor_applications WHERE info_hash=$1`, h).Scan(&applied))
	require.Equal(t, first.JobID, applied)
}
