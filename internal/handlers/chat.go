// chat.go handles transcript chat endpoints (MTA-27).
package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/middleware"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	evidenceservice "github.com/Shimizu-Technology/media-tools-api/internal/services/evidence"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
)

type chatTarget struct {
	ItemType     string
	ItemID       string
	ContextLabel string
	Text         string
	Title        string
	UserID       *string
	APIKeyID     *string
	// Sources is the transcript revision that Text and Title were read from.
	Sources database.ChatSources
}

func (h *Handler) loadTranscriptChatTarget(c *gin.Context) (*chatTarget, *models.ErrorResponse, int) {
	transcriptID := c.Param("id")
	actor := getActorOwnership(c)
	t, err := h.DB.GetTranscriptForActor(c.Request.Context(), transcriptID, actor.UserID, actor.APIKeyID)
	if err != nil {
		return nil, &models.ErrorResponse{
			Error:   "not_found",
			Message: "Transcript not found",
			Code:    http.StatusNotFound,
		}, http.StatusNotFound
	}
	if t.Status != models.StatusCompleted || t.TranscriptText == "" {
		return nil, &models.ErrorResponse{
			Error:   "transcript_not_ready",
			Message: "Transcript is not ready for chat",
			Code:    http.StatusConflict,
		}, http.StatusConflict
	}
	return &chatTarget{
		ItemType:     "transcript",
		ItemID:       t.ID,
		ContextLabel: "YouTube transcript",
		Text:         t.TranscriptText,
		Title:        t.Title,
		UserID:       actor.UserID,
		APIKeyID:     actor.APIKeyID,
	}, nil, 0
}

func (h *Handler) loadAudioChatTarget(c *gin.Context) (*chatTarget, *models.ErrorResponse, int) {
	audioID := c.Param("id")
	actor := getActorOwnership(c)
	at, err := h.DB.GetAudioTranscriptionForActor(c.Request.Context(), audioID, actor.UserID, actor.APIKeyID)
	if err != nil {
		return nil, &models.ErrorResponse{
			Error:   "not_found",
			Message: "Audio transcription not found",
			Code:    http.StatusNotFound,
		}, http.StatusNotFound
	}
	// A failed or rejected retry keeps the earlier transcript usable (#150).
	if at.TranscriptText == "" || (c.Request.Method != http.MethodGet && !at.HasUsableTranscript()) {
		return nil, &models.ErrorResponse{
			Error:   "transcription_not_ready",
			Message: "Audio transcription is not ready for chat",
			Code:    http.StatusConflict,
		}, http.StatusConflict
	}
	return &chatTarget{
		ItemType:     "audio",
		ItemID:       at.ID,
		ContextLabel: "audio transcription",
		Text:         at.TranscriptText,
		Title:        at.OriginalName,
		UserID:       actor.UserID,
		APIKeyID:     actor.APIKeyID,
		Sources:      database.ChatSources{at.ID: at.SourceRevision},
	}, nil, 0
}

func (h *Handler) loadPDFChatTarget(c *gin.Context) (*chatTarget, *models.ErrorResponse, int) {
	pdfID := c.Param("id")
	actor := getActorOwnership(c)
	pe, err := h.DB.GetPDFExtractionForActor(c.Request.Context(), pdfID, actor.UserID, actor.APIKeyID)
	if err != nil {
		return nil, &models.ErrorResponse{
			Error:   "not_found",
			Message: "PDF extraction not found",
			Code:    http.StatusNotFound,
		}, http.StatusNotFound
	}
	if pe.Status != "completed" || pe.TextContent == "" {
		return nil, &models.ErrorResponse{
			Error:   "extraction_not_ready",
			Message: "PDF extraction is not ready for chat",
			Code:    http.StatusConflict,
		}, http.StatusConflict
	}
	return &chatTarget{
		ItemType:     "pdf",
		ItemID:       pe.ID,
		ContextLabel: "PDF text extraction",
		Text:         pe.TextContent,
		Title:        pe.OriginalName,
		UserID:       actor.UserID,
		APIKeyID:     actor.APIKeyID,
	}, nil, 0
}

// chatSessionForRead keeps a scoped key's GET from creating a session. Browser and
// native clients keep their existing get-or-create behavior.
func (h *Handler) chatSessionForRead(c *gin.Context, itemType, itemID string, userID, apiKeyID *string) (*models.TranscriptChatSession, error) {
	apiKey := middleware.GetAPIKey(c)
	if apiKey == nil || !apiKey.IsScoped() {
		return h.DB.GetOrCreateChatSession(c.Request.Context(), itemType, itemID, userID, apiKeyID)
	}
	session, err := h.DB.FindChatSession(c.Request.Context(), itemType, itemID, userID, apiKeyID)
	if err != nil || session != nil {
		return session, err
	}
	return &models.TranscriptChatSession{ItemType: itemType, ItemID: itemID}, nil
}

