package providerguard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const (
	keyCheckInterval = 15 * time.Minute
	// This request is free. It reports the key's own spending limit, not the
	// account's credits, which only a management key could read.
	openRouterKeyEndpoint = "https://openrouter.ai/api/v1/key"
)

func keyCheckDue(r *Record, now time.Time) bool {
	return r.KeyCheckedAt == nil || !now.Before(r.KeyCheckedAt.Add(keyCheckInterval))
}

// startKeyCheck asks OpenRouter about the key in the background. The caller has
// already claimed the check by saving KeyCheckedAt, so instances do not repeat
// it. Real requests trigger it, so an idle server makes no calls.
func (g *Guard) startKeyCheck(ctx context.Context, stateChanged bool) {
	ctx = context.WithoutCancel(ctx)
	g.keyChecks.Add(1)
	go func() {
		defer g.keyChecks.Done()
		limit, remaining, err := g.fetchKeyLimit(ctx)
		if err != nil {
			logEvent("key_check_failed", OpenRouter, "error=%q", err)
			return
		}
		if err := g.saveKeyLimit(ctx, limit, remaining, stateChanged); err != nil {
			logEvent("state_not_saved", OpenRouter, "error=%q", err)
		}
	}()
}

func (g *Guard) saveKeyLimit(ctx context.Context, limit, remaining *float64, stateChanged bool) error {
	low, restored := false, false
	err := g.update(ctx, OpenRouter, func(r *Record, now time.Time) bool {
		// A refusal can come from an empty account while the key's own limit
		// still has room. So a positive number alone says nothing. Only a limit
		// that was used up and now has room again can explain the refusal and
		// end the cooldown, and a real request still has to prove it. The check
		// made on entering a pause is the reading to compare with.
		restored = !stateChanged && r.State == Paused && r.refusing(now) &&
			r.KeyLimitRemaining != nil && *r.KeyLimitRemaining <= 0 && remaining != nil && *remaining > 0
		if restored {
			r.NextTestAt = &now
		}
		r.KeyLimit, r.KeyLimitRemaining = limit, remaining
		low = r.lowKeyLimit()
		return true
	})
	if err != nil {
		return err
	}
	if restored {
		logEvent("key_limit_restored", OpenRouter, "")
	}
	if low {
		logEvent("key_limit_low", OpenRouter, "remaining=%.2f limit=%.2f", *remaining, *limit)
	}
	return nil
}

func (g *Guard) fetchKeyLimit(ctx context.Context) (limit, remaining *float64, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, openRouterKeyEndpoint, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+g.keys[OpenRouter])
	resp, err := g.httpClient.Do(req)
	if err != nil {
		// The wrapper only adds the address, which stays out of the logs.
		var wrapped *url.Error
		if errors.As(err, &wrapped) {
			err = wrapped.Err
		}
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// The body can hold account details, so leave it out.
		return nil, nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	var body struct {
		Data struct {
			Limit          *float64 `json:"limit"`
			LimitRemaining *float64 `json:"limit_remaining"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body); err != nil {
		return nil, nil, fmt.Errorf("unreadable answer: %w", err)
	}
	return body.Data.Limit, body.Data.LimitRemaining, nil
}
