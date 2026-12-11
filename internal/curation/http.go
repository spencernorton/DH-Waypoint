package curation

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/spencernorton/DH-Waypoint/internal/httpserver"
)

// HTTPHandler exposes the admin-scoped curation tuning, preview, and reversible
// sweep endpoints under /api/curation/v1. Authentication and admin scope
// enforcement are provided by httpserver.ScopedAPIKeyAuth.
type HTTPHandler struct {
	store *Store
}

// NewHTTPHandler constructs the curation HTTP option.
func NewHTTPHandler(store *Store) *HTTPHandler {
	return &HTTPHandler{store: store}
}

// Key identifies this HTTP option (see httpserver.Options config).
func (h *HTTPHandler) Key() string { return "curation" }

// Apply mounts the curation endpoints on e.
func (h *HTTPHandler) Apply(e *gin.Engine) error {
	g := e.Group("/api/curation/v1", httpserver.QueryBudget(60*time.Second))
	g.GET("/policy", h.handleGetPolicy)
	g.PUT("/policy", h.handlePutPolicy)
	g.POST("/preview", h.handlePreview)
	g.POST("/sweep", h.handleSweep)
	return nil
}

type policyResponse struct {
	Policy       Policy           `json:"policy"`
	Defaults     Policy           `json:"defaults"`
	Source       string           `json:"source"`
	UpdatedAt    *time.Time       `json:"updated_at,omitempty"`
	ActiveHolds  int64            `json:"active_holds"`
	HoldsByReason map[string]int64 `json:"holds_by_reason"`
}

func (h *HTTPHandler) handleGetPolicy(c *gin.Context) {
	snap := h.store.Snapshot()
	holds, total, err := h.store.ActiveCurationHolds(c.Request.Context())
	if err != nil {
		// Return the active policy even if hold summary temporarily fails.
		holds = map[string]int64{}
		total = 0
	}
	c.JSON(http.StatusOK, policyResponse{
		Policy:        snap.Policy,
		Defaults:      DefaultPolicy(),
		Source:        snap.Source,
		UpdatedAt:     snap.UpdatedAt,
		ActiveHolds:   total,
		HoldsByReason: holds,
	})
}

func (h *HTTPHandler) handlePutPolicy(c *gin.Context) {
	var body struct {
		Policy *Policy `json:"policy"`
		// Also accept a flat Policy JSON body directly for ergonomics.
		PolicyInline *Policy `json:"-"`
	}
	raw, err := c.GetRawData()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read request body"})
		return
	}
	var candidate Policy
	if err := decodePolicyPayload(raw, &body.Policy, &candidate); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.Policy != nil {
		candidate = *body.Policy
	}

	snap, err := h.store.Save(c.Request.Context(), candidate)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	holds, total, _ := h.store.ActiveCurationHolds(c.Request.Context())
	c.JSON(http.StatusOK, policyResponse{
		Policy:        snap.Policy,
		Defaults:      DefaultPolicy(),
		Source:        snap.Source,
		UpdatedAt:     snap.UpdatedAt,
		ActiveHolds:   total,
		HoldsByReason: holds,
	})
}

func (h *HTTPHandler) handlePreview(c *gin.Context) {
	var req PreviewRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid preview request: " + err.Error()})
		return
	}
	res, err := h.store.Preview(c.Request.Context(), req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, res)
}

func (h *HTTPHandler) handleSweep(c *gin.Context) {
	var req SweepRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sweep request: " + err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 55*time.Second)
	defer cancel()
	res, err := h.store.Sweep(ctx, req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, res)
}