func (h *Handler) getChatResponse(c *gin.Context, target *chatTarget) {
	session, err := h.chatSessionForRead(c, target.ItemType, target.ItemID, target.UserID, target.APIKeyID)
	if writeChatItemDeleted(c, err) {
		return
	}
	if err != nil {
		log.Printf("Chat session load failed (%s:%s): %v", target.ItemType, target.ItemID, err)
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error:   "database_error",
			Message: "Failed to load chat session",
			Code:    http.StatusInternalServerError,
		})
		return
	}

	if session.ID == "" {
		c.JSON(http.StatusOK, models.ChatResponse{Session: *session, Messages: []models.TranscriptChatMessage{}})
		return
	}

	conversation, err := h.DB.LoadChatConversation(c.Request.Context(), session, 100, nil)
	if err != nil {
		log.Printf("Chat messages load failed (session %s): %v", session.ID, err)
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error:   "database_error",
			Message: "Failed to load chat messages",
			Code:    http.StatusInternalServerError,
		})
		return
	}

	// Older clients read only messages, so an answer that is out of date
	// never looks current to them.
	c.JSON(http.StatusOK, models.ChatResponse{
		Session:            *session,
		Messages:           conversation.Current,
		SupersededMessages: conversation.Superseded,
	})
}

// guardChatSources stops a provider call once a transcript behind the
// question has been replaced, so the account is not charged for an answer
// that could not be saved.
func (h *Handler) guardChatSources(ctx context.Context, sources database.ChatSources) context.Context {
	return modelpolicy.WithDispatchGuard(ctx, func(ctx context.Context) error {
		return h.DB.CheckChatSources(ctx, sources)
	})
}

// writeChatItemDeleted answers a request whose recording, PDF or video was
// deleted while it ran. It is the same 404 the client gets if it tries again.
func writeChatItemDeleted(c *gin.Context, err error) bool {
	if !errors.Is(err, database.ErrChatItemDeleted) {
		return false
	}
	c.JSON(http.StatusNotFound, models.ErrorResponse{
		Error:   "not_found",
		Message: "This item was deleted, and its conversation with it.",
		Code:    http.StatusNotFound,
	})
	return true
}

// writeChatSourceChanged answers a question whose evidence was replaced while
// it was being answered. The client keeps the question, so asking again is the
// whole recovery.
func writeChatSourceChanged(c *gin.Context, itemType string, err error) bool {
	if !errors.Is(err, database.ErrChatSourceChanged) {
		return false
	}
	message := "This recording's transcript changed while your question was being answered. Ask again to use the new transcript."
	if itemType == "collection" {
		message = "A recording in this collection was changed or deleted while your question was being answered. Ask again to use the current recordings."
	}
	c.JSON(http.StatusConflict, models.ErrorResponse{
		Error:   "source_changed",
		Message: message,
		Code:    http.StatusConflict,
	})
	return true
}

// writeChatFailure reports a question no provider answered. Running out of
// credits has its own code: unlike ai_error, asking again straight away cannot
// work. Nothing is saved, and the client keeps the question.
func writeChatFailure(c *gin.Context, err error) {
	status, code := http.StatusInternalServerError, "ai_error"
	if summary.IsOutOfCredits(err) {
		status, code = http.StatusServiceUnavailable, "provider_out_of_credits"
	}
	c.JSON(status, models.ErrorResponse{Error: code, Message: summary.PublicChatErrorMessage(err), Code: status})
}

// saveChatTurn stores a finished answer and sends it, or explains why it
// cannot be used.
func (h *Handler) saveChatTurn(c *gin.Context, session *models.TranscriptChatSession, sources database.ChatSources, question string, answer *summary.CitedChatResult) {
	userMsg := &models.TranscriptChatMessage{SessionID: session.ID, Role: "user", Content: question}
	assistantMsg := &models.TranscriptChatMessage{
		SessionID: session.ID,
		Role:      "assistant",
		Content:   strings.TrimSpace(answer.Answer),
		ModelUsed: answer.Model,
	}
	assistantMsg.Citations, _ = json.Marshal(answer.Citations)
	err := h.DB.SaveChatTurn(c.Request.Context(), sources, userMsg, assistantMsg)
	if writeChatSourceChanged(c, session.ItemType, err) || writeChatItemDeleted(c, err) {
		return
	}
	if err != nil {
		log.Printf("Chat turn save failed (session %s): %v", session.ID, err)
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error:   "database_error",
			Message: "Failed to save the answer",
			Code:    http.StatusInternalServerError,
		})
		return
	}
	c.JSON(http.StatusOK, models.ChatResponse{
		Session:  *session,
		Messages: []models.TranscriptChatMessage{*userMsg, *assistantMsg},
	})
}

