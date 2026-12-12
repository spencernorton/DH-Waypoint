package dhtms

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLiveReplacementSearch(t *testing.T) {
	t.Setenv("DH_TMSD_URL", "")
	c, _ := startTestDaemon(t)
	ctx := t.Context()
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	require.NoError(t, enc.Encode(BuildHeaderLine{Kind: "header", PGLSN: 10, LeaseTTLMS: 60000, EstimatedDocs: 2}))
	for i := 1; i <= 2; i++ {
		require.NoError(t, enc.Encode(BuildDocLine{
			Kind: "doc", InfoHashV1: fmt.Sprintf("%040x", i), Name: "Synthetic.Orbit.S01E01.1080p", ContentType: 2,
			Files: []BuildFileInput{{Path: "old.mkv", Size: 100}}, SizeBytes: 100, PublishedEpoch: uint32(100 + i),
			AuthoritativePolicy: true, PubApproved: true,
		}))
	}
	_, err := c.BuildGeneration(ctx, &data, -1)
	require.NoError(t, err)
	q := SearchRequest{Query: "orbit", Mode: ModeAnd, Tier: TierBase, Limit: 1}
	first, err := c.Search(ctx, q)
	require.NoError(t, err)
	require.Len(t, first.Docs, 1)
	hash := first.Docs[0].InfoHashV1
	_, err = c.L0Upsert(ctx, L0UpsertRequest{Sync: true, Docs: []L0UpsertItem{{
		InfoHashV1: hash, Name: "Synthetic.Harbor.S02E05.1080p", ContentType: 2, SizeBytes: 300,
		Files: []BuildFileInput{{Path: "updated.mkv", Size: 200}, {Path: "captions.srt", Size: 100}},
	}}})
	require.NoError(t, err)
	for _, mode := range []QueryMode{ModeAnd, ModeOr} {
		t.Run(string(mode), func(t *testing.T) {
			req := q
			req.Mode = mode
			next, err := c.Search(ctx, req)
			require.NoError(t, err)
			require.Len(t, next.Docs, 1, "a replaced document must not consume a page slot")
			require.NotEqual(t, hash, next.Docs[0].InfoHashV1)
		})
	}
	t.Run("new episode and file list", func(t *testing.T) {
		season, ep := uint16(2), uint16(5)
		q := SearchRequest{Query: "harbor", Mode: ModeAnd, Tier: TierBase, Limit: 1, TVSeason: &season, TVEpisode: &ep, IncludeFiles: true}
		hits, err := c.Search(ctx, q)
		require.NoError(t, err)
		require.Len(t, hits.Docs, 1)
		got := hits.Docs[0]
		require.Equal(t, hash, got.InfoHashV1)
		require.Equal(t, uint32(2), got.FilesCount)
		require.Len(t, got.Files, 2)
		require.Equal(t, "updated.mkv", got.Files[0].Path)
	})
	t.Run("episode counts", func(t *testing.T) {
		season, ep := uint16(2), uint16(6)
		q := SearchRequest{Query: "harbor", Mode: ModeAnd, Tier: TierBase, Limit: 1, TVSeason: &season, TVEpisode: &ep, IncludeFacets: true}
		hits, err := c.Search(ctx, q)
		require.NoError(t, err)
		require.Empty(t, hits.Docs)
		require.NotNil(t, hits.TotalFacets)
		require.Equal(t, uint64(0), *hits.TotalFacets)
		ep--
		hits, err = c.Search(ctx, q)
		require.NoError(t, err)
		require.NotNil(t, hits.TotalFacets)
		require.Equal(t, uint64(1), *hits.TotalFacets)
	})
}
