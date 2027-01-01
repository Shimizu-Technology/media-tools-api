package providercredits

import "testing"

func TestExhausted(t *testing.T) {
	for _, code := range []string{
		"insufficient_quota", "credit_balance_exhausted", "organization_spend_limit_exceeded",
		"project_spend_limit_exceeded", "organization_usage_limit_exceeded", "api_key_spend_limit_exceeded",
	} {
		if !Exhausted("", code) {
			t.Errorf("%s alone was not recognized", code)
		}
	}
	if !Exhausted("insufficient_quota", "a_newer_code") {
		t.Error("the broad type was not recognized")
	}
	for _, temporary := range [][2]string{{"", ""}, {"requests", "rate_limit_exceeded"}, {"rate_limit_error", "slow_down"}} {
		if Exhausted(temporary[0], temporary[1]) {
			t.Errorf("%v is temporary", temporary)
		}
	}
}
