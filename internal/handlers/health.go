// Package handlers contains HTTP handler functions for the API.
//
// Go Pattern: Handlers in Gin receive a *gin.Context which provides:
// - Request data (params, query, body, headers)
// - Response methods (JSON, String, Status)
// - Middleware data (c.Get/c.Set)
//
// Unlike Ruby controllers, Go handlers are plain functions — no class inheritance.
// We group related handlers into a struct (Handler) that holds shared dependencies.
package handlers

import (
	"context"
	emailservice "github.com/Shimizu-Technology/media-tools-api/internal/services/email"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	accountservice "github.com/Shimizu-Technology/media-tools-api/internal/services/account"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/diagnostics"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/storage"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/transcriptformat"
	webhookservice "github.com/Shimizu-Technology/media-tools-api/internal/services/webhook"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/worker"
)

type readinessChecker interface {
	HealthCheck(context.Context) error
}

// Handlers commit jobs with their resources. They can wake workers, but
// cannot enqueue a second job after a concurrent Stop or Delete.
type handlerWorkers interface {
	Wake()
	QueueSize() int
	WorkerCount() int
	AudioTimingTracker() *diagnostics.AudioTimingTracker
	RunBackfill(context.Context, string, string, bool) (database.BackfillResult, error)
	NotifyWebhook(string, *string, *string, any)
}

// Handler holds shared dependencies for all HTTP handlers.
// Go Pattern: Dependency injection via struct fields. Instead of global
// variables or service locators, we pass dependencies explicitly.
// This makes testing easy — just create a Handler with mock dependencies.
type Handler struct {
	WebAppOrigin           string // Configured web app origin for links in downloaded documents.
	MonthlyMinutes         int
	MonthlyAIRequests      int
	OwnerUserID            string
	Email                  *emailservice.Service
	Pwned                  *accountservice.PwnedChecker
	PublicSignupEnabled    bool
	lastAuthPurge          atomic.Int64
	DB                     *database.DB
	Worker                 handlerWorkers
	AudioTranscriber       *audio.Transcriber              // MTA-16: Whisper API transcriber
	AudioStorage           *storage.S3                     // Raw audio storage + playback URLs
	AudioTimings           *diagnostics.AudioTimingTracker // Bounded server timing diagnostics
	WebhookService         *webhookservice.Service         // MTA-18: Webhook notifications
	TranscriptFormatter    *transcriptformat.Formatter
	Summarizer             *summary.Service               // MTA-22: AI summary service
	ProviderGuard          *providerguard.Guard           // Pauses providers that are out of credits
	JWTSecret              string                         // MTA-20: JWT signing secret
	AdminAPIKey            string                         // Admin key for protected bootstrap operations
	OwnerAPIKeyID          string                         // Optional owner key ID override
	OwnerAPIKeyPrefix      string                         // Optional owner key prefix override
	YtDlpCookiesConfigured bool                           // True when yt-dlp cookies are configured
	Passkeys               *webauthn.WebAuthn             // Enabled only behind the first-party auth flag
	Passwords              *accountservice.PasswordHasher // Enabled only behind the first-party password flag
	PasswordAuthEnabled    bool                           // Public capability used by clients during staged rollout
	// Version is the build identifier reported by health endpoints.
	Version          string
	readinessChecker readinessChecker
}

// NewHandler creates a new handler with all dependencies.
func NewHandler(db *database.DB, wp *worker.Pool, at *audio.Transcriber, as *storage.S3, ws *webhookservice.Service, sum *summary.Service, jwtSecret, adminAPIKey, ownerKeyID, ownerKeyPrefix string, ytDlpCookiesConfigured bool) *Handler {
	h := &Handler{
		DB:                     db,
		AudioTranscriber:       at,
		AudioStorage:           as,
		WebhookService:         ws,
		Summarizer:             sum,
		JWTSecret:              jwtSecret,
		AdminAPIKey:            adminAPIKey,
		OwnerAPIKeyID:          ownerKeyID,
		OwnerAPIKeyPrefix:      ownerKeyPrefix,
		YtDlpCookiesConfigured: ytDlpCookiesConfigured,
		readinessChecker:       db,
	}
	if wp != nil {
		h.Worker = wp
	}
	return h
}

// HealthCheck is a process-only liveness probe. It deliberately avoids the
// database so infrastructure probes do not prevent Neon from scaling to zero.
// GET /api/v1/health
func (h *Handler) HealthCheck(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, h.healthResponse("ok", "unchecked"))
}

// ReadinessCheck verifies that the API can reach its database. It is intended
// for explicit diagnostics, not high-frequency infrastructure polling.
// GET /api/v1/ready
func (h *Handler) ReadinessCheck(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if h.readinessChecker == nil {
		c.JSON(http.StatusServiceUnavailable, h.healthResponse("unhealthy", "unhealthy"))
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
	defer cancel()
	if err := h.readinessChecker.HealthCheck(ctx); err != nil {
		c.JSON(http.StatusServiceUnavailable, h.healthResponse("unhealthy", "unhealthy"))
		return
	}

	c.JSON(http.StatusOK, h.healthResponse("ok", "healthy"))
}

func (h *Handler) healthResponse(status, databaseStatus string) models.HealthResponse {
	workers := 0
	if h.Worker != nil {
		workers = h.Worker.WorkerCount()
	}
	version := h.Version
	if version == "" {
		version = "dev"
	}
	return models.HealthResponse{
		Status:                 status,
		Version:                version,
		Database:               databaseStatus,
		Workers:                workers,
		YtDlpCookiesConfigured: h.YtDlpCookiesConfigured,
		PasswordAuthEnabled:    h.PasswordAuthEnabled,
		SignupEnabled:          h.PublicSignupEnabled,
		AuthCapabilities:       map[string]bool{"email_codes": h.PasswordAuthEnabled && h.Email != nil, "password_reset": h.PasswordAuthEnabled && h.Email != nil, "optional_passkeys": h.PasswordAuthEnabled && h.Email != nil},
	}
}