// chatEvidenceBudget is how many bytes of passages one question may send,
// counting the ID, title and times around each. It holds a 48,000-character
// recording even when its passages average only 40 characters. That is about
// 90,000 tokens: it fits the 128,000-token models a caller can still choose,
// and stays below the 272,000 tokens where GPT-6 prices double.
const chatEvidenceBudget = 240_000

// followUpQuestions is how many earlier questions help choose passages, so
// "and who pays for it?" still looks for what "it" was.
const followUpQuestions = 3

// chatPassages returns every passage of an item. An item from before passages
// were stored gets them now.
func (h *Handler) chatPassages(ctx context.Context, itemType, itemID, title, text string) ([]summary.EvidenceSegment, error) {
	passages, err := h.DB.ListMediaSegments(ctx, itemType, itemID)
	if err != nil {
		return nil, err
	}
	if len(passages) == 0 {
		legacy := evidenceservice.ChunkText(text, 1_200)
		if len(legacy) == 0 {
			return nil, nil
		}
		err := h.DB.EnsureLegacyMediaSegments(ctx, itemType, itemID, text, legacy, nil)
		if errors.Is(err, sql.ErrNoRows) {
			// The item was deleted or its text replaced since it was read, so
			// this text is not evidence any more.
			log.Printf("Legacy evidence backfill skipped (%s:%s): %v", itemType, itemID, err)
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if passages, err = h.DB.ListMediaSegments(ctx, itemType, itemID); err != nil {
			return nil, err
		}
	}
	return evidenceservice.ToSummarySegments(passages, title), nil
}

// chooseEvidence returns all passages of one item if they fit the budget, and
// otherwise the ones that suit the conversation best. The last message of the
// history is the question being asked.
func (h *Handler) chooseEvidence(ctx context.Context, passages []summary.EvidenceSegment, history []summary.ChatMessage, budget int) ([]summary.EvidenceSegment, error) {
	if evidenceservice.Size(passages) <= budget {
		return passages, nil
	}
	questions := []string{}
	for i := len(history) - 1; i >= 0 && len(questions) <= followUpQuestions; i-- {
		if history[i].Role == "user" {
			questions = append(questions, history[i].Content)
		}
	}
	terms := evidenceservice.QuestionTerms(questions)
	words := make([][]string, len(terms))
	for i, term := range terms {
		words[i] = term.Forms
	}
	matches, err := h.DB.MatchMediaSegments(ctx, passages[0].ItemType, passages[0].ItemID, words)
	if err != nil {
		return nil, err
	}
	return evidenceservice.Select(passages, terms, matches, budget), nil
}

func (h *Handler) postChatResponse(c *gin.Context, target *chatTarget, req models.CreateChatMessageRequest) {
	req.Model = strings.TrimSpace(req.Model)

	if !h.allowTextProcessing(c, req.Model, h.Summarizer.CheckChat) {
		return
	}

	req.Message = strings.TrimSpace(req.Message)
	if req.Message == "" {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_request",
			Message: "message cannot be empty",
			Code:    http.StatusBadRequest,
		})
		return
	}

	dispatchContext := h.chatDispatch(c)

	session, err := h.DB.GetOrCreateChatSession(c.Request.Context(), target.ItemType, target.ItemID, target.UserID, target.APIKeyID)
	if writeChatItemDeleted(c, err) {
		return
	}
	if err != nil {
		log.Printf("Chat session load failed (%s:%s): %v", target.ItemType, target.ItemID, err)
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error:   "database_error",
			Message: "Failed to load chat session",
			Code:    http.StatusInternalServerError,
		})
		return
	}

	// Load this before the evidence below. It refuses if the transcript was
	// replaced since the target was read, because the title may describe the
	// old words. The answer is saved only if the revisions still hold.
	conversation, err := h.DB.LoadChatConversation(c.Request.Context(), session, 40, target.Sources)
	if writeChatSourceChanged(c, target.ItemType, err) {
		return
	}
	if err != nil {
		log.Printf("Chat history load failed (session %s): %v", session.ID, err)
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error:   "database_error",
			Message: "Failed to load chat history",
			Code:    http.StatusInternalServerError,
		})
		return
	}
	dispatchContext = h.guardChatSources(dispatchContext, conversation.Sources)
	// A PDF or video has no revision to compare, only an item that can go.
	dispatchContext = modelpolicy.WithDispatchGuard(dispatchContext, func(ctx context.Context) error {
		return h.DB.CheckChatItem(ctx, target.ItemType, target.ItemID)
	})

	chatHistory := make([]summary.ChatMessage, 0, len(conversation.Current)+1)
	for _, m := range conversation.Current {
		chatHistory = append(chatHistory, summary.ChatMessage{
			Role:    m.Role,
			Content: m.Content,
		})
	}
	chatHistory = append(chatHistory, summary.ChatMessage{
		Role:    "user",
		Content: req.Message,
	})

	segments, err := h.chatPassages(c.Request.Context(), target.ItemType, target.ItemID, target.Title, target.Text)
	partial := evidenceservice.Size(segments) > chatEvidenceBudget
	if err == nil {
		segments, err = h.chooseEvidence(c.Request.Context(), segments, chatHistory, chatEvidenceBudget)
	}
	if err != nil {
		log.Printf("Chat evidence load failed (%s:%s): %v", target.ItemType, target.ItemID, err)
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error: "database_error", Message: "Failed to retrieve source evidence", Code: http.StatusInternalServerError,
		})
		return
	}
	if len(segments) == 0 {
		c.JSON(http.StatusConflict, models.ErrorResponse{
			Error: "no_evidence", Message: "No source evidence is available for chat", Code: http.StatusConflict,
		})
		return
	}

	answer, err := h.Summarizer.ChatEvidence(
		dispatchContext,
		target.ContextLabel,
		segments,
		partial,
		chatHistory,
		req.Model,
	)
	if writeChatSourceChanged(c, target.ItemType, err) || writeChatItemDeleted(c, err) || writeModelUnavailable(c, err) || writeAIUsageCap(c, err) {
		return
	}
	if err != nil {
		writeChatFailure(c, err)
		return
	}

	h.saveChatTurn(c, session, conversation.Sources, req.Message, answer)
}

