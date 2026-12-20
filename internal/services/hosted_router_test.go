package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cikeyz/google-workspace-mcp/internal/registry"
)

func TestHostedRouterCircuitOpensAfterRepeatedFailures(t *testing.T) {
	requests := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer upstream.Close()
	manifest := &registry.Manifest{HostedBoundary: registry.HostedBoundary{
		GAProducts: []registry.HostedProduct{{Product: "gmail", V1Endpoint: upstream.URL + "/mcp/v1"}},
	}}
	router := NewHostedRouter(http.DefaultClient, manifest)
	router.policy.CircuitThreshold = 2
	router.policy.CircuitCooldown = time.Hour
	capability := registry.UniqueHostedCapability{
		ProposedName: "google_gmail_create_draft",
		Product:      "gmail",
		UpstreamTool: "create_draft",
		Mutability:   "read",
		Endpoints:    []string{"/mcp/v1"},
	}
	for attempt := 0; attempt < 2; attempt++ {
		if _, attempted, err := router.CallCapability(context.Background(), capability, nil); !attempted || err == nil {
			t.Fatalf("attempt %d = attempted %v err %v", attempt+1, attempted, err)
		}
	}
	if _, attempted, err := router.CallCapability(context.Background(), capability, nil); !attempted || err == nil {
		t.Fatalf("circuit call = attempted %v err %v", attempted, err)
	}
	if requests != 2 {
		t.Fatalf("upstream requests = %d, want 2 after circuit opens", requests)
	}
}

func TestHostedRouterDoesNotCircuitOnQuotaResponses(t *testing.T) {
	requests := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer upstream.Close()
	manifest := &registry.Manifest{HostedBoundary: registry.HostedBoundary{
		GAProducts: []registry.HostedProduct{{Product: "gmail", V1Endpoint: upstream.URL + "/mcp/v1"}},
	}}
	router := NewHostedRouter(http.DefaultClient, manifest)
	router.policy.CircuitThreshold = 1
	router.policy.CircuitCooldown = time.Hour
	capability := registry.UniqueHostedCapability{
		ProposedName: "google_gmail_create_draft",
		Product:      "gmail",
		UpstreamTool: "create_draft",
		Mutability:   "read",
		Endpoints:    []string{"/mcp/v1"},
	}
	for attempt := 0; attempt < 2; attempt++ {
		if _, attempted, err := router.CallCapability(context.Background(), capability, nil); !attempted || err == nil {
			t.Fatalf("attempt %d = attempted %v err %v", attempt+1, attempted, err)
		}
	}
	if requests != 2 {
		t.Fatalf("upstream requests = %d, want quota responses to remain callable", requests)
	}
}
