package handlers

import (
	"errors"
	"log"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/Shimizu-Technology/media-tools-api/internal/middleware"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
)

// GetProviderStatus tells the owner which AI providers are out of credits.
// GET /api/v1/ops/providers
func (h *Handler) GetProviderStatus(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !h.requireProviderOwner(c) {
		return
	}
	statuses, err := h.ProviderGuard.Statuses(c.Request.Context())
	if err != nil {
		writeProviderStatusError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"providers": statuses})
}

// ResumeProvider lets the next real request test a paused provider.
// POST /api/v1/ops/providers/:provider/resume
func (h *Handler) ResumeProvider(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !h.requireProviderOwner(c) {
		return
	}
	status, err := h.ProviderGuard.Resume(c.Request.Context(), providerguard.Provider(c.Param("provider")))
	if err != nil {
		writeProviderStatusError(c, err)
		return
	}
	c.JSON(http.StatusOK, status)
}

func (h *Handler) requireProviderOwner(c *gin.Context) bool {
	// Exact key ID only. Key prefixes are not unique, so a matching one must not
	// reveal or change account-wide state.
	if middleware.IsOwnerAPIKey(middleware.GetAPIKey(c), h.OwnerAPIKeyID, "") {
		return true
	}
	c.JSON(http.StatusForbidden, models.ErrorResponse{
		Error:   "forbidden",
		Message: "Owner key required for provider status",
		Code:    http.StatusForbidden,
	})
	return false
}

func writeProviderStatusError(c *gin.Context, err error) {
	if errors.Is(err, providerguard.ErrNotConfigured) {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error: "not_found", Message: "No such provider is configured", Code: http.StatusNotFound,
		})
		return
	}
	log.Printf("Provider status failed: %v", err)
	c.JSON(http.StatusServiceUnavailable, models.ErrorResponse{
		Error: "provider_status_unavailable", Message: "Provider status is unavailable. Try again.", Code: http.StatusServiceUnavailable,
	})
}
