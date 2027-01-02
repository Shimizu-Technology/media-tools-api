// Package worker provides a background job processing system using goroutines.
//
// Go Pattern: Goroutines and channels are Go's concurrency primitives.
// A goroutine is like a lightweight thread (thousands are fine), and
// channels are typed pipes for communication between goroutines.
//
// This worker pool pattern is very common in Go:
// 1. Create a buffered channel as a job queue
// 2. Spawn N worker goroutines that read from the channel
// 3. Send jobs to the channel from your HTTP handlers
// 4. Workers process jobs concurrently
//
// Think of it like a restaurant: the channel is the order window,
// workers are the cooks, and handlers are the waiters taking orders.
package worker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/diagnostics"
	emailservice "github.com/Shimizu-Technology/media-tools-api/internal/services/email"
	evidenceservice "github.com/Shimizu-Technology/media-tools-api/internal/services/evidence"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/storage"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/transcript"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/transcriptformat"
	webhookservice "github.com/Shimizu-Technology/media-tools-api/internal/services/webhook"
)

// JobType identifies what kind of work a job represents.
type JobType string

const (
	JobTranscriptExtraction  JobType = "transcript_extraction"
	JobSummaryGeneration     JobType = "summary_generation"
	JobAudioTranscription    JobType = "audio_transcription"
	JobAudioWaveform         JobType = "audio_waveform"
	JobAudioSummary          JobType = "audio_summary"
	JobAudioTranscriptFormat JobType = "audio_transcript_formatting"
	JobAccountDeletion       JobType = "account_deletion"
)

const whisperTargetBytes = 24 << 20 // Keep below 25MB hard limit to account for multipart overhead
const whisperInitialSegmentSeconds = 300
const whisperRecoverySegmentSeconds = 60
const whisperDurationChunkThresholdSeconds = 90
const whisperFFmpegTimeout = 30 * time.Minute
const whisperProbeTimeout = 30 * time.Second

const repeatedSegmentRunMin = 8
const repeatedSegmentLongRunMin = 16
const repeatedSegmentPhraseWordLimit = 8

const defaultClaimRetryInitialDelay = 250 * time.Millisecond
const defaultClaimRetryMaxDelay = 30 * time.Second
const defaultLeaseRecoveryGrace = 250 * time.Millisecond

// Normalize tricky browser/video uploads to MP3 for Whisper. Playable browser
// MediaRecorder M4A/WebM files can still decode poorly in Whisper and trigger
// hallucinated transcripts. MP3 is less compact, but it is the most consistently
// accepted container/codec combination for speech uploads.
const whisperPreparedExtension = ".mp3"
const whisperPreparedCodec = "libmp3lame"
const whisperPreparedBitrate = "64k"
const whisperPreparedSampleRate = 16000
const whisperPreparedChannels = 1

// Chunks share no audio today. splitAudioForWhisper cuts end to end, so a
// route that needs overlap must change the splitter and this value together.
const whisperChunkOverlapSeconds = 0

// whisperEmptySegmentBytes is well under one second of prepared 64 kbps audio,
// so an unprobeable file this small cannot be hiding real speech.
const whisperEmptySegmentBytes = 4 * 1024

func requiresWhisperTranscode(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	// We accept these uploads at the API boundary, but normalize them before
	// transcription so the worker feeds Whisper a predictable audio format.
	case ".mp4", ".m4a", ".caf", ".webm", ".flac", ".ogg", ".mov", ".qta", ".aac":
		return true
	default:
		return false
	}
}

// Job represents a unit of work to be processed by a worker.
type Job struct {
	// Shared only between this claim's dispatch and its durable outcome.
	ctx           context.Context
	timing        *diagnostics.Attempt
	claimedAt     time.Time
	claimNumber   int
	leaseOwner    string // Unique to one claim, even for retries within this pool.
	leaseToken    string // Database-generated UUID unique to one claim.
	alreadyClosed *atomic.Bool
	QueueID       string // Durable background_jobs row ID once claimed
	ID            string // The database record ID
	Type          JobType
	Payload       json.RawMessage // Flexible payload — different job types need different data
	CreatedAt     time.Time
}

func (j Job) lease() database.JobLease {
	return database.JobLease{
		JobID: j.QueueID,
		Owner: j.leaseOwner,
		Token: j.leaseToken,
	}
}

func (j Job) context(fallback context.Context) context.Context {
	if j.ctx != nil {
		return j.ctx
	}
	return fallback
}

func (j Job) markClosed() {
	if j.alreadyClosed != nil {
		j.alreadyClosed.Store(true)
	}
}

// jobAlreadyFailedError indicates that the worker already atomically marked
// both the background job and resource failed (and delivered any failure
// notification), so runClaimedJob must not fail or notify a second time.
type jobAlreadyFailedError struct{ err error }

func (e *jobAlreadyFailedError) Error() string { return e.err.Error() }
func (e *jobAlreadyFailedError) Unwrap() error { return e.err }

func isLeaseLostError(err error) bool {
	return errors.Is(err, database.ErrJobLeaseLost) ||
		errors.Is(err, database.ErrSummaryLeaseLost) ||
		// A replacement revokes the lease too. Either way this attempt must
		// stop quietly and leave the newer transcript's state alone.
		errors.Is(err, database.ErrSourceSuperseded) ||
		errors.Is(err, database.ErrUsageClaimLost)
}

type omittedAudioRange struct {
	Start  float64 `json:"start"`
	End    float64 `json:"end"`
	Reason string  `json:"reason"`
	// Kind tells silence from words we could not trust. Optional: rows saved
	// before it existed do not have it.
	Kind audio.SpeechKind `json:"kind,omitempty"`
}

type chunkTranscription struct {
	Index    int
	Start    float64
	Text     string
	Language string
	Duration float64
	Segments []audio.TranscriptionSegment
	Omitted  *omittedAudioRange
	Err      error
}

// SummaryPayload is the data needed for a summary generation job.
type SummaryPayload struct {
	PendingUsage  json.RawMessage `json:"pending_usage,omitempty"`
	UsageDispatch json.RawMessage `json:"usage_dispatch,omitempty"`
	TranscriptID  string          `json:"transcript_id"`
	Model         string          `json:"model"`
	ExplicitModel bool            `json:"explicit_model,omitempty"`
	Length        string          `json:"length"`
	Style         string          `json:"style"`
	ContentType   string          `json:"content_type"`
	SummaryID     string          `json:"summary_id"`
}

// Older recovery code and the queue trigger copied the result's model
// into the request. Only discard that exact copy on a row with output.
// A new request has its own empty row, a marked choice, or an admission
// record. Never replace its explicit selection with the current default.
func (p SummaryPayload) modelForDispatch(s *models.Summary) string {
	requested := strings.TrimSpace(p.Model)
	if !p.ExplicitModel && len(p.PendingUsage) == 0 && len(p.UsageDispatch) == 0 &&
		strings.TrimSpace(s.SummaryText) != "" && requested == strings.TrimSpace(s.ModelUsed) {
		return ""
	}
	return requested
}

type AudioSummaryPayload struct {
	PendingUsage  json.RawMessage `json:"pending_usage,omitempty"`
	UsageDispatch json.RawMessage `json:"usage_dispatch,omitempty"`
	Automatic     bool            `json:"automatic,omitempty"`
	TitleSource   string          `json:"title_source,omitempty"`
	TitleOnly     bool            `json:"title_only,omitempty"`
	AudioID       string          `json:"audio_id"`
	Model         string          `json:"model"`
	Length        string          `json:"length"`
	ContentType   string          `json:"content_type"`
}

// AudioPayload is the data needed for an audio transcription job.
// Durable storage is authoritative; legacy local paths remain readable for in-flight jobs.
type AudioPayload struct {
	AudioID      string `json:"audio_id"`
	TempFilePath string `json:"temp_file_path"`
	AudioS3Key   string `json:"audio_s3_key,omitempty"`
	OriginalName string `json:"original_name"`
}

// Pool manages a pool of worker goroutines.
type Pool struct {
	usageDefaults           database.UsageDefaults
	email                   *emailservice.Service
	wake                    chan struct{}
	workers                 int
	instanceID              string
	leaseDuration           time.Duration
	db                      *database.DB
	enqueueBackgroundJob    func(context.Context, string, string, []byte) (bool, error)
	ensureBackgroundJob     func(context.Context, string, string, []byte) (bool, error)
	claimBackgroundJob      func(context.Context, string, time.Duration) (*models.BackgroundJob, error)
	nextBackgroundJobWake   func(context.Context) (*time.Time, error)
	failBackgroundJob       func(context.Context, database.JobLease, string) (database.FailedJobResult, error)
	failAudioAfterSaveError func(context.Context, database.JobLease, string, string) (*models.AudioTranscription, error)
	getAudioForFormatting   func(context.Context, string) (*models.AudioTranscription, error)
	startAudioFormatting    func(context.Context, database.JobLease, string) (bool, error)
	completeAudioFormatting func(context.Context, database.JobLease, string, int64, string, string, string) error
	failAudioFormatting     func(context.Context, database.JobLease, string, string) error
	formatTranscript        func(context.Context, string) (*transcriptformat.Result, error)
	dispatchOverride        func(Job) error
	notifyWebhook           func(event string, userID, apiKeyID *string, data interface{})
	claimRetryInitialDelay  time.Duration
	claimRetryMaxDelay      time.Duration
	leaseRecoveryGrace      time.Duration
	extractor               transcript.Extractor
	summarizer              *summary.Service
	audioTranscriber        *audio.Transcriber // Audio transcription via Whisper
	transcriptFormatter     *transcriptformat.Formatter
	audioStorage            *storage.S3
	audioTempRoot           string // Parent directory for per-attempt audio temp dirs ("" uses os.TempDir())
	timings                 *diagnostics.AudioTimingTracker
	chunkConcurrency        int
	transcriptionSem        chan struct{}
	webhooks                *webhookservice.Service // MTA-18: webhook notifications
	webhookSem              chan struct{}           // Caps concurrent webhook goroutines
	wg                      sync.WaitGroup
	webhookWG               sync.WaitGroup
	webhookMu               sync.Mutex
	webhooksClosed          bool
	ctx                     context.Context
	cancel                  context.CancelFunc
	stopOnce                sync.Once
	stateMu                 sync.RWMutex
	stopped                 bool
}

// SetWebhookService sets the webhook service for notifications (MTA-18).
func (p *Pool) SetWebhookService(ws *webhookservice.Service) {
	p.webhooks = ws
}

// SetAudioTranscriber sets the audio transcriber for Whisper jobs.
func (p *Pool) SetAudioTranscriber(at *audio.Transcriber) {
	p.audioTranscriber = at
}

// SetTranscriptFormatter enables the optional, word-preserving readability pass.
func (p *Pool) SetTranscriptFormatter(formatter *transcriptformat.Formatter) {
	p.transcriptFormatter = formatter
}

func (p *Pool) SetAudioStorage(as *storage.S3) {
	p.audioStorage = as
}

// Wake asks an event-driven worker to inspect the durable queue. The account
// deletion request inserts its job in the same transaction as the data purge,
// so it only needs this signal after commit.
func (p *Pool) Wake() {
	p.signalWorkers()
}

// SetTranscriptionConcurrency bounds parallelism both within one long
// recording and across all worker jobs.
func (p *Pool) SetTranscriptionConcurrency(perJob, global int) {
	if perJob < 1 {
		perJob = 1
	}
	if global < perJob {
		global = perJob
	}
	p.chunkConcurrency = perJob
	p.transcriptionSem = make(chan struct{}, global)
}

// NotifyWebhook fires a webhook event asynchronously if the service is configured.
// BUG FIX: Previously synchronous — slow webhook delivery would block workers.
// Now fires in a goroutine with its own timeout context.
func (p *Pool) NotifyWebhook(event string, userID, apiKeyID *string, data interface{}) {
	if userID == nil && apiKeyID == nil {
		return
	}
	// A row with both IDs was created by an account-owned API key. Dispatch as
	// that exact key principal; browser-user webhooks remain a separate scope.
	if apiKeyID != nil {
		userID = nil
	}
	if p.notifyWebhook != nil {
		p.notifyWebhook(event, userID, apiKeyID, data)
		return
	}
	if p.webhooks != nil {
		p.webhookMu.Lock()
		if p.webhooksClosed {
			p.webhookMu.Unlock()
			return
		}
		p.webhookWG.Add(1)
		p.webhookMu.Unlock()

		go func() {
			defer p.webhookWG.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			// Wait briefly for a dispatch slot instead of silently dropping events.
			// The webhook service has its own bounded delivery workers, so this
			// semaphore covers only lookup and queueing—not the retry chain.
			select {
			case p.webhookSem <- struct{}{}:
				defer func() { <-p.webhookSem }()
				p.webhooks.NotifyEvent(ctx, event, userID, apiKeyID, data)
			case <-ctx.Done():
				log.Printf("⚠️ Timed out waiting to dispatch %s webhook event", event)
			case <-p.ctx.Done():
			}
		}()
	}
}

// NewPool creates a new worker pool.
func NewPool(workers, queueSize int, db *database.DB, ext transcript.Extractor, sum *summary.Service) *Pool {
	ctx, cancel := context.WithCancel(context.Background())
	wakeBuffer := queueSize
	if wakeBuffer < workers {
		wakeBuffer = workers
	}
	if wakeBuffer < 1 {
		wakeBuffer = 1
	}
	pool := &Pool{
		wake:                   make(chan struct{}, wakeBuffer),
		workers:                workers,
		instanceID:             uuid.NewString(),
		leaseDuration:          5 * time.Minute,
		db:                     db,
		claimRetryInitialDelay: defaultClaimRetryInitialDelay,
		claimRetryMaxDelay:     defaultClaimRetryMaxDelay,
		leaseRecoveryGrace:     defaultLeaseRecoveryGrace,
		extractor:              ext,
		summarizer:             sum,
		transcriptFormatter:    transcriptformat.New(),
		timings:                diagnostics.NewAudioTimingTracker(diagnostics.AudioTimingOptions{}),
		webhookSem:             make(chan struct{}, 20), // Cap concurrent webhook goroutines
		chunkConcurrency:       3,
		transcriptionSem:       make(chan struct{}, 6),
		ctx:                    ctx,
		cancel:                 cancel,
	}
	if db != nil {
		pool.enqueueBackgroundJob = db.EnqueueBackgroundJob
		pool.ensureBackgroundJob = db.EnsureBackgroundJob
		pool.claimBackgroundJob = db.ClaimBackgroundJob
		pool.nextBackgroundJobWake = db.NextBackgroundJobWake
		pool.failBackgroundJob = db.FailBackgroundJobWithLeaseSnapshot
		pool.failAudioAfterSaveError = db.FailAudioTranscriptionAfterProcessingErrorWithLeaseSnapshot
	}
	return pool
}

// Start launches the worker goroutines.
// Go Pattern: The `go` keyword starts a new goroutine (lightweight thread).
// Each worker runs in its own goroutine, reading from the shared jobs channel.
func (p *Pool) Start() {
	log.Printf("🚀 Starting %d event-driven background workers", p.workers)
	for i := 0; i < p.workers; i++ {
		p.wg.Add(1)
		go p.worker(i) // Launch worker goroutine
	}
}

// Stop gracefully shuts down all workers.
// Go Pattern: Close the channel + cancel the context + wait for completion.
func (p *Pool) Stop() {
	p.stopOnce.Do(func() {
		log.Println("⏹️  Stopping workers...")
		p.stateMu.Lock()
		p.stopped = true
		p.stateMu.Unlock()
		// Durable jobs remain leased and are reclaimed after lease expiry if an
		// in-flight operation cannot finish before shutdown.
		p.cancel()
		p.wg.Wait()
		log.Println("✅ All workers stopped")

		// No worker can launch another dispatch now. Callers racing with Stop are
		// rejected under the mutex, while already-started dispatches finish before
		// the webhook service is shut down.
		p.webhookMu.Lock()
		p.webhooksClosed = true
		p.webhookMu.Unlock()
		p.webhookWG.Wait()
	})
}

