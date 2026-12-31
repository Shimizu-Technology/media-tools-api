package worker

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestSubmitDoesNotWakeOnRejectedStaleEnqueue(t *testing.T) {
	pool := NewPool(1, 1, nil, nil, nil)
	pool.enqueueBackgroundJob = func(context.Context, string, string, []byte) (bool, error) {
		return false, nil
	}

	if err := pool.Submit(Job{ID: "stopped-id", Type: JobAudioTranscription}); err != nil {
		t.Fatalf("Submit() error = %v, want nil", err)
	}
	select {
	case <-pool.wake:
		t.Fatal("Submit woke worker even though enqueue returned (false, nil)")
	default:
	}

	if err := pool.SubmitBlocking(context.Background(), Job{ID: "deleted-id", Type: JobTranscriptExtraction}); err != nil {
		t.Fatalf("SubmitBlocking() error = %v, want nil", err)
	}
	select {
	case <-pool.wake:
		t.Fatal("SubmitBlocking woke worker even though enqueue returned (false, nil)")
	default:
	}
}

func TestSubmitWakesOnInsertedEnqueue(t *testing.T) {
	pool := NewPool(1, 1, nil, nil, nil)
	pool.enqueueBackgroundJob = func(context.Context, string, string, []byte) (bool, error) {
		return true, nil
	}

	if err := pool.Submit(Job{ID: "active-id", Type: JobTranscriptExtraction}); err != nil {
		t.Fatalf("Submit() error = %v", err)
	}
	select {
	case <-pool.wake:
	default:
		t.Fatal("Submit did not wake worker after inserting durable job")
	}
}

func TestEnsureDurableJobDefaultsEmptyPayloadAndRequiresPersistence(t *testing.T) {
	pool := NewPool(1, 1, nil, nil, nil)
	if _, err := pool.ensureDurableJob(context.Background(), Job{ID: "id-1", Type: JobTranscriptExtraction}); err == nil {
		t.Fatal("expected error when ensureBackgroundJob is nil")
	}

	var gotType, gotID string
	var gotPayload []byte
	pool.ensureBackgroundJob = func(_ context.Context, kind, id string, payload []byte) (bool, error) {
		gotType = kind
		gotID = id
		gotPayload = payload
		return true, nil
	}

	created, err := pool.ensureDurableJob(context.Background(), Job{
		ID:   "id-1",
		Type: JobTranscriptExtraction,
	})
	if err != nil || !created {
		t.Fatalf("ensureDurableJob() = (%v, %v), want (true, nil)", created, err)
	}
	if gotType != string(JobTranscriptExtraction) || gotID != "id-1" || string(gotPayload) != "{}" {
		t.Fatalf("ensureBackgroundJob got (%q, %q, %q)", gotType, gotID, string(gotPayload))
	}
}

func TestEnsureDurableJobPropagatesErrorAndDoesNotOverwritePayload(t *testing.T) {
	pool := NewPool(1, 1, nil, nil, nil)
	wantErr := errors.New("db unavailable")
	var received []byte
	pool.ensureBackgroundJob = func(_ context.Context, _ string, _ string, payload []byte) (bool, error) {
		received = payload
		return false, wantErr
	}

	in, _ := json.Marshal(AudioPayload{AudioID: "a1", OriginalName: "memo.wav"})
	created, err := pool.ensureDurableJob(context.Background(), Job{
		ID:      "a1",
		Type:    JobAudioTranscription,
		Payload: in,
	})
	if !errors.Is(err, wantErr) || created {
		t.Fatalf("ensureDurableJob() = (%v, %v), want (false, %v)", created, err, wantErr)
	}
	if string(received) != string(in) {
		t.Fatalf("payload mutated: got %s, want %s", received, in)
	}
}
