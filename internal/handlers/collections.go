// collections.go handles collection CRUD endpoints and collection-level AI chat.
// Collections allow users to group transcripts, audio transcriptions,
// and PDF extractions together for organization and cross-item AI analysis.
package handlers

import (
	"fmt"
	"log"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/middleware"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	evidenceservice "github.com/Shimizu-Technology/media-tools-api/internal/services/evidence"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
)

// ListCollections returns all collections for the authenticated user/key.
// GET /api/v1/collections
func (h *Handler) ListCollections(c *gin.Context) {
	actor := getActorOwnership(c)
	userID, apiKeyID := actor.UserID, actor.APIKeyID
	if userID == nil && apiKeyID == nil {
		c.JSON(http.StatusUnauthorized, models.ErrorResponse{
			Error: "unauthorized", Message: "Authentication required", Code: http.StatusUnauthorized,
		})
		return
	}

	collections, err := h.DB.ListCollections(c.Request.Context(), userID, apiKeyID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error: "internal_error", Message: "Failed to list collections", Code: http.StatusInternalServerError,
		})
		return
	}

	c.JSON(http.StatusOK, collections)
}

// CreateCollection creates a new collection.
// POST /api/v1/collections
func (h *Handler) CreateCollection(c *gin.Context) {
	var req models.CreateCollectionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error: "invalid_request", Message: "Name is required (max 255 chars)", Code: http.StatusBadRequest,
		})
		return
	}

	actor := getActorWriteOwnership(c)
	userID, apiKeyID := actor.UserID, actor.APIKeyID
	if userID == nil && apiKeyID == nil {
		c.JSON(http.StatusUnauthorized, models.ErrorResponse{
			Error: "unauthorized", Message: "Authentication required", Code: http.StatusUnauthorized,
		})
		return
	}

	col := &models.Collection{
		Name:        req.Name,
		Description: req.Description,
		UserID:      userID,
		APIKeyID:    apiKeyID,
	}

	if err := h.DB.CreateCollection(c.Request.Context(), col); err != nil {
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error: "internal_error", Message: "Failed to create collection", Code: http.StatusInternalServerError,
		})
		return
	}

	middleware.SetActivityItem(c, "collection", col.ID)
	c.JSON(http.StatusCreated, col)
}

// GetCollection returns a single collection with its items.
// GET /api/v1/collections/:id
func (h *Handler) GetCollection(c *gin.Context) {
	id := c.Param("id")
	actor := getActorOwnership(c)
	userID, apiKeyID := actor.UserID, actor.APIKeyID

	col, err := h.DB.GetCollection(c.Request.Context(), id, userID, apiKeyID)
	if err != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error: "not_found", Message: "Collection not found", Code: http.StatusNotFound,
		})
		return
	}

	items, err := h.DB.GetCollectionItems(c.Request.Context(), id, userID, apiKeyID)
	if err != nil {
		items = []models.CollectionItem{}
	}

	c.JSON(http.StatusOK, models.CollectionWithItems{
		Collection: *col,
		Items:      items,
	})
}

// UpdateCollection updates a collection's name and/or description.
// PATCH /api/v1/collections/:id
func (h *Handler) UpdateCollection(c *gin.Context) {
	id := c.Param("id")
	var req models.UpdateCollectionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error: "invalid_request", Message: "Invalid request body", Code: http.StatusBadRequest,
		})
		return
	}

	actor := getActorOwnership(c)
	userID, apiKeyID := actor.UserID, actor.APIKeyID

	col, err := h.DB.UpdateCollection(c.Request.Context(), id, userID, apiKeyID, req.Name, req.Description)
	if err != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error: "not_found", Message: "Collection not found or not owned by you", Code: http.StatusNotFound,
		})
		return
	}

	c.JSON(http.StatusOK, col)
}

// DeleteCollection removes a collection (items are NOT deleted, just ungrouped).
// DELETE /api/v1/collections/:id
func (h *Handler) DeleteCollection(c *gin.Context) {
	id := c.Param("id")
	actor := getActorOwnership(c)
	userID, apiKeyID := actor.UserID, actor.APIKeyID

	if err := h.DB.DeleteCollection(c.Request.Context(), id, userID, apiKeyID); err != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error: "not_found", Message: "Collection not found or not owned by you", Code: http.StatusNotFound,
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Collection deleted"})
}