// Submit adds a job to the queue.
// Work is persisted first; the channel is only a low-latency wake signal.
func (p *Pool) Submit(job Job) error {
	p.stateMu.RLock()
	stopped := p.stopped
	p.stateMu.RUnlock()
	if stopped {
		return fmt.Errorf("worker pool is stopping")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	inserted, err := p.enqueueDurableJob(ctx, job)
	// Database triggers persist the queue row in the same transaction as the
	// resource state change. Wake a worker when a job was inserted/refreshed or
	// when the refresh fails so it can recover an already-committed row as soon
	// as the database is reachable again.
	if inserted || err != nil {
		p.signalWorkers()
	}
	if err != nil {
		return err
	}
	if inserted {
		log.Printf("📥 Durable job queued: %s (type: %s)", job.ID, job.Type)
	}
	return nil
}

// SubmitBlocking adds a job to the queue and blocks until it can be queued
// or the provided context is canceled.
func (p *Pool) SubmitBlocking(ctx context.Context, job Job) error {
	p.stateMu.RLock()
	stopped := p.stopped
	p.stateMu.RUnlock()
	if stopped {
		return fmt.Errorf("worker pool is stopping")
	}
	inserted, err := p.enqueueDurableJob(ctx, job)
	if inserted || err != nil {
		p.signalWorkers()
	}
	if err != nil {
		return err
	}
	if inserted {
		log.Printf("📥 Durable job queued: %s (type: %s)", job.ID, job.Type)
	}
	return nil
}

func (p *Pool) enqueueDurableJob(ctx context.Context, job Job) (bool, error) {
	if p.enqueueBackgroundJob == nil {
		return false, errors.New("background job persistence is not configured")
	}
	if job.Type == JobAudioTranscription {
		var payload AudioPayload
		if json.Unmarshal(job.Payload, &payload) == nil && payload.AudioS3Key != "" {
			payload.TempFilePath = ""
			encoded, err := json.Marshal(payload)
			if err != nil {
				return false, err
			}
			job.Payload = encoded
		}
	}
	return p.enqueueBackgroundJob(ctx, string(job.Type), job.ID, job.Payload)
}

func (p *Pool) ensureDurableJob(ctx context.Context, job Job) (bool, error) {
	if p.ensureBackgroundJob == nil {
		return false, errors.New("background job persistence is not configured")
	}
	payload := job.Payload
	if len(payload) == 0 {
		payload = []byte(`{}`)
	}
	return p.ensureBackgroundJob(ctx, string(job.Type), job.ID, payload)
}

func (p *Pool) signalWorkers() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// QueueSize returns the current number of jobs in the queue.
func (p *Pool) QueueSize() int {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	count, err := p.db.CountQueuedBackgroundJobs(ctx)
	if err != nil {
		log.Printf("⚠️  Failed to count durable jobs: %v", err)
		return 0
	}
	return count
}

// WorkerCount returns the number of workers.
func (p *Pool) WorkerCount() int {
	return p.workers
}

// RecoverTranscriptJobs requeues pending/processing transcript jobs on startup.
func (p *Pool) RecoverTranscriptJobs(ctx context.Context, limit int) (int, error) {
	rows, err := p.db.ListRecoverableTranscripts(ctx, limit)
	if err != nil {
		return 0, err
	}

	requeued := 0
	var recoveryErrs []string
	for _, t := range rows {
		if t.Status == models.StatusCompleted || t.Status == models.StatusFailed {
			continue
		}
		job := Job{
			ID:        t.ID,
			Type:      JobTranscriptExtraction,
			Payload:   []byte(`{}`),
			CreatedAt: time.Now(),
		}
		created, err := p.ensureDurableJob(ctx, job)
		if err != nil {
			recoveryErrs = append(recoveryErrs, fmt.Sprintf("requeue %s: %v", t.ID, err))
			log.Printf("⚠️  Failed to requeue transcript %s during recovery: %v", t.ID, err)
		} else if created {
			p.Wake()
			requeued++
		}
	}

	if len(recoveryErrs) > 0 {
		return requeued, fmt.Errorf("transcript recovery completed with %d issue(s): %s", len(recoveryErrs), strings.Join(recoveryErrs, "; "))
	}

	return requeued, nil
}

// RecoverAudioJobs requeues pending/processing audio jobs on startup.
func (p *Pool) RecoverAudioJobs(ctx context.Context, limit int) (int, error) {
	rows, err := p.db.ListRecoverableAudioTranscriptions(ctx, limit)
	if err != nil {
		return 0, err
	}

	requeued := 0
	var recoveryErrs []string
	for _, at := range rows {
		if at.Status == "completed" {
			continue
		}

		payload := AudioPayload{
			AudioID:      at.ID,
			AudioS3Key:   at.AudioS3Key,
			OriginalName: at.OriginalName,
		}
		payloadJSON, err := json.Marshal(payload)
		if err != nil {
			recoveryErrs = append(recoveryErrs, fmt.Sprintf("marshal %s: %v", at.ID, err))
			log.Printf("⚠️  Failed to marshal audio job %s during recovery: %v", at.ID, err)
			continue
		}

		job := Job{
			ID:        at.ID,
			Type:      JobAudioTranscription,
			Payload:   payloadJSON,
			CreatedAt: time.Now(),
		}
		created, err := p.ensureDurableJob(ctx, job)
		if err != nil {
			recoveryErrs = append(recoveryErrs, fmt.Sprintf("requeue %s: %v", at.ID, err))
			log.Printf("Failed to requeue audio transcription %s during recovery: %v", at.ID, err)
		} else if created {
			p.Wake()
			requeued++
		}
	}

	if len(recoveryErrs) > 0 {
		return requeued, fmt.Errorf("audio recovery completed with %d issue(s): %s", len(recoveryErrs), strings.Join(recoveryErrs, "; "))
	}

	return requeued, nil
}

// RecoverSummaryJobs requeues summary records that were left pending or
// processing when the process stopped. The request options live on the summary
// row, so recovery does not depend on an in-memory queue.
func (p *Pool) RecoverSummaryJobs(ctx context.Context, limit int) (int, error) {
	rows, err := p.db.ListRecoverableSummaries(ctx, limit)
	if err != nil {
		return 0, err
	}

	requeued := 0
	var recoveryErrs []string
	for _, s := range rows {
		// A new video summary records its request before publication. If
		// a legacy row already has a result, its model belongs to that
		// output, never to a new request. Existing jobs retain their payload.
		requested := ""
		if strings.TrimSpace(s.SummaryText) == "" {
			requested = strings.TrimSpace(s.ModelUsed)
		}
		payload, err := json.Marshal(SummaryPayload{
			TranscriptID:  s.TranscriptID,
			Model:         requested,
			ExplicitModel: requested != "",
			Length:        s.Length,
			Style:         s.Style,
			ContentType:   s.ContentType,
			SummaryID:     s.ID,
		})
		if err != nil {
			recoveryErrs = append(recoveryErrs, fmt.Sprintf("marshal %s: %v", s.ID, err))
			continue
		}
		created, err := p.ensureDurableJob(ctx, Job{
			ID:        s.ID,
			Type:      JobSummaryGeneration,
			Payload:   payload,
			CreatedAt: time.Now(),
		})
		if err != nil {
			recoveryErrs = append(recoveryErrs, fmt.Sprintf("requeue %s: %v", s.ID, err))
		} else if created {
			p.Wake()
			requeued++
		}
	}

	if len(recoveryErrs) > 0 {
		return requeued, fmt.Errorf("summary recovery completed with %d issue(s): %s", len(recoveryErrs), strings.Join(recoveryErrs, "; "))
	}
	return requeued, nil
}

// RecoverAudioSummaryJobs ensures legacy/interrupted audio summary rows have a
// corresponding durable job.
func (p *Pool) RecoverAudioSummaryJobs(ctx context.Context, limit int) (int, error) {
	rows, err := p.db.ListRecoverableAudioSummaries(ctx, limit)
	if err != nil {
		return 0, err
	}
	requeued := 0
	var recoveryErrs []string
	for _, at := range rows {
		payload, err := json.Marshal(audioSummaryRecoveryPayload(at))
		if err != nil {
			recoveryErrs = append(recoveryErrs, fmt.Sprintf("marshal %s: %v", at.ID, err))
			continue
		}
		created, err := p.ensureDurableJob(ctx, Job{
			ID:        at.ID,
			Type:      JobAudioSummary,
			Payload:   payload,
			CreatedAt: time.Now(),
		})
		if err != nil {
			recoveryErrs = append(recoveryErrs, fmt.Sprintf("requeue %s: %v", at.ID, err))
			continue
		}
		if !created {
			continue
		}
		p.Wake()
		requeued++
	}
	if len(recoveryErrs) > 0 {
		return requeued, fmt.Errorf("audio summary recovery completed with %d issue(s): %s", len(recoveryErrs), strings.Join(recoveryErrs, "; "))
	}
	return requeued, nil
}

// RecoverAudioTranscriptFormattingJobs restores readability jobs whose source
// transcript already completed before a process restart.
func (p *Pool) RecoverAudioTranscriptFormattingJobs(ctx context.Context, limit int) (int, error) {
	rows, err := p.db.ListRecoverableAudioTranscriptFormatting(ctx, limit)
	if err != nil {
		return 0, err
	}
	requeued := 0
	var recoveryErrs []string
	for _, at := range rows {
		payload, err := json.Marshal(struct {
			AudioID string `json:"audio_id"`
		}{AudioID: at.ID})
		if err != nil {
			recoveryErrs = append(recoveryErrs, fmt.Sprintf("marshal %s: %v", at.ID, err))
			continue
		}
		created, err := p.ensureDurableJob(ctx, Job{
			ID:        at.ID,
			Type:      JobAudioTranscriptFormat,
			Payload:   payload,
			CreatedAt: time.Now(),
		})
		if err != nil {
			recoveryErrs = append(recoveryErrs, fmt.Sprintf("requeue %s: %v", at.ID, err))
			continue
		}
		if !created {
			continue
		}
		p.Wake()
		requeued++
	}
	if len(recoveryErrs) > 0 {
		return requeued, fmt.Errorf("transcript formatting recovery completed with %d issue(s): %s", len(recoveryErrs), strings.Join(recoveryErrs, "; "))
	}
	return requeued, nil
}

func audioSummaryRecoveryPayload(at models.AudioTranscription) AudioSummaryPayload {
	length := at.SummaryLength
	if length == "" {
		// Rows created before migration 039 use the historical default.
		length = "medium"
	}
	return AudioSummaryPayload{
		AudioID:     at.ID,
		ContentType: string(at.ContentType),
		Length:      length,
	}
}

// worker claims durable rows. The wake channel gives locally submitted jobs
// immediate pickup without continuously polling PostgreSQL.
func (p *Pool) worker(id int) {
	defer p.wg.Done() // Signal completion when this worker exits

	log.Printf("👷 Worker %d started", id)
	for p.ctx.Err() == nil {
		if p.runWorkerLoop(id) {
			return
		}
	}
}

// runWorkerLoop isolates unexpected infrastructure panics from the worker
// supervisor. Job-handler panics are already converted to ordinary job errors
// by dispatchJob, but a panic elsewhere must not permanently reduce the pool.
func (p *Pool) runWorkerLoop(id int) (stopping bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("⚠️  Worker %d recovered from infrastructure panic: %v", id, recovered)
			stopping = false
		}
	}()

	retryDelay := p.claimRetryInitialDelay

	for {
		claimed, err := p.claimDurableJob()
		if err != nil {
			if p.ctx.Err() != nil {
				return true
			}
			log.Printf("⚠️  Worker %d failed to claim a job: %v", id, err)
			if !p.waitForClaimRetry(retryDelay) {
				return true
			}
			retryDelay = nextClaimRetryDelay(retryDelay, p.claimRetryMaxDelay)
			continue
		}
		retryDelay = p.claimRetryInitialDelay
		if claimed != nil {
			p.runClaimedJob(id, claimed)
			continue
		}

		nextWake, err := p.nextDurableJobWake()
		if err != nil {
			if p.ctx.Err() != nil {
				return true
			}
			log.Printf("⚠️  Worker %d failed to schedule deferred durable work: %v", id, err)
			if !p.waitForClaimRetry(retryDelay) {
				return true
			}
			retryDelay = nextClaimRetryDelay(retryDelay, p.claimRetryMaxDelay)
			continue
		}
		retryDelay = p.claimRetryInitialDelay
		if p.waitForWork(nextWake) {
			log.Printf("👷 Worker %d shutting down", id)
			return true
		}
	}
}

type leaseRecoverySignal struct {
	renew    chan struct{}
	stop     chan struct{}
	stopOnce sync.Once
}

// startLeaseRecoverySignal schedules claim attempts only while a durable job
// is actively leased. Successful heartbeats push the deadline forward, while a
// lost worker or unacknowledged terminal update eventually wakes the pool once
// the last confirmed lease can be reclaimed. This closes the lease-expiry gap
// without performing database work while the service is genuinely idle.
func (p *Pool) startLeaseRecoverySignal() *leaseRecoverySignal {
	recovery := &leaseRecoverySignal{
		renew: make(chan struct{}, 1),
		stop:  make(chan struct{}),
	}
	delay := p.leaseDuration + p.leaseRecoveryGrace
	if delay <= 0 {
		delay = 5*time.Minute + defaultLeaseRecoveryGrace
	}

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		timer := time.NewTimer(delay)
		defer timer.Stop()
		for {
			select {
			case <-p.ctx.Done():
				return
			case <-recovery.stop:
				return
			case <-recovery.renew:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(delay)
			case <-timer.C:
				p.signalWorkers()
				// Keep a bounded safety signal alive until the job is durably
				// acknowledged or the pool stops. This matters if PostgreSQL
				// recovers briefly after a missed heartbeat and fails again.
				timer.Reset(delay)
			}
		}
	}()
	return recovery
}

func (r *leaseRecoverySignal) renewLease() {
	select {
	case r.renew <- struct{}{}:
	default:
	}
}

func (r *leaseRecoverySignal) stopSignaling() {
	r.stopOnce.Do(func() { close(r.stop) })
}

func (p *Pool) claimDurableJob() (*models.BackgroundJob, error) {
	if p.claimBackgroundJob == nil {
		return nil, errors.New("background job claiming is not configured")
	}
	// Another goroutine in this pool can reclaim the same expired row.
	return p.claimBackgroundJob(p.ctx, p.instanceID+"/"+uuid.NewString(), p.leaseDuration)
}

func (p *Pool) nextDurableJobWake() (*time.Time, error) {
	if p.nextBackgroundJobWake == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(p.ctx, 5*time.Second)
	defer cancel()
	return p.nextBackgroundJobWake(ctx)
}

// waitForWork sleeps indefinitely when no durable work exists, or until the
// database-reported time that a queued retry or inherited lease can become
// claimable. The grace period avoids racing PostgreSQL's clock at the boundary.
func (p *Pool) waitForWork(nextWake *time.Time) bool {
	if nextWake == nil {
		select {
		case <-p.ctx.Done():
			return true
		case <-p.wake:
			return false
		}
	}

	delay := time.Until(nextWake.Add(p.leaseRecoveryGrace))
	if delay <= 0 {
		delay = p.leaseRecoveryGrace
		if delay <= 0 {
			delay = defaultLeaseRecoveryGrace
		}
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-p.ctx.Done():
		return true
	case <-p.wake:
		return false
	case <-timer.C:
		return false
	}
}

