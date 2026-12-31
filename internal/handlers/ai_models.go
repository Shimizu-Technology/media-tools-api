package handlers

import (
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/Shimizu-Technology/media-tools-api/internal/middleware"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/gin-gonic/gin"
)

// Current iOS/web/CLI clients default to the server model (empty override).
// Keep the documented GPT-4o choices and the configured production defaults.
// Arbitrary CLI --model overrides are intentionally restricted for capped users.
// Every request requires zero data retention, so each model here needs a ZDR
// endpoint on OpenRouter. Without one, OpenRouter answers 404 "No endpoints found".
var publicAIModels = map[string]bool{
	"openai/gpt-4o":       true,
	"openai/gpt-4o-mini":  true,
	"openai/gpt-4.1-mini": true,
}

func (h *Handler) allowAIModel(c *gin.Context, model string) bool {
	if strings.TrimSpace(model) == "" || publicAIModels[strings.TrimSpace(model)] {
		return true
	}
	account := usageAccount(c)
	// Derive exemption from exact owner configuration, not the legacy prefix helper.
	if account != "" {
		if !h.ensureUsage(c, account) {
			return false
		}
		usage, err := h.DB.AccountUsage(c.Request.Context(), account)
		if err != nil {
			log.Printf("usage lookup failed: %v", err)
			authError(c, 503, "usage_unavailable", "Could not check account usage; retry")
			return false
		}
		if usage.Exempt {
			return true
		}
	} else if keyID := h.OwnerAPIKeyID; keyID != "" {
		// Unowned legacy keys may use only the exact configured key id.
		if key := middleware.GetAPIKey(c); key != nil && key.ID == keyID {
			return true
		}
	}
	authError(c, 400, "invalid_model", "Choose an allowed AI model or omit model to use the default")
	return false
}

func writeModelUnavailable(c *gin.Context, err error) bool {
	var unavailable *modelpolicy.Unavailable
	if !errors.As(err, &unavailable) {
		return false
	}
	if unavailable.Selection {
		authError(c, http.StatusBadRequest, "model_unavailable", unavailable.Error())
	} else {
		// Existing upload clients automatically retry 5xx responses. This
		// result requires a later explicit retry after route recovery.
		authError(c, http.StatusUnprocessableEntity, "model_unavailable", unavailable.Error())
	}
	return true
}

func (h *Handler) allowTextProcessing(c *gin.Context, model string, chat bool) bool {
	if h.Summarizer == nil {
		writeModelUnavailable(c, &modelpolicy.Unavailable{Operation: modelpolicy.Text})
		return false
	}
	check := h.Summarizer.CheckSummary
	if chat {
		check = h.Summarizer.CheckChat
	}
	return !writeModelUnavailable(c, check(model)) && h.allowAIModel(c, model)
}
