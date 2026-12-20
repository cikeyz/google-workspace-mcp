package fallback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"
)

type ErrorKind string

const (
	UnsupportedCapability ErrorKind = "unsupported_capability"
	TransportAvailability ErrorKind = "transport_availability"
	QuotaRatePolicy       ErrorKind = "quota_rate_policy"
	Authentication        ErrorKind = "authentication"
	Argument              ErrorKind = "argument"
	Elicitation           ErrorKind = "elicitation"
	Protocol              ErrorKind = "protocol"
	Unknown               ErrorKind = "unknown"
)

type BackendError struct {
	Kind       ErrorKind     `json:"kind"`
	StatusCode int           `json:"status_code,omitempty"`
	Code       int           `json:"code,omitempty"`
	Message    string        `json:"message"`
	RetryAfter time.Duration `json:"-"`
	Retryable  bool          `json:"retryable"`
	Err        error         `json:"-"`
}

func (e *BackendError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return string(e.Kind) + ": " + e.Message
	}
	return string(e.Kind)
}
func (e *BackendError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Classify turns transport, HTTP, and MCP errors into the routing categories.
func Classify(err error) *BackendError {
	if err == nil {
		return nil
	}
	var be *BackendError
	if errors.As(err, &be) {
		return be
	}
	var rpc *RPCError
	if errors.As(err, &rpc) {
		kind := Protocol
		switch rpc.Code {
		case -32601:
			kind = UnsupportedCapability
		case -32602:
			kind = Argument
		}
		return &BackendError{Kind: kind, Code: rpc.Code, Message: rpc.Message, Err: err}
	}
	var hostedRPC interface {
		RPCCode() int
		RPCMessage() string
	}
	if errors.As(err, &hostedRPC) {
		code := hostedRPC.RPCCode()
		kind := Protocol
		switch code {
		case -32601:
			kind = UnsupportedCapability
		case -32602:
			kind = Argument
		}
		return &BackendError{Kind: kind, Code: code, Message: hostedRPC.RPCMessage(), Err: err}
	}
	var elicitation *ElicitationError
	if errors.As(err, &elicitation) {
		return &BackendError{Kind: Elicitation, Message: elicitation.Error(), Err: err}
	}
	var hostedElicitation interface{ ElicitationMessage() string }
	if errors.As(err, &hostedElicitation) {
		return &BackendError{Kind: Elicitation, Message: hostedElicitation.ElicitationMessage(), Err: err}
	}
	var he interface{ HTTPStatusCode() int }
	if errors.As(err, &he) {
		return classifyHTTP(he.HTTPStatusCode(), err.Error(), 0, err)
	}
	var status interface{ StatusCodeValue() int }
	if errors.As(err, &status) {
		return classifyHTTP(status.StatusCodeValue(), err.Error(), 0, err)
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return &BackendError{Kind: TransportAvailability, Message: err.Error(), Retryable: true, Err: err}
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return &BackendError{Kind: TransportAvailability, Message: err.Error(), Retryable: true, Err: err}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) {
		return &BackendError{Kind: TransportAvailability, Message: err.Error(), Retryable: true, Err: err}
	}
	text := strings.ToLower(err.Error())
	switch {
	case strings.Contains(text, "unsupported") || strings.Contains(text, "not implemented") || strings.Contains(text, "method not found"):
		return &BackendError{Kind: UnsupportedCapability, Message: err.Error(), Err: err}
	case strings.Contains(text, "circuit breaker is open"):
		return &BackendError{Kind: TransportAvailability, Message: err.Error(), Retryable: true, Err: err}
	case strings.Contains(text, "elicitation") || strings.Contains(text, "user denied"):
		return &BackendError{Kind: Elicitation, Message: err.Error(), Err: err}
	case strings.Contains(text, "header mismatch") || strings.Contains(text, "json-rpc") || strings.Contains(text, "protocol"):
		return &BackendError{Kind: Protocol, Message: err.Error(), Err: err}
	case strings.Contains(text, "quota") || strings.Contains(text, "rate limit") || strings.Contains(text, "too many requests") || strings.Contains(text, "policy"):
		return &BackendError{Kind: QuotaRatePolicy, Message: err.Error(), Err: err}
	case strings.Contains(text, "unauthorized") || strings.Contains(text, "authentication") || strings.Contains(text, "invalid token"):
		return &BackendError{Kind: Authentication, Message: err.Error(), Err: err}
	case strings.Contains(text, "header mismatch") || strings.Contains(text, "missing or invalid _meta") || strings.Contains(text, "io.modelcontextprotocol"):
		return &BackendError{Kind: Protocol, Message: err.Error(), Err: err}
	case strings.Contains(text, "invalid argument") || strings.Contains(text, "bad request") || strings.Contains(text, "validation"):
		return &BackendError{Kind: Argument, Message: err.Error(), Err: err}
	default:
		return &BackendError{Kind: Unknown, Message: err.Error(), Err: err}
	}
}

func classifyHTTP(status int, message string, code int, err error) *BackendError {
	kind := Unknown
	retryable := false
	lowerMessage := strings.ToLower(message)
	switch {
	case status == http.StatusUnauthorized:
		kind = Authentication
	case status == http.StatusBadRequest:
		if strings.Contains(lowerMessage, "header mismatch") || strings.Contains(lowerMessage, "missing or invalid _meta") || strings.Contains(lowerMessage, "io.modelcontextprotocol") || strings.Contains(lowerMessage, "protocol") {
			kind = Protocol
		} else {
			kind = Argument
		}
	case status == http.StatusTooManyRequests:
		kind, retryable = QuotaRatePolicy, true
	case status == http.StatusForbidden:
		if strings.Contains(lowerMessage, "quota") || strings.Contains(lowerMessage, "rate limit") || strings.Contains(lowerMessage, "too many requests") || strings.Contains(lowerMessage, "policy") {
			kind = QuotaRatePolicy
		} else {
			kind = Authentication
		}
	case status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout:
		kind, retryable = TransportAvailability, true
	}
	result := &BackendError{Kind: kind, StatusCode: status, Code: code, Message: message, Retryable: retryable, Err: err}
	var retry interface{ RetryAfterDuration() time.Duration }
	if errors.As(err, &retry) {
		result.RetryAfter = retry.RetryAfterDuration()
	}
	return result
}

type HTTPStatusError struct {
	StatusCode int
	Status     string
	Body       string
	RetryAfter time.Duration
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("upstream HTTP %d: %s", e.StatusCode, e.Body)
}
func (e *HTTPStatusError) HTTPStatusCode() int  { return e.StatusCode }
func (e *HTTPStatusError) StatusCodeValue() int { return e.StatusCode }
func (e *HTTPStatusError) RetryAfterDuration() time.Duration {
	if e == nil {
		return 0
	}
	return e.RetryAfter
}

type RPCError struct {
	Code    int
	Message string
	Data    json.RawMessage
}

func (e *RPCError) Error() string { return fmt.Sprintf("MCP protocol error %d: %s", e.Code, e.Message) }

type ElicitationError struct{ Message string }

func (e *ElicitationError) Error() string { return e.Message }

type Request struct {
	Operation string
	ReadOnly  bool
	Attempts  int
	Error     error
}
type Policy struct {
	MaxRetries             int
	AllowQuotaRESTFallback bool
}
type Decision struct {
	UseFallback bool       `json:"use_fallback"`
	Retry       bool       `json:"retry"`
	Reason      string     `json:"fallback_reason,omitempty"`
	ErrorKind   ErrorKind  `json:"error_kind"`
	Provenance  Provenance `json:"provenance"`
}
type Provenance struct {
	Backend        string `json:"backend"`
	UpstreamTool   string `json:"upstream_tool,omitempty"`
	EndpointMode   string `json:"endpoint_mode"`
	FallbackReason string `json:"fallback_reason,omitempty"`
}

func Decide(request Request, policy Policy) Decision {
	classified := Classify(request.Error)
	decision := Decision{ErrorKind: Unknown, Provenance: Provenance{Backend: "hosted_mcp", UpstreamTool: request.Operation, EndpointMode: "stateless"}}
	if classified == nil {
		decision.ErrorKind = ""
		return decision
	}
	decision.ErrorKind = classified.Kind
	if request.ReadOnly && classified.Kind == UnsupportedCapability {
		decision.UseFallback, decision.Reason = true, "unsupported_capability"
	} else if request.ReadOnly && classified.Kind == TransportAvailability && request.Attempts >= max(1, policy.MaxRetries) {
		decision.UseFallback, decision.Reason = true, "upstream_unavailable_after_retry"
	} else if request.ReadOnly && classified.Kind == QuotaRatePolicy && policy.AllowQuotaRESTFallback {
		decision.UseFallback, decision.Reason = true, "operator_opt_in_quota_fallback"
	}
	decision.Retry = classified.Retryable && request.Attempts < max(1, policy.MaxRetries) && classified.Kind == TransportAvailability
	if decision.UseFallback {
		decision.Provenance.Backend = "google_rest"
		decision.Provenance.FallbackReason = decision.Reason
	}
	return decision
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
