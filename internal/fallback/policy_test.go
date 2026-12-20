package fallback

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/cikeyz/google-workspace-mcp/internal/hosted"
)

func TestClassifyHTTPAndRPC(t *testing.T) {
	cases := []struct {
		name string
		err  error
		kind ErrorKind
	}{
		{"quota", &HTTPStatusError{StatusCode: 429, Body: "quota exceeded"}, QuotaRatePolicy},
		{"policy", &HTTPStatusError{StatusCode: 403, Body: "rate policy"}, QuotaRatePolicy},
		{"plain policy", &HTTPStatusError{StatusCode: 403, Body: "daily policy limit exceeded"}, QuotaRatePolicy},
		{"forbidden auth", &HTTPStatusError{StatusCode: 403, Body: "insufficient permission"}, Authentication},
		{"unrelated rate text", &HTTPStatusError{StatusCode: 403, Body: "rate the request quality"}, Authentication},
		{"auth", &HTTPStatusError{StatusCode: 401, Body: "unauthorized"}, Authentication},
		{"argument", &HTTPStatusError{StatusCode: 400, Body: "invalid"}, Argument},
		{"protocol http", &HTTPStatusError{StatusCode: 400, Body: "missing or invalid _meta field io.modelcontextprotocol/protocolVersion"}, Protocol},
		{"availability", &HTTPStatusError{StatusCode: 503, Body: "unavailable"}, TransportAvailability},
		{"unsupported rpc", &RPCError{Code: -32601, Message: "method not found"}, UnsupportedCapability},
		{"argument rpc", &RPCError{Code: -32602, Message: "invalid params"}, Argument},
		{"protocol rpc", &RPCError{Code: -32020, Message: "Header mismatch"}, Protocol},
		{"elicitation", &ElicitationError{Message: "user denied"}, Elicitation},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got := Classify(test.err)
			if got.Kind != test.kind {
				t.Fatalf("kind = %q, want %q", got.Kind, test.kind)
			}
		})
	}
}

func TestClassifyTransport(t *testing.T) {
	err := &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}
	got := Classify(err)
	if got.Kind != TransportAvailability || !got.Retryable {
		t.Fatalf("classification = %#v", got)
	}
	if !errors.Is(got, context.DeadlineExceeded) {
		t.Fatal("transport cause was not retained")
	}
}

func TestClassifyCircuitBreakerAsTransportAvailability(t *testing.T) {
	got := Classify(errors.New("hosted MCP circuit breaker is open"))
	if got.Kind != TransportAvailability || !got.Retryable {
		t.Fatalf("classification = %#v", got)
	}
}

func TestClassifyHostedErrors(t *testing.T) {
	httpErr := &hosted.HTTPError{StatusCode: 403, Status: "403 Forbidden", Body: "quota policy exceeded"}
	if got := Classify(httpErr); got.Kind != QuotaRatePolicy {
		t.Fatalf("hosted HTTP classification = %q", got.Kind)
	}
	rpcErr := &hosted.RPCError{ErrorObject: hosted.ErrorObject{Code: -32601, Message: "method not found"}}
	if got := Classify(rpcErr); got.Kind != UnsupportedCapability {
		t.Fatalf("hosted RPC classification = %q", got.Kind)
	}
}

func TestRoutingPolicy(t *testing.T) {
	unavailable := &HTTPStatusError{StatusCode: 503, Body: "busy"}
	if !ShouldFallback(unavailable, true, 2, 2, false) {
		t.Fatal("expected fallback after bounded retry")
	}
	if ShouldFallback(unavailable, true, 0, 2, false) {
		t.Fatal("fell back before retry bound")
	}
	if ShouldFallback(unavailable, false, 2, 2, false) {
		t.Fatal("write auto-failed over")
	}
	quota := &HTTPStatusError{StatusCode: 429, Body: "quota exceeded"}
	if ShouldFallback(quota, true, 2, 2, false) {
		t.Fatal("quota fallback was not opt-in")
	}
	if !ShouldFallback(quota, true, 2, 2, true) {
		t.Fatal("opt-in quota read fallback missing")
	}
	if ShouldFallback(quota, false, 2, 2, true) {
		t.Fatal("quota write fallback was allowed")
	}
	unsupported := &RPCError{Code: -32601, Message: "method not found"}
	if ShouldFallback(unsupported, false, 2, 2, true) {
		t.Fatal("unsupported write fallback was allowed")
	}
	protocol := &HTTPStatusError{StatusCode: 400, Body: "missing or invalid _meta field io.modelcontextprotocol/protocolVersion"}
	if ShouldFallback(protocol, true, 1, 2, false) {
		t.Fatal("protocol mismatch must fail closed")
	}
}
