package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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

// call is the metadata of one provider request.
type call struct {
	Requested        string  `json:"requested_model"`
	Served           string  `json:"served_model,omitempty"`
	Provider         string  `json:"provider,omitempty"` // OpenRouter's upstream provider
	Status           int     `json:"status"`
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	ReasoningTokens  int     `json:"reasoning_tokens"`
	CostUSD          float64 `json:"cost_usd"`
}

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
	req = req.Clone(req.Context())
	req.Body = io.NopCloser(bytes.NewReader(raw))

	record, worst, err := quote(req.URL.String(), raw)
	if err != nil {
		return nil, m.stop(err)
	}
	if err := m.reserve(worst); err != nil {
		return nil, err
	}
	resp, err := m.next.RoundTrip(req)
	if err != nil {
		// The provider may have done the work, so count the full amount.
		record.CostUSD = worst
		m.settle(record, worst)
		return nil, err
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	record.Status = resp.StatusCode
	record.CostUSD = worst
	var parsed struct {
		Model    string `json:"model"`
		Provider string `json:"provider"`
		Usage    *struct {
			Prompt     int     `json:"prompt_tokens"`
			Completion int     `json:"completion_tokens"`
			Cost       float64 `json:"cost"`
			Details    struct {
				Reasoning int `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		} `json:"usage"`
	}
	if readErr == nil && json.Unmarshal(body, &parsed) == nil {
		record.Served, record.Provider = parsed.Model, parsed.Provider
		if u := parsed.Usage; u != nil && u.Prompt > 0 {
			record.PromptTokens, record.CompletionTokens = u.Prompt, u.Completion
			record.ReasoningTokens = u.Details.Reasoning
			price := prices[bareModel(record.Requested)]
			// Ignores cache discounts, so this can only overstate the cost.
			record.CostUSD = max(u.Cost, (float64(u.Prompt)*price.in+float64(u.Completion)*price.out)/1e6)
		} else if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			record.CostUSD = 0 // refused before any work
		}
	}
	m.settle(record, worst)
	return resp, readErr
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
	return call{Requested: body.Model}, (float64(len(raw))*price.in + float64(limit)*price.out) / 1e6, nil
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
