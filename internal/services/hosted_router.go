package services

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"

	"github.com/cikeyz/google-workspace-mcp/internal/hosted"
	"github.com/cikeyz/google-workspace-mcp/internal/registry"
)

// HostedRouter maps canonical legacy tool names to Google's hosted MCP
// products. It never decides whether a failed request may fall back. That
// decision stays in Dispatcher, where the local REST handler is available.
type HostedRouter struct {
	clients     map[string]*hosted.Client
	descriptors map[string]registry.LegacyTool
	policy      HostedPolicy
}

type HostedPolicy struct {
	MaxRetries             int
	AllowQuotaRESTFallback bool
}

// NewHostedRouter builds clients from the checked-in product endpoints. The
// self endpoint is preferred for user-level access unless the operator selects
// the full v1 endpoint with GOOGLE_WORKSPACE_MCP_HOSTED_MODE=v1.
func NewHostedRouter(httpClient *http.Client, manifest *registry.Manifest) *HostedRouter {
	if manifest == nil {
		manifest, _ = registry.Load()
	}
	router := &HostedRouter{
		clients:     make(map[string]*hosted.Client),
		descriptors: make(map[string]registry.LegacyTool),
		policy: HostedPolicy{
			MaxRetries:             2,
			AllowQuotaRESTFallback: strings.EqualFold(os.Getenv("GOOGLE_WORKSPACE_MCP_QUOTA_REST_FALLBACK"), "true"),
		},
	}
	if manifest == nil || strings.EqualFold(os.Getenv("GOOGLE_WORKSPACE_MCP_HOSTED_DISABLE"), "true") {
		return router
	}
	for _, descriptor := range manifest.LegacyTools {
		router.descriptors[descriptor.Name] = descriptor
	}
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("GOOGLE_WORKSPACE_MCP_HOSTED_MODE")))
	for _, product := range manifest.HostedBoundary.GAProducts {
		if product.V1Endpoint != "" {
			router.clients[product.Product+"/mcp/v1"] = hosted.NewClient(product.V1Endpoint, hosted.WithHTTPClient(httpClient))
		}
		if mode != "v1" && product.V1SelfEndpoint != nil && *product.V1SelfEndpoint != "" {
			router.clients[product.Product+"/mcp/v1self"] = hosted.NewClient(*product.V1SelfEndpoint, hosted.WithHTTPClient(httpClient))
		}
	}
	return router
}

func (r *HostedRouter) Descriptor(name string) (registry.LegacyTool, bool) {
	if r == nil {
		return registry.LegacyTool{}, false
	}
	descriptor, ok := r.descriptors[name]
	return descriptor, ok && len(descriptor.Routing.HostedEquivalents) > 0
}

func (r *HostedRouter) Policy() HostedPolicy {
	if r == nil {
		return HostedPolicy{}
	}
	return r.policy
}

func (r *HostedRouter) Call(ctx context.Context, descriptor registry.LegacyTool, args map[string]any) (any, bool, error) {
	if r == nil || len(descriptor.Routing.HostedEquivalents) == 0 {
		return nil, false, nil
	}
	if descriptor.Mutability == "write" || descriptor.Mutability == "local_write" {
		return nil, true, ErrWriteRequiresStage
	}
	for _, equivalent := range descriptor.Routing.HostedEquivalents {
		client, ok := r.clientFor(equivalent)
		if !ok || client == nil {
			continue
		}
		response, err := client.Call(ctx, "tools/call", map[string]any{
			"name":      equivalent.Tool,
			"arguments": args,
		}, hosted.RequestMetadata{})
		if err != nil {
			return nil, true, err
		}
		var result any
		if len(response.Result) == 0 {
			return map[string]any{}, true, nil
		}
		if err := json.Unmarshal(response.Result, &result); err != nil {
			return nil, true, err
		}
		return result, true, nil
	}
	return nil, false, nil
}

func (r *HostedRouter) CallCapability(ctx context.Context, capability registry.UniqueHostedCapability, args map[string]any) (any, bool, error) {
	if r == nil || capability.Product == "" || capability.UpstreamTool == "" {
		return nil, false, nil
	}
	equivalent := registry.HostedEquivalent{Product: capability.Product, Tool: capability.UpstreamTool, Endpoints: capability.Endpoints}
	client, ok := r.clientFor(equivalent)
	if !ok || client == nil {
		return nil, false, nil
	}
	response, err := client.Call(ctx, "tools/call", map[string]any{
		"name":      capability.UpstreamTool,
		"arguments": args,
	}, hosted.RequestMetadata{})
	if err != nil {
		return nil, true, err
	}
	var result any
	if len(response.Result) > 0 {
		if err := json.Unmarshal(response.Result, &result); err != nil {
			return nil, true, err
		}
	}
	return result, true, nil
}

func (r *HostedRouter) clientFor(equivalent registry.HostedEquivalent) (*hosted.Client, bool) {
	preferSelf := strings.ToLower(strings.TrimSpace(os.Getenv("GOOGLE_WORKSPACE_MCP_HOSTED_MODE"))) != "v1"
	for _, endpoint := range equivalent.Endpoints {
		if preferSelf && endpoint == "/mcp/v1self" {
			if client, ok := r.clients[equivalent.Product+endpoint]; ok {
				return client, true
			}
		}
	}
	for _, endpoint := range equivalent.Endpoints {
		if endpoint == "/mcp/v1" {
			if client, ok := r.clients[equivalent.Product+endpoint]; ok {
				return client, true
			}
		}
	}
	return nil, false
}
