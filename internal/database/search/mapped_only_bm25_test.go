package search

import (
	"context"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestResolveSkipUnlinkedRespectsMappedOnlyMode(t *testing.T) {
	t.Setenv("ADMISSION_MODE", "")
	require.False(t, ResolveSkipUnlinked())

	t.Setenv("ADMISSION_MODE", "legacy")
	require.False(t, ResolveSkipUnlinked())

	t.Setenv("ADMISSION_MODE", "mapped_only")
	require.True(t, ResolveSkipUnlinked())

	t.Setenv("ADMISSION_MODE", " MAPPED_ONLY ")
	require.True(t, ResolveSkipUnlinked())
}

func TestExactIDPrependedWithBM25SearchFalseReachesEagerWhereCriteria(t *testing.T) {
	db, err := gorm.Open(postgres.New(postgres.Config{
		DriverName: "pgx",
		DSN:        "postgres://invalid",
	}), &gorm.Config{
		DryRun:               true,
		DisableAutomaticPing: true,
	})
	require.NoError(t, err)

	var observedBM25 *bool
	probe := query.GenCriteria(func(dbCtx query.DBContext) (query.Criteria, error) {
		bm25Ctx, ok := dbCtx.(interface{ BM25Enabled() bool })
		require.True(t, ok, "OptionBuilder passed to Criteria.Raw must expose BM25Enabled()")
		v := bm25Ctx.BM25Enabled()
		observedBM25 = &v
		return query.DBCriteria{SQL: "1 = 1"}, nil
	})

	callerOpts := []query.Option{query.Where(probe)}
	combined := append(
		[]query.Option{query.SelectAll(), query.WithBM25Search(true)},
		append([]query.Option{query.WithBM25Search(false)}, callerOpts...)...,
	)
	_, _ = query.GenericQuerySerial[struct{}](
		context.Background(),
		dao.Use(db),
		query.Options(combined...),
		"torrent_contents",
		func(ctx context.Context, q *dao.Query) query.SubQuery {
			return query.GenericSubQuery[dao.ITorrentContentDo]{SubQuery: q.TorrentContent.WithContext(ctx)}
		},
	)
	require.NotNil(t, observedBM25)
	require.False(t, *observedBM25, "prepended WithBM25Search(false) must override prefix true before eager Where runs")
}
