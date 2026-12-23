package serving

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAudienceContextAndMemberTokenHelpers(t *testing.T) {
	require.Equal(t, AudiencePublic, CallerAudienceFromContext(nil))
	require.Equal(t, AudiencePublic, CallerAudienceFromContext(context.Background()))
	require.Equal(t, AudiencePublic, CallerAudienceFromContext(WithCallerAudience(context.Background(), Audience("bogus"))))
	require.Equal(t, AudienceMemberOnly, CallerAudienceFromContext(WithCallerAudience(context.Background(), AudienceMemberOnly)))

	require.False(t, MatchMemberToken("", ""))
	require.False(t, MatchMemberToken("", "anything"))
	require.False(t, MatchMemberToken("secret-member-tok", ""))
	require.False(t, MatchMemberToken("secret-member-tok", "wrong-tok"))
	require.True(t, MatchMemberToken("secret-member-tok", "secret-member-tok"))

	reqBearer := httptest.NewRequest(http.MethodGet, "/api/v1/search?member=true", nil)
	reqBearer.Header.Set("Authorization", "Bearer my-token-123")
	require.Equal(t, "my-token-123", ExtractMemberTokenFromHTTP(reqBearer))

	reqHeader := httptest.NewRequest(http.MethodGet, "/api/v1/search", nil)
	reqHeader.Header.Set(HeaderMemberToken, "hdr-token-456")
	require.Equal(t, "hdr-token-456", ExtractMemberTokenFromHTTP(reqHeader))

	reqAnon := httptest.NewRequest(http.MethodGet, "/api/v1/search?token=should_ignore_query", nil)
	require.Empty(t, ExtractMemberTokenFromHTTP(reqAnon))
}

func TestPolicyAudienceSQLAndFingerprintIsolation(t *testing.T) {
	cur := strings.Repeat("a", 64)
	p1, err := NewPolicy(Config{
		RequiredProcessor:               "synthetic-proc",
		RequiredProcessorArtifactDigest: cur,
		MemberAuthToken:                 "member-token-one",
		RequireBookEnglishText:          true,
		GamePCMinPinAgeHours:            48,
	}, []string{"siterip"}, []string{"mkv"})
	require.NoError(t, err)
	require.True(t, p1.AllowsMemberToken("member-token-one"))
	require.False(t, p1.AllowsMemberToken("member-token-two"))
	require.True(t, p1.RequiresBookEnglishText())

	// Rotating MemberAuthToken must NOT alter the public DH-TMS Policy Fingerprint.
	p2, err := NewPolicy(Config{
		RequiredProcessor:               "synthetic-proc",
		RequiredProcessorArtifactDigest: cur,
		MemberAuthToken:                 "member-token-rotated",
		RequireBookEnglishText:          true,
		GamePCMinPinAgeHours:            48,
	}, []string{"siterip"}, []string{"mkv"})
	require.NoError(t, err)
	require.Equal(t, p1.Fingerprint(), p2.Fingerprint())

	pubExpr := p1.TorrentCondition("torrents")
	require.Contains(t, pubExpr.SQL, "review.audience = 'public'")
	require.Contains(t, pubExpr.SQL, "review.release_text_lang_v1 = 'english'")
	require.Contains(t, pubExpr.SQL, "FROM origin_pins op")
	require.Contains(t, pubExpr.SQL, "interval '48 hours'")
	require.NotContains(t, pubExpr.SQL, "review.audience IN ('public','member_only')")

	memCtx := WithCallerAudience(context.Background(), AudienceMemberOnly)
	memExpr := p1.TorrentConditionForContext(memCtx, "torrents")
	require.Contains(t, memExpr.SQL, "review.audience IN ('public','member_only')")
	require.Contains(t, memExpr.SQL, "FROM origin_pins op")

	// Default TorrentConditionForContext with empty context fails closed to public.
	anonExpr := p1.TorrentConditionForContext(context.Background(), "torrents")
	require.Contains(t, anonExpr.SQL, "review.audience = 'public'")

	// Invalid configs rejected fail-closed (including setting member/book/game_pc gates without RequiredProcessor).
	for _, broken := range []Config{
		{GamePCMinPinAgeHours: -1},
		{GamePCMinPinAgeHours: 999},
		{MemberAuthToken: "member-tok"},
		{RequireBookEnglishText: true},
		{GamePCMinPinAgeHours: 24},
	} {
		_, err = NewPolicy(broken, []string{"siterip"}, []string{"mkv"})
		require.Error(t, err)
	}

	// Defense-in-depth: even with RequiredProcessor == "", BaseCondition and
	// TorrentCondition exclude member_only reviews for public callers!
	pNoProc, err := NewPolicy(Config{}, []string{"siterip"}, []string{"mkv"})
	require.NoError(t, err)
	require.Contains(t, pNoProc.BaseCondition("torrents").SQL, "serving_aud.audience = 'member_only'")
	require.Contains(t, pNoProc.TorrentCondition("torrents").SQL, "serving_aud.audience = 'member_only'")
	require.NotContains(t, pNoProc.BaseConditionForAudience("torrents", AudienceMemberOnly).SQL, "serving_aud.audience = 'member_only'")

	// P0-2 / Stage 7 P0-3: SQL gate joins torrents op_t and binds origin_pins to
	// review.info_hash + hybrid info_hash_v2 (both exact hash and torrent-bound match_digest).
	require.Contains(t, pubExpr.SQL, "JOIN torrents op_t ON op_t.info_hash = review.info_hash")
	require.Contains(t, pubExpr.SQL, "op.info_hash_v1 = review.info_hash OR op.info_hash_v2 = review.info_hash")
	require.Contains(t, pubExpr.SQL, "op.info_hash_v2 = op_t.info_hash_v2")
	require.Contains(t, pubExpr.SQL, "'bound-sha256:'")
	require.Contains(t, pubExpr.SQL, "op.pieces_digest IS NOT NULL")
	require.Contains(t, pubExpr.SQL, "jsonb_typeof(op.v2_file_roots) = 'object'")
}
