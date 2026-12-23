package serving

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"
)

// Audience controls server-side consumer visibility scope.
// Anonymous and standard public callers ALWAYS receive AudiencePublic.
// Member-scoped records (such as game_rom and origin-pinned game_pc releases)
// are strictly invisible unless the server itself verified a member credential
// at the request boundary.
type Audience string

const (
	AudiencePublic     Audience = "public"
	AudienceMemberOnly Audience = "member_only"
)

// HeaderMemberToken is an optional HTTP header carrying a server-verified
// member token (in addition to standard Authorization: Bearer <token>).
const HeaderMemberToken = "X-Member-Token"

type callerAudienceContextKey struct{}

// NormalizeAudience fails closed to AudiencePublic for any unrecognized value.
func NormalizeAudience(a Audience) Audience {
	if a == AudienceMemberOnly {
		return AudienceMemberOnly
	}
	return AudiencePublic
}

// WithCallerAudience binds a server-verified caller audience onto ctx.
// Callers must ONLY pass AudienceMemberOnly after verifying a server-side
// credential (never from untrusted query parameters or client headers).
func WithCallerAudience(ctx context.Context, audience Audience) context.Context {
	return context.WithValue(ctx, callerAudienceContextKey{}, NormalizeAudience(audience))
}

// CallerAudienceFromContext returns the caller's server-verified audience,
// failing closed to AudiencePublic when unset or invalid.
func CallerAudienceFromContext(ctx context.Context) Audience {
	if ctx == nil {
		return AudiencePublic
	}
	if v, ok := ctx.Value(callerAudienceContextKey{}).(Audience); ok {
		return NormalizeAudience(v)
	}
	return AudiencePublic
}

// MatchMemberToken performs a constant-time comparison against a configured
// server-side member token. Empty configured or presented tokens NEVER match.
func MatchMemberToken(configured, presented string) bool {
	if configured == "" || presented == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(configured), []byte(presented)) == 1
}

// ExtractMemberTokenFromHTTP extracts a bearer token from Authorization or
// X-Member-Token headers without trusting query parameters.
func ExtractMemberTokenFromHTTP(r *http.Request) string {
	if r == nil {
		return ""
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
			return strings.TrimSpace(auth[7:])
		}
	}
	return strings.TrimSpace(r.Header.Get(HeaderMemberToken))
}
