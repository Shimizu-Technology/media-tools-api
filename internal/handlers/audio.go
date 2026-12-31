// audio.go handles recording transcription HTTP endpoints (MTA-16).
//
// POST /api/v1/audio/transcribe — Upload audio or recording file for transcription
// GET  /api/v1/audio/transcriptions/:id — Get transcription result by ID
// GET  /api/v1/audio/transcriptions — List recent transcriptions
package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/middleware"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/diagnostics"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/worker"
)

const supportedTranscriptionUploadFormats = "mp3, wav, caf, m4a, mp4, mov, qta, aac, ogg, flac, webm"

// supportedTranscriptionUploadTypes maps upload extensions accepted by the app.
//
// Phase 1 Zoom support adds `.mp4` so users can upload Zoom cloud/computer
// recordings while the worker continues to normalize them into audio.
var supportedTranscriptionUploadTypes = map[string]bool{
	".mp3":  true,
	".wav":  true,
	".caf":  true,
	".m4a":  true,
	".mp4":  true,
	".mov":  true,
	".qta":  true,
	".aac":  true,
	".ogg":  true,
	".flac": true,
	".webm": true,
}

func isSupportedTranscriptionUploadExt(ext string) bool {
	return supportedTranscriptionUploadTypes[strings.ToLower(ext)]
}

func isSupportedAudioListStatus(status string) bool {
	switch status {
	case "", "active", "pending", "processing", "completed", "failed":
		return true
	default:
		return false
	}
}

func parseAudioContentType(value string) (models.AudioContentType, bool) {
	contentType := models.AudioContentType(strings.TrimSpace(value))
	if contentType == "" {
		contentType = models.ContentGeneral
	}
	return contentType, models.ValidContentTypes[contentType]
}

// maxAudioSize is the max upload size for audio and recording files.
// 2GB keeps room for very long recordings while chunking handles Whisper limits.
const maxAudioSize = 2 << 30

// Multipart framing and the content_type field sit outside the file-size cap.
// Leave room for them while still bounding the complete request body.
const maxAudioRequestSize = maxAudioSize + (1 << 20)

// A presigned URL is intentionally short-lived, but iOS may finish a background
// transfer while the app remains suspended. Keep the authenticated completion
// session long enough for the app to be relaunched and finalize that accepted
// object without uploading the recording a second time.
const audioUploadCompletionRetention = 7 * 24 * time.Hour

