package serving_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/gin-gonic/gin"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/gql"
	gqlhttp "github.com/spencernorton/DH-Waypoint/internal/gql/httpserver"
	"github.com/spencernorton/DH-Waypoint/internal/gql/resolvers"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
	namehttp "github.com/spencernorton/DH-Waypoint/internal/namepolicy/httpserver"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/restapi"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"github.com/spencernorton/DH-Waypoint/internal/torznab"
	"github.com/spencernorton/DH-Waypoint/internal/torznab/adapter"
	torznabhttp "github.com/spencernorton/DH-Waypoint/internal/torznab/httpserver"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// TestAudienceIsolationAndOriginPinRevocationAcrossAllSurfaces verifies Stage 3's
// end-to-end server-side audience boundary, family-bound SQL gates, PayloadProof
// coexistence, cross-type relabelling lock, and live origin_pins revocation across
// SQL, GraphQL, REST v1/v2, Torznab, and public hash checks.
func TestAudienceIsolationAndOriginPinRevocationAcrossAllSurfaces(t *testing.T) {
	for _, withPayload := range []bool{false, true} {
		name := "publication_only"
		if withPayload {
			name = "publication_and_payload"
		}
		t.Run(name, func(t *testing.T) {
			runAudienceIsolationSuite(t, withPayload)
		})
	}
}

