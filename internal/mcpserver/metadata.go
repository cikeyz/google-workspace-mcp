package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/cikeyz/google-workspace-mcp/internal/services"
	"github.com/cikeyz/google-workspace-mcp/internal/staging"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	serverWebsiteURL        = "https://github.com/cikeyz/google-workspace-mcp"
	serverIconEnvVar        = "GOOGLE_WORKSPACE_MCP_ICON_PATH"
	maxServerIconBytes      = 24576
	maxInlineServerIconSize = 4096
	maxCompletionValues     = 100

	metaVendorPrefix      = "com.cikeyz.googleworkspace/"
	metaPrincipalKey      = metaVendorPrefix + "principal"
	metaIdempotencyKey    = metaVendorPrefix + "idempotency_key"
	resourceServerInfoURI = "google-workspace://server/info"
	resourceAuthStatusURI = "google-workspace://auth/status"
)

// defaultServerIconSVG is an original vector icon bundled with the open-source
// server so MCP clients and HTTP favicon lookups display a crisp badge without
// embedding third-party trademarks. Operators can override it locally via
// GOOGLE_WORKSPACE_MCP_ICON_PATH (<= 24 KiB PNG, SVG, ICO, or WebP).
const defaultServerIconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64" width="64" height="64"><rect width="64" height="64" rx="14" fill="#1a73e8"/><rect x="13" y="13" width="16" height="16" rx="4" fill="#ffffff"/><rect x="35" y="13" width="16" height="16" rx="4" fill="#e8f0fe"/><rect x="13" y="35" width="16" height="16" rx="4" fill="#d2e3fc"/><rect x="35" y="35" width="16" height="16" rx="4" fill="#ffffff"/></svg>`

func resolveServerIcon(logger *slog.Logger) ([]byte, string, []string) {
	if customPath := strings.TrimSpace(os.Getenv(serverIconEnvVar)); customPath != "" {
		data, mimeType, sizes, ok := loadCustomServerIcon(customPath)
		if ok {
			return data, mimeType, sizes
		}
		if logger != nil {
			logger.Warn("ignoring invalid server icon path; falling back to default icon", "env", serverIconEnvVar)
		}
	}
	return []byte(defaultServerIconSVG), "image/svg+xml", []string{"any"}
}

func loadCustomServerIcon(path string) ([]byte, string, []string, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxServerIconBytes {
		return nil, "", nil, false
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 || len(data) > maxServerIconBytes {
		return nil, "", nil, false
	}
	mimeType, sizes, ok := detectServerIconMIME(path, data)
	if !ok {
		return nil, "", nil, false
	}
	return data, mimeType, sizes, true
}

func detectServerIconMIME(path string, data []byte) (string, []string, bool) {
	ext := strings.ToLower(filepath.Ext(path))
	trimmed := bytes.TrimSpace(data)
	switch ext {
	case ".svg":
		if (bytes.HasPrefix(trimmed, []byte("<svg")) || bytes.HasPrefix(trimmed, []byte("<?xml"))) && bytes.Contains(bytes.ToLower(trimmed), []byte("<svg")) {
			return "image/svg+xml", []string{"any"}, true
		}
		return "", nil, false
	case ".png":
		if bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
			return "image/png", []string{"64x64"}, true
		}
		return "", nil, false
	case ".ico":
		if len(data) >= 4 && data[0] == 0x00 && data[1] == 0x00 && data[2] == 0x01 && data[3] == 0x00 {
			return "image/x-icon", []string{"32x32"}, true
		}
		return "", nil, false
	case ".webp":
		if len(data) >= 12 && bytes.Equal(data[0:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
			return "image/webp", []string{"64x64"}, true
		}
		return "", nil, false
	}
	detected := strings.ToLower(strings.TrimSpace(strings.Split(http.DetectContentType(data), ";")[0]))
	switch detected {
	case "image/png":
		return "image/png", []string{"64x64"}, true
	case "image/x-icon", "image/vnd.microsoft.icon":
		return "image/x-icon", []string{"32x32"}, true
	case "image/webp":
		return "image/webp", []string{"64x64"}, true
	default:
		return "", nil, false
	}
}

func serverIcons(logger *slog.Logger) []mcp.Icon {
	data, mimeType, sizes := resolveServerIcon(logger)
	// Protocol 2026-07-28 carries serverInfo in per-response _meta, so keep
	// inline data-URI icons compact (<= 4 KiB). Larger custom icons (up to
	// 24 KiB) are still served in full by GET /favicon.ico.
	if len(data) > maxInlineServerIconSize {
		data = []byte(defaultServerIconSVG)
		mimeType = "image/svg+xml"
		sizes = []string{"any"}
	}
	return []mcp.Icon{{
		Source:   "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data),
		MIMEType: mimeType,
		Sizes:    sizes,
	}}
}

// FaviconHTTPHandler serves the configured or default server icon at
// /favicon.ico for HTTP MCP hosts that discover server logos via origin
// favicon lookup without bearer credentials.
func (s *Server) FaviconHTTPHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		data, mimeType, _ := resolveServerIcon(nil)
		w.Header().Set("Content-Type", mimeType)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if mimeType == "image/svg+xml" {
			w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
		}
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	})
}