type AudioUploadPresignRequest struct {
	Filename    string `json:"filename" binding:"required"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
}

type AudioUploadCompleteRequest struct {
	ObjectKey    string `json:"object_key" binding:"required"`
	OriginalName string `json:"original_name" binding:"required"`
	SizeBytes    int64  `json:"size_bytes"`
	ContentType  string `json:"content_type"`
}

// TranscribeAudio handles audio/recording file upload and queues transcription job.
// POST /api/v1/audio/transcribe
//
// Accepts multipart file upload with field name "file".
// Supported formats: mp3, wav, caf, m4a, mp4, mov, qta, aac, ogg, flac, webm
//
// Returns 202 Accepted immediately with the transcription record.
// Frontend should poll GET /api/v1/audio/transcriptions/:id for completion.
// This async pattern handles long audio files without timeout issues.
func (h *Handler) TranscribeAudio(c *gin.Context) {
	if writeModelUnavailable(c, h.AudioTranscriber.CheckAvailability()) {
		return
	}

	actor := getActorWriteOwnership(c)
	if !actor.IsAuthenticated() {
		c.JSON(http.StatusUnauthorized, models.ErrorResponse{
			Error:   "unauthorized",
			Message: "Authentication required",
			Code:    http.StatusUnauthorized,
		})
		return
	}

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxAudioRequestSize)

	// Get the uploaded file
	file, header, err := c.Request.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_request",
			Message: "No file provided. Upload an audio or recording file with the field name 'file'. Max size: 2GB.",
			Code:    http.StatusBadRequest,
		})
		return
	}
	defer file.Close()

	// Check file size (25MB limit for Whisper API)
	if header.Size > maxAudioSize {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "file_too_large",
			Message: fmt.Sprintf("File size (%.1f MB) exceeds maximum (2048 MB).", float64(header.Size)/(1024*1024)),
			Code:    http.StatusBadRequest,
		})
		return
	}

	// Validate file extension
	ext := strings.ToLower(filepath.Ext(header.Filename))
	if !isSupportedTranscriptionUploadExt(ext) {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_file_type",
			Message: fmt.Sprintf("Unsupported upload format '%s'. Supported formats: %s", ext, supportedTranscriptionUploadFormats),
			Code:    http.StatusBadRequest,
		})
		return
	}
	contentType, validContentType := parseAudioContentType(c.PostForm("content_type"))
	if !validContentType {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_content_type",
			Message: "content_type must be general, phone_call, meeting, voice_memo, interview, or lecture",
			Code:    http.StatusBadRequest,
		})
		return
	}

	// Generate unique identifiers
	storedFilename := uuid.New().String() + ext

	// Save the uploaded file to a temp location for async processing
	tempDir := os.TempDir()
	tempFilePath := filepath.Join(tempDir, storedFilename)

	tempFile, err := os.Create(tempFilePath)
	if err != nil {
		log.Printf("Failed to create temp file: %v", err)
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error:   "server_error",
			Message: "Failed to process uploaded file",
			Code:    http.StatusInternalServerError,
		})
		return
	}

	if _, err := io.Copy(tempFile, file); err != nil {
		tempFile.Close()
		os.Remove(tempFilePath)
		log.Printf("Failed to save temp file: %v", err)
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error:   "server_error",
			Message: "Failed to save uploaded file",
			Code:    http.StatusInternalServerError,
		})
		return
	}
	tempFile.Close()

	audioS3Status := "not_configured"
	audioS3Key := ""
	audioS3Size := int64(0)
	if h.AudioStorage != nil && h.AudioStorage.IsConfigured() {
		audioS3Key = h.AudioStorage.BuildKey(storedFilename)
		uploadCtx, cancel := context.WithTimeout(c.Request.Context(), 90*time.Second)
		defer cancel()
		if err := h.AudioStorage.UploadFile(uploadCtx, tempFilePath, audioS3Key, header.Header.Get("Content-Type")); err != nil {
			os.Remove(tempFilePath)
			log.Printf("Failed to persist audio to S3: %v", err)
			c.JSON(http.StatusInternalServerError, models.ErrorResponse{
				Error:   "storage_error",
				Message: "Failed to persist recording before transcription",
				Code:    http.StatusInternalServerError,
			})
			return
		}
		audioS3Status = "uploaded"
		audioS3Size = header.Size
	}

	// Create a pending record in the database
	at := &models.AudioTranscription{
		Filename:           storedFilename,
		OriginalName:       header.Filename,
		Status:             "pending",
		AudioS3Key:         audioS3Key,
		AudioS3Status:      audioS3Status,
		AudioS3Size:        audioS3Size,
		ProcessingStage:    "queued",
		ProcessingProgress: 0,
		ContentType:        contentType,
		UserID:             actor.UserID,
		APIKeyID:           actor.APIKeyID,
	}

	if err := h.AudioTranscriber.CheckAvailability(); err != nil {
		_ = os.Remove(tempFilePath)
		if audioS3Key != "" {
			if deleteErr := h.AudioStorage.DeleteObject(c.Request.Context(), audioS3Key); deleteErr != nil {
				log.Printf("Failed to clean up refused recording upload: %v", deleteErr)
			}
		}
		writeModelUnavailable(c, err)
		return
	}

	// Record the start of acceptance only if the transaction succeeds.
	// A worker can claim the committed row before this handler resumes.
	timings := h.audioTimingTracker()
	acceptedAt := timings.Now()
	if err := h.DB.CreateAudioTranscriptionWithJob(c.Request.Context(), at, tempFilePath); err != nil {
		os.Remove(tempFilePath)
		if quotaCreationError(c, err) {
			return
		}
		os.Remove(tempFilePath) // Clean up temp file on error
		log.Printf("Failed to create audio transcription record: %v", err)
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error:   "database_error",
			Message: "Failed to create transcription record",
			Code:    http.StatusInternalServerError,
		})
		return
	}
	timings.RecordAccepted(at.ID, acceptedAt, diagnostics.Int64Ptr(header.Size))

	// Create the job payload
	payload := worker.AudioPayload{
		AudioID:      at.ID,
		TempFilePath: tempFilePath,
		AudioS3Key:   at.AudioS3Key,
		OriginalName: header.Filename,
	}

	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		os.Remove(tempFilePath)
		log.Printf("Failed to marshal audio payload: %v", err)
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error:   "server_error",
			Message: "Failed to queue transcription job",
			Code:    http.StatusInternalServerError,
		})
		return
	}

	job := worker.Job{
		ID:        at.ID,
		Type:      worker.JobAudioTranscription,
		Payload:   payloadJSON,
		CreatedAt: time.Now().UTC(),
	}

	if err := h.Worker.Submit(job); err != nil {
		// The transactional queue row contains the durable S3 recovery payload.
		// Submit still emits a local wake signal after this richer temporary-path
		// refresh fails, allowing a worker to claim the row after DB recovery.
		log.Printf("Audio transcription %s queued durably; payload refresh failed and recovery was signaled: %v", at.ID, err)
	}

	if at.AudioS3Key != "" {
		_ = os.Remove(tempFilePath)
	}

	log.Printf("📤 Audio transcription job queued: %s (%s, %.1f MB)",
		at.ID, "[recording]", float64(header.Size)/(1024*1024))

	middleware.SetActivityItem(c, "audio", at.ID)
	// Return 202 Accepted — frontend should poll for completion
	c.JSON(http.StatusAccepted, at)
}

// PresignAudioUpload returns a short-lived S3 URL for direct client upload.
// POST /api/v1/audio/uploads/presign
func (h *Handler) PresignAudioUpload(c *gin.Context) {
	actor := getActorWriteOwnership(c)
	if !actor.IsAuthenticated() {
		c.JSON(http.StatusUnauthorized, models.ErrorResponse{
			Error:   "unauthorized",
			Message: "Authentication required",
			Code:    http.StatusUnauthorized,
		})
		return
	}

	if writeModelUnavailable(c, h.AudioTranscriber.CheckAvailability()) {
		return
	}

	if h.AudioStorage == nil || !h.AudioStorage.IsConfigured() {
		c.JSON(http.StatusServiceUnavailable, models.ErrorResponse{
			Error:   "storage_unavailable",
			Message: "Audio storage is not configured.",
			Code:    http.StatusServiceUnavailable,
		})
		return
	}

	var req AudioUploadPresignRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_request",
			Message: "filename is required",
			Code:    http.StatusBadRequest,
		})
		return
	}
	if req.SizeBytes <= 0 || req.SizeBytes > maxAudioSize {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "file_too_large",
			Message: "size_bytes must be between 1 byte and 2GB",
			Code:    http.StatusBadRequest,
		})
		return
	}
	ext := strings.ToLower(filepath.Ext(req.Filename))
	if !isSupportedTranscriptionUploadExt(ext) {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_file_type",
			Message: fmt.Sprintf("Unsupported upload format '%s'. Supported formats: %s", ext, supportedTranscriptionUploadFormats),
			Code:    http.StatusBadRequest,
		})
		return
	}

	storedFilename := uuid.New().String() + ext
	objectKey := h.AudioStorage.BuildKey(storedFilename)
	contentType := req.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	putURL, err := h.AudioStorage.PresignedPutURL(objectKey, contentType)
	if err != nil {
		c.JSON(http.StatusBadGateway, models.ErrorResponse{
			Error:   "storage_error",
			Message: "Failed to generate upload URL",
			Code:    http.StatusBadGateway,
		})
		return
	}

	session := &models.AudioUploadSession{
		ObjectKey:    objectKey,
		OriginalName: filepath.Base(req.Filename),
		ContentType:  contentType,
		SizeBytes:    req.SizeBytes,
		UserID:       actor.UserID,
		APIKeyID:     actor.APIKeyID,
		ExpiresAt:    time.Now().UTC().Add(audioUploadCompletionRetention),
	}
	if err := h.DB.CreateAudioUploadSession(c.Request.Context(), session); err != nil {
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error:   "database_error",
			Message: "Failed to create upload session",
			Code:    http.StatusInternalServerError,
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"upload_url":            putURL,
		"object_key":            objectKey,
		"stored_name":           storedFilename,
		"upload_id":             session.ID,
		"expires_in":            "60m",
		"completion_expires_in": "7d",
	})
}

// CompleteAudioUpload creates a transcription job after direct S3 upload.
// POST /api/v1/audio/uploads/complete
func (h *Handler) CompleteAudioUpload(c *gin.Context) {
	actor := getActorOwnership(c)
	if !actor.IsAuthenticated() {
		c.JSON(http.StatusUnauthorized, models.ErrorResponse{
			Error:   "unauthorized",
			Message: "Authentication required",
			Code:    http.StatusUnauthorized,
		})
		return
	}

	if h.AudioStorage == nil || !h.AudioStorage.IsConfigured() {
		c.JSON(http.StatusServiceUnavailable, models.ErrorResponse{
			Error:   "storage_unavailable",
			Message: "Audio storage is not configured.",
			Code:    http.StatusServiceUnavailable,
		})
		return
	}

	var req AudioUploadCompleteRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_request",
			Message: "object_key and original_name are required",
			Code:    http.StatusBadRequest,
		})
		return
	}

	ext := strings.ToLower(filepath.Ext(req.OriginalName))
	if !isSupportedTranscriptionUploadExt(ext) {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_file_type",
			Message: fmt.Sprintf("Unsupported upload format '%s'. Supported formats: %s", ext, supportedTranscriptionUploadFormats),
			Code:    http.StatusBadRequest,
		})
		return
	}
	if req.SizeBytes <= 0 || req.SizeBytes > maxAudioSize {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "file_too_large",
			Message: "size_bytes must be between 1 byte and 2GB",
			Code:    http.StatusBadRequest,
		})
		return
	}
	contentType, validContentType := parseAudioContentType(req.ContentType)
	if !validContentType {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_content_type",
			Message: "content_type must be general, phone_call, meeting, voice_memo, interview, or lecture",
			Code:    http.StatusBadRequest,
		})
		return
	}

	session, err := h.DB.GetAudioUploadSessionForActor(c.Request.Context(), req.ObjectKey, actor.UserID, actor.APIKeyID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusServiceUnavailable, models.ErrorResponse{Error: "database_unavailable", Message: "Please try again shortly", Code: http.StatusServiceUnavailable})
			return
		}

		c.JSON(http.StatusForbidden, models.ErrorResponse{
			Error:   "forbidden",
			Message: "Upload session not found, expired, or not owned by you",
			Code:    http.StatusForbidden,
		})
		return
	}
	if session.OriginalName != filepath.Base(req.OriginalName) || session.SizeBytes != req.SizeBytes {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_upload_completion",
			Message: "Upload completion does not match the presigned upload session",
			Code:    http.StatusBadRequest,
		})
		return
	}
	if session.Status == "completed" {
		existing, findErr := h.DB.GetAudioTranscriptionByS3KeyForActor(
			c.Request.Context(), req.ObjectKey, actor.UserID, actor.APIKeyID,
		)
		writeCompletedAudioUploadResponse(c, existing, findErr)
		return
	}
	if writeModelUnavailable(c, h.AudioTranscriber.CheckAvailability()) {
		return
	}

	objectInfo, err := h.AudioStorage.HeadObject(c.Request.Context(), req.ObjectKey)
	if err != nil {
		c.JSON(http.StatusBadGateway, models.ErrorResponse{
			Error:   "storage_error",
			Message: "Uploaded object could not be verified",
			Code:    http.StatusBadGateway,
		})
		return
	}
	if objectInfo.Size != req.SizeBytes {
		if deleteErr := h.AudioStorage.DeleteObject(c.Request.Context(), req.ObjectKey); deleteErr != nil {
			log.Printf("⚠️  Failed to delete rejected oversized upload %s: %v", req.ObjectKey, deleteErr)
		}
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_upload_size",
			Message: "Uploaded object size does not match the presigned upload",
			Code:    http.StatusBadRequest,
		})
		return
	}

	at := &models.AudioTranscription{
		Filename:           filepath.Base(req.ObjectKey),
		OriginalName:       req.OriginalName,
		Status:             "pending",
		AudioS3Key:         req.ObjectKey,
		AudioS3Status:      "uploaded",
		AudioS3Size:        req.SizeBytes,
		ProcessingStage:    "queued",
		ProcessingProgress: 0,
		ContentType:        contentType,
		UserID:             session.UserID,
		APIKeyID:           session.APIKeyID,
	}
	if writeModelUnavailable(c, h.AudioTranscriber.CheckAvailability()) {
		return
	}

	// Record the start of acceptance only if the transaction succeeds.
	// A worker can claim the committed row before this handler resumes.
	timings := h.audioTimingTracker()
	acceptedAt := timings.Now()
	if err := h.DB.CompleteAudioUploadAndCreateTranscription(c.Request.Context(), session.ID, at); err != nil {
		if quotaCreationError(c, err) {
			return
		}
		if errors.Is(err, database.ErrAudioUploadSessionNotPending) {
			// A concurrent completion request can read the session while it is
			// still pending, then lose the conditional update after the winning
			// transaction commits. At that point the upload succeeded, so replay
			// the winner's response instead of surfacing a misleading conflict.
			existing, findErr := h.DB.GetAudioTranscriptionByS3KeyForActor(
				c.Request.Context(), req.ObjectKey, actor.UserID, actor.APIKeyID,
			)
			writeCompletedAudioUploadResponse(c, existing, findErr)
		} else {
			c.JSON(http.StatusInternalServerError, models.ErrorResponse{
				Error:   "database_error",
				Message: "Failed to create transcription record",
				Code:    http.StatusInternalServerError,
			})
		}
		return
	}
	timings.RecordAccepted(at.ID, acceptedAt, diagnostics.Int64Ptr(at.AudioS3Size))

	payload := worker.AudioPayload{
		AudioID:      at.ID,
		AudioS3Key:   req.ObjectKey,
		OriginalName: req.OriginalName,
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error:   "server_error",
			Message: "Failed to queue transcription job",
			Code:    http.StatusInternalServerError,
		})
		return
	}

	job := worker.Job{
		ID:        at.ID,
		Type:      worker.JobAudioTranscription,
		Payload:   payloadJSON,
		CreatedAt: time.Now().UTC(),
	}

	if err := h.Worker.Submit(job); err != nil {
		// Completing the upload session and inserting the audio row also commits
		// its durable job. Submit only refreshes the payload and wakes this
		// process; the trigger payload already contains the S3 recovery key.
		log.Printf("Direct audio upload %s queued durably; payload refresh failed and recovery was signaled: %v", at.ID, err)
	}

	middleware.SetActivityItem(c, "audio", at.ID)
	c.JSON(http.StatusAccepted, at)
}

// writeCompletedAudioUploadResponse keeps duplicate completion behavior the
// same whether the request observes a completed session immediately or loses a
// concurrent conditional update. A missing transcription is the only case that
// remains a conflict because the server cannot safely reconstruct the response.
func writeCompletedAudioUploadResponse(c *gin.Context, existing *models.AudioTranscription, findErr error) {
	if findErr != nil || existing == nil {
		c.JSON(http.StatusConflict, models.ErrorResponse{
			Error:   "upload_already_completed",
			Message: "Upload session has already been completed",
			Code:    http.StatusConflict,
		})
		return
	}
	c.JSON(http.StatusAccepted, existing)
}

// GetAudioTranscription retrieves a single audio transcription by ID.
// GET /api/v1/audio/transcriptions/:id
func (h *Handler) GetAudioTranscription(c *gin.Context) {
	id := c.Param("id")
	actor := getActorOwnership(c)

	at, err := h.DB.GetAudioTranscriptionForActor(c.Request.Context(), id, actor.UserID, actor.APIKeyID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusServiceUnavailable, models.ErrorResponse{Error: "database_unavailable", Message: "Please try again shortly", Code: http.StatusServiceUnavailable})
			return
		}

		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error:   "not_found",
			Message: "Audio transcription not found",
			Code:    http.StatusNotFound,
		})
		return
	}

	c.JSON(http.StatusOK, at)
}

// RenameAudioTranscription updates the display name for a recording.
// PATCH /api/v1/audio/transcriptions/:id
func (h *Handler) RenameAudioTranscription(c *gin.Context) {
	id := c.Param("id")
	actor := getActorOwnership(c)

	var req models.RenameAudioTranscriptionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_request",
			Message: "name is required",
			Code:    http.StatusBadRequest,
		})
		return
	}
	name, errCode, errMsg := resolveAudioRenameName(req)
	if errCode != "" {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   errCode,
			Message: errMsg,
			Code:    http.StatusBadRequest,
		})
		return
	}

	at, err := h.DB.RenameAudioTranscriptionForActor(c.Request.Context(), id, actor.UserID, actor.APIKeyID, name)
	if err != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error:   "not_found",
			Message: "Audio transcription not found",
			Code:    http.StatusNotFound,
		})
		return
	}

	c.JSON(http.StatusOK, at)
}

// resolveAudioRenameName distinguishes updated clients sending an explicit
// canonical_name from older clients echoing a server-decorated display title.
func resolveAudioRenameName(req models.RenameAudioTranscriptionRequest) (name, errCode, errMsg string) {
	if req.CanonicalName != nil {
		trimmed := strings.TrimSpace(*req.CanonicalName)
		if trimmed == "" || utf8.RuneCountInString(trimmed) > 500 {
			return "", "invalid_name", "name must be between 1 and 500 characters"
		}
		return trimmed, "", ""
	}
	if strings.TrimSpace(req.Name) == "" {
		return "", "invalid_request", "name is required"
	}
	cleaned, _ := models.StripServerPartialDecoration(req.Name)
	if cleaned == "" || utf8.RuneCountInString(cleaned) > 500 {
		return "", "invalid_name", "name must be between 1 and 500 characters"
	}
	return cleaned, "", ""
}

// RetryAudioTranscription re-queues a failed or completed transcription from durable S3 audio.
// This powers both "retry failed job" and "re-transcribe bad transcript" UX.
// POST /api/v1/audio/transcriptions/:id/retry
func (h *Handler) RetryAudioTranscription(c *gin.Context) {
	id := c.Param("id")

	actor := getActorOwnership(c)
	at, err := h.DB.GetAudioTranscriptionForActor(c.Request.Context(), id, actor.UserID, actor.APIKeyID)
	if err != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error:   "not_found",
			Message: "Audio transcription not found",
			Code:    http.StatusNotFound,
		})
		return
	}

	if at.Status == "pending" || at.Status == "processing" {
		c.JSON(http.StatusConflict, models.ErrorResponse{
			Error:   "already_processing",
			Message: "This recording is already being transcribed.",
			Code:    http.StatusConflict,
		})
		return
	}

	if audioSourceRetryBlocked(at) {
		if at.ProcessingStage != "invalid_source" {
			// Older workers stored raw ffmpeg diagnostics under the generic
			// `failed` stage. Normalize those records when they next reach the
			// retry boundary so clients stop offering a futile action.
			at.ProcessingStage = "invalid_source"
			at.ProcessingProgress = 100
			at.ErrorMessage = worker.InvalidAudioSourceMessage()
			if err := h.DB.UpdateAudioTranscription(c.Request.Context(), at); err != nil {
				log.Printf("Failed to normalize invalid audio source %s: %v", at.ID, err)
				c.JSON(http.StatusInternalServerError, models.ErrorResponse{
					Error:   "database_error",
					Message: "Media Tools recognized the invalid recording but could not save its status. Please try again.",
					Code:    http.StatusInternalServerError,
				})
				return
			}
		}
		c.JSON(http.StatusUnprocessableEntity, models.ErrorResponse{
			Error:   "invalid_audio_source",
			Message: "This recording file is invalid and cannot be repaired by retrying. Replace it with the original recording if available.",
			Code:    http.StatusUnprocessableEntity,
		})
		return
	}

	if h.AudioStorage == nil || !h.AudioStorage.IsConfigured() || at.AudioS3Key == "" {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "storage_unavailable",
			Message: "Durable audio storage is not available for this transcription",
			Code:    http.StatusBadRequest,
		})
		return
	}

	if writeModelUnavailable(c, h.AudioTranscriber.CheckAvailability()) {
		return
	}

	tempFilePath := "" // The durable worker downloads and retries storage failures.

	payload := worker.AudioPayload{
		AudioID:      at.ID,
		TempFilePath: tempFilePath,
		AudioS3Key:   at.AudioS3Key,
		OriginalName: at.OriginalName,
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		os.Remove(tempFilePath)
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error:   "server_error",
			Message: "Failed to queue retry job",
			Code:    http.StatusInternalServerError,
		})
		return
	}
	job := worker.Job{
		ID:        at.ID,
		Type:      worker.JobAudioTranscription,
		Payload:   payloadJSON,
		CreatedAt: time.Now(),
	}

	at.Status = "pending"
	at.ErrorMessage = ""
	at.ProcessingStage = "queued"
	at.ProcessingProgress = 0

	// Atomically swap from completed/failed to pending. The DB status predicate
	// closes the concurrent-request window where two re-transcribe clicks could
	// otherwise enqueue duplicate Whisper jobs.
	timings := h.audioTimingTracker()
	enqueueStarted := timings.Now()
	_, prepared, err := h.DB.PrepareAudioRetranscriptionForActor(c.Request.Context(), at, actor.UserID, actor.APIKeyID)
	if err != nil {
		os.Remove(tempFilePath)
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error:   "database_error",
			Message: "Failed to prepare re-transcription. Please refresh before trying again.",
			Code:    http.StatusInternalServerError,
		})
		return
	}
	if !prepared {
		os.Remove(tempFilePath)
		c.JSON(http.StatusConflict, models.ErrorResponse{
			Error:   "already_processing",
			Message: "A transcription or summary is in progress. Wait for it to finish before retrying.",
			Code:    http.StatusConflict,
		})
		return
	}
	timings.RecordQueued(at.ID, diagnostics.AttemptTranscription, enqueueStarted)
	if err := h.Worker.Submit(job); err != nil {
		// The pending state and an S3-backed recovery payload were committed by
		// one UPDATE transaction. If the richer temporary-path refresh fails,
		// discard that local copy; the signaled worker can download from S3.
		os.Remove(tempFilePath)
		log.Printf("Audio retry %s queued durably; payload refresh failed and recovery was signaled: %v", at.ID, err)
	}

	c.JSON(http.StatusAccepted, at)
}

func audioSourceRetryBlocked(at *models.AudioTranscription) bool {
	return at != nil && (at.ProcessingStage == "invalid_source" || at.ErrorMessage == worker.InvalidAudioSourceMessage() ||
		worker.IsInvalidAudioSourceError(errors.New(at.ErrorMessage)))
}

// FormatAudioTranscript queues a word-preserving readability pass. It also
// supports existing recordings and explicit retries after a provider failure.
// POST /api/v1/audio/transcriptions/:id/format
func (h *Handler) FormatAudioTranscript(c *gin.Context) {
	id := c.Param("id")
	actor := getActorOwnership(c)
	at, err := h.DB.GetAudioTranscriptionForActor(c.Request.Context(), id, actor.UserID, actor.APIKeyID)
	if err != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error: "not_found", Message: "Audio transcription not found", Code: http.StatusNotFound,
		})
		return
	}
	if at.Status != "completed" || strings.TrimSpace(at.TranscriptText) == "" {
		c.JSON(http.StatusConflict, models.ErrorResponse{
			Error: "not_ready", Message: "The original transcript must finish before readability formatting can start.", Code: http.StatusConflict,
		})
		return
	}

	if writeModelUnavailable(c, h.TranscriptFormatter.CheckAvailability()) {
		return
	}

	if account := usageAccount(c); account != "" && !h.ensureUsage(c, account) {
		return
	}
	if err := h.DB.QueueAudioTranscriptFormatting(c.Request.Context(), at.ID); err != nil {
		if database.IsUsageCap(err) {
			authError(c, 402, "monthly_ai_cap", "Monthly AI limit reached; try again next month")
			return
		}
		if errors.Is(err, database.ErrAudioFormattingNotQueueable) {
			c.JSON(http.StatusConflict, models.ErrorResponse{
				Error: "already_processing", Message: "Readable formatting is already in progress.", Code: http.StatusConflict,
			})
			return
		}
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error: "database_error", Message: "Readable formatting could not be queued.", Code: http.StatusInternalServerError,
		})
		return
	}
	if err := h.Worker.Submit(worker.Job{ID: at.ID, Type: worker.JobAudioTranscriptFormat, CreatedAt: time.Now()}); err != nil {
		// The job is already durable. A worker will recover it even if this
		// best-effort wake refresh loses its database connection.
		log.Printf("Transcript formatting %s queued durably; wake refresh failed: %v", at.ID, err)
	}
	updated, err := h.DB.GetAudioTranscriptionForActor(c.Request.Context(), id, actor.UserID, actor.APIKeyID)
	if err != nil {
		c.JSON(http.StatusAccepted, gin.H{"id": id, "formatting_status": "pending"})
		return
	}
	c.JSON(http.StatusAccepted, updated)
}

// CancelAudioTranscription stops the UI from polling a pending/processing job.
// It marks the record failed so the user can retry from durable audio or start over.
// POST /api/v1/audio/transcriptions/:id/cancel
func (h *Handler) CancelAudioTranscription(c *gin.Context) {
	id := c.Param("id")

	actor := getActorOwnership(c)
	at, err := h.DB.CancelAudioTranscriptionForActor(
		c.Request.Context(),
		id,
		actor.UserID,
		actor.APIKeyID,
		"Processing was stopped by the user.",
	)
	if err != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error:   "not_found",
			Message: "Audio transcription not found",
			Code:    http.StatusNotFound,
		})
		return
	}

	if at.Status == "completed" {
		c.JSON(http.StatusConflict, models.ErrorResponse{
			Error:   "already_completed",
			Message: "Completed transcriptions cannot be canceled.",
			Code:    http.StatusConflict,
		})
		return
	}

	c.JSON(http.StatusOK, at)
}

// GetAudioPlaybackURL returns a short-lived URL for replaying the stored recording.
// GET /api/v1/audio/transcriptions/:id/audio
func (h *Handler) GetAudioPlaybackURL(c *gin.Context) {
	id := c.Param("id")

	actor := getActorOwnership(c)
	at, err := h.DB.GetAudioTranscriptionForActor(c.Request.Context(), id, actor.UserID, actor.APIKeyID)
	if err != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error:   "not_found",
			Message: "Audio transcription not found",
			Code:    http.StatusNotFound,
		})
		return
	}

	if h.AudioStorage == nil || !h.AudioStorage.IsConfigured() || at.AudioS3Key == "" {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "storage_unavailable",
			Message: "Audio file is not available for playback",
			Code:    http.StatusBadRequest,
		})
		return
	}

	url, err := h.AudioStorage.PresignedGetURL(at.AudioS3Key)
	if err != nil {
		c.JSON(http.StatusBadGateway, models.ErrorResponse{
			Error:   "storage_error",
			Message: "Failed to create playback URL",
			Code:    http.StatusBadGateway,
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"url":        url,
		"expires_in": "60m",
	})
}

// ListAudioTranscriptions returns recent audio transcriptions for the authenticated API key.
// GET /api/v1/audio/transcriptions
func (h *Handler) ListAudioTranscriptions(c *gin.Context) {
	actor := getActorOwnership(c)
	status := strings.TrimSpace(c.Query("status"))
	if !isSupportedAudioListStatus(status) {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_status",
			Message: "Status must be active, pending, processing, completed, or failed",
			Code:    http.StatusBadRequest,
		})
		return
	}

	var transcriptions []models.AudioTranscription
	var err error
	if status == "" {
		transcriptions, err = h.DB.ListAudioTranscriptions(c.Request.Context(), 50, actor.UserID, actor.APIKeyID)
	} else {
		transcriptions, err = h.DB.ListAudioTranscriptionsByStatus(c.Request.Context(), 100, actor.UserID, actor.APIKeyID, status)
	}
	if err != nil {
		log.Printf("Failed to list audio transcriptions: %v", err)
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error:   "database_error",
			Message: "Failed to list audio transcriptions",
			Code:    http.StatusInternalServerError,
		})
		return
	}

	if transcriptions == nil {
		transcriptions = []models.AudioTranscription{}
	}

	c.JSON(http.StatusOK, transcriptions)
}

// SummarizeAudio generates an AI summary for an audio transcription (MTA-22).
// POST /api/v1/audio/transcriptions/:id/summarize
//
// Request body (all optional):
//
//	{
//	  "content_type": "phone_call",  // phone_call, meeting, voice_memo, interview, lecture, general
//	  "model": "",     // override AI model
//	  "length": "medium"             // short, medium, detailed
//	}
func (h *Handler) SummarizeAudio(c *gin.Context) {
	id := c.Param("id")

	// Get the transcription
	actor := getActorOwnership(c)
	at, err := h.DB.GetAudioTranscriptionForActor(c.Request.Context(), id, actor.UserID, actor.APIKeyID)
	if err != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error:   "not_found",
			Message: "Audio transcription not found",
			Code:    http.StatusNotFound,
		})
		return
	}

	if at.Status != "completed" {
		c.JSON(http.StatusConflict, models.ErrorResponse{
			Error:   "not_ready",
			Message: "Audio transcription is not completed yet (status: " + at.Status + ")",
			Code:    http.StatusConflict,
		})
		return
	}

	if at.TranscriptText == "" {
		c.JSON(http.StatusConflict, models.ErrorResponse{
			Error:   "empty_transcript",
			Message: "No transcript text available to summarize",
			Code:    http.StatusConflict,
		})
		return
	}

	// Parse request body
	var req models.SummarizeAudioRequest
	c.ShouldBindJSON(&req) // Optional body — ok if empty

	if !h.allowTextProcessing(c, req.Model, h.Summarizer.CheckSummary) {
		return
	}

	// Validate content type
	contentType := models.AudioContentType(req.ContentType)
	if req.ContentType == "" {
		contentType = models.ContentGeneral
	}
	if !models.ValidContentTypes[contentType] {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_content_type",
			Message: fmt.Sprintf("Invalid content_type '%s'. Valid types: general, phone_call, meeting, voice_memo, interview, lecture", req.ContentType),
			Code:    http.StatusBadRequest,
		})
		return
	}

	if req.Length == "" {
		req.Length = "medium"
	}
	if req.Length != "short" && req.Length != "medium" && req.Length != "detailed" {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error: "invalid_length", Message: "length must be short, medium, or detailed", Code: http.StatusBadRequest,
		})
		return
	}
	if at.SummaryStatus == "pending" || at.SummaryStatus == "processing" {
		c.JSON(http.StatusAccepted, at)
		return
	}

	payload, err := json.Marshal(worker.AudioSummaryPayload{
		AudioID:     at.ID,
		Model:       req.Model,
		Length:      req.Length,
		ContentType: string(contentType),
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error:   "queue_error",
			Message: "Failed to prepare summary job",
			Code:    http.StatusInternalServerError,
		})
		return
	}
	// The queue transaction preserves the request and its reservation.
	// Wake only signals workers so it cannot replace the durable payload.
	at.SummaryStatus = "pending"
	at.SummaryErrorMessage = ""
	at.SummaryLength = req.Length
	at.ContentType = contentType
	timings := h.audioTimingTracker()
	enqueueStarted := timings.Now()
	if err := h.DB.QueueAudioSummary(c.Request.Context(), at, payload, usageAccount(c)); err != nil {
		if writeAIUsageCap(c, err) {
			return
		}
		if !errors.Is(err, database.ErrAudioSummaryNotQueueable) {
			log.Printf("Failed to queue audio summary %s: %v", at.ID, err)
			c.JSON(http.StatusInternalServerError, models.ErrorResponse{
				Error: "database_error", Message: "Failed to queue audio summary.", Code: http.StatusInternalServerError,
			})
			return
		}
		c.JSON(http.StatusConflict, models.ErrorResponse{
			Error: "summary_not_queued", Message: "The summary is already active or could not be queued.", Code: http.StatusConflict,
		})
		return
	}
	timings.RecordQueued(at.ID, diagnostics.AttemptSummary, enqueueStarted)
	h.Worker.Wake()

	c.JSON(http.StatusAccepted, at)
}

// SearchAudioTranscriptions searches audio transcriptions with full-text search (MTA-25).
// GET /api/v1/audio/transcriptions/search?q=keyword&content_type=phone_call&page=1&per_page=20
func (h *Handler) SearchAudioTranscriptions(c *gin.Context) {
	var params models.AudioSearchParams
	if err := c.ShouldBindQuery(&params); err != nil {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_params",
			Message: "Invalid search parameters",
			Code:    http.StatusBadRequest,
		})
		return
	}

	actor := getActorOwnership(c)
	results, total, err := h.DB.SearchAudioTranscriptions(c.Request.Context(), params, actor.UserID, actor.APIKeyID)
	if err != nil {
		log.Printf("Audio search failed: %v", err)
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error:   "search_failed",
			Message: "Search failed",
			Code:    http.StatusInternalServerError,
		})
		return
	}

	if results == nil {
		results = []models.AudioTranscription{}
	}

	perPage := params.PerPage
	if perPage < 1 {
		perPage = 20
	}
	page := params.Page
	if page < 1 {
		page = 1
	}

	c.JSON(http.StatusOK, models.PaginatedResponse[models.AudioTranscription]{
		Data:       results,
		Page:       page,
		PerPage:    perPage,
		TotalItems: total,
		TotalPages: int(math.Ceil(float64(total) / float64(perPage))),
	})
}

// ExportAudioTranscription exports a transcription in the requested format (MTA-26).
// GET /api/v1/audio/transcriptions/:id/export?format=md
func (h *Handler) ExportAudioTranscription(c *gin.Context) {
	id := c.Param("id")
	format := c.DefaultQuery("format", "txt")
	source := strings.ToLower(strings.TrimSpace(c.DefaultQuery("source", "readable")))
	if source != "readable" && source != "original" {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error: "invalid_source", Message: "Supported transcript sources: readable, original", Code: http.StatusBadRequest,
		})
		return
	}

	actor := getActorOwnership(c)
	at, err := h.DB.GetAudioTranscriptionForActor(c.Request.Context(), id, actor.UserID, actor.APIKeyID)
	if err != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error:   "not_found",
			Message: "Audio transcription not found",
			Code:    http.StatusNotFound,
		})
		return
	}

	baseName := sanitizeFilename(strings.TrimSuffix(at.OriginalName, filepath.Ext(at.OriginalName)))
	if baseName == "" {
		baseName = "audio-transcription"
	}

	cov := at.EffectiveCoverage()
	c.Header("X-Media-Tools-Transcript-Coverage", cov.Status)

	switch format {
	case "txt":
		c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s_transcript.txt"`, baseName))
		c.Data(http.StatusOK, "text/plain", []byte(audioTranscriptText(at, source)))

	case "md":
		md := buildMarkdownExportWithSource(at, source, h.WebAppOrigin)
		c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s_summary.md"`, baseName))
		c.Data(http.StatusOK, "text/markdown", []byte(md))

	case "json":
		c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s_data.json"`, baseName))
		c.JSON(http.StatusOK, at)

	default:
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_format",
			Message: "Supported formats: txt, md, json",
			Code:    http.StatusBadRequest,
		})
	}
}

