package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
)

const (
	openRouterURL = "https://openrouter.ai/api/v1/chat/completions"
	openAIURL     = "https://api.openai.com/v1/chat/completions"
)

var errStopped = errors.New("trial stopped")

// Standard prices in US dollars per million tokens, read on January 1, 2027.
// A model without a price here cannot be called.
//
//	https://developers.openai.com/api/docs/pricing
//	https://openrouter.ai/api/v1/endpoints/zdr
var prices = map[string]struct{ in, out float64 }{
	"gpt-4o-mini":   {0.15, 0.60},
	"gpt-4.1-mini":  {0.40, 1.60},
	"gpt-6-luna":    {0.10, 0.50},
	"gpt-6.1-terra": {1.00, 5.00},
}

// GPT-5.6 and later bill prompt-cache writes at 1.25 times the input price.
// https://developers.openai.com/api/docs/guides/prompt-caching
const cacheWriteRate = 1.25

// maxRequestBytes keeps every request below the 272,000-token threshold where
// GPT-6 prices double.
const maxRequestBytes = 272_000

// call is one provider request and what came back. Content is the answer before
// the app cleans it up, and every source is generated, so it is safe to save.
type call struct {
	Requested        string  `json:"requested_model"`
	Served           string  `json:"served_model,omitempty"`
	Provider         string  `json:"provider,omitempty"` // OpenRouter's upstream provider
	Status           int     `json:"status"`
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	ReasoningTokens  int     `json:"reasoning_tokens"`
	CostUSD          float64 `json:"cost_usd"`
	FullReserve      bool    `json:"cost_is_full_reserve"` // the real cost is not known
	FinishReason     string  `json:"finish_reason,omitempty"`
	Content          string  `json:"content,omitempty"`
}

// answered is false when the provider failed, so nothing was tested.
func (c call) answered() bool { return c.Status == http.StatusOK && c.Content != "" }

// meter sits under the production client, so retries and parallel batches all
// pass through it. Before sending, it sets aside the most the request could
// cost. A request that does not fit under the cap is never sent.
type meter struct {
	next http.RoundTripper
	cap  float64

	mu       sync.Mutex
	spent    float64
	reserved float64
	stopped  error
	calls    []call
}

