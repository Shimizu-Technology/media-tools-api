package handlers

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/diagnostics"
)

const defaultOpsTimingsLimit = 50

func (h *Handler) audioTimingTracker() *diagnostics.AudioTimingTracker {
	if h == nil {
		return nil
	}
	if h.AudioTimings != nil {
		return h.AudioTimings
	}
	if h.Worker != nil {
		return h.Worker.AudioTimingTracker()
	}
	return nil
}

// GetAudioOpsTimings returns bounded, short-lived, privacy-safe server timing
// diagnostics across recent audio recordings.
// GET /api/v1/ops/audio/timings
func (h *Handler) GetAudioOpsTimings(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !h.isOwnerRequest(c) {
		c.JSON(http.StatusForbidden, models.ErrorResponse{
			Error:   "forbidden",
			Message: "Owner key required for ops timing diagnostics",
			Code:    http.StatusForbidden,
		})
		return
	}

	var query struct {
		Limit string `form:"limit"`
	}
	err := c.ShouldBindQuery(&query)
	limit := defaultOpsTimingsLimit
	if raw := strings.TrimSpace(query.Limit); err == nil && raw != "" {
		limit, err = strconv.Atoi(raw)
	}
	if err != nil || limit < 1 {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_limit",
			Message: "limit must be a positive integer",
			Code:    http.StatusBadRequest,
		})
		return
	}
	limit = min(limit, diagnostics.DefaultMaxEntries)

	tracker := h.audioTimingTracker()
	c.JSON(http.StatusOK, tracker.Report(limit))
}

// GetAudioOpsTimingByID returns the bounded server timing trace for a single
// opaque recording ID or trace ID.
// GET /api/v1/ops/audio/timings/:id
func (h *Handler) GetAudioOpsTimingByID(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !h.isOwnerRequest(c) {
		c.JSON(http.StatusForbidden, models.ErrorResponse{
			Error:   "forbidden",
			Message: "Owner key required for ops timing diagnostics",
			Code:    http.StatusForbidden,
		})
		return
	}

	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_id",
			Message: "Timing lookup ID is required",
			Code:    http.StatusBadRequest,
		})
		return
	}

	trace, ok := h.audioTimingTracker().Get(id)
	if !ok {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error:   "not_found",
			Message: "Audio timing trace not found or expired",
			Code:    http.StatusNotFound,
		})
		return
	}

	c.JSON(http.StatusOK, trace)
}