// ExportWebOrigin chooses a configured web origin, never a request header
// or a temporary signed audio URL. Prefer HTTPS over local development URLs.
func ExportWebOrigin(origins []string) string {
	fallback := ""
	for _, origin := range origins {
		u, err := url.Parse(origin)
		if err != nil || u.Hostname() == "" || u.User != nil || strings.Contains(u.Host, "*") ||
			(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
			continue
		}
		if u.Scheme == "https" {
			return "https://" + u.Host
		}
		if u.Scheme == "http" && fallback == "" {
			fallback = "http://" + u.Host
		}
	}
	return fallback
}

func buildMarkdownExportWithSource(at *models.AudioTranscription, source, origin string) string {
	var sb strings.Builder

	sb.WriteString(fmt.Sprintf("# %s\n\n", at.OriginalName))
	sb.WriteString(fmt.Sprintf("**Date:** %s  \n", at.CreatedAt.Format("January 2, 2006 3:04 PM")))
	sb.WriteString(fmt.Sprintf("**Duration:** %.0f seconds  \n", at.Duration))
	sb.WriteString(fmt.Sprintf("**Language:** %s  \n", at.Language))
	sb.WriteString(fmt.Sprintf("**Words:** %d  \n\n", at.WordCount))

	cov := at.EffectiveCoverage()
	if cov.IsPartial {
		sb.WriteString("> **Partial transcript warning:** ")
		warning := strings.ReplaceAll(cov.Warning, "\r\n", "\n")
		warning = strings.ReplaceAll(warning, "\r", "\n")
		sb.WriteString(strings.ReplaceAll(warning, "\n", "\n> "))
		sb.WriteString("\n>\n")
		if len(cov.MissingRanges) > 0 {
			formatted := make([]string, 0, len(cov.MissingRanges))
			for _, r := range cov.MissingRanges {
				label := fmt.Sprintf("%s–%s", models.FormatRangeClock(r.Start), models.FormatRangeClock(r.End))
				if r.Reason != "" {
					label = fmt.Sprintf("%s (%s)", label, strings.Join(strings.Fields(r.Reason), " "))
				}
				if cov.DetailPath != "" {
					seconds := strconv.FormatFloat(r.Start, 'f', -1, 64)
					label = fmt.Sprintf("[%s](%s%s?t=%s)", label, origin, cov.DetailPath, seconds)
				}
				formatted = append(formatted, label)
			}
			sb.WriteString("> **Missing ranges:** ")
			sb.WriteString(strings.Join(formatted, ", "))
			sb.WriteString("\n")
		} else {
			sb.WriteString("> **Missing ranges:** Exact missing time ranges are not available for this recording.\n")
		}
		if cov.DetailPath != "" {
			sb.WriteString(fmt.Sprintf("> [Open recording](%s%s)\n", origin, cov.DetailPath))
		}
		sb.WriteString("\n")
	}

	if at.SummaryText != "" {
		sb.WriteString("## Summary\n\n")
		sb.WriteString(at.SummaryText)
		sb.WriteString("\n\n")

		var keyPoints []string
		json.Unmarshal(at.KeyPoints, &keyPoints)
		if len(keyPoints) > 0 {
			sb.WriteString("## Key Points\n\n")
			for _, kp := range keyPoints {
				sb.WriteString(fmt.Sprintf("- %s\n", kp))
			}
			sb.WriteString("\n")
		}

		var actionItems []string
		json.Unmarshal(at.ActionItems, &actionItems)
		if len(actionItems) > 0 {
			sb.WriteString("## Action Items\n\n")
			for _, ai := range actionItems {
				sb.WriteString(fmt.Sprintf("- [ ] %s\n", ai))
			}
			sb.WriteString("\n")
		}

		var decisions []string
		json.Unmarshal(at.Decisions, &decisions)
		if len(decisions) > 0 {
			sb.WriteString("## Decisions\n\n")
			for _, d := range decisions {
				sb.WriteString(fmt.Sprintf("- %s\n", d))
			}
			sb.WriteString("\n")
		}
	}

	sb.WriteString("## Full Transcript\n\n")
	sb.WriteString(audioTranscriptText(at, source))
	sb.WriteString("\n")

	return sb.String()
}