var promptCompletionOptions = map[string]map[string][]string{
	"triage_inbox": {
		"time_window": {"1d", "3d", "7d", "14d", "30d", "90d", "1y"},
		"max_items":   {"10", "25", "50", "100"},
	},
	"summarize_thread": {
		"detail": {"short", "full"},
	},
	"find_anything": {
		"surfaces": {"all", "gmail", "drive", "calendar", "contacts", "tasks", "chat"},
	},
}

func completionHandler(_ context.Context, req *mcp.CompleteRequest) (*mcp.CompleteResult, error) {
	if req == nil || req.Params == nil || req.Params.Ref == nil {
		return &mcp.CompleteResult{Completion: mcp.CompletionResultDetails{Values: []string{}}}, nil
	}
	if req.Params.Ref.Type != "ref/prompt" {
		return &mcp.CompleteResult{Completion: mcp.CompletionResultDetails{Values: []string{}}}, nil
	}
	candidates := promptCompletionOptions[req.Params.Ref.Name][req.Params.Argument.Name]
	prefix := strings.ToLower(strings.TrimSpace(req.Params.Argument.Value))
	matches := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if prefix == "" || strings.HasPrefix(strings.ToLower(candidate), prefix) {
			matches = append(matches, candidate)
		}
	}
	hasMore := false
	if len(matches) > maxCompletionValues {
		matches = matches[:maxCompletionValues]
		hasMore = true
	}
	return &mcp.CompleteResult{
		Completion: mcp.CompletionResultDetails{
			Values:  matches,
			Total:   len(matches),
			HasMore: hasMore,
		},
	}, nil
}

func authStatusMap(ctx context.Context, server *Server, dispatcher *services.Dispatcher) map[string]any {
	authenticated := dispatcher != nil && dispatcher.API != nil
	status := map[string]any{"authenticated": authenticated, "backend": "google_rest"}
	if server != nil && server.AuthError != "" {
		status["authenticated"] = false
		status["error"] = server.AuthError
	}
	if server != nil && server.AuthCheck != nil {
		if err := server.AuthCheck(ctx); err != nil {
			status["authenticated"] = false
			status["error"] = err.Error()
		}
	}
	return status
}

func addResources(server *Server, icons []mcp.Icon) {
	if server == nil || server.MCP == nil {
		return
	}
	server.MCP.AddResource(&mcp.Resource{
		URI:         resourceServerInfoURI,
		Name:        "server-info",
		Title:       "Server Info",
		Description: "Current Google Workspace MCP server version, exposure profile, and write approval policy.",
		MIMEType:    "application/json",
		Icons:       icons,
		Annotations: &mcp.Annotations{
			Audience: []mcp.Role{"assistant"},
			Priority: 0.7,
		},
	}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		approvalMode := string(staging.ApprovalRiskBased)
		if server.Staged != nil {
			approvalMode = string(server.Staged.ApprovalPolicy().Mode)
		}
		payload, err := json.Marshal(map[string]any{
			"name":             "google-workspace",
			"title":            "Google Workspace",
			"version":          Version,
			"website_url":      serverWebsiteURL,
			"exposure_profile": server.Exposure,
			"approval_mode":    approvalMode,
			"daemon_mode":      server.daemonMode,
		})
		if err != nil {
			return nil, err
		}
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{{
				URI:      req.Params.URI,
				MIMEType: "application/json",
				Text:     string(payload),
			}},
		}, nil
	})

	server.MCP.AddResource(&mcp.Resource{
		URI:         resourceAuthStatusURI,
		Name:        "auth-status",
		Title:       "Auth Status",
		Description: "Current Google Workspace OAuth authentication status and active backend.",
		MIMEType:    "application/json",
		Icons:       icons,
		Annotations: &mcp.Annotations{
			Audience: []mcp.Role{"assistant"},
			Priority: 0.9,
		},
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		ctx, cancel := boundedToolContext(ctx)
		defer cancel()
		payload, err := json.Marshal(authStatusMap(ctx, server, server.Dispatcher))
		if err != nil {
			return nil, err
		}
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{{
				URI:      req.Params.URI,
				MIMEType: "application/json",
				Text:     string(payload),
			}},
		}, nil
	})
}

func driveResourceLink(value any) *mcp.ResourceLink {
	obj, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	webViewLink, _ := obj["webViewLink"].(string)
	webViewLink = strings.TrimSpace(webViewLink)
	if webViewLink == "" || (!strings.HasPrefix(webViewLink, "https://") && !strings.HasPrefix(webViewLink, "http://")) {
		return nil
	}
	id, _ := obj["id"].(string)
	name, _ := obj["name"].(string)
	if name == "" {
		name, _ = obj["title"].(string)
	}
	if id == "" {
		id = name
	}
	if id == "" {
		id = "drive-file"
	}
	mimeType, _ := obj["mimeType"].(string)
	return &mcp.ResourceLink{
		URI:         webViewLink,
		Name:        id,
		Title:       name,
		Description: "Open in Google Drive",
		MIMEType:    mimeType,
	}
}