// GetTranscriptChat returns the chat session and messages for a transcript.
// GET /api/v1/transcripts/:id/chat
func (h *Handler) GetTranscriptChat(c *gin.Context) {
	target, apiErr, status := h.loadTranscriptChatTarget(c)
	if apiErr != nil {
		c.JSON(status, *apiErr)
		return
	}
	h.getChatResponse(c, target)
}

// PostTranscriptChat sends a message and returns the AI response.
// POST /api/v1/transcripts/:id/chat
func (h *Handler) PostTranscriptChat(c *gin.Context) {
	var req models.CreateChatMessageRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_request",
			Message: "message is required",
			Code:    http.StatusBadRequest,
		})
		return
	}

	target, apiErr, status := h.loadTranscriptChatTarget(c)
	if apiErr != nil {
		c.JSON(status, *apiErr)
		return
	}
	h.postChatResponse(c, target, req)
}

// GetAudioChat returns the chat session and messages for an audio transcription.
// GET /api/v1/audio/transcriptions/:id/chat
func (h *Handler) GetAudioChat(c *gin.Context) {
	target, apiErr, status := h.loadAudioChatTarget(c)
	if apiErr != nil {
		c.JSON(status, *apiErr)
		return
	}
	h.getChatResponse(c, target)
}

// PostAudioChat sends a message and returns the AI response for audio.
// POST /api/v1/audio/transcriptions/:id/chat
func (h *Handler) PostAudioChat(c *gin.Context) {
	var req models.CreateChatMessageRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_request",
			Message: "message is required",
			Code:    http.StatusBadRequest,
		})
		return
	}
	target, apiErr, status := h.loadAudioChatTarget(c)
	if apiErr != nil {
		c.JSON(status, *apiErr)
		return
	}
	h.postChatResponse(c, target, req)
}

// GetPDFChat returns the chat session and messages for a PDF extraction.
// GET /api/v1/pdf/extractions/:id/chat
func (h *Handler) GetPDFChat(c *gin.Context) {
	target, apiErr, status := h.loadPDFChatTarget(c)
	if apiErr != nil {
		c.JSON(status, *apiErr)
		return
	}
	h.getChatResponse(c, target)
}

// PostPDFChat sends a message and returns the AI response for a PDF extraction.
// POST /api/v1/pdf/extractions/:id/chat
func (h *Handler) PostPDFChat(c *gin.Context) {
	var req models.CreateChatMessageRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error:   "invalid_request",
			Message: "message is required",
			Code:    http.StatusBadRequest,
		})
		return
	}
	target, apiErr, status := h.loadPDFChatTarget(c)
	if apiErr != nil {
		c.JSON(status, *apiErr)
		return
	}
	h.postChatResponse(c, target, req)
}