func (p *Pool) waitForClaimRetry(delay time.Duration) bool {
	if delay <= 0 {
		delay = defaultClaimRetryInitialDelay
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-p.ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func nextClaimRetryDelay(current, maximum time.Duration) time.Duration {
	if maximum <= 0 {
		maximum = defaultClaimRetryMaxDelay
	}
	if current <= 0 {
		return defaultClaimRetryInitialDelay
	}
	if current >= maximum || current > maximum/2 {
		return maximum
	}
	return current * 2
}

func (p *Pool) runClaimedJob(workerNumber int, claimed *models.BackgroundJob) {
	defer p.signalWorkers() // release the maintenance slot to sleepers
	if claimed.LockedBy == nil || (*claimed.LockedBy != p.instanceID && !strings.HasPrefix(*claimed.LockedBy, p.instanceID+"/")) {
		return
	}
	// Production claims must always carry the token assigned by PostgreSQL.
	// Never fall back to owner-only compatibility methods on a malformed job.
	if claimed.LeaseToken == nil || *claimed.LeaseToken == "" {
		log.Printf("Skipping durable job %s without a lease token", claimed.ID)
		return
	}
	leaseRecovery := p.startLeaseRecoverySignal()
	var timing diagnostics.Attempt
	var closed atomic.Bool
	var heartbeatLost atomic.Bool
	jobCtx, cancelJob := context.WithCancel(p.ctx)
	defer cancelJob()
	job := Job{
		ctx:           jobCtx,
		timing:        &timing,
		claimedAt:     p.timings.Now(),
		claimNumber:   claimed.Attempts,
		leaseOwner:    *claimed.LockedBy,
		leaseToken:    *claimed.LeaseToken,
		alreadyClosed: &closed,
		QueueID:       claimed.ID,
		ID:            claimed.ResourceID,
		Type:          JobType(claimed.JobType),
		Payload:       claimed.Payload,
		CreatedAt:     claimed.CreatedAt,
	}
	started := time.Now()
	log.Printf("👷 Worker %d processing durable job %s: %s (type: %s, attempt: %d)",
		workerNumber, job.QueueID, job.ID, job.Type, claimed.Attempts)

	heartbeatDone := make(chan struct{})
	heartbeatStopped := make(chan struct{})
	go func() {
		defer close(heartbeatStopped)
		p.heartbeatJob(job.lease(), heartbeatDone, leaseRecovery, func() {
			if !closed.Load() {
				heartbeatLost.Store(true)
				cancelJob()
			}
		})
	}()
	err := p.dispatchJob(job)
	close(heartbeatDone)
	<-heartbeatStopped
	if isLeaseLostError(err) || (heartbeatLost.Load() && !closed.Load() && p.ctx.Err() == nil) {
		timing.Refine(diagnostics.OutcomeFailed, diagnostics.ErrorLeaseLost, false)
		leaseRecovery.stopSignaling()
		return
	}
	if errors.Is(err, errAudioStopped) {
		timing.Refine(diagnostics.OutcomeCancelled, diagnostics.ErrorCancelled, false)
		leaseRecovery.stopSignaling()
		return
	}
	var alreadyFailed *jobAlreadyFailedError
	if errors.As(err, &alreadyFailed) {
		timing.Refine(diagnostics.OutcomeFailed, diagnostics.ErrorNone, false)
		leaseRecovery.stopSignaling()
		log.Printf("❌ Worker %d: job %s failed after %s: %v", workerNumber, job.ID, time.Since(started).Round(time.Millisecond), err)
		return
	}

	if p.ctx.Err() != nil {
		timing.Refine(diagnostics.OutcomeCancelled, diagnostics.ErrorCancelled, false)
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 10*time.Second)
		releaseErr := p.db.ExpireBackgroundJobLeaseWithLease(releaseCtx, job.lease())
		releaseCancel()
		if releaseErr != nil {
			log.Printf("⚠️  Worker %d could not release job %s during shutdown: %v", workerNumber, job.QueueID, releaseErr)
		} else {
			leaseRecovery.stopSignaling()
			log.Printf("⏹️  Worker %d released job %s for immediate recovery", workerNumber, job.QueueID)
		}
		return
	}
	markCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err != nil {
		failureMessage := err.Error()
		switch job.Type {
		case JobSummaryGeneration, JobAudioSummary:
			failureMessage = summary.PublicErrorMessage(err)
		case JobAudioTranscription:
			failureMessage = publicAudioFailureMessage(err)
		case JobTranscriptExtraction:
			failureMessage = publicVideoFailureMessage(err)
		case JobAudioTranscriptFormat:
			failureMessage = "Paragraph layout could not finish. The original transcript is still available."
		}
		if isRetryableError(err) || job.Type == JobAudioWaveform {
			delay := time.Duration(1<<min(claimed.Attempts, 8)) * time.Second
			var whisperErr *audio.WhisperAPIError
			if errors.As(err, &whisperErr) && whisperErr.RetryAfter > delay {
				delay = whisperErr.RetryAfter
			}
			var summaryErr *summary.ProviderError
			if errors.As(err, &summaryErr) && summaryErr.RetryAfter > delay {
				delay = summaryErr.RetryAfter
			}
			err = &retryableJobError{err: err, delay: delay}
		}
		var retryable *retryableJobError
		if errors.As(err, &retryable) && (claimed.Attempts < claimed.MaxAttempts || job.Type == JobAccountDeletion) {
			// Account deletion is a privacy guarantee, not ordinary best-effort
			// background work. Reset its attempt counter whenever it is safely
			// requeued so a long provider outage cannot strand user data.
			resetAttempts := job.Type == JobAccountDeletion
			if markErr := p.db.RequeueBackgroundJobWithLease(markCtx, job.lease(), failureMessage, retryable.delay, resetAttempts); markErr != nil {
				if isLeaseLostError(markErr) {
					timing.Refine(diagnostics.OutcomeFailed, diagnostics.ErrorLeaseLost, false)
					leaseRecovery.stopSignaling()
				}
				log.Printf("⚠️  Failed to requeue durable job %s: %v", job.QueueID, markErr)
			} else {
				timing.Refine(diagnostics.OutcomeRetryableError, diagnostics.ErrorNone, true)
				leaseRecovery.stopSignaling()
				p.signalWorkers()
				log.Printf("↻ Worker %d: job %s will retry in %s: %v", workerNumber, job.ID, retryable.delay.Round(time.Second), err)
			}
			return
		}
		if job.Type == JobAccountDeletion {
			if updateErr := p.db.FailAccountDeletion(markCtx, job.ID, err.Error()); updateErr != nil {
				log.Printf("⚠️  Failed to mark account deletion %s failed: %v", job.ID, updateErr)
			}
		}
		if result, markErr := p.failDurableJob(markCtx, job.lease(), failureMessage); markErr != nil {
			if isLeaseLostError(markErr) {
				timing.Refine(diagnostics.OutcomeFailed, diagnostics.ErrorLeaseLost, false)
				leaseRecovery.stopSignaling()
			}
			log.Printf("⚠️  Failed to mark durable job %s failed: %v", job.QueueID, markErr)
		} else {
			// The job is terminal even when the resource was already failed.
			// Refine preserves a completed, skipped or cancelled outcome.
			timing.Refine(diagnostics.OutcomeFailed, diagnostics.ErrorNone, false)
			leaseRecovery.stopSignaling()
			if result.Changed {
				switch job.Type {
				case JobAudioTranscription:
					// A provider or save failure must leave the only copy available for retry.
					if failureMessage == InvalidAudioSourceMessage() && hasLocalAudioSourcePayload(job.Payload) {
						p.cleanupTerminalLocalAudioSource(markCtx, job.ID, job.QueueID)
					}
					p.finishAudioFailure(result.Audio)
				case JobSummaryGeneration:
					p.notifySummaryFailure(result.SummaryFailure)
				case JobTranscriptExtraction:
					p.notifyTranscriptFailure(markCtx, result.Transcript)
				}
			}
		}
		log.Printf("❌ Worker %d: job %s failed after %s: %v", workerNumber, job.ID, time.Since(started).Round(time.Millisecond), err)
		return
	}
	if !closed.Load() {
		if err := p.db.CompleteBackgroundJobWithLease(markCtx, job.lease()); err != nil {
			if isLeaseLostError(err) {
				timing.Refine(diagnostics.OutcomeFailed, diagnostics.ErrorLeaseLost, false)
				leaseRecovery.stopSignaling()
			}
			log.Printf("⚠️  Failed to mark durable job %s complete: %v", job.QueueID, err)
			return
		}
	}
	leaseRecovery.stopSignaling()
	log.Printf("✅ Worker %d: job %s completed in %s", workerNumber, job.ID, time.Since(started).Round(time.Millisecond))
}

func (p *Pool) heartbeatJob(lease database.JobLease, done <-chan struct{}, leaseRecovery *leaseRecoverySignal, onLeaseLost func()) {
	ticker := time.NewTicker(p.leaseDuration / 3)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-p.ctx.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := p.db.HeartbeatBackgroundJobWithLease(ctx, lease, p.leaseDuration)
			cancel()
			if err != nil {
				log.Printf("⚠️  Background job %s heartbeat failed: %v", lease.JobID, err)
				if errors.Is(err, database.ErrJobLeaseLost) {
					if onLeaseLost != nil {
						onLeaseLost()
					}
					return
				}
			} else {
				leaseRecovery.renewLease()
			}
		}
	}
}

func (p *Pool) dispatchJob(job Job) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("worker panic: %v", recovered)
		}
	}()
	if p.dispatchOverride != nil {
		return p.dispatchOverride(job)
	}
	switch job.Type {
	case JobTranscriptExtraction:
		return p.processTranscript(job)
	case JobSummaryGeneration:
		return p.processSummary(job)
	case JobAudioTranscription:
		return p.processAudioTranscription(job)
	case JobType("admin_backfill"):
		return p.processBackfill(job)
	case JobAudioWaveform:
		return p.processAudioWaveform(job)
	case JobAudioSummary:
		return p.processAudioSummary(job)
	case JobAudioTranscriptFormat:
		return p.processAudioTranscriptFormatting(job)
	case JobType("auth_email"):
		return p.processAuthEmail(job)
	case JobAccountDeletion:
		return p.processAccountDeletion(job)
	default:
		return fmt.Errorf("unknown job type: %s", job.Type)
	}
}

// processTranscript handles transcript extraction jobs.
func (p *Pool) processTranscript(job Job) error {
	ctx := job.context(p.ctx)

	// Get the transcript record from the database
	t, err := p.db.GetTranscript(ctx, job.ID)
	if err != nil {
		return fmt.Errorf("failed to get transcript: %w", err)
	}
	if t.Status == models.StatusCompleted || t.Status == models.StatusFailed {
		// A worker may crash after saving the resource but before acknowledging
		// the queue row. Treat that replay as success instead of doing paid work
		// twice or overwriting a terminal user-visible result.
		return nil
	}

	// Update status to processing under the active lease
	started, err := p.db.StartTranscriptWithLease(ctx, job.lease(), t.ID)
	if err != nil {
		return fmt.Errorf("failed to update status: %w", err)
	}
	if !started {
		return nil
	}
	t.Status = models.StatusProcessing

	durationReserved := false
	ctx = transcript.WithDurationGuard(p.dispatchContext(ctx, job), func(ctx context.Context, seconds float64, preview bool) error {
		if preview {
			return p.db.CheckTranscriptionDuration(ctx, t.UserID, t.APIKeyID, t.ID, seconds, p.usageDefaults)
		}
		durationReserved = true
		return p.db.ReserveTranscriptionDuration(ctx, t.UserID, t.APIKeyID, t.ID, seconds, p.usageDefaults)
	})
	// Extract the transcript (supports YouTube, Vimeo, and other yt-dlp sites)
	result, err := p.extractor.ExtractFromURL(ctx, t.YouTubeURL, t.YouTubeID)
	if isLeaseLostError(err) {
		return err
	}
	if err != nil {
		return fmt.Errorf("extraction failed: %w", err)
	}

	t.Title = result.Title
	t.ChannelName = result.ChannelName
	if err := func() error {
		if durationReserved {
			return nil
		}
		return p.db.ReserveTranscriptionDuration(ctx, t.UserID, t.APIKeyID, t.ID, float64(result.Duration), p.usageDefaults)
	}(); err != nil {
		if isLeaseLostError(err) {
			return err
		}
		return fmt.Errorf("Monthly transcription limit reached or duration unavailable: %w", err)
	}
	t.Duration = result.Duration
	t.Language = result.Language
	t.TranscriptText = result.Transcript
	t.WordCount = result.WordCount
	t.Status = models.StatusCompleted
	t.ErrorMessage = ""

	segments := make([]models.MediaSegment, 0, len(result.Segments))
	for _, segment := range result.Segments {
		startMS := segment.StartMS
		endMS := segment.EndMS
		segments = append(segments, models.MediaSegment{
			StartMS: &startMS,
			EndMS:   &endMS,
			Text:    segment.Text,
		})
	}
	if err := p.db.CompleteTranscriptWithSegmentsWithLease(ctx, job.lease(), t, segments); err != nil {
		return fmt.Errorf("failed to save transcript and evidence: %w", err)
	}
	job.markClosed()

	p.NotifyWebhook("transcript.completed", t.UserID, t.APIKeyID, t) // MTA-18

	p.finishBatch(ctx, t.BatchID)
	return nil
}

// Success and failure can both be the last member of a mixed batch. Claim
// once, independently of any heartbeat that noticed the committed member.
func (p *Pool) finishBatch(ctx context.Context, batchID *string) {
	if batchID == nil || p.db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	batch, err := p.db.ClaimBatchCompletion(ctx, *batchID)
	if err != nil {
		log.Printf("Failed to update batch counts for %s: %v", *batchID, err)
		return
	}
	if batch != nil {
		p.NotifyWebhook("batch.completed", batch.UserID, batch.APIKeyID, batch)
	}
}

func (p *Pool) notifyTranscriptFailure(ctx context.Context, snapshot *models.Transcript) {
	if snapshot == nil {
		return
	}
	p.NotifyWebhook("transcript.failed", snapshot.UserID, snapshot.APIKeyID, snapshot)
	p.finishBatch(ctx, snapshot.BatchID)
}

// A worker may have saved a terminal result but exited before closing the
// queue row. Only a reservation that never reached dispatch is still present.
// Finish through FailBackgroundJob so the refund is atomic with queue closure.
// Its conditional resource update leaves the existing result and reason intact.
func finishSkippedSummary(pending json.RawMessage) error {
	if len(pending) > 0 {
		return errors.New("summary ended before provider dispatch")
	}
	return nil
}

func (j Job) summaryLease() database.SummaryLease {
	return database.SummaryLease{JobID: j.QueueID, Owner: j.leaseOwner, Token: j.leaseToken}
}

func (p *Pool) notifySummaryFailure(snapshot *database.SummaryFailureSnapshot) {
	if snapshot == nil {
		return
	}
	p.NotifyWebhook("summary.failed", snapshot.UserID, snapshot.APIKeyID, map[string]interface{}{
		"transcript_id": snapshot.TranscriptID,
		"summary_id":    snapshot.SummaryID,
		"error":         snapshot.Error,
	})
}

// processSummary handles AI summary generation jobs.
func (p *Pool) processSummary(job Job) error {
	ctx := job.context(p.ctx)

	// Parse the job payload
	var payload SummaryPayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		return fmt.Errorf("invalid summary payload: %w", err)
	}

	s, err := p.db.GetSummary(ctx, payload.SummaryID)
	if err != nil {
		return fmt.Errorf("summary job not found: %w", err)
	}
	if s.Status == models.StatusCompleted || s.Status == models.StatusFailed {
		return finishSkippedSummary(payload.PendingUsage)
	}
	if err := p.db.StartSummary(ctx, job.summaryLease(), s.ID); err != nil {
		return err
	}
	t, err := p.db.GetTranscript(ctx, s.TranscriptID)
	if err != nil {
		return fmt.Errorf("transcript not found: %w", err)
	}
	if t.Status != models.StatusCompleted {
		return fmt.Errorf("transcript not ready (status: %s)", t.Status)
	}

	// Generate the summary
	opts := summary.Options{
		Model:       payload.modelForDispatch(s),
		Length:      payload.Length,
		Style:       payload.Style,
		ContentType: payload.ContentType,
	}

	segments, err := p.ensureMediaSegments(ctx, job.lease(), "transcript", t.ID, t.Title, t.TranscriptText)
	if err != nil {
		return fmt.Errorf("load transcript evidence: %w", err)
	}
	var dispatchCtx context.Context
	if len(payload.PendingUsage) > 0 || len(payload.UsageDispatch) > 0 {
		dispatchCtx = p.withSummarySlot(ctx, job)
	} else {
		dispatchCtx = p.dispatchContext(ctx, job)
	}
	result, err := p.summarizer.SummarizeEvidence(
		dispatchCtx,
		evidenceservice.ToSummarySegments(segments, t.Title),
		opts,
	)
	if err != nil {
		return fmt.Errorf("summary generation failed: %w", err)
	}

	// Save to database
	keyPointsJSON, _ := json.Marshal(result.KeyPoints)
	evidenceJSON, _ := json.Marshal(result.Evidence)

	s.ModelUsed = result.Model
	s.PromptUsed = result.Prompt
	s.SummaryText = result.Summary
	s.KeyPoints = keyPointsJSON
	s.Evidence = evidenceJSON
	s.Status = models.StatusCompleted
	s.ErrorMessage = ""
	if err := p.db.UpdateSummary(ctx, s, job.summaryLease()); err != nil {
		return err
	}

	p.NotifyWebhook("summary.completed", t.UserID, t.APIKeyID, s)
	return nil
}

