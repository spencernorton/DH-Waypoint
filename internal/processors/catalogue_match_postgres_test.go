package processors

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
)

func seedMatch(t *testing.T, p *pgxpool.Pool, h []byte) {
	t.Helper()
	_, err := p.Exec(testContext, `INSERT INTO content(type,source,id,title,original_title,release_year,original_language,adult,vote_count,created_at,updated_at)
 VALUES('movie','tmdb','990120','Synthetic Amber','Ambre synthétique',2024,'fr',false,37,now(),now());
 UPDATE torrent_contents SET content_source='tmdb',content_id='990120' WHERE info_hash=$1`, h)
	require.NoError(t, err)
}

// matchFixture registers a reviewer with the given features and scans one
// stored movie. It returns the stored input revision of its job.
func matchFixture(t *testing.T, matched bool, features ...string) (*Store, *pgxpool.Pool, []byte, string) {
	t.Helper()
	s, p, _ := fixture(t)
	svc := newService(t, "synthetic-reviewer", []v1.Stage{v1.Policy}, policyResult)
	svc.features = features
	register(t, s, svc)
	h := seedTorrent(t, p, 121, "movie")
	if matched {
		seedMatch(t, p, h)
	}
	require.Equal(t, 1, scanned(t, s))
	var revision string
	require.NoError(t, p.QueryRow(testContext, `SELECT input_revision FROM processor_jobs`).Scan(&revision))
	return s, p, h, revision
}

func prepared(t *testing.T, s *Store) (*Lease, v1.Job) {
	t.Helper()
	lease, err := s.Claim(testContext)
	require.NoError(t, err)
	require.NotNil(t, lease)
	j, err := s.Prepare(testContext, *lease)
	require.NoError(t, err)
	return lease, j
}

func TestPostgresCatalogueMatchIsSentWithTheFeatureOnly(t *testing.T) {
	s, p, h, with := matchFixture(t, true, v1.FeatureCatalogueMatchV1)
	lease, j := prepared(t, s)
	adult, votes := false, 37
	want := &v1.CatalogueMatch{Source: "tmdb", ID: "990120", ContentType: "movie", Titles: []string{"Synthetic Amber", "Ambre synthétique"},
		Year: 2024, OriginalLanguage: "fr", Adult: &adult, Votes: &votes}
	require.Equal(t, want, j.Input.CatalogueMatch)
	require.Equal(t, []v1.File{{Path: "Synthetic.Amber.2024.1080p.WEB-DL.H264-GROUP.mkv", Size: 734003200}}, j.Input.Files)

	// New votes change neither the frozen job nor the approval that follows.
	_, err := p.Exec(testContext, `UPDATE content SET vote_count=38,updated_at=now() WHERE id='990120'`)
	require.NoError(t, err)
	again, err := s.Prepare(testContext, *lease)
	require.NoError(t, err)
	require.Equal(t, j.JobID, again.JobID)
	require.Equal(t, want, again.Input.CatalogueMatch)
	require.NoError(t, s.Finish(testContext, *lease, again, policyResult(again), false))
	approval := approvalRows(t, p, h)
	require.Contains(t, approval, `"approved": true`)
	_, err = p.Exec(testContext, `UPDATE content SET vote_count=39,updated_at=now() WHERE id='990120'`)
	require.NoError(t, err)
	require.Equal(t, approval, approvalRows(t, p, h))

	s, _, _, without := matchFixture(t, true)
	_, j = prepared(t, s)
	require.Nil(t, j.Input.CatalogueMatch)
	require.Equal(t, with, without, "the stored revision does not depend on the feature")

	s, p, _, before := matchFixture(t, true, v1.FeatureCatalogueMatchV1)
	_, err = p.Exec(testContext, `UPDATE content SET vote_count=40 WHERE id='990120'`)
	require.NoError(t, err)
	_, j = prepared(t, s)
	require.Equal(t, 40, *j.Input.CatalogueMatch.Votes)
	require.Equal(t, with, before)
}

func TestPostgresCatalogueMatchIsAbsentWithoutAMatch(t *testing.T) {
	s, _, _, _ := matchFixture(t, false, v1.FeatureCatalogueMatchV1)
	_, j := prepared(t, s)
	require.Nil(t, j.Input.CatalogueMatch)
}

func TestPostgresCatalogueMatchBoundsTitles(t *testing.T) {
	s, p, _, _ := matchFixture(t, true, v1.FeatureCatalogueMatchV1)
	_, err := p.Exec(testContext, `UPDATE content SET title=$1,original_title=$1,release_year=NULL,original_language=NULL,adult=NULL,vote_count=NULL WHERE id='990120'`, "a"+strings.Repeat("é", 400))
	require.NoError(t, err)
	_, j := prepared(t, s)
	require.Equal(t, &v1.CatalogueMatch{Source: "tmdb", ID: "990120", ContentType: "movie", Titles: []string{"a" + strings.Repeat("é", 255)}}, j.Input.CatalogueMatch)
}
