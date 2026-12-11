package curation

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/spencernorton/DH-Waypoint/internal/httpserver"
	"github.com/stretchr/testify/require"
)

func TestHTTPPolicyGetPutAndScopeAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewStore(nil, nil, nil)
	handler := NewHTTPHandler(store)

	scoped, err := httpserver.ParseScopedAPIKeys("reader:read:tok-read,searcher:search:tok-search,admin1:admin:tok-admin")
	require.NoError(t, err)

	engine := gin.New()
	engine.Use(httpserver.ScopedAPIKeyAuth("", scoped))
	require.NoError(t, handler.Apply(engine))

	// Unauthenticated -> 401
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/curation/v1/policy", nil)
	engine.ServeHTTP(w, req)
	require.Equal(t, http.StatusUnauthorized, w.Code)

	// Read-scoped key -> 403
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/curation/v1/policy", nil)
	req.Header.Set("X-API-Key", "tok-read")
	engine.ServeHTTP(w, req)
	require.Equal(t, http.StatusForbidden, w.Code)

	// Admin-scoped key -> 200 GET policy
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/curation/v1/policy", nil)
	req.Header.Set("X-API-Key", "tok-admin")
	engine.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	var got policyResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.True(t, got.Policy.Enabled)
	require.Equal(t, ForeignPolicyRequireDubEvidence, got.Policy.ForeignPolicy)

	// Admin-scoped PUT updates active policy in memory immediately
	updated := got.Policy
	updated.ForeignPolicy = ForeignPolicyEnglishOriginalOnly
	updated.BlockedTMDBIDs = []string{"movie:709352"}
	body, err := json.Marshal(map[string]any{"policy": updated})
	require.NoError(t, err)

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/curation/v1/policy", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", "tok-admin")
	engine.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	require.Equal(t, ForeignPolicyEnglishOriginalOnly, store.Current().Policy.ForeignPolicy)
	require.Equal(t, []string{"movie:709352"}, store.Current().Policy.BlockedTMDBIDs)

	// Invalid regex -> 400 and does NOT overwrite active policy
	bad := updated
	bad.SoftcoreTitlePatterns = []string{"(broken"}
	badBody, _ := json.Marshal(bad)
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/curation/v1/policy", bytes.NewReader(badBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", "tok-admin")
	engine.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Equal(t, ForeignPolicyEnglishOriginalOnly, store.Current().Policy.ForeignPolicy)
}
