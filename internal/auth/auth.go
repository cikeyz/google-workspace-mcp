package auth

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/option"
)

// HTTPClient uses only an explicitly supplied token source. It never reads credentials.
func HTTPClient(ctx context.Context, source oauth2.TokenSource) *http.Client {
	baseTransport := http.DefaultTransport
	if std, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := std.Clone()
		cloned.MaxIdleConns = 64
		cloned.MaxIdleConnsPerHost = 32
		cloned.IdleConnTimeout = 90 * time.Second
		cloned.ForceAttemptHTTP2 = true
		baseTransport = cloned
	}
	transport := &oauth2.Transport{Source: source, Base: baseTransport}
	client := &http.Client{Transport: &refreshOnUnauthorizedTransport{base: transport, source: source}}
	// Do not impose a total response deadline here. Drive downloads and exports
	// can legitimately stream for longer than a minute. JSON callers attach
	// operation-specific context deadlines, while streaming callers retain
	// cancellation control over the response body.
	client.Timeout = 0
	return client
}

type forceRefreshTokenSource interface {
	ForceRefresh(context.Context) (*oauth2.Token, error)
}

// refreshOnUnauthorizedTransport retries idempotent requests once after an
// access token is rejected early. Mutating methods are deliberately excluded
// so a 401 can never duplicate a write.
type refreshOnUnauthorizedTransport struct {
	base   http.RoundTripper
	source oauth2.TokenSource
}

func (t *refreshOnUnauthorizedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	response, err := base.RoundTrip(req)
	if err != nil || response == nil || response.StatusCode != http.StatusUnauthorized || !retryableMethod(req.Method) {
		return response, err
	}
	refresher, ok := t.source.(forceRefreshTokenSource)
	if !ok {
		return response, nil
	}
	body, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	if _, refreshErr := refresher.ForceRefresh(req.Context()); refreshErr != nil {
		response.Body = io.NopCloser(bytes.NewReader(body))
		response.ContentLength = int64(len(body))
		return response, nil
	}
	retry := req.Clone(req.Context())
	retry.Header.Del("Authorization")
	return base.RoundTrip(retry)
}

func retryableMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

func ClientOption(source oauth2.TokenSource) option.ClientOption {
	return option.WithTokenSource(source)
}