func runAudienceIsolationSuite(t *testing.T, withPayload bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	p, q := newServingPostgresDatabase(t, ctx)

	artifact := strings.Repeat("a", 64)
	payloadArtifact := strings.Repeat("c", 64)
	identity := `{"id":"synthetic-reviewer","version":"2.0.0","artifact_digest":"` + artifact + `"}`
	memberToken := strings.Repeat("m", 32)
	publicTorznabKey := "pub-key-1111"
	memberTorznabKey := "mem-key-2222"
	internalToken := strings.Repeat("i", 32)

	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := p.Exec(ctx, sql, args...)
		require.NoError(t, err)
	}

	exec(`INSERT INTO processor_registry(id,generation,execution_generation,endpoint,mode,state,priority,manifest,configuration)
 VALUES('synthetic-reviewer',1,1,'http://synthetic.invalid','apply','active',1,jsonb_build_object('processor',$1::jsonb,'capabilities',jsonb_build_array('policy')),'{}')`, identity)

	hMovie := protocol.InfoHash{0x11}
	hBook := protocol.InfoHash{0x22}
	hROM := protocol.InfoHash{0x33}
	hPC := protocol.InfoHash{0x44}

	// Seed 4 torrents across video, book, game_rom, game_pc.
	seedRelease := func(h protocol.InfoHash, name, ct, filePath string) {
		t.Helper()
		exec(`INSERT INTO torrents(info_hash,name,size,private,files_status,files_count,created_at,updated_at) VALUES($1,$2,4096,false,'multi',1,now(),now())`, h.Bytes(), name)
		exec(`INSERT INTO torrent_files(info_hash,"index",path,size,created_at,updated_at) VALUES($1,0,$2,4096,now(),now())`, h.Bytes(), filePath)
		exec(`INSERT INTO torrent_contents(info_hash,content_type,size,published_at,created_at,updated_at) VALUES($1,$2,4096,now(),now(),now())`, h.Bytes(), ct)
	}

	seedRelease(hMovie, "Synthetic.Film.2026.1080p.mkv", "movie", "Synthetic.Film.2026.1080p.mkv")
	seedRelease(hBook, "Synthetic.Book.2026.epub", "ebook", "Synthetic.Book.2026.epub")
	seedRelease(hROM, "Synthetic.Console.Title.nsp", "game", "Synthetic.Console.Title.nsp")
	seedRelease(hPC, "Synthetic.PC.Game.Repack", "game", "setup.exe")

	// Seed active origin pin older than 24h for game_pc.
	var pinID int64
	err := p.QueryRow(ctx, `INSERT INTO origin_pins(origin_id,canonical_url,release_slug,info_hash_v1,canonical_file_tree_digest,first_seen_utc,status,origin_enabled)
 VALUES('synthetic-origin','https://origin.invalid/release-1','release-1',$1,repeat('f',64),now()-interval '48 hours','active',true)
 RETURNING id`, hPC.Bytes()).Scan(&pinID)
	require.NoError(t, err)

	// Approve movie with English audio receipt (via processor_applications).
	movieJob := strings.Repeat("1", 64)
	movieReceipt := `[{"result":{"job_id":"` + movieJob + `","outcome":"completed","processor":` + identity + `,"proposal":{"content_type":"movie","language":{"audio":["en"],"evidence":"metadata_claim","english_audio":"main"}},"trace":{"anime":false,"audio_language":"english","neural_heads":{"category":"movie"}}}}]`
	exec(`INSERT INTO processor_applications(info_hash,job_id,input_revision,applied_revision,pipeline_revision,results) VALUES($1,$2,repeat('b',64),repeat('b',64),repeat('c',64),$3::jsonb)`, hMovie.Bytes(), movieJob, movieReceipt)
	exec(`INSERT INTO processor_publication_reviews(info_hash,processor_id,source_revision,execution_generation,processor_identity,approved,reason,job_id,approved_family,approved_content_type,audience)
 SELECT info_hash,'synthetic-reviewer',revision,1,$2::jsonb,true,'approved',$3,'video','movie','public'
 FROM processor_publication_sources WHERE info_hash=$1`, hMovie.Bytes(), identity, movieJob)
	if withPayload {
		exec(`INSERT INTO processor_payload_reviews(info_hash,source_revision,verifier_artifact,policy,approved,reason,receipt,expires_at)
 SELECT info_hash,revision,$2,$3,true,'synthetic_fixture','{}',now()+interval '1 day' FROM processor_publication_sources WHERE info_hash=$1`, hMovie.Bytes(), payloadArtifact, serving.PayloadEvidenceContract)
	}

	// Approve public ebook with English text language receipt (no video PayloadProof row!).
	bookJob := strings.Repeat("2", 64)
	bookReceipt := `[{"result":{"job_id":"` + bookJob + `","outcome":"completed","processor":` + identity + `,"proposal":{"content_type":"ebook"},"trace":{"text_language":"english"}}}]`
	exec(`INSERT INTO processor_applications(info_hash,job_id,input_revision,applied_revision,pipeline_revision,results) VALUES($1,$2,repeat('b',64),repeat('b',64),repeat('c',64),$3::jsonb)`, hBook.Bytes(), bookJob, bookReceipt)
	exec(`INSERT INTO processor_publication_reviews(info_hash,processor_id,source_revision,execution_generation,processor_identity,approved,reason,job_id,approved_family,approved_content_type,audience)
 SELECT info_hash,'synthetic-reviewer',revision,1,$2::jsonb,true,'approved',$3,'book','ebook','public'
 FROM processor_publication_sources WHERE info_hash=$1`, hBook.Bytes(), identity, bookJob)

	// Approve game_rom — intentionally attempt audience='public' and verify PG trigger forces 'member_only'!
	romJob := strings.Repeat("3", 64)
	exec(`INSERT INTO processor_publication_reviews(info_hash,processor_id,source_revision,execution_generation,processor_identity,approved,reason,job_id,approved_family,approved_content_type,audience)
 SELECT info_hash,'synthetic-reviewer',revision,1,$2::jsonb,true,'approved',$3,'game_rom','game','public'
 FROM processor_publication_sources WHERE info_hash=$1`, hROM.Bytes(), identity, romJob)
	var romAud string
	require.NoError(t, p.QueryRow(ctx, `SELECT audience FROM processor_publication_reviews WHERE info_hash=$1`, hROM.Bytes()).Scan(&romAud))
	require.Equal(t, "member_only", romAud, "DB trigger must force game_rom audience to member_only")

	// Approve game_pc with origin_pin_id — trigger also forces 'member_only'.
	pcJob := strings.Repeat("4", 64)
	exec(`INSERT INTO processor_publication_reviews(info_hash,processor_id,source_revision,execution_generation,processor_identity,approved,reason,job_id,approved_family,approved_content_type,audience,origin_pin_id)
 SELECT info_hash,'synthetic-reviewer',revision,1,$2::jsonb,true,'approved',$3,'game_pc','game','public',$4
 FROM processor_publication_sources WHERE info_hash=$1`, hPC.Bytes(), identity, pcJob, pinID)

	// Verify trigger fails closed when game_pc omits origin_pin_id OR binds another torrent's pin (P0-2!).
	hPCNoPin := protocol.InfoHash{0x55}
	seedRelease(hPCNoPin, "Unpinned.PC.Game", "game", "setup.exe")
	exec(`INSERT INTO processor_publication_reviews(info_hash,processor_id,source_revision,execution_generation,processor_identity,approved,reason,job_id,approved_family,approved_content_type,audience,origin_pin_id)
 SELECT info_hash,'synthetic-reviewer',revision,1,$2::jsonb,true,'approved',repeat('5',64),'game_pc','game','member_only',NULL
 FROM processor_publication_sources WHERE info_hash=$1`, hPCNoPin.Bytes(), identity)
	var noPinApproved bool
	require.NoError(t, p.QueryRow(ctx, `SELECT approved FROM processor_publication_reviews WHERE info_hash=$1`, hPCNoPin.Bytes()).Scan(&noPinApproved))
	require.False(t, noPinApproved, "trigger must reject game_pc review without origin_pin_id")

	// Cross-hash pin spoofing: attempting to reuse hPC's valid pinID for unrelated hPCSpoof MUST fail closed!
	hPCSpoof := protocol.InfoHash{0x56}
	seedRelease(hPCSpoof, "Spoofed.PC.Game", "game", "setup.exe")
	exec(`INSERT INTO processor_publication_reviews(info_hash,processor_id,source_revision,execution_generation,processor_identity,approved,reason,job_id,approved_family,approved_content_type,audience,origin_pin_id)
 SELECT info_hash,'synthetic-reviewer',revision,1,$2::jsonb,true,'approved',repeat('6',64),'game_pc','game','member_only',$3
 FROM processor_publication_sources WHERE info_hash=$1`, hPCSpoof.Bytes(), identity, pinID)
	var spoofApproved bool
	require.NoError(t, p.QueryRow(ctx, `SELECT approved FROM processor_publication_reviews WHERE info_hash=$1`, hPCSpoof.Bytes()).Scan(&spoofApproved))
	require.False(t, spoofApproved, "trigger must reject game_pc review referencing another torrent's origin_pin_id")

	// P1-4: Direct UPDATE of release_text_lang_v1 without a matching English receipt cannot spoof English language.
	hBookNonEn := protocol.InfoHash{0x57}
	seedRelease(hBookNonEn, "Synthetic.French.Book.epub", "ebook", "Synthetic.French.Book.epub")
	frJob := strings.Repeat("7", 64)
	frReceipt := `[{"result":{"job_id":"` + frJob + `","outcome":"completed","processor":` + identity + `,"proposal":{"content_type":"ebook"},"trace":{"text_language":"french"}}}]`
	exec(`INSERT INTO processor_applications(info_hash,job_id,input_revision,applied_revision,pipeline_revision,results) VALUES($1,$2,repeat('b',64),repeat('b',64),repeat('c',64),$3::jsonb)`, hBookNonEn.Bytes(), frJob, frReceipt)
	exec(`INSERT INTO processor_publication_reviews(info_hash,processor_id,source_revision,execution_generation,processor_identity,approved,reason,job_id,approved_family,approved_content_type,audience)
 SELECT info_hash,'synthetic-reviewer',revision,1,$2::jsonb,true,'approved',$3,'book','ebook','public'
 FROM processor_publication_sources WHERE info_hash=$1`, hBookNonEn.Bytes(), identity, frJob)
	exec(`UPDATE processor_publication_reviews SET release_text_lang_v1 = 'english' WHERE info_hash=$1`, hBookNonEn.Bytes())
	var frLang string
	require.NoError(t, p.QueryRow(ctx, `SELECT release_text_lang_v1 FROM processor_publication_reviews WHERE info_hash=$1`, hBookNonEn.Bytes()).Scan(&frLang))
	require.Equal(t, "non_english", frLang, "trigger must recompute release_text_lang_v1 on direct UPDATE")

	// Build serving policy and mount GraphQL, REST v1/v2, Torznab, and PublicHashCheck.
	cfg := serving.Config{
		RequiredProcessor:               "synthetic-reviewer",
		RequiredProcessorArtifactDigest: artifact,
		RequireEnglishMainAudio:         true,
		RequireBookEnglishText:          true,
		GamePCMinPinAgeHours:            24,
		MemberAuthToken:                 memberToken,
	}
	if withPayload {
		cfg.RequiredPayloadVerifierArtifactDigest = payloadArtifact
	}
	policy, err := serving.NewPolicy(cfg, []string{"syntheticadult"}, []string{"mkv"})
	require.NoError(t, err)
	consumer := search.New(search.Params{
		Query:         lazy.New(func() (*dao.Query, error) { return q, nil }),
		ServingPolicy: policy,
	}).ServingSearch
	s, err := consumer.Get()
	require.NoError(t, err)

	engine := gin.New()
	es := gql.NewExecutableSchema(gql.Config{Resolvers: &resolvers.Resolver{Search: s, Dao: q}})
	require.NoError(t, gqlhttp.New(gqlhttp.Params{Schema: lazy.New(func() (graphql.ExecutableSchema, error) { return es, nil }), Serving: cfg}).Option.Apply(engine))
	require.NoError(t, restapi.New(consumer, nil).WithMemberAuthToken(memberToken).Apply(engine))
	tzCfg := torznab.NewDefaultConfig()
	tzCfg.APIKeys = "pub:" + publicTorznabKey
	tzCfg.MemberAPIKeys = "mem:" + memberTorznabKey
	tzClient := adapter.NewWithFilters(s, nil, false, nil, adapter.FreshnessConfig{})
	require.NoError(t, torznabhttp.NewWithReview(lazy.New(func() (torznab.Client, error) { return tzClient, nil }), tzCfg, nil, cfg).Apply(engine))
	names, err := namepolicy.New(namepolicy.Config{Enabled: true, InternalCheckToken: namepolicy.SecretToken(internalToken)})
	require.NoError(t, err)
	require.NoError(t, namehttp.NewPublicHashWithReview(consumer, names, cfg).Apply(engine))

	doReq := func(method, path, body, authHeader, memberHdr string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, bytes.NewBufferString(body)).WithContext(ctx)
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		if authHeader != "" {
			r.Header.Set("Authorization", authHeader)
		}
		if memberHdr != "" {
			r.Header.Set(serving.HeaderMemberToken, memberHdr)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		return w
	}

	gqlHashes := func(authHeader, memberHdr string) []string {
		t.Helper()
		w := doReq(http.MethodPost, "/graphql", `{"query":"{torrentContent{search(input:{limit:20,totalCount:true}){totalCount items{infoHash}}}}"}`, authHeader, memberHdr)
		require.Equal(t, 200, w.Code, w.Body.String())
		var doc struct {
			Data struct {
				TorrentContent struct {
					Search struct {
						TotalCount int
						Items      []struct{ InfoHash string }
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &doc))
		out := make([]string, 0, len(doc.Data.TorrentContent.Search.Items))
		for _, it := range doc.Data.TorrentContent.Search.Items {
			out = append(out, it.InfoHash)
		}
		require.Equal(t, len(out), doc.Data.TorrentContent.Search.TotalCount)
		return out
	}

	// 1. Anonymous & wrong-token callers MUST see ONLY public movie + ebook (ZERO game_rom/game_pc leakage!).
	for _, badAuth := range []struct{ auth, hdr string }{
		{"", ""},
		{"Bearer wrong-token", ""},
		{"", "wrong-member-token"},
	} {
		hashes := gqlHashes(badAuth.auth, badAuth.hdr)
		require.ElementsMatch(t, []string{hMovie.String(), hBook.String()}, hashes)
		require.NotContains(t, hashes, hROM.String())
		require.NotContains(t, hashes, hPC.String())

		// REST v1 & v2 detail/files MUST deny member_only hashes with 404.
		for _, path := range []string{
			"/api/v1/torrents/" + hROM.String(),
			"/api/v1/torrents/" + hPC.String(),
			"/api/v2/torrents/" + hROM.String(),
			"/api/v2/torrents/" + hPC.String(),
			"/api/v2/torrents/" + hROM.String() + "/files",
			"/api/v2/torrents/" + hPC.String() + "/files",
		} {
			require.Equal(t, 404, doReq(http.MethodGet, path, "", badAuth.auth, badAuth.hdr).Code, path)
		}
		// Public book and movie remain visible on REST v1/v2, and Vary includes member headers.
		wPubRest := doReq(http.MethodGet, "/api/v1/torrents/"+hMovie.String(), "", badAuth.auth, badAuth.hdr)
		require.Equal(t, 200, wPubRest.Code)
		require.Contains(t, wPubRest.Header().Values("Vary"), "Authorization")
		require.Contains(t, wPubRest.Header().Values("Vary"), serving.HeaderMemberToken)
		require.Equal(t, 200, doReq(http.MethodGet, "/api/v1/torrents/"+hBook.String(), "", badAuth.auth, badAuth.hdr).Code)
	}

	// An English-only listing that does not review book text lists no books, and
	// one that requires neither lists every approved book.
	for _, tc := range []struct {
		audio bool
		want  []protocol.InfoHash
	}{{true, nil}, {false, []protocol.InfoHash{hBook, hBookNonEn}}} {
		bookCfg := cfg
		bookCfg.RequireBookEnglishText, bookCfg.RequireEnglishMainAudio = false, tc.audio
		bookPolicy, err := serving.NewPolicy(bookCfg, []string{"syntheticadult"}, []string{"mkv"})
		require.NoError(t, err)
		var got []protocol.InfoHash
		require.NoError(t, q.Torrent.UnderlyingDB().Session(&gorm.Session{NewDB: true}).Table("torrents").
			Where(bookPolicy.TorrentCondition("torrents")).Where("info_hash IN ?", [][]byte{hBook.Bytes(), hBookNonEn.Bytes()}).
			Pluck("info_hash", &got).Error)
		require.ElementsMatch(t, tc.want, got, "audio required=%v", tc.audio)
	}

	// P0-1: Even when RequiredProcessor == "", public queries MUST NOT expose member_only hashes!
	noProcPol, err := serving.NewPolicy(serving.Config{}, []string{"syntheticadult"}, []string{"mkv"})
	require.NoError(t, err)
	noProcConsumer := search.New(search.Params{
		Query:         lazy.New(func() (*dao.Query, error) { return q, nil }),
		ServingPolicy: noProcPol,
	}).ServingSearch
	noProcSearch, err := noProcConsumer.Get()
	require.NoError(t, err)
	noProcRes, err := noProcSearch.Torrents(ctx)
	require.NoError(t, err)
	noProcHashes := make([]string, 0, len(noProcRes.Items))
	for _, it := range noProcRes.Items {
		noProcHashes = append(noProcHashes, it.InfoHash.String())
	}
	require.NotContains(t, noProcHashes, hROM.String(), "RequiredProcessor=='' must still hide member_only game_rom")
	require.NotContains(t, noProcHashes, hPC.String(), "RequiredProcessor=='' must still hide member_only game_pc")

	// Torznab public API key MUST NOT see game_rom or game_pc, and must emit Vary: X-Api-Key!
	tzPub := doReq(http.MethodGet, "/torznab/api?t=search&apikey="+publicTorznabKey, "", "", "")
	require.Equal(t, 200, tzPub.Code)
	require.Contains(t, tzPub.Header().Values("Vary"), "X-Api-Key")
	require.Contains(t, tzPub.Body.String(), hMovie.String())
	require.Contains(t, tzPub.Body.String(), hBook.String())
	require.NotContains(t, tzPub.Body.String(), hROM.String())
	require.NotContains(t, tzPub.Body.String(), hPC.String())

	// Public hash check MUST NEVER report member_only hashes as eligible.
	pubCheck := doReq(http.MethodPost, "/internal/name-policy/check-public", `{"infoHashes":["`+hMovie.String()+`","`+hBook.String()+`","`+hROM.String()+`","`+hPC.String()+`"]}`, "Bearer "+internalToken, "")
	require.Equal(t, 200, pubCheck.Code)
	var pubGrants struct{ Results []struct{ Eligible bool } }
	require.NoError(t, json.Unmarshal(pubCheck.Body.Bytes(), &pubGrants))
	require.Len(t, pubGrants.Results, 4)
	require.True(t, pubGrants.Results[0].Eligible)
	require.True(t, pubGrants.Results[1].Eligible)
	require.False(t, pubGrants.Results[2].Eligible)
	require.False(t, pubGrants.Results[3].Eligible)

	// 2. Verified member callers see all 4 releases across GraphQL, REST v1/v2, and Torznab.
	memHashes := gqlHashes("Bearer "+memberToken, "")
	require.ElementsMatch(t, []string{hMovie.String(), hBook.String(), hROM.String(), hPC.String()}, memHashes)
	memHashesHdr := gqlHashes("", memberToken)
	require.ElementsMatch(t, []string{hMovie.String(), hBook.String(), hROM.String(), hPC.String()}, memHashesHdr)

	restMem := doReq(http.MethodGet, "/api/v1/torrents/"+hPC.String(), "", "Bearer "+memberToken, "")
	require.Equal(t, 200, restMem.Code)
	require.Equal(t, "private, no-store", restMem.Header().Get("Cache-Control"))
	require.Equal(t, 200, doReq(http.MethodGet, "/api/v2/torrents/"+hROM.String(), "", "Bearer "+memberToken, "").Code)

	tzMem := doReq(http.MethodGet, "/torznab/api?t=search&apikey="+memberTorznabKey, "", "", "")
	require.Equal(t, 200, tzMem.Code)
	require.Equal(t, "private, no-store", tzMem.Header().Get("Cache-Control"))
	require.Contains(t, tzMem.Body.String(), hROM.String())
	require.Contains(t, tzMem.Body.String(), hPC.String())

	// 3. Live origin_pins 24h window & instant revocation + kill switch tests!
	exec(`UPDATE origin_pins SET first_seen_utc = now() - interval '12 hours' WHERE id = $1`, pinID)
	require.NotContains(t, gqlHashes("Bearer "+memberToken, ""), hPC.String(), "pin younger than 24h must be hidden")

	exec(`UPDATE origin_pins SET first_seen_utc = now() - interval '48 hours' WHERE id = $1`, pinID)
	require.Contains(t, gqlHashes("Bearer "+memberToken, ""), hPC.String())

	exec(`DELETE FROM dhtms_outbox`)
	exec(`UPDATE origin_pins SET status = 'revoked' WHERE id = $1`, pinID)
	require.NotContains(t, gqlHashes("Bearer "+memberToken, ""), hPC.String(), "revoked pin must immediately hide game_pc")
	require.Equal(t, 404, doReq(http.MethodGet, "/api/v1/torrents/"+hPC.String(), "", "Bearer "+memberToken, "").Code)
	var outboxHits int
	require.NoError(t, p.QueryRow(ctx, `SELECT count(*) FROM dhtms_outbox WHERE op='policy' AND info_hash=$1`, hPC.Bytes()).Scan(&outboxHits))
	require.GreaterOrEqual(t, outboxHits, 1, "revoking origin_pin must emit dhtms_outbox policy event")

	exec(`UPDATE origin_pins SET status = 'active', origin_enabled = false WHERE id = $1`, pinID)
	require.NotContains(t, gqlHashes("Bearer "+memberToken, ""), hPC.String(), "tripping whole-origin kill switch must immediately hide game_pc")

	// 4. Cross-type relabelling lock (P2-4): re-sync source_revision to isolate lockContentType!
	// First: adding a second mismatched torrent_contents row at the exact same source_revision MUST hide hBook.
	exec(`INSERT INTO torrent_contents(info_hash,content_type,size,published_at,created_at,updated_at) VALUES($1,'movie',4096,now(),now(),now())`, hBook.Bytes())
	exec(`UPDATE processor_publication_reviews r SET source_revision = s.revision FROM processor_publication_sources s WHERE r.info_hash = $1 AND s.info_hash = r.info_hash`, hBook.Bytes())
	require.NotContains(t, gqlHashes("Bearer "+memberToken, ""), hBook.String(), "adding mismatched second content_type row must hide approved book even at current source_revision")

	// Second: single row relabelled to 'movie' at current source_revision MUST remain hidden.
	exec(`DELETE FROM torrent_contents WHERE info_hash = $1 AND content_type = 'ebook'`, hBook.Bytes())
	exec(`UPDATE processor_publication_reviews r SET source_revision = s.revision FROM processor_publication_sources s WHERE r.info_hash = $1 AND s.info_hash = r.info_hash`, hBook.Bytes())
	require.NotContains(t, gqlHashes("Bearer "+memberToken, ""), hBook.String(), "cross-type relabelled book must be hidden even at current source_revision")
}