func (p *Pool) processAudioSummary(job Job) (retErr error) {
	ctx := job.context(p.ctx)
	var payload AudioSummaryPayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		return fmt.Errorf("invalid audio summary payload: %w", err)
	}
	at, err := p.db.GetAudioTranscription(ctx, payload.AudioID)
	if err != nil {
		return fmt.Errorf("audio summary item not found: %w", err)
	}
	if !payload.TitleOnly && at.SummaryStatus == "completed" {
		if payload.Automatic && payload.TitleSource != "" {
			payload.TitleOnly = true
		} else {
			return finishSkippedSummary(payload.PendingUsage)
		}
	}
	if !payload.Automatic && at.SummaryStatus == "failed" {
		return finishSkippedSummary(payload.PendingUsage)
	}
	if at.Status != "completed" || strings.TrimSpace(at.TranscriptText) == "" {
		return fmt.Errorf("audio transcription is not ready for summarization")
	}

	enabled := true
	var preferenceErr error
	if payload.Automatic {
		preferenceErr = p.db.GetContext(ctx, &enabled, `SELECT COALESCE(p.automatic_summaries,true) FROM audio_transcriptions a LEFT JOIN api_keys k ON k.id=a.api_key_id LEFT JOIN processing_preferences p ON p.user_id=COALESCE(a.user_id,k.user_id) WHERE a.id=$1`, at.ID)
	}

	var (
		summaryAttempt  diagnostics.Attempt
		summaryStarted  time.Time
		summaryStages   = diagnostics.NewUnknownStageBreakdown()
		summaryOutcome  = diagnostics.OutcomeFailed
		summaryErrCat   = diagnostics.ErrorNone
		summarySaved    bool
		recordTiming    bool
		summaryFinished bool
	)
	// A title retry can retain the original payload after the user turned
	// summaries off. The skipped summary must not accrue another attempt.
	titleRetry := preferenceErr == nil && !enabled && at.SummaryStatus == "skipped"
	if !payload.TitleOnly && !titleRetry {
		summaryAttempt = p.startTiming(job, payload.AudioID, diagnostics.AttemptSummary, 1)
		recordTiming = true
		defer func() {
			if !recordTiming || summaryFinished {
				return
			}
			if !summaryStarted.IsZero() && summaryStages.Summary.Status == diagnostics.StageUnknown {
				summaryStages.Summary = diagnostics.ObservedDuration(time.Since(summaryStarted))
			}
			if retErr != nil {
				summaryOutcome, summaryErrCat = classifySummaryTimingError(retErr)
			} else if summaryOutcome == diagnostics.OutcomeFailed {
				// dispatchJob recovers a panic after this defer unwinds.
				summaryErrCat = diagnostics.ErrorUnknown
			}
			summaryAttempt.Finish(diagnostics.AttemptUpdate{
				Stages:        summaryStages,
				HasStages:     true,
				Outcome:       summaryOutcome,
				ErrorCategory: summaryErrCat,
				SummarySaved:  summarySaved,
			})
		}()
	}

	if payload.Automatic {
		// Return after registering the attempt so lookup failures are counted.
		if preferenceErr != nil {
			return preferenceErr
		}
		if !enabled {
			payload.TitleOnly = true
			if err := p.db.SkipAudioSummary(ctx, job.summaryLease(), at.ID, "Automatic summaries are disabled"); err != nil {
				return err
			}
			if recordTiming {
				summaryStages.Summary = diagnostics.OmittedStage()
				summaryOutcome = diagnostics.OutcomeSkipped
				summaryErrCat = diagnostics.ErrorNone
				summaryAttempt.Finish(diagnostics.AttemptUpdate{
					Stages:        summaryStages,
					HasStages:     true,
					Outcome:       summaryOutcome,
					ErrorCategory: summaryErrCat,
				})
				summaryFinished = true
			} else if at.SummaryStatus != "completed" {
				p.timings.RecordSummaryOmitted(at.ID)
			}
		}

		if payload.TitleOnly {
			return p.generateAudioTitle(ctx, job, at, payload.TitleSource)
		}
	}

	if payload.ContentType != "" {
		at.ContentType = models.AudioContentType(payload.ContentType)
	}
	if at.ContentType == "" {
		at.ContentType = models.ContentGeneral
	}
	if payload.Length == "" {
		payload.Length = "medium"
	}
	at.SummaryLength = payload.Length
	summaryStarted = time.Now()
	if err := p.db.StartAudioSummary(ctx, job.summaryLease(), at.ID); err != nil {
		return fmt.Errorf("mark audio summary processing: %w", err)
	}

	segments, err := p.ensureMediaSegments(ctx, job.lease(), "audio", at.ID, at.OriginalName, at.TranscriptText)
	if err != nil {
		return fmt.Errorf("load audio evidence: %w", err)
	}
	options := summary.Options{
		Model:       payload.Model,
		Length:      payload.Length,
		ContentType: string(at.ContentType),
		Style:       "bullet",
	}
	evidence := evidenceservice.ToSummarySegments(segments, at.OriginalName)
	var dispatchCtx context.Context
	if len(payload.PendingUsage) > 0 || len(payload.UsageDispatch) > 0 {
		dispatchCtx = p.withSummarySlot(ctx, job)
	} else if payload.Automatic {
		dispatchCtx = p.withJobUsage(ctx, job, at.UserID, at.APIKeyID, "summary")
	} else {
		dispatchCtx = p.dispatchContext(ctx, job)
	}
	result, err := p.summarizer.SummarizeAudioEvidence(dispatchCtx, evidence, options)
	// On long recordings a model sometimes leaves out the citations a summary must
	// carry: 4 of 106 did in the first backfill, and all 4 passed when run again.
	// One more run spares the person a failed summary, and stays cheap and bounded.
	var rejected *summary.StructuredOutputError
	if errors.As(err, &rejected) {
		log.Printf("↻ Audio summary %s was rejected; generating it once more: %v", at.ID, err)
		result, err = p.summarizer.SummarizeAudioEvidence(dispatchCtx, evidence, options)
	}
	if err != nil {
		if payload.Automatic && database.IsUsageCap(err) {
			if skipErr := p.db.SkipAudioSummary(ctx, job.summaryLease(), at.ID, aiCapSkipMessage); skipErr != nil {
				return skipErr
			}
			summaryStages.Summary = diagnostics.ObservedDuration(time.Since(summaryStarted))
			summaryOutcome = diagnostics.OutcomeSkipped
			summaryErrCat = diagnostics.ErrorUsageCap
			return nil
		}
		return fmt.Errorf("generate audio summary: %w", err)
	}

	at.SummaryText = result.Summary
	at.KeyPoints, _ = json.Marshal(result.KeyPoints)
	at.ActionItems, _ = json.Marshal(result.ActionItems)
	at.Decisions, _ = json.Marshal(result.Decisions)
	at.SummaryEvidence, _ = json.Marshal(result.Evidence)
	at.SummaryModel = result.Model
	at.SummaryStatus = "completed"
	at.SummaryErrorMessage = ""
	if err := p.db.UpdateAudioSummary(ctx, at, job.summaryLease()); err != nil {
		return fmt.Errorf("save audio summary: %w", err)
	}
	summaryStages.Summary = diagnostics.ObservedDuration(time.Since(summaryStarted))
	summaryOutcome = diagnostics.OutcomeSucceeded
	summarySaved = true
	if recordTiming {
		summaryAttempt.Finish(diagnostics.AttemptUpdate{
			Stages:       summaryStages,
			HasStages:    true,
			Outcome:      summaryOutcome,
			SummarySaved: summarySaved,
		})
		summaryFinished = true
	}
	if payload.Automatic {
		// An optional title may use the remaining quota after the summary.
		if err := p.generateAudioTitle(ctx, job, at, payload.TitleSource); err != nil {
			log.Printf("Automatic title failed for audio %s: %v", at.ID, err)
		}
	}
	return nil
}

