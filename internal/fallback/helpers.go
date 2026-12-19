package fallback

import "time"

// ShouldFallback is a compact policy helper for callers that only need the decision.
func ShouldFallback(err error, readOnly bool, attempts, maxRetries int, quotaOptIn bool) bool {
	return Decide(Request{ReadOnly: readOnly, Attempts: attempts, Error: err}, Policy{MaxRetries: maxRetries, AllowQuotaRESTFallback: quotaOptIn}).UseFallback
}

func WithRetryAfter(be *BackendError, retryAfter time.Duration) *BackendError {
	if be == nil {
		return nil
	}
	copy := *be
	copy.RetryAfter = retryAfter
	return &copy
}
