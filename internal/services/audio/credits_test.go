package audio

import (
	"fmt"
	"testing"
)

// The code alone has to be enough: OpenAI only says the type "can still be"
// insufficient_quota.
func TestWhisperOutOfCreditsKnowsEveryQuotaCode(t *testing.T) {
	for code, want := range map[string]bool{
		`"insufficient_quota"`:                true,
		`"credit_balance_exhausted"`:          true,
		`"organization_spend_limit_exceeded"`: true,
		`"project_spend_limit_exceeded"`:      true,
		`"organization_usage_limit_exceeded"`: true,
		`"api_key_spend_limit_exceeded"`:      true,
		`"rate_limit_exceeded"`:               false,
		`null`:                                false,
		`429`:                                 false,
	} {
		err := &WhisperAPIError{StatusCode: 429, Body: fmt.Sprintf(`{"error":{"type":"fixture","code":%s}}`, code)}
		if err.OutOfCredits() != want {
			t.Errorf("code %s: OutOfCredits() = %v, want %v", code, !want, want)
		}
	}
	if (&WhisperAPIError{StatusCode: 429, Body: "not JSON"}).OutOfCredits() {
		t.Error("an unreadable body was taken for exhausted credits")
	}
}