func (p *Pool) generateAudioTitle(ctx context.Context, job Job, at *models.AudioTranscription, source string) error {
	// Keep names a person chose, such as a named Voice Memo or a manual rename.
	// Only placeholders without a manual edit get a generated title.
	if source != "" && !at.TitleManuallySet && at.OriginalName == source && isGeneratedRecordingName(at.OriginalName) {
		text := at.TranscriptText
		if len(text) > 12000 {
			text = strings.ToValidUTF8(text[:12000], "")
		}
		dispatchCtx := p.withJobUsage(ctx, job, at.UserID, at.APIKeyID, "title")
		dispatchCtx = p.db.WithAutomaticTitleGuard(dispatchCtx, at.ID, source, at.UserID, at.APIKeyID)
		title, _, err := p.summarizer.GenerateTitle(dispatchCtx, text)
		// A joined refund failure needs to reach the worker even after a rename.
		if err == database.ErrTitleChanged {
			return nil
		}
		if err != nil {
			log.Printf("Automatic title failed for audio %s: %v", at.ID, err)
			return err
		} else if title = strings.Trim(strings.TrimSpace(title), "\""); title != "" && len([]rune(title)) <= 160 {
			// Compare-and-swap protects a rename made during the provider call.
			if err := p.db.SaveGeneratedAudioTitle(ctx, job.summaryLease(), at.ID, at.SourceRevision, source, title); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *Pool) ensureMediaSegments(
	ctx context.Context, lease database.JobLease,
	itemType, itemID, itemTitle, text string,
) ([]models.MediaSegment, error) {
	segments, err := p.db.ListMediaSegments(ctx, itemType, itemID)
	if err != nil {
		return nil, err
	}
	if len(segments) > 0 {
		return segments, nil
	}
	legacy := evidenceservice.ChunkText(text, 1_200)
	if len(legacy) == 0 {
		return nil, fmt.Errorf("no evidence could be created for %s", itemTitle)
	}
	if err := p.db.EnsureLegacyMediaSegments(ctx, itemType, itemID, text, legacy, &lease); err != nil {
		return nil, err
	}
	return p.db.ListMediaSegments(ctx, itemType, itemID)
}

// A stop or deletion can make the guarded publication a no-op. Keep that
// distinct from a failed database write, even when both happen during save.
var errAudioStopped = errors.New("audio transcription stopped before completion")

// Progress is best effort. A transient reporting error must not repeat a paid
// request, but a revoked claim must stop the attempt immediately.
func (p *Pool) audioProgress(ctx context.Context, lease database.JobLease, id, stage string, progress int) error {
	err := p.db.UpdateAudioProcessingWithLease(ctx, lease, id, stage, progress)
	if isLeaseLostError(err) {
		return err
	}
	if err != nil {
		log.Printf("Audio progress update failed during %s: %v", stage, err)
	}
	return nil
}

// processAudioTranscription handles audio transcription jobs via Whisper API.
func (p *Pool) processAudioTranscription(job Job) (retErr error) {
	ctx := job.context(p.ctx)
	lease := job.lease()

	// Parse the job payload
	var payload AudioPayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		return fmt.Errorf("invalid audio payload: %w", err)
	}

	// Get the audio transcription record from the database
	at, err := p.db.GetAudioTranscription(ctx, payload.AudioID)
	if err != nil {
		return fmt.Errorf("failed to get audio transcription: %w", err)
	}
	if at.Status == "completed" || at.Status == "failed" {
		return nil
	}
	// Remember whether a retry started with earlier words. Only this
	// attempt's own publication can replace them, so this snapshot stays
	// valid even if a later read fails.
	startedWithEarlierTranscript := strings.TrimSpace(at.TranscriptText) != ""

	attempt := p.startTiming(job, at.ID, diagnostics.AttemptTranscription, at.RetryCount+1)
	stages := diagnostics.NewUnknownStageBreakdown()
	metrics := diagnostics.AttemptMetrics{}
	currentStage := "availability"
	var prepStart time.Time
	var saveStart time.Time
	published := false
	defer func() {
		if published {
			return
		}
		if !prepStart.IsZero() && stages.Preparation.Status == diagnostics.StageUnknown {
			stages.Preparation = diagnostics.ObservedDuration(time.Since(prepStart))
		}
		if !saveStart.IsZero() && stages.Save.Status == diagnostics.StageUnknown {
			stages.Save = diagnostics.ObservedDuration(time.Since(saveStart))
		}
		outcome, errCat := classifyAudioTimingError(retErr, currentStage)
		if retErr == nil {
			// A panic unwinds this defer before dispatchJob recovers.
			outcome, errCat = diagnostics.OutcomeFailed, diagnostics.ErrorUnknown
		}
		attempt.Finish(diagnostics.AttemptUpdate{
			Stages:        stages,
			HasStages:     true,
			Outcome:       outcome,
			ErrorCategory: errCat,
			Metrics:       metrics,
		})
	}()

	if err := p.audioTranscriber.CheckAvailability(); err != nil {
		return err
	}

	retryCount, started, err := p.db.StartAudioTranscription(ctx, lease, at.ID)
	if err != nil {
		return err
	}
	if !started {
		return errAudioStopped
	}
	at.RetryCount = retryCount
	at.Status = "processing"
	at.ProcessingStage = "starting"
	at.ProcessingProgress = 5
	log.Printf("🎙️  Audio job %s started: %s (retry=%d, s3=%t)", at.ID, "[recording]", at.RetryCount, payload.AudioS3Key != "")

	prepStart = time.Now()
	currentStage = "preparation"

	workspace := newAudioAttemptWorkspace(p.audioTempRoot, at.ID)
	defer workspace.Cleanup()

	if workspace.useLocalSource(payload.TempFilePath) {
		log.Printf("📁 Audio job %s using local upload file %s", at.ID, workspace.sourcePath)
	} else {
		if payload.AudioS3Key == "" {
			payload.AudioS3Key = at.AudioS3Key
		}
		if p.audioStorage == nil || !p.audioStorage.IsConfigured() || payload.AudioS3Key == "" {
			currentStage = "storage"
			return fmt.Errorf("no local temp file or durable S3 key available")
		}
		currentStage = "storage"
		if err := p.audioProgress(ctx, lease, at.ID, "downloading", 10); err != nil {
			return err
		}
		log.Printf("⬇️  Audio job %s downloading source from storage key %s", at.ID, payload.AudioS3Key)
		downloadedPath, err := workspace.downloadSource(ctx, at.Filename, payload.AudioS3Key, p.audioStorage.DownloadFile)
		if err != nil {
			if isRetryableError(err) {
				return err
			}

			return fmt.Errorf("failed to download source audio: %w", err)
		}
		log.Printf("✅ Audio job %s downloaded source to %s", at.ID, downloadedPath)
		currentStage = "preparation"
	}

	sourcePath := workspace.sourcePath
	transcriptionPath := sourcePath

	fileInfo, err := os.Stat(sourcePath)
	if err != nil {

		return fmt.Errorf("failed to stat temp file: %w", err)
	}
	metrics.SourceBytes = diagnostics.Int64Ptr(fileInfo.Size())
	log.Printf("📊 Audio job %s source ready: %s (%.1fMB)", at.ID, filepath.Ext(sourcePath), bytesToMB(fileInfo.Size()))
	sourceDuration, probeErr := probeMediaDuration(ctx, sourcePath)
	if probeErr != nil {
		if IsInvalidAudioSourceError(probeErr) {
			log.Printf("❌ Audio job %s source validation failed: %v", at.ID, probeErr)
			return newPublicAudioError(InvalidAudioSourceMessage())
		}
		log.Printf("⚠️  Audio job %s could not probe source duration; using safe chunked recovery: %v", at.ID, probeErr)
	} else {
		metrics.SourceDurationMS = diagnostics.Int64Ptr(int64(sourceDuration * 1000))
		log.Printf("⏱️  Audio job %s source duration: %.1fs", at.ID, sourceDuration)
	}

	dispatchCtx := modelpolicy.WithReservation(p.dispatchContext(ctx, job), func(ctx context.Context) error {
		err := p.db.ReserveTranscriptionDuration(ctx, at.UserID, at.APIKeyID, at.ID, sourceDuration, p.usageDefaults)
		if database.IsUsageCap(err) {
			if sourceDuration <= 0 {
				return newPublicAudioError("We couldn't read this recording's duration. Try another supported audio file.")
			}
			return newPublicAudioError("Monthly transcription limit reached. Try again next month.")
		}
		return err
	})

	var transcriptionParts []string
	chunkSeconds := 0
	// Set instead of transcriptionParts for a model that returns no times.
	var pieces []audio.Piece
	// How long the audio really is, for bounding citations: the length of the
	// copy we prepare below, since ffmpeg decoded all of the source to make
	// it. The source's header is never used for this. Some headers only
	// estimate the length, in either direction, and raw .aac has none.
	var audioDuration float64
	// Set once audioDuration holds that measurement.
	audioDurationMeasured := false
	// If duration probing fails, prefer safe chunking. Splitting a short file into
	// one part costs little, while silently reverting to a single Whisper request
	// can recreate the long-silence hallucination this path is meant to contain.
	shouldChunkForRecovery := probeErr != nil || sourceDuration >= whisperDurationChunkThresholdSeconds
	byPiece := p.audioTranscriber.TimesByPiece()
	if fileInfo.Size() > whisperTargetBytes || requiresWhisperTranscode(sourcePath) || shouldChunkForRecovery || byPiece {
		if err := p.audioProgress(ctx, lease, at.ID, "transcoding", 25); err != nil {
			return err
		}
		compressedPath, err := workspace.transcodePath()
		if err != nil {
			return err
		}
		log.Printf("🎚️  Audio job %s preparing recording for Whisper: %s (%.1fMB)", at.ID, "[recording]", bytesToMB(fileInfo.Size()))
		lastLoggedTranscodeProgress := 25
		transcodeCtx, cancelTranscode := context.WithCancel(ctx)
		defer cancelTranscode()
		var transcodeLeaseLost atomic.Bool
		transcodeProgress := func(progress int) {
			if err := p.audioProgress(transcodeCtx, lease, at.ID, "transcoding", progress); err != nil {
				transcodeLeaseLost.Store(true)
				cancelTranscode()
				return
			}
			if progress >= lastLoggedTranscodeProgress+3 || progress >= 34 {
				lastLoggedTranscodeProgress = progress
				log.Printf("🎚️  Audio job %s transcode progress: %d%%", at.ID, progress)
			}
		}
		if err := transcodeForWhisper(transcodeCtx, sourcePath, compressedPath, transcodeProgress); err != nil {
			if transcodeLeaseLost.Load() {
				return database.ErrJobLeaseLost
			}

			if strings.Contains(strings.ToLower(err.Error()), "matches no streams") {
				return newPublicAudioError(noAudioTrackPublicMessage)
			}
			if IsInvalidAudioSourceError(err) {
				return newPublicAudioError(InvalidAudioSourceMessage())
			}
			return fmt.Errorf("failed to transcode large audio: %w", err)
		}

		compressedInfo, err := os.Stat(compressedPath)
		if err != nil {

			return fmt.Errorf("failed to stat compressed audio: %w", err)
		}

		log.Printf("🎚️  Transcoded recording for Whisper: %s %.1fMB -> %.1fMB",
			"[recording]",
			bytesToMB(fileInfo.Size()),
			bytesToMB(compressedInfo.Size()),
		)
		if preparedDuration, err := probeMediaDuration(ctx, compressedPath); err == nil {
			audioDuration = preparedDuration
			audioDurationMeasured = true
		} else {
			log.Printf("⚠️  Audio job %s could not measure its prepared audio; citations are bounded by the provider or chunk lengths: %v", at.ID, err)
		}

		if byPiece {
			if err := p.audioProgress(ctx, lease, at.ID, "chunking", 35); err != nil {
				return err
			}
			if pieces, err = audio.SplitAtPauses(ctx, compressedPath); err != nil {
				return fmt.Errorf("failed to split compressed audio: %w", err)
			}
			chunkSeconds = audio.MaxPieceSeconds
			log.Printf("🧩 Audio job %s split into %d piece(s) at pauses", at.ID, len(pieces))
		} else if compressedInfo.Size() > whisperTargetBytes || shouldChunkForRecovery {
			segmentSeconds := whisperInitialSegmentSeconds
			if shouldChunkForRecovery {
				segmentSeconds = whisperRecoverySegmentSeconds
			}
			for {
				if err := p.audioProgress(ctx, lease, at.ID, "chunking", 35); err != nil {
					return err
				}
				log.Printf("🧩 Audio job %s splitting compressed audio into %ds segments", at.ID, segmentSeconds)
				segmentPaths, err := splitAudioForWhisper(ctx, compressedPath, segmentSeconds)
				if err != nil {

					return fmt.Errorf("failed to split compressed audio: %w", err)
				}

				oversized := false
				largestSegmentBytes := int64(0)
				for _, segmentPath := range segmentPaths {
					info, err := os.Stat(segmentPath)
					if err != nil {

						return fmt.Errorf("failed to stat segment %s: %w", segmentPath, err)
					}
					if info.Size() > whisperTargetBytes {
						oversized = true
					}
					if info.Size() > largestSegmentBytes {
						largestSegmentBytes = info.Size()
					}
				}

				if !oversized {
					transcriptionParts = segmentPaths
					chunkSeconds = segmentSeconds
					log.Printf("🧩 Audio job %s split into %d segment(s) at %ds each for Whisper (largest %.1fMB)", at.ID, len(segmentPaths), segmentSeconds, bytesToMB(largestSegmentBytes))
					break
				}

				for _, segmentPath := range segmentPaths {
					_ = os.Remove(segmentPath)
				}
				log.Printf("🧩 Audio job %s segments still too large at %ds (largest %.1fMB); retrying smaller segments", at.ID, segmentSeconds, bytesToMB(largestSegmentBytes))
				segmentSeconds /= 2
				if segmentSeconds < 120 {

					return fmt.Errorf("chunked segments still exceed whisper size limits")
				}
			}
		} else {
			transcriptionPath = compressedPath
		}
	} else {
		log.Printf("🎙️  Audio job %s source can be sent directly to Whisper without transcoding", at.ID)
	}

	// Only chunked work is saved for resuming, so only it needs an identity.
	var fingerprint audio.Fingerprint
	if len(transcriptionParts) > 0 || byPiece {
		fingerprint = p.chunkFingerprint(ctx, at.ID, sourcePath, chunkSeconds)
	}

	stages.Preparation = diagnostics.ObservedDuration(time.Since(prepStart))
	metrics.ChunkCount = diagnostics.IntPtr(len(transcriptionParts) + len(pieces))

	var transcriptText string
	var language string
	var duration float64
	var transcriptionSegments []audio.TranscriptionSegment
	var omittedRanges []omittedAudioRange

	if len(transcriptionParts) == 0 && !byPiece {
		currentStage = "provider"
		stages.Checkpoint = diagnostics.OmittedStage()
		if err := p.audioProgress(ctx, lease, at.ID, "transcribing", 70); err != nil {
			return err
		}
		log.Printf("📝 Audio job %s sending single file to Whisper: %s", at.ID, "[audio]")
		// Single-file transcription
		var calls int
		var elapsed time.Duration
		result, err := p.transcribeMeasured(dispatchCtx, transcriptionPath, payload.OriginalName, func(d time.Duration) {
			calls++
			elapsed += d
		})
		metrics.ProviderCalls = diagnostics.IntPtr(calls)
		if calls > 0 {
			stages.Provider = diagnostics.ObservedDuration(elapsed)
		}
		if err != nil {
			log.Printf("❌ Whisper transcription failed for %s: %v", "[recording]", err)
			if isRetryableError(err) {
				return err
			}

			return fmt.Errorf("transcription failed: %w", err)
		}
		cleanedText, cleanedSegments, removedSegments := sanitizeTranscriptionResult(result)
		if removedSegments > 0 {
			log.Printf("🧹 Audio job %s removed %d repeated Whisper segment(s) from transcription output", at.ID, removedSegments)
		}
		transcriptText = cleanedText
		language = result.Language
		duration = result.Duration
		// Cap citations at the best length we have. A length we measured from
		// the prepared copy comes first. Next is the provider's, since it
		// decoded the whole file. A source sent as it is has only its header's
		// length, and a VBR header can be wrong in either direction, so it is
		// never used: with neither length, citations stay as the provider gave
		// them (0 means no cap), as they did before caps existed.
		capAt := 0.0
		switch {
		case audioDurationMeasured:
			capAt = audioDuration
		case result.Duration > 0:
			capAt = result.Duration
		}
		transcriptionSegments = audio.CapSegments(cleanedSegments, capAt)
	} else {
		currentStage = "provider"
		languageCounts := map[string]int{}
		// An unmeasured header length could clip the last chunk, so pass 0
		// instead: each chunk's own length still bounds its times.
		chunkDuration := 0.0
		if audioDurationMeasured {
			chunkDuration = audioDuration
		}
		if !byPiece {
			pieces = evenChunks(transcriptionParts, fingerprint.Preprocessing, chunkDuration)
		}
		chunkResults, chunkStats, chunkErr := p.transcribePieces(dispatchCtx, lease, at.ID, payload.OriginalName, pieces, fingerprint)
		if chunkStats.checkpointObserved {
			stages.Checkpoint = diagnostics.ObservedDuration(chunkStats.checkpointDuration)
			metrics.CheckpointHits = diagnostics.IntPtr(chunkStats.checkpointHits)
			metrics.CheckpointWrites = diagnostics.IntPtr(chunkStats.checkpointWrites)
		}
		metrics.ProviderCalls = diagnostics.IntPtr(chunkStats.providerCalls)
		if chunkStats.providerCalls > 0 {
			stages.Provider = diagnostics.ObservedDuration(chunkStats.providerDuration)
		} else if chunkErr == nil && chunkStats.checkpointHits > 0 {
			stages.Provider = diagnostics.OmittedStage()
		}
		if chunkErr != nil {
			log.Printf("❌ Whisper chunk transcription failed for %s: %v", "[recording]", chunkErr)
			if isRetryableError(chunkErr) {
				return chunkErr
			}

			return chunkErr
		}
		for _, result := range chunkResults {
			duration += result.Duration
			if result.Index > 0 {
				duration -= float64(fingerprint.Preprocessing.OverlapSeconds)
			}
			if result.Omitted != nil {
				omittedRanges = append(omittedRanges, *result.Omitted)
				continue
			}
			if result.Language != "" {
				languageCounts[result.Language]++
			}
		}
		transcriptText, transcriptionSegments = stitchChunks(chunkResults, fingerprint.Preprocessing.OverlapSeconds)
		if byPiece {
			transcriptText = audio.JoinPieces(transcriptionSegments)
			omittedRanges = pieceGaps(omittedRanges, pieces[len(pieces)-1].End)
		}
		language = pickDominantLanguage(languageCounts)
		if sourceDuration > 0 {
			duration = sourceDuration
		}
	}

	// Update the record with results
	saveStart = time.Now()
	currentStage = "save"
	if err := p.audioProgress(ctx, lease, at.ID, "stitching", 95); err != nil {
		return err
	}
	log.Printf("🧵 Audio job %s stitching transcription result", at.ID)
	latest, err := p.db.GetAudioTranscription(ctx, at.ID)
	if err == nil && latest.Status == "failed" {
		return errAudioStopped
	}
	// rejectReplacement keeps the earlier transcript without sending a
	// webhook. The database decides under the job lease whether earlier words
	// exist, so a failed read above cannot turn a rejection into a failure
	// notice. It reports handled=false only for a first attempt with no
	// earlier words, which still fails and notifies as before.
	rejectReplacement := func(reason string) (bool, error) {
		outcome, err := p.db.RejectAudioReplacementWithLease(ctx, lease, at.ID, reason)
		stages.Save = diagnostics.ObservedDuration(time.Since(saveStart))
		if err != nil {
			return true, p.handleAudioSaveError(ctx, job, at.ID, workspace.hasSharedLocalSource(), err)
		}
		if !outcome.Rejected {
			if startedWithEarlierTranscript {
				// The earlier words exist, so the row left the active
				// state: Stop or Delete won. Publish nothing.
				return true, errAudioStopped
			}
			return false, nil
		}
		p.finishRejectedAudioReplacement(job, attempt, stages, metrics, at.ID, outcome.RejectionReason, &published)
		return true, nil
	}
	stitchedText, stitchedSegments, stitchedRemovedSegments := sanitizeStitchedTranscription(transcriptText, transcriptionSegments)
	if stitchedRemovedSegments > 0 {
		log.Printf("🧹 Audio job %s removed %d repeated Whisper segment(s) after stitching", at.ID, stitchedRemovedSegments)
	}
	transcriptText = stitchedText
	transcriptionSegments = stitchedSegments

	at.TranscriptText = transcriptText
	at.Language = language
	at.Duration = duration
	at.WordCount = audio.CountWords(transcriptText)
	metrics.OmittedRanges = diagnostics.IntPtr(len(omittedRanges))
	if err := applyOmittedAudioDiagnostics(at, omittedRanges); err != nil {
		return err
	}

	// Treat empty transcripts as a processing failure so users can retry immediately
	// instead of seeing a misleading "completed" state that cannot be chatted with.
	if strings.TrimSpace(at.TranscriptText) == "" || at.WordCount == 0 {
		currentStage = "quality"
		if handled, err := rejectReplacement(models.EmptyReplacementReason); handled {
			return err
		}
		return newPublicAudioError(emptyTranscriptionErrorMessage(len(omittedRanges)))
	}

	if qualityErr := validateTranscriptionQuality(at.TranscriptText, at.Duration, transcriptionSegments); qualityErr != nil {
		currentStage = "quality"
		if handled, err := rejectReplacement(models.QualityRejectedReplacementReason(qualityErr.Error())); handled {
			return err
		}
		return newPublicAudioError("Transcription quality check failed: " + qualityErr.Error() + ". The original recording was saved, so you can re-transcribe it from the same audio.")
	}

	at.Status = "completed"
	at.ProcessingStage = "completed"
	at.ProcessingProgress = 100
	at.FormattedTranscript = ""
	at.FormattingModel = ""
	at.FormattingVersion = ""
	at.FormattingError = ""
	if p.transcriptFormatter != nil && p.transcriptFormatter.IsConfigured() {
		at.FormattingStatus = "pending"
	} else {
		at.FormattingStatus = "none"
	}

	segments := make([]models.MediaSegment, 0, len(transcriptionSegments))
	for _, segment := range transcriptionSegments {
		text := strings.TrimSpace(segment.Text)
		if text == "" {
			continue
		}
		startMS := int64(segment.Start * 1000)
		endMS := int64(segment.End * 1000)
		segments = append(segments, models.MediaSegment{
			StartMS: &startMS,
			EndMS:   &endMS,
			Text:    text,
		})
	}
	metrics.SegmentCount = diagnostics.IntPtr(len(segments))
	outcome, err := p.db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, lease, at, segments)
	stages.Save = diagnostics.ObservedDuration(time.Since(saveStart))
	if err != nil {
		return p.handleAudioSaveError(ctx, job, at.ID, workspace.hasSharedLocalSource(), err)
	}
	if outcome.Rejected {
		p.finishRejectedAudioReplacement(job, attempt, stages, metrics, at.ID, outcome.RejectionReason, &published)
		return nil
	}
	if !outcome.Published {
		return errAudioStopped
	}
	job.markClosed()
	// Stop at commit, before wake-up and webhook work.
	published = true
	attempt.Finish(diagnostics.AttemptUpdate{
		Stages: stages, HasStages: true, Metrics: metrics, Readable: true, Outcome: diagnostics.OutcomeSucceeded,
	})

	// Completion already enqueued derivative jobs (formatting, waveform, and
	// optional summary) inside the same database transaction. Wake workers
	// without calling Submit so a concurrent delete cannot be undone.
	p.Wake()
	committed := at
	if outcome.Audio != nil {
		committed = outcome.Audio
	}
	p.NotifyWebhook("audio.completed", committed.UserID, committed.APIKeyID, committed)
	if workspace.hasSharedLocalSource() {
		postCommit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		p.cleanupTerminalLocalAudioSource(postCommit, at.ID, job.QueueID)
		cancel()
	}
	log.Printf("✅ Audio transcription completed: %s (%s, %.0fs, %d words)",
		"[recording]", language, duration, at.WordCount)

	return nil
}

func isRetryableLocalFormattingDBError(err error) bool {
	if err == nil || isLeaseLostError(err) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, transcriptformat.ErrUnsafeRewrite) ||
		errors.Is(err, transcriptformat.ErrInvalidResponse) ||
		errors.Is(err, database.ErrAudioFormattingNotActive) {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if pgErr.ConstraintName == "processing_lease_fence" {
			return false
		}
		return pgErr.Code == "40P01" || pgErr.Code == "40001"
	}
	return false
}

func localFormattingRetryDelay(attempt int) time.Duration {
	return time.Duration(1<<min(max(attempt, 1), 8)) * time.Second
}

