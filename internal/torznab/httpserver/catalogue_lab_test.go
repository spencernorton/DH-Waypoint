//go:build cataloglab

package httpserver

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"github.com/gin-gonic/gin"
	lab "github.com/spencernorton/DH-Waypoint/internal/cataloglab"
	"github.com/spencernorton/DH-Waypoint/internal/cataloglab/ebooks"
	"github.com/spencernorton/DH-Waypoint/internal/cataloglab/index"
	"github.com/spencernorton/DH-Waypoint/internal/cataloglab/music"
	"github.com/spencernorton/DH-Waypoint/internal/cataloglab/spoken"
	"github.com/spencernorton/DH-Waypoint/internal/torznab/adapter"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/migrations"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"github.com/spencernorton/DH-Waypoint/internal/torznab"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestOfflineCatalogueVisibility(t *testing.T) {
	dsn := os.Getenv("DH_WAYPOINT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DH_WAYPOINT_TEST_POSTGRES_DSN to disposable PostgreSQL")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(admin.Close)

	_, err = admin.Exec(ctx, `SELECT pg_advisory_lock(830571);CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;CREATE EXTENSION IF NOT EXISTS btree_gin WITH SCHEMA public;SELECT pg_advisory_unlock(830571)`)
	require.NoError(t, err)

	schema := fmt.Sprintf("catalogue_lab_%d", time.Now().UnixNano())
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

	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{Logger: gormlogger.Discard})
	require.NoError(t, err)

	mig, err := migrations.New(migrations.Params{
		DB:     lazy.New(func() (*gorm.DB, error) { return db, nil }),
		Logger: zap.NewNop().Sugar(),
	}).Migrator.Get()
	require.NoError(t, err)
	require.NoError(t, mig.Up(ctx))

	q := dao.Use(db)
	// Exercise the actual review gate separately. A tagged search projection
	// cannot make a release publishable. No approved review is inserted.
	policy := func(strict bool) *serving.Policy {
		cfg := serving.Config{ExcludeAdult: true, ProcessorExclusions: true}
		if strict {
			cfg.RequiredProcessor = "offline-fixture"
			cfg.RequiredProcessorArtifactDigest = strings.Repeat("1", 64)
			cfg.RequireBookEnglishText = true
			cfg.RequireEnglishMainAudio = true
		}
		p, err := serving.NewPolicy(cfg, []string{"siterip"}, []string{"mkv", "flac", "m4b", "epub"})
		require.NoError(t, err)
		return p
	}
	required, projection := policy(true), policy(false)
	require.True(t, required.RequiresPublicationReview())
	require.NoError(t, db.Save(&model.TorrentSource{Key: "dht", Name: "DHT"}).Error)
	for _, key := range []string{"catalogue", model.SourceISBN} {
		require.NoError(t, db.Save(&model.MetadataSource{Key: key, Name: key}).Error)
	}
	// Checksum-valid invented ISBN.
	code := func(core string) string {
		n := 0
		for i, c := range core {
			n += int(c-'0') * (1 + 2*(i%2))
		}
		return fmt.Sprintf("%s%d", core, (10-n%10)%10)
	}
	isbn := code("978999991001")
	book := lab.Entry{Category: "ebook", WorkID: "OL11W", EditionID: "OL111M", Creator: "Enna Harrow", Title: "The Copper Arch", Language: "en", Format: "epub", IDs: []lab.ID{{Kind: "isbn", Value: isbn}}}
	record := lab.Entry{Category: "music", WorkID: "11111111-1111-4111-8111-000000000001", EditionID: "11111111-1111-4111-8111-000000000002", Creator: "Etched Cobalt", Title: "Falcon Vistas", Date: "2021"}
	voice := lab.Entry{Category: "audiobook", WorkID: "V11", EditionID: "V11A", Creator: "Leto Garrow", Title: "Silver Almanac", Narrator: "Mari Erland", IDs: []lab.ID{{Kind: "librivox", Value: "700001"}}}
	entries := []lab.Entry{book, record, voice}
	catalog := index.New()
	require.NoError(t, catalog.Replace(ctx, 1, entries))
	type release struct {
		kind, ext string
		entry     lab.Entry
		mapWork   lab.Mapper
		ids       []lab.ID
	}
	sources := []release{{"music", "flac", record, music.Map, []lab.ID{{Kind: "mb_release", Value: record.EditionID}}}, {"audiobook", "m4b", voice, spoken.Map, voice.IDs}, {"ebook", "epub", book, ebooks.Map, book.IDs}}
	fn := func(i int) protocol.InfoHash {
		raw, err := hex.DecodeString(fmt.Sprintf("%040x", 0xd010+i))
		require.NoError(t, err)
		var h protocol.InfoHash
		copy(h[:], raw)
		return h
	}
	now := time.Date(2026, 11, 12, 1, 0, 0, 0, time.UTC)
	for j, r := range sources {
		name := r.entry.Creator + " - " + r.entry.Title
		in := lab.Input{Name: name, Category: r.kind, Creator: r.entry.Creator, Title: r.entry.Title, IDs: r.ids, Complete: true, Files: []lab.File{{Path: name + "." + r.ext, Size: 80000000}}}
		require.Empty(t, lab.FileProblem(r.kind, in))
		hit, err := catalog.Lookup(ctx, in, 512)
		require.NoError(t, err)
		require.False(t, hit.Overflow)
		result := r.mapWork(in, hit.Entries)
		require.Equal(t, r.entry.WorkID, result.WorkID, "%s: %+v", r.kind, result)
		require.Equal(t, r.entry.EditionID, result.EditionID, "%s: %+v", r.kind, result)
		require.True(t, catalog.Current(hit.Revision))
		mt := model.ContentType(r.kind)
		c := model.Content{Type: mt, Source: "catalogue", ID: result.WorkID, Title: r.entry.Title, ReleaseYear: 2021, Adult: model.NewNullBool(false)}
		if r.kind == "ebook" {
			c.Attributes = []model.ContentAttribute{{ContentType: mt, ContentSource: "catalogue", ContentID: c.ID, Source: model.SourceISBN, Key: "id", Value: isbn}}
		}
		c.UpdateTsv()
		require.NoError(t, db.Create(&c).Error)
		// All rows are private simulation records. Only two per domain will
		// qualify for the member view. The others have a hold or a privacy flag.
		for i, variant := range []string{"citrine", "nephrite", "holdquartz", "prehnite"} {
			h := fn(10*j + i)
			pub := now.Add(time.Duration(10*j+i) * time.Minute)
			tor := model.Torrent{InfoHash: h, Name: name + " 2021 " + variant + "." + r.ext, Size: 80000000, FilesStatus: model.FilesStatusSingle, Extension: model.NewNullString(r.ext),
				Sources: []model.TorrentsTorrentSource{{Source: "dht", InfoHash: h, Seeders: model.NewNullUint(17), PublishedAt: sql.NullTime{Time: pub, Valid: true}, UpdatedAt: pub}}}
			require.NoError(t, db.Create(&tor).Error)
			tc := model.TorrentContent{InfoHash: h, Torrent: tor, ContentType: model.NewNullContentType(mt), ContentSource: model.NewNullString(c.Source), ContentID: model.NewNullString(c.ID), Content: c, Seeders: model.NewNullUint(17), PublishedAt: pub}
			tc.ID = tc.InferID()
			tc.UpdateTsv()
			require.NoError(t, db.Create(&tc).Error)
			require.NoError(t, db.Exec(`INSERT INTO processor_publication_reviews(info_hash,processor_id,source_revision,execution_generation,processor_identity,approved,reason,job_id,audience) VALUES (decode(?,'hex'),'offline-fixture',1,1,'{}',false,'projection','fixture','member_only')`, h.String()).Error)
			if i == 2 {
				require.NoError(t, db.Exec(`INSERT INTO processor_publication_holds(info_hash,held,reason,request_id) VALUES (decode(?,'hex'),true,'fixture','fixture')`, h.String()).Error)
			}
			if i == 3 {
				require.NoError(t, db.Exec("UPDATE torrents SET private = true WHERE info_hash=decode(?,'hex')", h.String()).Error)
			}
		}
	}
	for _, p := range []*serving.Policy{required, projection} {
		for _, aud := range []serving.Audience{serving.AudiencePublic, serving.AudienceMemberOnly} {
			for g := range sources {
				for i := 0; i < 4; i++ {
					h := fn(10*g + i)
					var n int64
					err := db.Table("torrent_contents").Where("info_hash=decode(?,'hex')", h.String()).Where(p.TorrentConditionForAudience("torrent_contents", aud)).Count(&n).Error
					require.NoError(t, err)
					want := int64(0)
					if p == projection && aud == serving.AudienceMemberOnly && i < 2 {
						want = 1
					}
					require.Equal(t, want, n, "direct domain %d row %d audience %s", g, i, aud)
				}
			}
		}
	}
	routes := func(p *serving.Policy, extend bool) *gin.Engine {
		sr := search.New(search.Params{Query: lazy.New(func() (*dao.Query, error) { return q, nil }), ServingPolicy: p})
		s, err := sr.ServingSearch.Get()
		require.NoError(t, err)
		var client torznab.Client = adapter.New(s)
		if extend {
			client = catalogueAudioClient{client}
		}
		h := handler{config: torznab.Config{APIKeys: "public:public-fixture", MemberAPIKeys: "lab:member-fixture"}, client: client}
		router := gin.New()
		router.GET("/*any", h.handleRequest)
		return router
	}
	strict := routes(required, false)
	stock := routes(projection, false)
	preview := routes(projection, true)
	get := func(t *testing.T, rt *gin.Engine, key, query string, want, total int) string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/api?apikey="+key+"&"+query, nil)
		rt.ServeHTTP(rec, req)
		require.Equal(t, 200, rec.Code, query)
		if key == "member-fixture" {
			require.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))
		}
		var doc struct {
			XMLName xml.Name `xml:"rss"`
			Channel struct {
				Items []struct {
					Title string `xml:"title"`
				} `xml:"item"`
				Response *struct {
					Total int `xml:"total,attr"`
				} `xml:"response"`
			} `xml:"channel"`
		}
		body := rec.Body.String()
		require.NoError(t, xml.Unmarshal(rec.Body.Bytes(), &doc), "%s %s", query, body)
		require.NotNil(t, doc.Channel.Response, query)
		require.Equal(t, want, len(doc.Channel.Items), "%s %s", query, body)
		require.Equal(t, total, doc.Channel.Response.Total, query)
		for _, term := range []string{"holdquartz", "prehnite"} {
			require.NotContains(t, body, term)
		}
		return body
	}
	for _, tc := range []struct {
		req      string
		positive bool
	}{
		{"t=music&artist=Etched+Cobalt&album=Falcon+Vistas&year=2021", true},
		{"t=music&artist=Etched+Cobalt&album=Unknown+Bridge", false},
		{"t=audio&artist=Etched+Cobalt&album=Falcon+Vistas", true},
		{"t=music&q=Falcon&year=2019", false},
		{"t=book&author=Enna+Harrow&title=Copper+Arch&cat=7020", true},
		{"t=book&author=Impossible&title=Copper+Arch", false},
		{"t=audio&q=Silver+Almanac&cat=3030", true},
		{"t=audio&author=Leto+Garrow&title=Silver+Almanac", true},
		{"t=audio&author=Impossible&title=Silver+Almanac", false},
		{"t=book&author=Leto+Garrow&title=Silver+Almanac&cat=3030", true},
		{"t=book&isbn=" + isbn, true}, {"t=book&isbn=" + code("978999992100"), false},
		{"t=music&q=Silver+Almanac", false}, {"t=audio&q=Silver+Almanac&cat=7020", false},
		{"t=search&q=holdquartz", false}, {"t=search&q=prehnite", false},
	} {
		t.Run(tc.req, func(t *testing.T) {
			get(t, strict, "member-fixture", tc.req, 0, 0)
			get(t, preview, "public-fixture", tc.req, 0, 0)
			n := 0
			if tc.positive {
				n = 2
			}
			get(t, preview, "member-fixture", tc.req, n, n)
		})
	}
	one := get(t, preview, "member-fixture", "t=music&album=Falcon+Vistas&limit=1&offset=0", 1, 2)
	two := get(t, preview, "member-fixture", "t=music&album=Falcon+Vistas&limit=1&offset=1", 1, 2)
	require.NotEqual(t, strings.Contains(one, "citrine"), strings.Contains(two, "citrine"))
	// Native Torznab uses a next-page hint. Past the end an empty page advertises zero.
	get(t, preview, "member-fixture", "t=music&album=Falcon+Vistas&limit=1&offset=3", 0, 0)
	// Verify why a separate client for audio is needed in this lab.
	get(t, stock, "member-fixture", "t=audio&author=Impossible&title=Impossible", 4, 4)

	// A real, current member-only book review is different from a positive
	// experiment in the non-mandatory projection. This one must pass the stock
	// policy. The other two categories have no such publication family.
	identity := `{"id":"offline-fixture","version":"1.0.0","artifact_digest":"` + strings.Repeat("1", 64) + `"}`
	require.NoError(t, db.Exec("INSERT INTO processor_registry(id,generation,execution_generation,endpoint,mode,state,priority,manifest,configuration) VALUES ('offline-fixture',1,1,'http://unused.invalid','apply','active',1,jsonb_build_object('processor',?::jsonb,'capabilities',jsonb_build_array('policy')),'{}')", identity).Error)
	h := fn(20)
	issue := func(job string, lang string) {
		receipt := `[{"result":{"job_id":"` + job + `","outcome":"completed","processor":` + identity + `,"proposal":{"content_type":"ebook"},"trace":{"text_language":"` + lang + `"}}}]`
		require.NoError(t, db.Exec("INSERT INTO processor_applications(info_hash,job_id,input_revision,applied_revision,pipeline_revision,results) VALUES(decode(?,'hex'),?,repeat('b',64),repeat('b',64),repeat('c',64),?::jsonb) ON CONFLICT(info_hash) DO UPDATE SET job_id=excluded.job_id,results=excluded.results", h.String(), job, receipt).Error)
		require.NoError(t, db.Exec("UPDATE processor_publication_reviews r SET approved=true, processor_identity=?::jsonb, source_revision=s.revision, job_id=?, reason='approved', approved_family='book', approved_content_type='ebook', audience='member_only' FROM processor_publication_sources s WHERE s.info_hash=r.info_hash AND r.info_hash=decode(?,'hex')", identity, job, h.String()).Error)
	}
	checkBook := func(want int) {
		t.Helper()
		get(t, strict, "member-fixture", "t=book&isbn="+isbn, want, want)
		get(t, strict, "member-fixture", "t=book&author=Enna+Harrow&title=Copper+Arch", want, want)
		get(t, strict, "public-fixture", "t=book&isbn="+isbn, 0, 0)
		for _, aud := range []serving.Audience{serving.AudiencePublic, serving.AudienceMemberOnly} {
			var count int64
			require.NoError(t, db.Table("torrent_contents").Where("info_hash=decode(?,'hex')", h.String()).Where(required.TorrentConditionForAudience("torrent_contents", aud)).Count(&count).Error)
			if aud == serving.AudiencePublic {
				require.Zero(t, count)
			} else {
				require.Equal(t, int64(want), count)
			}
		}
	}
	issue(strings.Repeat("2", 64), "english")
	checkBook(1)
	// A late result for another review generation cannot be served.
	require.NoError(t, db.Exec("UPDATE processor_registry SET execution_generation=2 WHERE id='offline-fixture'").Error)
	checkBook(0)
	require.NoError(t, db.Exec("UPDATE processor_registry SET execution_generation=1 WHERE id='offline-fixture'").Error)
	checkBook(1)
	require.NoError(t, db.Exec("UPDATE torrents SET name=name || '.changed' WHERE info_hash=decode(?,'hex')", h.String()).Error)
	checkBook(0)
	issue(strings.Repeat("3", 64), "non_english")
	checkBook(0)
	issue(strings.Repeat("4", 64), "english")
	checkBook(1)
	require.NoError(t, catalog.Replace(ctx, 2, entries))
	require.False(t, catalog.Current(1))
	checkBook(1)
	for _, q := range []string{"t=book&isbn=" + isbn, "t=audio&q=Almanac", "t=music&q=Falcon"} {
		get(t, preview, "member-fixture", q, 2, 2)
	}
	// Install the local hold *before* retiring a revision. Failure to set it
	// must leave the current revision intact. Never touch a live catalogue.
	retire := func(rollback bool) {
		t.Helper()
		tx := db.Begin()
		require.NoError(t, tx.Error)
		require.NoError(t, tx.Exec("INSERT INTO processor_publication_holds(info_hash,held,reason,request_id) SELECT info_hash,true,'withdrawn','fixture' FROM torrents ON CONFLICT(info_hash) DO NOTHING").Error)
		if rollback {
			require.NoError(t, tx.Rollback().Error)
			return
		}
		require.NoError(t, tx.Commit().Error)
		require.NoError(t, catalog.Replace(ctx, 3, nil))
	}
	retire(true)
	require.True(t, catalog.Current(2))
	checkBook(1)
	retire(false)
	require.False(t, catalog.Current(2))
	checkBook(0)
	for _, q := range []string{"t=book&isbn=" + isbn, "t=audio&q=Almanac", "t=music&q=Falcon"} {
		get(t, preview, "member-fixture", q, 0, 0)
	}
	t.Log("member review, language, revision, generation, invalidation, rollback and visibility checked")

}

// Torznab clients also send author/title when fetching spoken books.
// Preserve the existing filter and audience pipeline for these requests.
type catalogueAudioClient struct{ torznab.Client }

func (c catalogueAudioClient) Search(ctx context.Context, r torznab.SearchRequest) (torznab.SearchResult, error) {
	if r.Type == torznab.FunctionAudio && (r.Author != "" || r.Title != "") {
		r.Query = strings.TrimSpace(strings.Join([]string{r.Query, r.Author, r.Title}, " "))
		r.Author = ""
		r.Title = ""
		if len(r.Cats) == 0 {
			r.Cats = []int{3030}
		}
	}
	return c.Client.Search(ctx, r)
}