// AddCollectionItems adds one or more items to a collection.
// POST /api/v1/collections/:id/items
func (h *Handler) AddCollectionItems(c *gin.Context) {
	id := c.Param("id")
	actor := getActorOwnership(c)
	userID, apiKeyID := actor.UserID, actor.APIKeyID

	// Verify ownership first
	_, err := h.DB.GetCollection(c.Request.Context(), id, userID, apiKeyID)
	if err != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error: "not_found", Message: "Collection not found", Code: http.StatusNotFound,
		})
		return
	}

	var req models.AddCollectionItemsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error: "invalid_request", Message: "Provide items array with item_type and item_id", Code: http.StatusBadRequest,
		})
		return
	}

	for _, item := range req.Items {
		owned, err := h.DB.ActorOwnsCollectionItem(c.Request.Context(), item.ItemType, item.ItemID, userID, apiKeyID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, models.ErrorResponse{
				Error: "database_error", Message: "Failed to verify item ownership", Code: http.StatusInternalServerError,
			})
			return
		}
		if !owned {
			c.JSON(http.StatusForbidden, models.ErrorResponse{
				Error: "forbidden", Message: "You can only add items you own to a collection", Code: http.StatusForbidden,
			})
			return
		}
	}

	added, err := h.DB.AddCollectionItems(c.Request.Context(), id, req.Items)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error: "internal_error", Message: "Failed to add items", Code: http.StatusInternalServerError,
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{"added": added})
}

// RemoveCollectionItem removes a single item from a collection.
// DELETE /api/v1/collections/:id/items/:itemId
func (h *Handler) RemoveCollectionItem(c *gin.Context) {
	collectionID := c.Param("id")
	itemID := c.Param("itemId")
	actor := getActorOwnership(c)
	userID, apiKeyID := actor.UserID, actor.APIKeyID

	// Verify ownership
	_, err := h.DB.GetCollection(c.Request.Context(), collectionID, userID, apiKeyID)
	if err != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error: "not_found", Message: "Collection not found", Code: http.StatusNotFound,
		})
		return
	}

	if err := h.DB.RemoveCollectionItem(c.Request.Context(), collectionID, itemID); err != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error: "not_found", Message: "Item not found in collection", Code: http.StatusNotFound,
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Item removed from collection"})
}

// GetCollectionChat returns the chat session for a collection.
// GET /api/v1/collections/:id/chat
func (h *Handler) GetCollectionChat(c *gin.Context) {
	id := c.Param("id")
	actor := getActorOwnership(c)
	userID, apiKeyID := actor.UserID, actor.APIKeyID

	_, err := h.DB.GetCollection(c.Request.Context(), id, userID, apiKeyID)
	if err != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error: "not_found", Message: "Collection not found", Code: http.StatusNotFound,
		})
		return
	}

	h.getChatResponse(c, &chatTarget{ItemType: "collection", ItemID: id, UserID: userID, APIKeyID: apiKeyID})
}