func (p *Pool) processAudioTranscriptFormatting(job Job) error {
	ctx := job.context(p.ctx)
	lease := job.lease()
	getAudio := p.getAudioForFormatting
	if getAudio == nil {
		getAudio = p.db.GetAudioTranscription
	}
	at, err := getAudio(ctx, job.ID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		wrapped := fmt.Errorf("failed to get audio for transcript formatting: %w", err)
		if isRetryableLocalFormattingDBError(wrapped) {
			return &retryableJobError{err: wrapped, delay: localFormattingRetryDelay(job.claimNumber)}
		}
		return wrapped
	}
	if at.FormattingStatus == "completed" && strings.TrimSpace(at.FormattedTranscript) != "" {
		return nil
	}
	if at.Status != "completed" || strings.TrimSpace(at.TranscriptText) == "" {
		return nil
	}

	startFormatting := p.startAudioFormatting
	if startFormatting == nil {
		startFormatting = p.db.StartAudioTranscriptFormattingWithLease
	}
	started, err := startFormatting(ctx, lease, at.ID)
	if err != nil {
		if isLeaseLostError(err) {
			return err
		}
		if isRetryableLocalFormattingDBError(err) {
			return &retryableJobError{err: err, delay: localFormattingRetryDelay(job.claimNumber)}
		}
		return err
	}
	if !started {
		return nil
	}

	formatFn := p.formatTranscript
	if formatFn == nil {
		formatter := p.transcriptFormatter
		if formatter == nil {
			formatter = transcriptformat.New()
		}
		formatFn = formatter.Format
	}
	failFormatting := p.failAudioFormatting
	if failFormatting == nil {
		failFormatting = p.db.FailAudioTranscriptFormattingWithLease
	}
	completeFormatting := p.completeAudioFormatting
	if completeFormatting == nil {
		completeFormatting = p.db.CompleteAudioTranscriptFormattingWithLease
	}

	// Deterministic local paragraph layout makes zero remote calls and zero AI
	// reservations, while still respecting lease cancellation on ctx.
	result, err := formatFn(ctx, at.TranscriptText)
	if isLeaseLostError(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if err != nil {
		message := "Paragraph layout could not finish. The original transcript is still available."
		if errors.Is(err, transcriptformat.ErrUnsafeRewrite) {
			message = "Paragraph layout was skipped because the result did not exactly preserve the original words. The original transcript is still available."
		}
		if saveErr := failFormatting(ctx, lease, at.ID, message); saveErr != nil {
			if isLeaseLostError(saveErr) {
				return saveErr
			}
			if errors.Is(saveErr, database.ErrAudioFormattingNotActive) {
				return nil
			}
			wrapped := fmt.Errorf("format transcript: %v; save failure: %w", err, saveErr)
			if isRetryableLocalFormattingDBError(saveErr) {
				return &retryableJobError{err: wrapped, delay: localFormattingRetryDelay(job.claimNumber)}
			}
			return wrapped
		}
		job.markClosed()
		return &jobAlreadyFailedError{err: fmt.Errorf("format transcript: %w", err)}
	}
	if result == nil || strings.TrimSpace(result.Text) == "" {
		message := "Paragraph layout could not produce saved output. The original transcript is still available."
		if saveErr := failFormatting(ctx, lease, at.ID, message); saveErr != nil {
			if isLeaseLostError(saveErr) {
				return saveErr
			}
			if errors.Is(saveErr, database.ErrAudioFormattingNotActive) {
				return nil
			}
			wrapped := fmt.Errorf("format transcript: empty output; save failure: %w", saveErr)
			if isRetryableLocalFormattingDBError(saveErr) {
				return &retryableJobError{err: wrapped, delay: localFormattingRetryDelay(job.claimNumber)}
			}
			return wrapped
		}
		job.markClosed()
		return &jobAlreadyFailedError{err: fmt.Errorf("format transcript: %w", transcriptformat.ErrInvalidResponse)}
	}
	if err := completeFormatting(ctx, lease, at.ID, at.SourceRevision, result.Text, result.Model, result.Version); err != nil {
		if isLeaseLostError(err) {
			return err
		}
		if errors.Is(err, database.ErrAudioFormattingNotActive) {
			return nil
		}
		if isRetryableLocalFormattingDBError(err) {
			return &retryableJobError{err: err, delay: localFormattingRetryDelay(job.claimNumber)}
		}
		return err
	}
	job.markClosed()
	log.Printf("✨ Transcript readability formatting completed: %s (model=%s, version=%s)", at.ID, result.Model, result.Version)
	return nil
}

func (p *Pool) transcribeMeasured(ctx context.Context, path, originalName string, observe func(time.Duration)) (*audio.TranscriptionResult, error) {
	select {
	case p.transcriptionSem <- struct{}{}:
		defer func() { <-p.transcriptionSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return p.transcribeFileWithRetry(ctx, path, originalName, 4, observe)
}

// chunkFingerprint names what this attempt's chunk results will come from. If
// the source cannot be read for hashing, the fingerprint stays incomplete and
// the attempt neither reuses nor saves chunks.
func (p *Pool) chunkFingerprint(ctx context.Context, audioID, sourcePath string, chunkSeconds int) audio.Fingerprint {
	source, err := fileSHA256(ctx, sourcePath)
	if err != nil {
		log.Printf("⚠️  Audio job %s could not identify its source, so chunk results will not be resumable: %v", audioID, err)
	}
	return p.audioTranscriber.Fingerprint(source, audio.Preprocessing{
		Codec: whisperPreparedCodec, Bitrate: whisperPreparedBitrate,
		SampleRate: whisperPreparedSampleRate, Channels: whisperPreparedChannels,
		ChunkSeconds: chunkSeconds, OverlapSeconds: whisperChunkOverlapSeconds,
	})
}

// stitchChunks joins the usable chunks in order, one paragraph per chunk.
func stitchChunks(results []chunkTranscription, overlapSeconds int) (string, []audio.TranscriptionSegment) {
	chunks := make([]audio.SpeechChunk, 0, len(results))
	for _, result := range results {
		if result.Omitted != nil {
			continue
		}
		chunks = append(chunks, audio.SpeechChunk{
			Index: result.Index, Start: result.Start, Duration: result.Duration,
			Overlap: float64(overlapSeconds), Text: result.Text, Segments: result.Segments,
		})
	}
	texts := make([]string, 0, len(chunks))
	var segments []audio.TranscriptionSegment
	for _, chunk := range audio.RemoveOverlap(chunks) {
		// A short last chunk can hold nothing its neighbour did not hear.
		if chunk.Text != "" {
			texts = append(texts, chunk.Text)
		}
		segments = append(segments, chunk.Segments...)
	}
	return strings.TrimSpace(strings.Join(texts, "\n\n")), segments
}

// pieceGaps decides which wordless pieces count as gaps in the transcript.
//
// Every recording has pauses of a few seconds. The 60-second chunks only ever
// reported a silence that filled one of them, so a silence here has to fill a
// whole minute too. Otherwise ordinary recordings would be marked partial, and
// a retry of a complete transcript would be rejected for losing speech.
// Uncertain words are always reported.
func pieceGaps(ranges []omittedAudioRange, recordingEnd float64) []omittedAudioRange {
	var gaps []omittedAudioRange
	for i := 0; i < len(ranges); i++ {
		gap := ranges[i]
		if gap.Kind != audio.SpeechSilence {
			gaps = append(gaps, gap)
			continue
		}
		for i+1 < len(ranges) && ranges[i+1].Kind == audio.SpeechSilence && ranges[i+1].Start <= gap.End {
			i++
			gap.End = ranges[i].End
		}
		gap.Start = math.Ceil(gap.Start/whisperRecoverySegmentSeconds) * whisperRecoverySegmentSeconds
		if gap.End < recordingEnd {
			gap.End = math.Floor(gap.End/whisperRecoverySegmentSeconds) * whisperRecoverySegmentSeconds
		}
		if gap.Start < gap.End {
			gaps = append(gaps, gap)
		}
	}
	return gaps
}

// evenChunks places chunks of equal length on the recording's timeline.
func evenChunks(paths []string, prep audio.Preprocessing, audioDuration float64) []audio.Piece {
	if audioDuration < prep.ChunkStart(len(paths)-1)-1 {
		// The recording cannot end before its last chunk starts, so this length
		// is wrong or unknown. Chunk lengths still bound the times. The second
		// of slack is for encoder padding, which can add a tiny extra chunk
		// right where the recording ends.
		audioDuration = 0
	}
	chunks := make([]audio.Piece, len(paths))
	for index, path := range paths {
		start := prep.ChunkStart(index)
		// The audio we sent sets the limit, whatever the provider says.
		end := start + float64(prep.ChunkSeconds)
		if audioDuration > 0 {
			end = max(start, min(end, audioDuration))
		}
		chunks[index] = audio.Piece{Path: path, Start: start, End: end}
	}
	return chunks
}

func (p *Pool) transcribePieces(
	ctx context.Context,
	lease database.JobLease,
	audioID, originalName string,
	pieces []audio.Piece,
	fingerprint audio.Fingerprint,
) ([]chunkTranscription, chunkTimingStats, error) {
	if len(pieces) == 0 {
		return nil, chunkTimingStats{}, nil
	}
	concurrency := min(max(1, p.chunkConcurrency), len(pieces))
	chunkCtx, cancel := context.WithCancel(providerguard.WithJob(ctx))
	defer cancel()
	// Stops handing out chunks but lets requests already sent finish.
	sendCtx, stopSending := context.WithCancel(chunkCtx)
	defer stopSending()

	// Finished work from earlier attempts, and from this one once it is saved.
	var saved *savedPieces
	var loadTime time.Duration
	if p.db != nil {
		started := time.Now()
		var err error
		saved, err = p.loadSavedPieces(chunkCtx, audioID, fingerprint)
		loadTime = time.Since(started)
		if err != nil {
			return nil, chunkTimingStats{checkpointDuration: loadTime, checkpointObserved: true}, err
		}
	}

	cutter, err := audio.NewCutter(chunkCtx, pieces)
	if err != nil {
		return nil, chunkTimingStats{}, err
	}
	defer cutter.Close()

	results := make([]chunkTranscription, len(pieces))
	indexes := make(chan int)
	var completed atomic.Int64
	var reported atomic.Int64 // The last percentage written.
	var providerNanos atomic.Int64
	var checkpointNanos atomic.Int64
	var providerCalls atomic.Int64
	var checkpointHits atomic.Int64
	var checkpointWrites atomic.Int64
	var checkpointObserved atomic.Bool
	checkpointNanos.Store(loadTime.Nanoseconds())
	var wg sync.WaitGroup

	hashes := make([]string, len(pieces))
	answers := make([]*audio.TranscriptionResult, len(pieces)) // For RecoverBlanks.

	send := func(ctx context.Context, piece audio.Piece) (*audio.TranscriptionResult, error) {
		return p.transcribeMeasured(ctx, piece.Path, originalName, func(d time.Duration) {
			providerCalls.Add(1)
			providerNanos.Add(d.Nanoseconds())
		})
	}
	// write saves a result, or only the progress when key is "". It uses ctx and
	// not chunkCtx: a sibling may have stopped new requests while this paid
	// result was in flight. Keep it for retry. The job context and lease still
	// enforce revocation.
	write := func(key string, encoded []byte) error {
		progress := 40 + completed.Load()*50/int64(len(pieces))
		if key == "" && progress <= reported.Load() {
			return nil
		}
		err := p.db.SaveAudioPieceWithLease(ctx, lease, audioID, int(progress), key, encoded)
		switch {
		case err == nil:
			reported.Store(progress)
		case isLeaseLostError(err):
		case key == "":
			// As in audioProgress, a reporting error must not repeat paid work.
			log.Printf("Audio progress update failed during transcribing: %v", err)
			return nil
		default:
			return &checkpointError{err}
		}
		return err
	}
	// save keeps a finished answer for a retry. A worker waits for it, so it
	// never pays for another piece while this one could still be lost.
	save := func(index int, result *audio.TranscriptionResult) error {
		if p.db == nil {
			return nil
		}
		// An incomplete fingerprint has no key, and an unexpected model
		// has no proof. Either way, saving the chunk would leave a row
		// that could never be reused. An answer with a problem is not
		// finished work: if it were saved, no later retry could send
		// that piece again.
		key := fingerprint.CheckpointKey(hashes[index])
		if key == "" || !fingerprint.AcceptsModel(result.Model) || pieces[index].Problem(result) != "" {
			return write("", nil)
		}
		started := time.Now()
		defer func() {
			checkpointNanos.Add(time.Since(started).Nanoseconds())
			checkpointObserved.Store(true)
		}()
		encoded, err := audio.EncodeCheckpoint(fingerprint, hashes[index], result)
		if err != nil {
			return &checkpointError{err}
		}
		if err := write(key, encoded); err != nil {
			return err
		}
		checkpointWrites.Add(1)
		saved.add(hashes[index], result)
		return nil
	}
	// place cleans an answer and puts it on the recording's timeline.
	place := func(index int, result *audio.TranscriptionResult) chunkTranscription {
		chunkStart, chunkLimit := pieces[index].Start, pieces[index].End
		if p.audioTranscriber.TimesByPiece() {
			result = audio.SpanWholePiece(result, chunkLimit-chunkStart)
		}
		cleanedText, cleanedSegments, removedSegments, kind, qualityErr := assessTranscriptionChunk(result)
		if problem := pieces[index].Problem(result); problem != "" {
			kind, qualityErr = audio.SpeechUncertain, errors.New(problem)
		}
		if removedSegments > 0 {
			log.Printf("🧹 Audio job %s removed %d repeated Whisper segment(s) from chunk %d/%d", audioID, removedSegments, index+1, len(pieces))
		}
		chunkEnd := chunkLimit
		if result.Duration > 0 {
			chunkEnd = min(chunkLimit, chunkStart+result.Duration)
		}
		chunkResult := chunkTranscription{
			Index: index, Start: chunkStart, Text: cleanedText, Language: result.Language, Duration: chunkEnd - chunkStart,
			Segments: audio.CapSegments(audio.ShiftSegments(cleanedSegments, chunkStart, index+1), pieces[index].LatestEnd()),
		}
		if qualityErr != nil {
			chunkResult.Omitted = &omittedAudioRange{
				Start: chunkStart, End: chunkEnd, Reason: qualityErr.Error(), Kind: kind,
			}
			log.Printf("⚠️  Audio job %s omitted chunk %d/%d (%.1fs-%.1fs): %v",
				audioID, index+1, len(pieces), chunkStart, chunkEnd, qualityErr)
		}
		return chunkResult
	}

	for workerIndex := 0; workerIndex < concurrency; workerIndex++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range indexes {
				log.Printf("📝 Audio job %s sending chunk %d/%d to Whisper", audioID, index+1, len(pieces))
				var result *audio.TranscriptionResult
				var err error
				checkpointStart := time.Now()
				hash, hashErr := fileSHA256(chunkCtx, pieces[index].Path)
				if hashErr != nil {
					checkpointNanos.Add(time.Since(checkpointStart).Nanoseconds())
					checkpointObserved.Store(true)
					results[index].Err = &checkpointError{hashErr}
					cancel()
					continue
				}
				hashes[index] = hash
				if p.db != nil {
					if result = saved.get(hash); result != nil {
						checkpointHits.Add(1)
					}
					checkpointObserved.Store(true)
				}
				checkpointNanos.Add(time.Since(checkpointStart).Nanoseconds())
				if result == nil {
					if result, err = send(chunkCtx, pieces[index]); err == nil {
						completed.Add(1)
						err = save(index, result)
					}
				} else {
					completed.Add(1)
					err = write("", nil)
				}
				pieces[index].Discard()
				if err != nil {
					results[index] = chunkTranscription{Index: index, Err: fmt.Errorf("chunk transcription failed (%d): %w", index+1, err)}
					if providerguard.IsPaused(err) {
						// Requests sent before the pause are paid for. Save
						// their chunks, so a retry does not buy them again.
						stopSending()
					} else {
						cancel()
					}
					continue
				}
				results[index] = place(index, result)
				if results[index].Omitted == nil || results[index].Text == "" {
					answers[index] = result
				}
			}
		}()
	}

sendLoop:
	for index := range pieces {
		if err := cutter.Cut(pieces[index]); err != nil {
			if sendCtx.Err() == nil {
				results[index] = chunkTranscription{Index: index, Err: err}
				cancel()
			}
			break
		}
		select {
		case indexes <- index:
		case <-sendCtx.Done():
			break sendLoop
		}
	}
	close(indexes)
	wg.Wait()

	if chunkFailure(results) == nil && chunkCtx.Err() == nil {
		audio.RecoverBlanks(chunkCtx, pieces, answers, concurrency, send, func(index int, result *audio.TranscriptionResult, err error) bool {
			if err == nil {
				recovered := place(index, result)
				if recovered.Omitted != nil {
					return true // Still a gap, and not saved.
				}
				if err = save(index, result); err == nil {
					results[index] = recovered
					return true
				}
			}
			results[index] = chunkTranscription{Index: index, Err: fmt.Errorf("chunk transcription failed (%d): %w", index+1, err)}
			return false
		})
	}

	stats := chunkTimingStats{
		providerDuration:   time.Duration(providerNanos.Load()),
		checkpointDuration: time.Duration(checkpointNanos.Load()),
		providerCalls:      int(providerCalls.Load()),
		checkpointHits:     int(checkpointHits.Load()),
		checkpointWrites:   int(checkpointWrites.Load()),
		checkpointObserved: checkpointObserved.Load(),
	}

	if err := chunkFailure(results); err != nil {
		return nil, stats, err
	}

	if err := chunkCtx.Err(); err != nil && ctx.Err() == nil {
		return nil, stats, fmt.Errorf("chunk transcription canceled: %w", err)
	}
	return results, stats, ctx.Err()
}

// chunkFailure picks the error that decides what happens to the whole job.
func chunkFailure(results []chunkTranscription) error {
	for _, result := range results {
		if isLeaseLostError(result.Err) {
			return result.Err
		}
	}
	for _, result := range results {
		if modelpolicy.Refused(result.Err) || errors.Is(result.Err, audio.ErrOtherModel) {
			return result.Err
		}
	}
	// No other chunk's temporary failure may restart a job that has no credits.
	for _, result := range results {
		if isOutOfCredits(result.Err) {
			return result.Err
		}
	}
	var firstErr error
	for _, result := range results {
		if result.Err == nil {
			continue
		}
		// One failed chunk cancels the others. A canceled request looks like a network
		// error worth retrying, so it must not stand in for the failure that caused it.
		if errors.Is(result.Err, context.Canceled) {
			if firstErr == nil {
				firstErr = result.Err
			}
			continue
		}
		if isRetryableError(result.Err) {
			return result.Err
		}
		if firstErr == nil || errors.Is(firstErr, context.Canceled) {
			firstErr = result.Err
		}
	}
	return firstErr
}

// whisperUploadFilename ensures the multipart filename extension matches the
// actual file being uploaded. OpenAI validates the uploaded media container; if
// we transcode a WhatsApp .mp4 to MP3 but still send the original .mp4 filename,
// Whisper can reject it as an invalid format.
func whisperUploadFilename(path, originalName string) string {
	actualExt := strings.ToLower(filepath.Ext(path))
	if actualExt == "" {
		return filepath.Base(originalName)
	}
	base := strings.TrimSuffix(filepath.Base(originalName), filepath.Ext(originalName))
	if strings.TrimSpace(base) == "" {
		base = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	return base + actualExt
}

// isRetryableError checks if a Whisper API error is transient and worth retrying.
// Retryable: 5xx server errors, 429 rate limits, timeouts, network errors.
// Non-retryable: 4xx client errors (bad format, bad API key, etc).
func isRetryableError(err error) bool {
	if err == nil || modelpolicy.Refused(err) || providerguard.IsPaused(err) {
		return false
	}

	// Check for structured WhisperAPIError first (preferred — no string parsing)
	var whisperErr *audio.WhisperAPIError
	if errors.As(err, &whisperErr) {
		if whisperErr.OutOfCredits() {
			return false // Starting the whole job over cannot add credits
		}
		if whisperErr.StatusCode == 429 {
			return true // Rate limited
		}
		if whisperErr.StatusCode >= 500 {
			return true // Server error
		}
		if whisperErr.StatusCode >= 400 {
			return false // Client error (bad request, unauthorized, etc)
		}
	}

	var networkErr net.Error
	if errors.As(err, &networkErr) {
		return true
	}
	var providerErr *summary.ProviderError
	if errors.As(err, &providerErr) {
		if providerErr.OutOfCredits() {
			return false // OpenAI sends this as a 429 too
		}
		return providerErr.StatusCode == 429 || providerErr.StatusCode >= 500
	}
	var transportErr *summary.ProviderTransportError
	if errors.As(err, &transportErr) {
		return true
	}
	var httpErr interface{ HTTPStatusCode() int }
	if errors.As(err, &httpErr) {
		return httpErr.HTTPStatusCode() == 429 || httpErr.HTTPStatusCode() >= 500
	}
	// Network/timeout errors are always retryable
	errStr := err.Error()
	if strings.Contains(errStr, "timeout") || strings.Contains(errStr, "connection") ||
		strings.Contains(errStr, "EOF") || strings.Contains(errStr, "reset by peer") {
		return true
	}

	// Default: don't retry unknown errors
	return false
}

// transcribeFileWithRetry calls the Whisper API with exponential backoff retry.
// Only retries transient failures (5xx, timeouts, network errors).
// Non-retryable errors (400, 401) fail immediately.
// An answer without a transcription gets one more try. It is not counted as
// transient, because that would also restart the whole job.
// maxAttempts is the total number of attempts (e.g., 4 = 1 initial + 3 retries).
// Backoff: 1s, 4s, 16s (exponential with base 4).
func (p *Pool) transcribeFileWithRetry(ctx context.Context, path, originalName string, maxAttempts int, observe func(time.Duration)) (*audio.TranscriptionResult, error) {
	var lastErr error
	retriedEmptyAnswer := false
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(1<<(2*uint(attempt-1))) * time.Second // 1s, 4s, 16s
			var providerErr *audio.WhisperAPIError
			if errors.As(lastErr, &providerErr) && providerErr.RetryAfter > backoff {
				backoff = providerErr.RetryAfter
			}
			log.Printf("🔄 Whisper retry %d/%d for %s (backoff %v)", attempt, maxAttempts, "[recording]", backoff)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		file, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("failed to open audio file: %w", err)
		}
		uploadName := whisperUploadFilename(path, "recording")
		if attempt == 0 {
			log.Printf("📝 Whisper upload prepared: %s as %s", "[audio]", "[audio]")
		}
		result, err := p.audioTranscriber.TranscribeMeasured(ctx, file, uploadName, observe)
		file.Close()
		if err == nil {
			if attempt > 0 {
				log.Printf("✅ Whisper succeeded on retry %d for %s", attempt, "[recording]")
			}
			return result, nil
		}
		lastErr = err
		log.Printf("⚠️  Whisper attempt %d/%d failed for %s: %v", attempt+1, maxAttempts, "[recording]", err)

		if errors.Is(err, audio.ErrNoTranscription) && !retriedEmptyAnswer {
			retriedEmptyAnswer = true
			continue
		}

		// Don't retry non-transient errors (4xx, bad format, etc). For some minutes after
		// credits are added, OpenAI still refuses an occasional request for having none,
		// and the next attempt works, so that one refusal must not end the job. The
		// provider guard allows this only soon after a recovery. At any other time the
		// refusal pauses the account, and the next attempt stops here without a request.
		if providerguard.IsPaused(err) || !isRetryableError(err) && !isOutOfCredits(err) {
			log.Printf("❌ Non-retryable error, failing immediately: %v", err)
			return nil, err
		}
	}
	return nil, fmt.Errorf("all %d Whisper attempts failed: %w", maxAttempts, lastErr)
}

