package admission

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	mi "github.com/anacrolix/torrent/metainfo"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/spencernorton/DH-Waypoint/internal/classifier"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/migrations"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/openlibrary"
	"github.com/spencernorton/DH-Waypoint/internal/processors"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"github.com/spencernorton/DH-Waypoint/internal/torznab"
	"github.com/spencernorton/DH-Waypoint/internal/torznab/adapter"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestBookAdmissionAndTorznabE2EPostgres(t *testing.T) {
	dsn := os.Getenv("DH_WAYPOINT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DH_WAYPOINT_TEST_POSTGRES_DSN to disposable PostgreSQL")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(admin.Close)

	_, err = admin.Exec(ctx, `SELECT pg_advisory_lock(830574);CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;CREATE EXTENSION IF NOT EXISTS btree_gin WITH SCHEMA public;SELECT pg_advisory_unlock(830574)`)
	require.NoError(t, err)

	schema := fmt.Sprintf("book_e2e_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+quoted)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, dropErr := admin.Exec(ctx, "DROP SCHEMA "+quoted+" CASCADE")
		require.NoError(t, dropErr)
	})

	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = schema + ",public"
	sqlDB := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })

	gdb, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{Logger: gormlogger.Discard})
	require.NoError(t, err)

	mig, err := migrations.New(migrations.Params{
		DB:     lazy.New(func() (*gorm.DB, error) { return gdb, nil }),
		Logger: zap.NewNop().Sugar(),
	}).Migrator.Get()
	require.NoError(t, err)
	require.NoError(t, mig.Up(ctx))

	// Verify migration 00110 seeded openlibrary, isbn, hardcover metadata sources
	// and migration 00111 created content_attributes_isbn_lookup_idx.
	var srcCount int64
	require.NoError(t, gdb.Raw(`SELECT count(*) FROM metadata_sources WHERE key IN ('openlibrary','isbn','hardcover')`).Scan(&srcCount).Error)
	require.EqualValues(t, 3, srcCount)
	var idxExists bool
	require.NoError(t, gdb.Raw(`SELECT EXISTS(SELECT 1 FROM pg_indexes WHERE schemaname = ? AND indexname = 'content_attributes_isbn_lookup_idx')`, schema).Scan(&idxExists).Error)
	require.True(t, idxExists)
	require.NoError(t, gdb.Exec(`INSERT INTO torrent_sources(key, name, created_at, updated_at) VALUES ('dht', 'DHT', now(), now()) ON CONFLICT DO NOTHING`).Error)

	q := dao.Use(gdb)
	dig := strings.Repeat("c", 64)
	procID := v1.Identity{
		ID:             "synthetic-book-pg",
		Version:        "4.1.0",
		ModelVersion:   "v4",
		PolicyVersion:  "p4",
		ArtifactDigest: dig,
		CapabilityDigests: v1.CapabilityDigests{
			SafetyDigest: "aaaaaaaaaaaaaaaaaaaaaaaa",
			PolicyDigest: "bbbbbbbbbbbbbbbbbbbbbbbb",
			CoreDigest:   "cccccccccccccccccccccccc",
			MMGLDigest:   "dddddddddddddddddddddddd",
		},
	}
	manifestJSON, err := json.Marshal(v1.Manifest{
		Contract:     v1.Contract,
		Processor:    procID,
		Capabilities: []v1.Stage{v1.Classify, v1.Extract, v1.Language, v1.Policy},
		Features:     []string{v1.FeatureFullFileSummaryV1},
	})
	require.NoError(t, err)
	require.NoError(t, gdb.Exec(`INSERT INTO processor_registry(
		id, generation, execution_generation, safety_generation, policy_generation, core_generation, mmgl_generation, revocation_generation,
		capability_digests, driver, endpoint, auth_env, mode, state, priority, configuration, learning, manifest, selector, observed, source
	) VALUES (
		?, 1, 1, 1, 1, 1, 1, 1,
		'{"safety_digest":"aaaaaaaaaaaaaaaaaaaaaaaa","policy_digest":"bbbbbbbbbbbbbbbbbbbbbbbb","core_digest":"cccccccccccccccccccccccc","mmgl_digest":"dddddddddddddddddddddddd"}'::jsonb,
		'http', 'http://127.0.0.1:8095', '', 'apply', 'active', 1, '{}'::jsonb, '{"enabled":false}'::jsonb, ?::jsonb, '{}'::jsonb, '{}'::jsonb, 'api'
	)`, procID.ID, string(manifestJSON)).Error)

	target := ProcessorTarget{
		ID:                  procID.ID,
		Identity:            procID,
		Features:            []string{v1.FeatureFullFileSummaryV1},
		ExecutionGeneration: 1,
		SafetyGeneration:    1,
		PolicyGeneration:    1,
		CoreGeneration:      1,
		MMGLGeneration:      1,
	}

	servingPolicy, err := serving.NewPolicy(serving.Config{
		ExcludeAdult:                    true,
		RequiredProcessor:               target.ID,
		RequiredProcessorArtifactDigest: dig,
		RequireBookEnglishText:          true,
		RequireEnglishMainAudio:         true,
	}, []string{"xxx"}, []string{"example-adult-domain.invalid"})
	require.NoError(t, err)
	srchRes := search.New(search.Params{
		Query:         lazy.New(func() (*dao.Query, error) { return q, nil }),
		ServingPolicy: servingPolicy,
	})
	rawSearch, err := srchRes.Search.Get()
	require.NoError(t, err)
	servingSearch, err := srchRes.ServingSearch.Get()
	require.NoError(t, err)
	localSearch := classifier.NewAdmissionSearch(rawSearch, classifier.Config{})

	ol := &stubOpenLibrary{
		byISBN: map[string]openlibrary.Work{
			"9780441172719": {
				ID:               "OL893415W",
				Title:            "Dune",
				Authors:          []string{"Frank Herbert"},
				FirstPublishYear: 1965,
				ISBN13:           []string{"9780441172719", "9780593099322"},
				ISBN10:           []string{"0441172717"},
				Languages:        []string{"eng"},
				EditionCount:     120,
			},
		},
	}

	bookMapper := &BookCatalogMapper{
		Local:           localSearch,
		OpenLibrary:     ol,
		AllowLiveLookup: true,
	}
	committer := NewPGCommitter(
		lazy.New(func() (*dao.Query, error) { return q, nil }),
		nil,
		true,
		true,
	).WithRequireBookEnglishText(true)

	ih1 := protocol.MustParseInfoHash("1111111111111111111111111111111111111111")
	tor1 := model.Torrent{
		InfoHash:    ih1,
		Name:        "Frank Herbert - Dune (1965) [ISBN 978-0-441-17271-9] [English].epub",
		Size:        2_400_000,
		FilesStatus: model.FilesStatusSingle,
	}
	mapped, err := bookMapper.Map(ctx, MapCandidate{
		Torrent:     tor1,
		ContentType: model.ContentTypeEbook,
	})
	require.NoError(t, err)
	require.Equal(t, "isbn_openlibrary", mapped.Strategy)

	jobUnknown := strings.Repeat("1", 64)
	// 1. Unknown text_language must roll back atomically when RequireBookEnglishText is enabled.
	err = committer.CommitMapped(ctx, AdmittedRelease{
		Identity:       ih1,
		Validated:      metainfo.ValidatedInfo{Info: mi.Info{Name: tor1.Name, Length: int64(tor1.Size)}},
		Torrent:        tor1,
		Mapped:         mapped,
		Target:         target,
		ApprovedFamily: processors.FamilyBook,
		Audience:       serving.AudiencePublic,
		ProcessorResult: v1.Result{
			Binding: v1.Binding{
				Contract:            v1.Contract,
				JobID:               jobUnknown,
				InputRevision:       jobUnknown,
				PipelineRevision:    jobUnknown,
				ConfigurationDigest: jobUnknown,
				Processor:           procID,
				Stage:               v1.Classify,
			},
			Outcome:  v1.Completed,
			Proposal: &v1.Proposal{ContentType: string(model.ContentTypeEbook)},
			Trace:    json.RawMessage(`{"text_language":"unknown"}`),
		},
	})
	require.ErrorIs(t, err, ErrReleaseTextLangRejected)
	var tcCount int64
	require.NoError(t, gdb.Raw(`SELECT count(*) FROM torrent_contents`).Scan(&tcCount).Error)
	require.Zero(t, tcCount)

	jobEn := strings.Repeat("2", 64)
	// 2. Confirmed English text_language commits cleanly and becomes searchable via Torznab.
	require.NoError(t, committer.CommitMapped(ctx, AdmittedRelease{
		Identity:       ih1,
		Validated:      metainfo.ValidatedInfo{Info: mi.Info{Name: tor1.Name, Length: int64(tor1.Size)}},
		Torrent:        tor1,
		Mapped:         mapped,
		Target:         target,
		ApprovedFamily: processors.FamilyBook,
		Audience:       serving.AudiencePublic,
		ProcessorResult: v1.Result{
			Binding: v1.Binding{
				Contract:            v1.Contract,
				JobID:               jobEn,
				InputRevision:       jobEn,
				PipelineRevision:    jobEn,
				ConfigurationDigest: jobEn,
				Processor:           procID,
				Stage:               v1.Classify,
			},
			Outcome:  v1.Completed,
			Proposal: &v1.Proposal{ContentType: string(model.ContentTypeEbook)},
			Trace:    json.RawMessage(`{"text_language":"english"}`),
		},
	}))

	// Verify LocalSearch.ContentByID works for BOTH SourceOpenLibrary and SourceISBN.
	byOL, err := localSearch.ContentByID(ctx, model.ContentRef{
		Type:   model.ContentTypeEbook,
		Source: model.SourceOpenLibrary,
		ID:     "OL893415W",
	})
	require.NoError(t, err)
	require.Equal(t, "Dune", byOL.Title)

	byISBN, err := localSearch.ContentByID(ctx, model.ContentRef{
		Type:   model.ContentTypeEbook,
		Source: model.SourceISBN,
		ID:     "9780441172719",
	})
	require.NoError(t, err)
	require.Equal(t, "OL893415W", byISBN.ID)

	// Verify dated ebook reprint (2020 edition of 1965 Dune) resolves locally without live OpenLibrary lookup.
	localOnlyMapper := &BookCatalogMapper{Local: localSearch, AllowLiveLookup: false}
	reprintMapped, err := localOnlyMapper.Map(ctx, MapCandidate{
		Torrent:     model.Torrent{Name: "Frank Herbert - Dune (2020) [EPUB]"},
		ContentType: model.ContentTypeEbook,
	})
	require.NoError(t, err)
	require.Equal(t, "book_local", reprintMapped.Strategy)
	require.Equal(t, "OL893415W", reprintMapped.Content.ID)

	// Verify external link validation rejects traversal/empty IDs and formats clean OL URLs.
	badContent := model.Content{Type: model.ContentTypeEbook, Source: model.SourceOpenLibrary, ID: "../evil?x=1"}
	require.Empty(t, badContent.ExternalLinks())
	require.NotEmpty(t, byOL.ExternalLinks())
	require.Equal(t, "https://openlibrary.org/works/OL893415W", byOL.ExternalLinks()[0].URL)

	// Verify Torznab searches via ISBN-10, secondary edition ISBN-13, author+title, and cat=7020.
	torz := adapter.New(servingSearch)
	for _, tc := range []struct {
		name string
		req  torznab.SearchRequest
	}{
		{
			name: "isbn10 lookup",
			req:  torznab.SearchRequest{Profile: torznab.ProfileDefault, Type: torznab.FunctionBook, ISBN: model.NewNullString("0-441-17271-7")},
		},
		{
			name: "secondary edition isbn13 lookup",
			req:  torznab.SearchRequest{Profile: torznab.ProfileDefault, Type: torznab.FunctionBook, ISBN: model.NewNullString("978-0-593-09932-2")},
		},
		{
			name: "author and title search",
			req:  torznab.SearchRequest{Profile: torznab.ProfileDefault, Type: torznab.FunctionBook, Author: "Frank Herbert", Title: "Dune"},
		},
		{
			name: "category 7020 ebook browse",
			req:  torznab.SearchRequest{Profile: torznab.ProfileDefault, Type: torznab.FunctionSearch, Cats: []int{7020}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, sErr := torz.Search(ctx, tc.req)
			require.NoError(t, sErr)
			require.Len(t, res.Channel.Items, 1)
			got := res.Channel.Items[0]
			require.Equal(t, ih1.String(), got.GUID)
			attrs := map[string][]string{}
			for _, a := range got.TorznabAttrs {
				attrs[a.AttrName] = append(attrs[a.AttrName], a.AttrValue)
			}
			require.Contains(t, attrs[torznab.AttrCategory], "7000")
			require.Contains(t, attrs[torznab.AttrCategory], "7020")
			require.Equal(t, []string{"Frank Herbert"}, attrs[torznab.AttrAuthor])
			require.Equal(t, []string{"Dune"}, attrs[torznab.AttrBookTitle])
			require.Equal(t, []string{"9780441172719"}, attrs[torznab.AttrISBN])
		})
	}
}
