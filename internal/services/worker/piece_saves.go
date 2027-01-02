package worker

import (
	"context"
	"log"
	"sync"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
)

// savedPieces holds the results that this recording does not have to pay for
// again, by content hash. Nobody changes a result after it is added.
type savedPieces struct {
	mu      sync.Mutex
	results map[string]*audio.TranscriptionResult
}

func (s *savedPieces) get(contentHash string) *audio.TranscriptionResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.results[contentHash]
}

func (s *savedPieces) add(contentHash string, result *audio.TranscriptionResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.results[contentHash] = result
}

// loadSavedPieces reads every saved result made the same way as this attempt
// would make it. One query does for the whole recording, because asking for each
// piece would cost a round trip even on a first attempt, which has none.
func (p *Pool) loadSavedPieces(ctx context.Context, audioID string, fingerprint audio.Fingerprint) (*savedPieces, error) {
	saved := &savedPieces{results: map[string]*audio.TranscriptionResult{}}
	prefix := fingerprint.CheckpointPrefix()
	if prefix == "" {
		return saved, nil
	}
	rows, err := p.db.QueryContext(ctx, `
		SELECT substr(content_hash, length($2::text) + 1), result
		FROM audio_chunk_checkpoints
		WHERE audio_id = $1 AND starts_with(content_hash, $2::text)`, audioID, prefix)
	if err != nil {
		return nil, &checkpointError{err}
	}
	defer rows.Close()
	for rows.Next() {
		var contentHash string
		var raw []byte
		if err := rows.Scan(&contentHash, &raw); err != nil {
			return nil, &checkpointError{err}
		}
		result, ok := audio.DecodeCheckpoint(raw, fingerprint, contentHash)
		if !ok {
			log.Printf("♻️  Audio job %s has a saved chunk it cannot verify; transcribing it again", audioID)
			continue
		}
		saved.results[contentHash] = result
	}
	if err := rows.Err(); err != nil {
		return nil, &checkpointError{err}
	}
	return saved, nil
}