func sanitizeTranscriptionResult(result *audio.TranscriptionResult) (string, []audio.TranscriptionSegment, int) {
	if result == nil {
		return "", nil, 0
	}
	return sanitizeStitchedTranscription(result.Text, result.Segments)
}

// assessTranscriptionChunk cleans one chunk and decides whether its words can be
// used. The kind is set only together with an error.
func assessTranscriptionChunk(result *audio.TranscriptionResult) (string, []audio.TranscriptionSegment, int, audio.SpeechKind, error) {
	cleanedText, cleanedSegments, removed := sanitizeTranscriptionResult(result)
	if strings.TrimSpace(cleanedText) == "" {
		return cleanedText, cleanedSegments, removed, audio.SpeechSilence, fmt.Errorf("no speech detected")
	}
	// A chunk made entirely from one Whisper loop can look harmless after the
	// sanitizer collapses it to a single phrase. Treat that shape as unusable,
	// while still allowing a chunk that has real speech before or after a loop.
	if removed >= repeatedSegmentRunMin && len(cleanedSegments) <= 1 {
		return cleanedText, cleanedSegments, removed, audio.SpeechUncertain, fmt.Errorf("the output consisted entirely of repeated/hallucinated speech")
	}
	if qualityErr := validateTranscriptionQuality(cleanedText, result.Duration, cleanedSegments); qualityErr != nil {
		return cleanedText, cleanedSegments, removed, audio.SpeechUncertain, qualityErr
	}
	return cleanedText, cleanedSegments, removed, "", nil
}

func applyOmittedAudioDiagnostics(at *models.AudioTranscription, omittedRanges []omittedAudioRange) error {
	at.QualityWarning = ""
	at.OmittedRanges = json.RawMessage("[]")
	if len(omittedRanges) == 0 {
		return nil
	}

	omittedJSON, err := json.Marshal(omittedRanges)
	if err != nil {
		return fmt.Errorf("failed to encode omitted audio ranges: %w", err)
	}
	at.OmittedRanges = omittedJSON
	if at.WordCount > 0 {
		at.QualityWarning = fmt.Sprintf(
			"Recovered the usable speech, but omitted %d low-confidence or silent section(s). Review the transcript alongside the saved recording if those sections matter.",
			len(omittedRanges),
		)
	} else {
		at.QualityWarning = fmt.Sprintf(
			"Omitted all %d analyzed section(s) because none passed transcription quality checks.",
			len(omittedRanges),
		)
	}
	return nil
}

func emptyTranscriptionErrorMessage(omittedRangeCount int) string {
	if omittedRangeCount > 0 {
		return "Transcription quality checks rejected every audio section as silent, low-confidence, or likely hallucinated. The original recording was saved, so you can re-transcribe it from the same audio."
	}
	return "No speech was detected in this audio. Please re-record or upload a clearer recording and try again."
}

func sanitizeStitchedTranscription(text string, segments []audio.TranscriptionSegment) (string, []audio.TranscriptionSegment, int) {
	if len(segments) == 0 {
		return strings.TrimSpace(text), nil, 0
	}

	cleanedSegments, removed := removeRepeatedSegmentRuns(segments)
	if removed == 0 {
		return strings.TrimSpace(text), segments, 0
	}
	return transcriptionTextFromSegments(cleanedSegments), cleanedSegments, removed
}

func removeRepeatedSegmentRuns(segments []audio.TranscriptionSegment) ([]audio.TranscriptionSegment, int) {
	if len(segments) == 0 {
		return nil, 0
	}

	cleaned := make([]audio.TranscriptionSegment, 0, len(segments))
	removed := 0
	for i := 0; i < len(segments); {
		key := normalizedSegmentKey(segments[i].Text)
		if key == "" {
			cleaned = append(cleaned, segments[i])
			i++
			continue
		}

		j := i + 1
		for j < len(segments) && normalizedSegmentKey(segments[j].Text) == key {
			j++
		}

		run := segments[i:j]
		if shouldCollapseRepeatedSegmentRun(run, key) {
			// Keep one occurrence so the transcript still reflects that the phrase was
			// heard, but remove the synthetic loop that Whisper often emits over
			// unclear/silent audio.
			cleaned = append(cleaned, run[0])
			removed += len(run) - 1
		} else {
			cleaned = append(cleaned, run...)
		}
		i = j
	}

	return cleaned, removed
}

func shouldCollapseRepeatedSegmentRun(run []audio.TranscriptionSegment, key string) bool {
	if len(run) < repeatedSegmentRunMin {
		return false
	}

	phraseWords := strings.Fields(key)
	if len(phraseWords) == 0 {
		return false
	}

	highCompression := 0
	highNoSpeech := 0
	for _, segment := range run {
		if segment.CompressionRatio > 2.4 {
			highCompression++
		}
		if segment.NoSpeechProb > 0.5 {
			highNoSpeech++
		}
	}

	// Exact short-phrase runs are the classic Whisper failure shape seen in
	// long phone recordings: one phrase repeated once per second for tens of
	// seconds, often with high compression/no-speech probabilities. Natural
	// conversations can repeat a word a few times, so only collapse short runs
	// when they are very long or carry clear Whisper instability signals.
	if len(phraseWords) <= repeatedSegmentPhraseWordLimit {
		return len(run) >= repeatedSegmentLongRunMin || highCompression*3 >= len(run) || highNoSpeech*3 >= len(run)
	}

	return highCompression*2 >= len(run) || highNoSpeech*2 >= len(run)
}

func normalizedSegmentKey(text string) string {
	return strings.Join(normalizedTranscriptWords(text), " ")
}

func transcriptionTextFromSegments(segments []audio.TranscriptionSegment) string {
	var builder strings.Builder
	var previous audio.TranscriptionSegment
	hasPrevious := false

	for _, segment := range segments {
		text := strings.TrimSpace(segment.Text)
		if text == "" {
			continue
		}

		if builder.Len() > 0 {
			if hasPrevious && isLikelyChunkBoundary(previous, segment) {
				builder.WriteString("\n\n")
			} else {
				builder.WriteByte(' ')
			}
		}
		builder.WriteString(text)
		previous = segment
		hasPrevious = true
	}

	return strings.TrimSpace(builder.String())
}

func isLikelyChunkBoundary(previous, current audio.TranscriptionSegment) bool {
	// Whisper segment timestamps restart from zero for each chunk. If the stitched
	// segment stream jumps backward substantially, preserve the paragraph break
	// that the multi-chunk transcript originally had between chunks.
	if previous.End <= 0 || current.End <= current.Start {
		return false
	}
	return current.Start+2 < previous.End
}

func validateTranscriptionQuality(text string, duration float64, segments []audio.TranscriptionSegment) error {
	words := normalizedTranscriptWords(text)
	if len(words) >= 80 {
		// Check for local repetition instead of whole-transcript repetition. Long,
		// real meetings naturally reuse phrases across hours, but hallucinations tend
		// to loop the same words within a short window.
		minLocalUniqueRatio := minWindowUniqueRatio(words, 220)
		fourGramCoverage := maxWindowRepeatedNGramCoverage(words, 4, 220)
		sixGramCoverage := maxWindowRepeatedNGramCoverage(words, 6, 220)
		if minLocalUniqueRatio < 0.16 && (fourGramCoverage >= 0.50 || sixGramCoverage >= 0.45) {
			return fmt.Errorf("the output looked highly repetitive/hallucinated instead of like natural speech")
		}
	}

	checkedSegments := 0
	badCompression := 0
	badLogprob := 0
	badNoSpeech := 0
	for _, segment := range segments {
		if strings.TrimSpace(segment.Text) == "" {
			continue
		}
		checkedSegments++
		if segment.CompressionRatio > 2.4 {
			badCompression++
		}
		if segment.AvgLogprob < -1.0 {
			badLogprob++
		}
		if segment.NoSpeechProb > 0.8 && segment.AvgLogprob < -1.0 {
			badNoSpeech++
		}
	}
	if checkedSegments >= 3 {
		if badCompression*2 >= checkedSegments {
			return fmt.Errorf("Whisper reported unstable compression on most transcript segments")
		}
		if badLogprob*3 >= checkedSegments*2 {
			return fmt.Errorf("Whisper reported low confidence on most transcript segments")
		}
		if badNoSpeech*2 >= checkedSegments {
			return fmt.Errorf("Whisper treated most segments as likely silence")
		}
	}

	return nil
}

func normalizedTranscriptWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func uniqueWordRatio(words []string) float64 {
	if len(words) == 0 {
		return 0
	}
	seen := make(map[string]struct{}, len(words))
	for _, word := range words {
		seen[word] = struct{}{}
	}
	return float64(len(seen)) / float64(len(words))
}

func minWindowUniqueRatio(words []string, windowSize int) float64 {
	if len(words) == 0 {
		return 0
	}
	minRatio := 1.0
	forEachWordWindow(words, windowSize, func(window []string) {
		if len(window) < 80 {
			return
		}
		if ratio := uniqueWordRatio(window); ratio < minRatio {
			minRatio = ratio
		}
	})
	return minRatio
}

func maxWindowRepeatedNGramCoverage(words []string, n, windowSize int) float64 {
	maxCoverage := 0.0
	forEachWordWindow(words, windowSize, func(window []string) {
		if len(window) < 80 {
			return
		}
		if coverage := repeatedNGramCoverage(window, n); coverage > maxCoverage {
			maxCoverage = coverage
		}
	})
	return maxCoverage
}

func forEachWordWindow(words []string, windowSize int, visit func([]string)) {
	if windowSize <= 0 || len(words) <= windowSize {
		visit(words)
		return
	}

	step := windowSize / 2
	if step <= 0 {
		step = windowSize
	}
	for start := 0; start < len(words); start += step {
		end := start + windowSize
		if end >= len(words) {
			// Always evaluate the final full-size tail window. A short partial
			// tail under-represents repetition density near the end of long audio.
			visit(words[len(words)-windowSize:])
			return
		}
		visit(words[start:end])
	}
}

func repeatedNGramCoverage(words []string, n int) float64 {
	if n <= 0 || len(words) < n {
		return 0
	}
	counts := make(map[string]int, len(words)-n+1)
	for i := 0; i <= len(words)-n; i++ {
		counts[strings.Join(words[i:i+n], " ")]++
	}

	// Measure all words covered by any repeated n-gram, not only the single most
	// common phrase. Hallucinations can rotate between a few repeated patterns,
	// so max-count-only coverage can under-report obvious repetitive output.
	covered := make([]bool, len(words))
	coveredCount := 0
	for i := 0; i <= len(words)-n; i++ {
		gram := strings.Join(words[i:i+n], " ")
		if counts[gram] <= 1 {
			continue
		}
		for j := i; j < i+n; j++ {
			if !covered[j] {
				covered[j] = true
				coveredCount++
			}
		}
	}
	return float64(coveredCount) / float64(len(words))
}

func pickDominantLanguage(counts map[string]int) string {
	if len(counts) == 0 {
		return ""
	}
	bestLang := ""
	bestCount := 0
	for lang, count := range counts {
		if count > bestCount {
			bestLang = lang
			bestCount = count
		}
	}
	return bestLang
}

func bytesToMB(bytes int64) float64 {
	return float64(bytes) / (1024 * 1024)
}

func splitAudioForWhisper(ctx context.Context, inputPath string, segmentSeconds int) ([]string, error) {
	baseDir := filepath.Dir(inputPath)
	baseName := strings.TrimSuffix(filepath.Base(inputPath), filepath.Ext(inputPath))
	pattern := filepath.Join(baseDir, fmt.Sprintf("%s.part-%%04d%s", baseName, whisperPreparedExtension))

	cmdCtx, cancel := context.WithTimeout(ctx, whisperFFmpegTimeout)
	defer cancel()

	cmd := exec.CommandContext(
		cmdCtx,
		"ffmpeg",
		"-nostdin",
		"-hide_banner",
		"-loglevel", "error",
		"-y",
		"-i", inputPath,
		"-map", "0:a:0",
		"-c", "copy",
		"-f", "segment",
		"-segment_format", "mp3",
		"-segment_time", fmt.Sprintf("%d", segmentSeconds),
		"-reset_timestamps", "1",
		pattern,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if errors.Is(cmdCtx.Err(), context.DeadlineExceeded) && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("ffmpeg segment timed out after %s", whisperFFmpegTimeout)
		}
		return nil, fmt.Errorf("ffmpeg segment failed: %v (%s)", err, string(out))
	}

	globPattern := filepath.Join(baseDir, fmt.Sprintf("%s.part-*%s", baseName, whisperPreparedExtension))
	parts, err := filepath.Glob(globPattern)
	if err != nil {
		return nil, fmt.Errorf("glob segment outputs failed: %w", err)
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("no segment outputs created")
	}
	sort.Strings(parts)
	return dropEmptyTailSegments(ctx, parts), nil
}