func audioTranscriptText(at *models.AudioTranscription, source string) string {
	if source != "original" && at.FormattingStatus == "completed" && strings.TrimSpace(at.FormattedTranscript) != "" {
		return at.FormattedTranscript
	}
	return at.TranscriptText
}

// GetAudioOpsHealth returns operational metrics for audio processing.
// GET /api/v1/ops/audio/health
func (h *Handler) GetAudioOpsHealth(c *gin.Context) {
	if !h.isOwnerRequest(c) {
		c.JSON(http.StatusForbidden, models.ErrorResponse{
			Error:   "forbidden",
			Message: "Owner key required for ops metrics",
			Code:    http.StatusForbidden,
		})
		return
	}

	type stats struct {
		Pending    int `db:"pending"`
		Processing int `db:"processing"`
		Failed     int `db:"failed"`
		Completed  int `db:"completed"`
		Last24h    int `db:"last_24h"`
	}
	var s stats
	err := h.DB.GetContext(c.Request.Context(), &s, `
		SELECT
			COUNT(*) FILTER (WHERE status = 'pending') AS pending,
			COUNT(*) FILTER (WHERE status = 'processing') AS processing,
			COUNT(*) FILTER (WHERE status = 'failed') AS failed,
			COUNT(*) FILTER (WHERE status = 'completed') AS completed,
			COUNT(*) FILTER (WHERE created_at >= NOW() - INTERVAL '24 hours') AS last_24h
		FROM audio_transcriptions
	`)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error:   "database_error",
			Message: "Failed to load ops metrics",
			Code:    http.StatusInternalServerError,
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"queue_size":      h.Worker.QueueSize(),
		"worker_count":    h.Worker.WorkerCount(),
		"pending":         s.Pending,
		"processing":      s.Processing,
		"failed":          s.Failed,
		"completed":       s.Completed,
		"created_last24h": s.Last24h,
		"timestamp":       time.Now().UTC(),
	})
}

