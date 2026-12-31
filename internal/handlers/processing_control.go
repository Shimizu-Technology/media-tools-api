package handlers

import (
	"database/sql"
	"errors"
	"log"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

// A failed transaction can leave the job running. Only report a missing
// item when the actor cannot address it or the ownership lookup found none.
func processingControlError(c *gin.Context, err error, missing string) {
	if errors.Is(err, sql.ErrNoRows) || !getActorOwnership(c).IsAuthenticated() || uuid.Validate(c.Param("id")) != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error: "not_found", Message: missing, Code: http.StatusNotFound,
		})
		return
	}
	log.Printf("Could not confirm processing control on %s: %v", c.FullPath(), err)
	c.Header("Retry-After", "1")
	c.JSON(http.StatusServiceUnavailable, models.ErrorResponse{
		Error:   "processing_control_unavailable",
		Message: "We couldn't confirm the change. Processing may still be running. Please retry.",
		Code:    http.StatusServiceUnavailable,
	})
}