// dropEmptyTailSegments removes a trailing part holding no playable audio.
// Stream copy cuts on packet boundaries, so some ffmpeg versions write a final
// header-only file that Whisper would reject and fail the whole recording. Only
// the tail is trimmed, so chunk indexes still line up with transcript timestamps.
func dropEmptyTailSegments(ctx context.Context, parts []string) []string {
	for len(parts) > 1 {
		last := parts[len(parts)-1]
		if _, err := probeMediaDuration(ctx, last); err == nil {
			break
		}
		if info, err := os.Stat(last); err != nil || info.Size() >= whisperEmptySegmentBytes {
			break
		}
		_ = os.Remove(last)
		parts = parts[:len(parts)-1]
	}
	return parts
}

func transcodeForWhisper(ctx context.Context, inputPath, outputPath string, onProgress func(int)) error {
	cmdCtx, cancel := context.WithTimeout(ctx, whisperFFmpegTimeout)
	defer cancel()

	durationSeconds, probeErr := probeMediaDuration(ctx, inputPath)
	if probeErr != nil || durationSeconds <= 0 {
		log.Printf("⚠️  ffprobe duration unavailable for %s; using elapsed transcode progress fallback", filepath.Base(inputPath))
	}

	cmd := exec.CommandContext(
		cmdCtx,
		"ffmpeg",
		"-nostdin",
		"-hide_banner",
		"-loglevel", "error",
		"-progress", "pipe:1",
		"-nostats",
		"-y",
		"-i", inputPath,
		"-map", "0:a:0",
		"-ac", strconv.Itoa(whisperPreparedChannels),
		"-ar", strconv.Itoa(whisperPreparedSampleRate),
		"-c:a", whisperPreparedCodec,
		"-b:a", whisperPreparedBitrate,
		"-f", "mp3",
		outputPath,
	)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("ffmpeg progress pipe failed: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("ffmpeg transcode failed to start: %w", err)
	}

	lastProgress := 25
	progressMu := sync.Mutex{}
	recordProgress := func(progress int) {
		if onProgress == nil {
			return
		}
		if progress > 34 {
			progress = 34
		}
		shouldNotify := false
		progressMu.Lock()
		if progress > lastProgress {
			lastProgress = progress
			shouldNotify = true
		}
		progressMu.Unlock()
		if shouldNotify {
			onProgress(progress)
		}
	}

	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if durationSeconds <= 0 {
				continue
			}
			line := scanner.Text()
			value, ok := strings.CutPrefix(line, "out_time_ms=")
			if !ok {
				// ffmpeg progress historically reports microseconds under both key names.
				value, ok = strings.CutPrefix(line, "out_time_us=")
			}
			if !ok {
				continue
			}
			microseconds, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err != nil {
				continue
			}
			fraction := (microseconds / 1_000_000) / durationSeconds
			progress := 25 + int(fraction*9)
			recordProgress(progress)
		}
	}()

	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		if durationSeconds > 0 {
			return
		}
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-progressDone:
				return
			case <-cmdCtx.Done():
				return
			case <-ticker.C:
				progressMu.Lock()
				nextProgress := lastProgress + 1
				progressMu.Unlock()
				if nextProgress < 34 {
					recordProgress(nextProgress)
				}
			}
		}
	}()

	<-progressDone
	<-heartbeatDone
	err = cmd.Wait()
	if err != nil {
		if errors.Is(cmdCtx.Err(), context.DeadlineExceeded) && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("ffmpeg transcode timed out after %s", whisperFFmpegTimeout)
		}
		return fmt.Errorf("ffmpeg transcode failed: %v (%s)", err, stderr.String())
	}
	progressMu.Lock()
	needsFinalProgress := lastProgress < 34
	progressMu.Unlock()
	if needsFinalProgress {
		recordProgress(34)
	}
	return nil
}

func probeMediaDuration(ctx context.Context, inputPath string) (float64, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, whisperProbeTimeout)
	defer cancel()

	cmd := exec.CommandContext(
		cmdCtx,
		"ffprobe",
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		inputPath,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("ffprobe failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	duration, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		return 0, fmt.Errorf("ffprobe returned an invalid duration: %w", err)
	}
	if duration <= 0 {
		return 0, fmt.Errorf("ffprobe returned a non-positive duration: %v", duration)
	}
	return duration, nil
}

const noAudioTrackPublicMessage = "This video has no audio track. Upload a video that contains audio."
const invalidAudioSourcePublicMessage = database.InvalidAudioSourcePublicMessage

// InvalidAudioSourceMessage is safe for API clients. Detailed ffprobe and
// ffmpeg diagnostics remain in server logs.
func InvalidAudioSourceMessage() string {
	return invalidAudioSourcePublicMessage
}

// IsInvalidAudioSourceError identifies permanent media-container failures.
// It is exported so the retry handler can also recognize records written by
// older workers that stored the raw ffmpeg message with a generic stage.
func IsInvalidAudioSourceError(err error) bool {
	if err == nil {
		return false
	}
	// Conversion replaces tool output with a safe, typed message. Recognize
	// both forms without treating arbitrary stored text as a worker error.
	var public *publicAudioError
	if errors.As(err, &public) {
		switch public.message {
		case invalidAudioSourcePublicMessage, noAudioTrackPublicMessage:
			return true
		}
	}
	message := strings.ToLower(err.Error())
	for _, marker := range []string{
		"moov atom not found",
		"invalid data found when processing input",
		"could not find codec parameters",
		"does not contain any stream",
		"matches no streams",
		"stream map '0:a:0' matches no streams",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

// fileSHA256 reads the whole file, which for a long recording takes a while,
// so it stops between reads once ctx is cancelled.
func fileSHA256(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, contextReader{ctx, f}); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// contextReader fails the next read once its context is done.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// publicAudioError marks a failure message as written for people. Anything else
// can carry file paths, ffmpeg output, or provider responses, so it stays in logs.
type publicAudioError struct{ message string }

func (e *publicAudioError) Error() string { return e.message }

func newPublicAudioError(message string) error { return &publicAudioError{message: message} }

const genericAudioFailureMessage = "We couldn't finish this transcription. Your recording is saved, so you can try again."

// Trying again cannot work until someone adds credits, so this must not suggest it will.
const outOfCreditsMessage = "Your recording is saved. Transcription is paused because Media Tools has run out of credits. Once an admin adds credits or raises the limit, retry to finish it."

// Trying again cannot work until someone fixes the setting.
const otherModelMessage = "Your recording is saved. Transcription is not set up correctly on the server. Once an admin fixes it, retry to finish it."

func isOutOfCredits(err error) bool {
	if providerguard.IsPaused(err) {
		return true
	}
	var whisperErr *audio.WhisperAPIError
	return errors.As(err, &whisperErr) && whisperErr.OutOfCredits()
}

func publicAudioFailureMessage(err error) string {
	var unavailable *modelpolicy.Unavailable
	if errors.As(err, &unavailable) {
		return unavailable.Error()
	}
	if isOutOfCredits(err) {
		return outOfCreditsMessage
	}
	if errors.Is(err, audio.ErrOtherModel) {
		return otherModelMessage
	}
	var public *publicAudioError
	if errors.As(err, &public) {
		return public.message
	}
	return genericAudioFailureMessage
}

const genericVideoFailureMessage = "We couldn't get a transcript for this video. Try again. If it keeps failing, check that the link works and the video is public."
const videoOutOfCreditsMessage = "We couldn't read captions for this video, and Media Tools has run out of credits to transcribe its audio. Once an admin adds credits or raises the limit, try the video again."
const videoOtherModelMessage = "We couldn't read captions for this video, and transcribing its audio is not set up correctly on the server. Once an admin fixes it, try the video again."
const videoUsageCapMessage = "This video would go over your monthly transcription limit, or its length couldn't be checked."
const videoTemporaryFailureMessage = "We couldn't get a transcript for this video right now. Please try again in a few minutes."
const videoSpeechFailureMessage = "We couldn't read captions for this video, and transcribing its audio didn't work."

// publicVideoFailureMessage describes a failed video for its owner. The error
// itself can hold yt-dlp output, server settings, or a provider's response body,
// and this message is saved with the video and sent to webhooks.
func publicVideoFailureMessage(err error) string {
	var unavailable *modelpolicy.Unavailable
	var whisperErr *audio.WhisperAPIError
	switch {
	case errors.As(err, &unavailable):
		return unavailable.Error()
	case isOutOfCredits(err):
		return videoOutOfCreditsMessage
	case errors.Is(err, audio.ErrOtherModel):
		return videoOtherModelMessage
	case database.IsUsageCap(err):
		return videoUsageCapMessage
	case isRetryableError(err):
		return videoTemporaryFailureMessage
	case errors.As(err, &whisperErr), errors.Is(err, audio.ErrNoTranscription):
		return videoSpeechFailureMessage
	default:
		return genericVideoFailureMessage
	}
}

const durableAudioSaveFailureMessage = "Transcription finished, but Media Tools could not save the result. The original recording is safe. Please retry transcription."
const localAudioSaveFailureMessage = "Transcription finished, but Media Tools could not save the result. Keep your original recording. Without durable storage, you can retry through the API on the same host while the temporary copy remains. Otherwise, upload the recording again."

func (p *Pool) failDurableJob(ctx context.Context, lease database.JobLease, message string) (database.FailedJobResult, error) {
	if p.failBackgroundJob != nil {
		return p.failBackgroundJob(ctx, lease, message)
	}
	if p.db == nil {
		return database.FailedJobResult{}, errors.New("background job persistence is not configured")
	}
	return p.db.FailBackgroundJobWithLeaseSnapshot(ctx, lease, message)
}

func (p *Pool) failAudioAfterProcessingError(ctx context.Context, lease database.JobLease, id, message string) (*models.AudioTranscription, error) {
	if p.failAudioAfterSaveError != nil {
		return p.failAudioAfterSaveError(ctx, lease, id, message)
	}
	if p.db == nil {
		return nil, errors.New("background job persistence is not configured")
	}
	return p.db.FailAudioTranscriptionAfterProcessingErrorWithLeaseSnapshot(ctx, lease, id, message)
}

func (p *Pool) handleAudioSaveError(ctx context.Context, job Job, audioID string, hasSharedLocalSource bool, saveErr error) error {
	if isLeaseLostError(saveErr) {
		return saveErr
	}
	log.Printf("⚠️  Failed to save audio transcription result and evidence: %v", saveErr)
	message := durableAudioSaveFailureMessage
	if hasSharedLocalSource {
		message = localAudioSaveFailureMessage
	}
	snapshot, failErr := p.failAudioAfterProcessingError(ctx, job.lease(), audioID, message)
	if failErr != nil {
		if isLeaseLostError(failErr) {
			return failErr
		}
		log.Printf("⚠️  Failed to expose terminal status for audio transcription %s: %v", audioID, failErr)
	} else if snapshot != nil {
		job.markClosed()
		log.Printf("Audio %s failed while saving its transcript", audioID)
		p.finishAudioFailure(snapshot)
		return &jobAlreadyFailedError{err: fmt.Errorf("failed to save transcription and evidence: %w", saveErr)}
	}
	return fmt.Errorf("failed to save transcription and evidence: %w", saveErr)
}

// finishAudioFailure emits the audio.failed webhook using the exact row
// snapshot committed by this attempt's failure transaction. Never reload the
// row post-commit: a concurrent retry could have already moved it to another
// status or failed it with a different error.
func (p *Pool) finishAudioFailure(snapshot *models.AudioTranscription) {
	if snapshot == nil {
		return
	}
	p.NotifyWebhook("audio.failed", snapshot.UserID, snapshot.APIKeyID, snapshot)
}

// Only real media suffixes may be removed. filepath.Ext alone would erase a
// person's dotted title, turning "New Recording 12. Family interview" into a
// placeholder and allowing both automatic and backfill titling to overwrite it.
func recordingNameBase(name string) string {
	name = strings.TrimSpace(name)
	ext := filepath.Ext(name)
	// "Voice Memo 3.Opus" is a title. Real suffixes are all lowercase or all caps.
	if ext != strings.ToLower(ext) && ext != strings.ToUpper(ext) {
		return name
	}
	switch strings.ToLower(ext) {
	case ".m4a", ".caf", ".mp3", ".wav", ".webm", ".mp4", ".mov", ".qta", ".ogg", ".aac", ".flac", ".opus", ".aif", ".aiff", ".m4b", ".mpeg", ".mpga", ".3gp":
		name = strings.TrimSuffix(name, ext)
	}
	return strings.TrimSpace(name)
}

var generatedRecordingName = regexp.MustCompile(`(?i)^(recording|recording-\d{4}-\d{2}-\d{2}([-_ t]\d+)*|recording \d{4}-\d{2}-\d{2} \d{2}\.\d{2}(\.\d{2})?|new recording( \d+)?|voice memo( \d+)?|audio( \d+)?|untitled|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|\d{4}-\d{2}-\d{2}[ t_\d:.-]*)$`)
var legacyPlaceholderName = regexp.MustCompile(`(?i)^(recording|recording-\d{4}-\d{2}-\d{2}([-_ t]\d+)*|recording \d{4}-\d{2}-\d{2} \d{2}\.\d{2}(\.\d{2})?|new recording( \d+)?|voice memo( \d+)?|untitled|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`)
var datedRecordingName = regexp.MustCompile(`(?i)^recording — (Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) ([1-9]|[12][0-9]|3[01]), ([0-9]{4}) at ([0-9]{1,2}):([0-5][0-9])(?:[ \x{00A0}\x{202F}](AM|PM))?$`)

func isDatedRecordingName(base string) bool {
	parts := datedRecordingName.FindStringSubmatch(base)
	if parts == nil {
		return false
	}
	month, err := time.Parse("Jan", parts[1])
	if err != nil {
		return false
	}
	day, _ := strconv.Atoi(parts[2])
	year, _ := strconv.Atoi(parts[3])
	hour, _ := strconv.Atoi(parts[4])
	if year < 1 || (parts[6] != "" && (hour < 1 || hour > 12)) || (parts[6] == "" && hour > 23) {
		return false
	}
	date := time.Date(year, month.Month(), day, 0, 0, 0, 0, time.UTC)
	return date.Year() == year && date.Month() == month.Month() && date.Day() == day
}

// For enrichment of whichever user_id the admin selects, migration 055's flag
// may be overridden only on old rows matching these exact app/default formats.
// Names typed to exactly match a default are indistinguishable; dry-run
// title_names is the operator's review surface before this explicit backfill.
func isLegacyPlaceholderName(name string) bool {
	base := recordingNameBase(name)
	return legacyPlaceholderName.MatchString(base) || isDatedRecordingName(base)
}
func isGeneratedRecordingName(name string) bool {
	base := recordingNameBase(name)
	return generatedRecordingName.MatchString(base) || isDatedRecordingName(base) || isLocalizedRecordingName(base)
}

var (
	localizedRecordingName = regexp.MustCompile(`(?i)^recording — (.*\d{4}.*\d{1,2}[:.]\d{2}(?:[ \x{00A0}\x{202F}]?\p{L}+)?)$`)
	recordingNameWord      = regexp.MustCompile(`\p{L}+`)
)

// iOS writes the date in the phone's locale: "26 Aug 2026 at 20:35" in Britain,
// "2026/08/26 20:35" in Japan. Accept a year and a closing time with at most a
// month, a connector, and AM or PM between them, so this never needs a locale
// table. It only applies to new recordings, because migration 055's flag on old
// rows needs the stricter isLegacyPlaceholderName. "Recording — Mayor interview
// 2026 at 10:35 AM" has four words and stays a person's name.
func isLocalizedRecordingName(base string) bool {
	// isDatedRecordingName owns the US format, so an impossible date stays a name.
	if datedRecordingName.MatchString(base) {
		return false
	}
	parts := localizedRecordingName.FindStringSubmatch(base)
	return parts != nil && len(recordingNameWord.FindAllString(parts[1], -1)) <= 3
}

// finishRejectedAudioReplacement records a retry whose candidate was not used
// because an earlier transcript was kept. Only committed replacements send
// completion notices, and a rejected candidate is not a new failure of the
// recording, so no webhook is sent. The local source stays so the user can
// retry again later.
func (p *Pool) finishRejectedAudioReplacement(
	job Job,
	attempt diagnostics.Attempt,
	stages diagnostics.StageBreakdown,
	metrics diagnostics.AttemptMetrics,
	audioID, reason string,
	published *bool,
) {
	job.markClosed()
	*published = true
	attempt.Finish(diagnostics.AttemptUpdate{
		Stages:        stages,
		HasStages:     true,
		Metrics:       metrics,
		Readable:      false,
		Outcome:       diagnostics.OutcomeFailed,
		ErrorCategory: diagnostics.ErrorQualityRejected,
	})
	log.Printf("⚠️  Audio replacement rejected for %s (prior transcript kept): %s", audioID, reason)
}