// PostCollectionChat sends a message about all items in a collection.
// POST /api/v1/collections/:id/chat
func (h *Handler) PostCollectionChat(c *gin.Context) {

	id := c.Param("id")
	actor := getActorOwnership(c)
	userID, apiKeyID := actor.UserID, actor.APIKeyID

	col, err := h.DB.GetCollection(c.Request.Context(), id, userID, apiKeyID)
	if err != nil {
		c.JSON(http.StatusNotFound, models.ErrorResponse{
			Error: "not_found", Message: "Collection not found", Code: http.StatusNotFound,
		})
		return
	}

	var req models.CreateChatMessageRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error: "invalid_request", Message: "message is required", Code: http.StatusBadRequest,
		})
		return
	}
	req.Model = strings.TrimSpace(req.Model)
	if !h.allowTextProcessing(c, req.Model, h.Summarizer.CheckChat) {
		return
	}

	req.Message = strings.TrimSpace(req.Message)
	if req.Message == "" {
		c.JSON(http.StatusBadRequest, models.ErrorResponse{
			Error: "invalid_request", Message: "message cannot be empty", Code: http.StatusBadRequest,
		})
		return
	}

	// Load all item texts from collection
	contents, err := h.DB.GetCollectionItemContents(c.Request.Context(), id, userID, apiKeyID)
	if err != nil {
		log.Printf("Failed to load collection contents for %s: %v", id, err)
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error: "database_error", Message: "Failed to load collection contents", Code: http.StatusInternalServerError,
		})
		return
	}
	if len(contents) == 0 {
		c.JSON(http.StatusConflict, models.ErrorResponse{
			Error: "no_content", Message: "Collection has no completed items to chat about", Code: http.StatusConflict,
		})
		return
	}

	contextLabel := fmt.Sprintf("collection '%s' containing %d items", col.Name, len(contents))

	// Chat session
	dispatchContext := h.chatDispatch(c)

	session, err := h.DB.GetOrCreateChatSession(c.Request.Context(), "collection", id, userID, apiKeyID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error: "database_error", Message: "Failed to load chat session", Code: http.StatusInternalServerError,
		})
		return
	}

	// Load this before the evidence below. The contents above came first, so it
	// checks that none of them has been replaced, and it keeps them as sources
	// even if one has left the collection since. The answer is saved only if
	// every revision still holds.
	conversation, err := h.DB.LoadChatConversation(c.Request.Context(), session, 40, database.CollectionChatSources(contents))
	if writeChatSourceChanged(c, "collection", err) {
		return
	}
	if err != nil {
		log.Printf("Collection chat history load failed (session %s): %v", session.ID, err)
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error: "database_error", Message: "Failed to load chat history", Code: http.StatusInternalServerError,
		})
		return
	}
	dispatchContext = h.guardChatSources(dispatchContext, conversation.Sources)

	// Build history for AI
	chatHistory := make([]summary.ChatMessage, 0, len(conversation.Current)+1)
	for _, m := range conversation.Current {
		if m.Content == "" || (m.Role != "user" && m.Role != "assistant") {
			continue
		}
		chatHistory = append(chatHistory, summary.ChatMessage{Role: m.Role, Content: m.Content})
	}
	chatHistory = append(chatHistory, summary.ChatMessage{Role: "user", Content: req.Message})

	// Every item gets an equal part of the budget, and what a short item
	// leaves over goes to the longer ones.
	// An answer that quietly lacks one item looks complete, so a database
	// error fails the question before anything is charged.
	evidenceFailed := func(item database.CollectionItemContent, err error) {
		log.Printf("Collection evidence load failed (%s:%s): %v", item.ItemType, item.ItemID, err)
		c.JSON(http.StatusInternalServerError, models.ErrorResponse{
			Error: "database_error", Message: "Failed to retrieve source evidence", Code: http.StatusInternalServerError,
		})
	}
	passages := make([][]summary.EvidenceSegment, len(contents))
	total := 0
	sizes := make([]int, len(contents))
	for i, content := range contents {
		passages[i], err = h.chatPassages(c.Request.Context(), content.ItemType, content.ItemID, content.Title, content.Text)
		if err != nil {
			evidenceFailed(content, err)
			return
		}
		sizes[i] = evidenceservice.Size(passages[i])
		total += sizes[i]
	}
	var evidenceSegments []summary.EvidenceSegment
	for i, budget := range shareBudget(sizes, chatEvidenceBudget) {
		chosen, err := h.chooseEvidence(c.Request.Context(), passages[i], chatHistory, budget)
		if err != nil {
			evidenceFailed(contents[i], err)
			return
		}
		evidenceSegments = append(evidenceSegments, chosen...)
	}
	if len(evidenceSegments) == 0 {
		c.JSON(http.StatusConflict, models.ErrorResponse{
			Error: "no_evidence", Message: "The collection has no source evidence available for chat", Code: http.StatusConflict,
		})
		return
	}

	answer, err := h.Summarizer.ChatEvidence(
		dispatchContext,
		contextLabel,
		evidenceSegments,
		total > chatEvidenceBudget,
		chatHistory,
		req.Model,
	)
	if writeChatSourceChanged(c, "collection", err) || writeModelUnavailable(c, err) || writeAIUsageCap(c, err) {
		return
	}
	if err != nil {
		writeChatFailure(c, err)
		return
	}

	h.saveChatTurn(c, session, conversation.Sources, req.Message, answer)
}

// buildCollectionContext shares the prompt budget across every item before
// redistributing unused space. This keeps later collection items represented
// instead of concatenating everything and losing the tail to global truncation.
func buildCollectionContext(contents []database.CollectionItemContent, maxBytes int) string {
	if len(contents) == 0 || maxBytes <= 0 {
		return ""
	}

	headers := make([]string, len(contents))
	headerBytes := 0
	for i, item := range contents {
		label := fmt.Sprintf("[%s] %s", item.ItemType, item.Title)
		if item.Title == "" {
			label = fmt.Sprintf("[%s #%d]", item.ItemType, i+1)
		}
		headers[i] = fmt.Sprintf("=== %s ===\n", label)
		headerBytes += len(headers[i]) + 2
	}
	if headerBytes >= maxBytes {
		return truncateUTF8(strings.Join(headers, ""), maxBytes)
	}

	sizes := make([]int, len(contents))
	for i, item := range contents {
		sizes[i] = len(item.Text)
	}
	allocations := shareBudget(sizes, maxBytes-headerBytes)

	var combined strings.Builder
	combined.Grow(maxBytes)
	for i, item := range contents {
		combined.WriteString(headers[i])
		combined.WriteString(truncateUTF8(item.Text, allocations[i]))
		combined.WriteString("\n\n")
	}
	return combined.String()
}

// shareBudget gives every item an equal part of the budget, then hands what
// short items do not need to the longer ones.
func shareBudget(sizes []int, budget int) []int {
	allocations := make([]int, len(sizes))
	for remaining := budget; remaining > 0; {
		active := 0
		for i, size := range sizes {
			if allocations[i] < size {
				active++
			}
		}
		if active == 0 {
			break
		}
		extra := max(1, remaining/active)
		for i, size := range sizes {
			add := min(extra, size-allocations[i], remaining)
			allocations[i] += add
			remaining -= add
		}
	}
	return allocations
}

func truncateUTF8(value string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(value) <= maxBytes {
		return value
	}
	end := maxBytes
	// PostgreSQL text is valid UTF-8, so only the byte at the cut boundary can
	// split a rune. Walk back over continuation bytes instead of repeatedly
	// validating the entire prefix.
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end]
}