func (m *meter) RoundTrip(req *http.Request) (*http.Response, error) {
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	_ = req.Body.Close()
	record, worst, err := quote(req.URL.String(), raw)
	if err != nil {
		return nil, m.stop(err)
	}
	if raw, err = pinPrice(req.URL.String(), record.Requested, raw); err != nil {
		return nil, m.stop(err)
	}
	req = req.Clone(req.Context())
	req.Body, req.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
	req.GetBody = nil // the HTTP client must not resend a request on its own
	if err := m.reserve(worst); err != nil {
		return nil, err
	}
	resp, err := m.next.RoundTrip(req)
	if err != nil {
		// The provider may have done the work, so count the full amount.
		record.CostUSD, record.FullReserve = worst, true
		m.settle(record, worst)
		return nil, err
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	record.Status = resp.StatusCode
	// Every path below starts from the full amount and lowers it only on proof.
	record.CostUSD, record.FullReserve = worst, true
	var parsed struct {
		Model    string `json:"model"`
		Provider string `json:"provider"`
		Tier     string `json:"service_tier"`
		Choices  []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage *struct {
			Prompt     *int     `json:"prompt_tokens"`
			Completion *int     `json:"completion_tokens"`
			Cost       *float64 `json:"cost"` // OpenRouter only
			Details    struct {
				Reasoning int `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		} `json:"usage"`
	}
	if readErr == nil && json.Unmarshal(body, &parsed) == nil {
		record.Served, record.Provider = parsed.Model, parsed.Provider
		if len(parsed.Choices) > 0 {
			record.FinishReason, record.Content = parsed.Choices[0].FinishReason, parsed.Choices[0].Message.Content
		}
		standard := slices.Contains([]string{"", "default", "standard"}, strings.ToLower(parsed.Tier))
		u := parsed.Usage
		switch {
		case u != nil:
			if u.Prompt != nil {
				record.PromptTokens = *u.Prompt
			}
			if u.Completion != nil {
				record.CompletionTokens = *u.Completion
			}
			record.ReasoningTokens = u.Details.Reasoning
			complete := record.PromptTokens > 0 && record.CompletionTokens > 0 &&
				(u.Cost != nil || req.URL.String() == openAIURL)
			if resp.StatusCode == http.StatusOK && complete && standard && sameModel(record.Requested, record.Served) {
				price := prices[bareModel(record.Requested)]
				record.CostUSD = (float64(record.PromptTokens)*price.in*cacheWriteRate + float64(record.CompletionTokens)*price.out) / 1e6
				if u.Cost != nil {
					record.CostUSD = max(record.CostUSD, *u.Cost)
				}
				record.FullReserve = false
			} else if u.Cost != nil {
				record.CostUSD = max(worst, *u.Cost)
			}
		case refusedBeforeDispatch(resp.StatusCode):
			record.CostUSD, record.FullReserve = 0, false
		}
		if !standard {
			_ = m.stop(fmt.Errorf("%s was served at the %q price tier", record.Requested, parsed.Tier))
		}
	}
	m.settle(record, worst)
	return resp, readErr
}

// refusedBeforeDispatch lists the only failures that free the reserve: a bad
// key, no credit, no matching endpoint and a rate limit. Others, such as a 400
// from a content filter or a timeout, may follow billed work.
func refusedBeforeDispatch(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusNotFound, http.StatusTooManyRequests:
		return true
	}
	return false
}

// pinPrice asks for the standard tier, so an account or project default cannot
// choose a dearer one, and tells OpenRouter the most it may pay per token.
//
//	https://openrouter.ai/docs/guides/features/service-tiers
//	https://openrouter.ai/docs/guides/routing/provider-selection#max-price
func pinPrice(url, model string, raw []byte) ([]byte, error) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	body["service_tier"] = json.RawMessage(`"default"`)
	if url == openRouterURL {
		var provider map[string]json.RawMessage
		if err := json.Unmarshal(body["provider"], &provider); err != nil {
			return nil, err
		}
		price := prices[bareModel(model)]
		limit, err := json.Marshal(map[string]float64{"prompt": price.in, "completion": price.out})
		if err != nil {
			return nil, err
		}
		provider["max_price"] = limit
		if body["provider"], err = json.Marshal(provider); err != nil {
			return nil, err
		}
	}
	return json.Marshal(body)
}

// quote refuses anything the trial did not plan and returns the highest
// possible cost of the rest. A token is at least one byte, so the request size
// is an upper bound for the input.
func quote(url string, raw []byte) (call, float64, error) {
	var body struct {
		Model               string `json:"model"`
		MaxTokens           int    `json:"max_tokens"`
		MaxCompletionTokens int    `json:"max_completion_tokens"`
		Provider            *struct {
			ZDR            bool   `json:"zdr"`
			DataCollection string `json:"data_collection"`
		} `json:"provider"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return call{}, 0, fmt.Errorf("unreadable request: %w", err)
	}
	switch url {
	case openRouterURL:
		if body.Provider == nil || !body.Provider.ZDR || body.Provider.DataCollection != "deny" {
			return call{}, 0, errors.New("OpenRouter request without zero data retention")
		}
	case openAIURL:
	default:
		return call{}, 0, errors.New("unexpected destination")
	}
	price, known := prices[bareModel(body.Model)]
	limit := max(body.MaxTokens, body.MaxCompletionTokens)
	if !known || limit <= 0 {
		return call{}, 0, fmt.Errorf("no price or output limit for model %q", body.Model)
	}
	if len(raw) > maxRequestBytes {
		return call{}, 0, errors.New("request is large enough for long-context prices")
	}
	return call{Requested: body.Model}, (float64(len(raw))*price.in*cacheWriteRate + float64(limit)*price.out) / 1e6, nil
}

func (m *meter) reserve(worst float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped == nil && m.spent+m.reserved+worst > m.cap {
		m.stopped = fmt.Errorf("%w: the next call could pass the $%.2f cap ($%.4f already counted)", errStopped, m.cap, m.spent+m.reserved)
	}
	if m.stopped != nil {
		return m.stopped
	}
	m.reserved += worst
	return nil
}

func (m *meter) settle(c call, worst float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reserved -= worst
	m.spent += c.CostUSD
	m.calls = append(m.calls, c)
	if c.CostUSD > worst && m.stopped == nil {
		m.stopped = fmt.Errorf("%w: a %s call cost more than its maximum estimate", errStopped, c.Requested)
	}
}

func (m *meter) stop(reason error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped == nil {
		m.stopped = fmt.Errorf("%w: %w", errStopped, reason)
	}
	return m.stopped
}

// take returns the calls made since the last take.
func (m *meter) take() []call {
	m.mu.Lock()
	defer m.mu.Unlock()
	calls := m.calls
	m.calls = nil
	return calls
}

func (m *meter) state() (spent float64, stopped error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.spent, m.stopped
}

func bareModel(model string) string { return strings.TrimPrefix(model, "openai/") }

var dateSuffix = regexp.MustCompile(`^-(\d{4}-\d{2}-\d{2}|\d{8})$`)

// sameModel accepts the requested ID itself or a dated snapshot of it.
func sameModel(requested, served string) bool {
	rest, ok := strings.CutPrefix(served, requested)
	return ok && (rest == "" || dateSuffix.MatchString(rest))
}
