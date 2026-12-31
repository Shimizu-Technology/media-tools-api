package handlers

import (
	"context"
	"log"
	"net/http"
	"strings"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/middleware"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/gin-gonic/gin"
)

func usageAccount(c *gin.Context) string {
	if user := middleware.GetUser(c); user != nil {
		return user.ID
	}
	if key := middleware.GetAPIKey(c); key != nil && key.UserID != nil {
		return *key.UserID
	}
	return ""
}
func (h *Handler) ensureUsage(c *gin.Context, userID string) bool {
	if err := h.DB.EnsureUsagePolicy(c.Request.Context(), userID, h.MonthlyMinutes, h.MonthlyAIRequests, h.OwnerUserID, h.OwnerAPIKeyID); err != nil {
		log.Printf("usage policy check failed: %v", err)
		authError(c, 503, "usage_unavailable", "Could not check account usage; retry")
		c.Abort()
		return false
	}
	return true
}
func (h *Handler) GetUsage(c *gin.Context) {
	userID := usageAccount(c)
	if userID == "" {
		authError(c, 401, "unauthorized", "Sign in to see account usage")
		return
	}
	if !h.ensureUsage(c, userID) {
		return
	}
	usage, err := h.DB.AccountUsage(c.Request.Context(), userID)
	if err != nil {
		log.Printf("usage lookup failed: %v", err)
		authError(c, 503, "usage_unavailable", "Could not check account usage; retry")
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, usage)
}

// UsageGuard checks before accepting work. Database admission triggers reserve
// one minute per new resource in the creation transaction, closing the race
// between simultaneous API processes. Workers replace it with actual duration
// before speech dispatch. Text handlers check their route before usage.
func (h *Handler) UsageGuard() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method != "POST" {
			c.Next()
			return
		}
		route := c.FullPath()
		transcription := route == "/api/v1/transcripts" || route == "/api/v1/transcripts/batch" || route == "/api/v1/audio/transcribe" || route == "/api/v1/audio/uploads/presign" || route == "/api/v1/audio/uploads/complete" || strings.HasSuffix(route, "/retry")
		switch route {
		case "/api/v1/audio/transcribe", "/api/v1/audio/uploads/presign", "/api/v1/audio/transcriptions/:id/retry":
			if writeModelUnavailable(c, h.AudioTranscriber.CheckAvailability()) {
				c.Abort()
				return
			}
		}
		// Preserve the monthly cap response even for an incomplete request.
		// The queue transaction checks it again under lock before returning 202.
		if route == "/api/v1/summaries" || strings.HasSuffix(route, "/summarize") ||
			strings.HasSuffix(route, "/chat") || strings.HasSuffix(route, "/messages") {
			if !h.allowQueuedAI(c) {
				c.Abort()
				return
			}
		}
		userID := usageAccount(c)
		if userID == "" || !transcription {
			c.Next()
			return
		}
		if !h.ensureUsage(c, userID) {
			return
		}
		usage, err := h.DB.AccountUsage(c.Request.Context(), userID)
		if err != nil {
			log.Printf("usage lookup failed: %v", err)
			authError(c, 503, "usage_unavailable", "Could not check account usage; retry")
			c.Abort()
			return
		}
		if usage.Exempt {
			c.Next()
			return
		}
		atomicAdmission := route == "/api/v1/transcripts" || route == "/api/v1/transcripts/batch" || route == "/api/v1/audio/uploads/complete"
		if transcription && !atomicAdmission && usage.TranscriptionSeconds+60 > usage.TranscriptionLimitSeconds {
			authError(c, 402, "monthly_transcription_cap", "Monthly transcription limit reached; try again next month")
			c.Abort()
			return
		}
		c.Next()
	}
}

// allowQueuedAI is a read-only early check. It cannot reserve a slot.
func (h *Handler) allowQueuedAI(c *gin.Context) bool {
	account := usageAccount(c)
	if account == "" {
		return true
	}
	if !h.ensureUsage(c, account) {
		return false
	}
	usage, err := h.DB.AccountUsage(c.Request.Context(), account)
	if err != nil {
		log.Printf("AI usage lookup failed: %v", err)
		authError(c, http.StatusServiceUnavailable, "usage_unavailable", "Could not check account usage. Try again.")
		return false
	}
	if !usage.Exempt && usage.AIRequests >= usage.AIRequestLimit {
		writeAIUsageCap(c, database.ErrMonthlyUsageCap)
		return false
	}
	return true
}

func writeAIUsageCap(c *gin.Context, err error) bool {
	if !database.IsUsageCap(err) {
		return false
	}
	authError(c, http.StatusPaymentRequired, "monthly_ai_cap", "Monthly summary and chat limit reached. Try again next month.")
	return true
}

// chatDispatch applies the same limit as queued work, immediately before the
// first permitted provider request. An unavailable route never spends a unit.
func (h *Handler) chatDispatch(c *gin.Context) context.Context {
	ctx := c.Request.Context()
	account := usageAccount(c)
	if account == "" {
		return ctx
	}
	return modelpolicy.WithReservation(ctx, func(ctx context.Context) error {
		_, err := h.DB.ReserveAIRequest(ctx, account)
		return err
	})
}

// quotaCreationError converts the database's atomic admission rejection to the
// same public 402 contract as the early guard. Other database errors remain the
// responsibility of the existing handler.
func quotaCreationError(c *gin.Context, err error) bool {
	if !database.IsUsageCap(err) {
		return false
	}
	authError(c, 402, "monthly_transcription_cap", "Monthly transcription limit reached; try again next month")
	return true
}