// DeleteAudioTranscription removes an audio transcription by ID.
// DELETE /api/v1/audio/transcriptions/:id
func (h *Handler) DeleteAudioTranscription(c *gin.Context) {
	id := c.Param("id")
	actor := getActorOwnership(c)

	at, err := h.DB.GetAudioTranscriptionForActor(c.Request.Context(), id, actor.UserID, actor.APIKeyID)
	if err != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error:   "not_found",
			Message: "Audio transcription not found",
			Code:    http.StatusNotFound,
		})
		return
	}

	if err := h.DB.DeleteAudioTranscriptionForActor(c.Request.Context(), id, actor.UserID, actor.APIKeyID); err != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error:   "not_found",
			Message: "Audio transcription not found",
			Code:    http.StatusNotFound,
		})
		return
	}

	if h.AudioStorage != nil && h.AudioStorage.IsConfigured() && at.AudioS3Key != "" {
		if err := h.AudioStorage.DeleteObject(c.Request.Context(), at.AudioS3Key); err != nil {
			log.Printf("Warning: failed to delete S3 audio object %s: %v", at.AudioS3Key, err)
		} else {
			log.Printf("Deleted S3 audio object: %s", at.AudioS3Key)
		}
	}

	c.JSON(http.StatusOK, gin.H{"message": "Audio transcription deleted"})
}
