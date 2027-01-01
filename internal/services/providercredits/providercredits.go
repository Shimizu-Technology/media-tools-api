// Package providercredits recognizes the errors OpenAI sends when an account
// has nothing left to spend. Speech and text requests share it, so a code is
// never known to one of them and missed by the other.
package providercredits

// Exhausted reports whether an OpenAI error means the account, project or key
// has used up its credits or reached a spending limit. OpenAI sends the same 429
// for these as for a rate limit, but waiting a moment does not fix them.
//
// The codes are listed at
// https://platform.openai.com/docs/guides/error-codes/api-errors
func Exhausted(errorType, code string) bool {
	// The broad type covers a code that is missing or newer than this list.
	if errorType == "insufficient_quota" {
		return true
	}
	switch code {
	case "insufficient_quota",
		"credit_balance_exhausted",
		"organization_spend_limit_exceeded",
		"project_spend_limit_exceeded",
		"organization_usage_limit_exceeded",
		"api_key_spend_limit_exceeded":
		return true
	}
	return false
}
