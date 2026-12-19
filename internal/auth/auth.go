package auth

import (
	"context"
	"net/http"

	"golang.org/x/oauth2"
	"google.golang.org/api/option"
)

// HTTPClient uses only an explicitly supplied token source. It never reads credentials.
func HTTPClient(ctx context.Context, source oauth2.TokenSource) *http.Client {
	client := oauth2.NewClient(ctx, source)
	// Do not impose a total response deadline here. Drive downloads and exports
	// can legitimately stream for longer than a minute. JSON callers attach
	// operation-specific context deadlines, while streaming callers retain
	// cancellation control over the response body.
	client.Timeout = 0
	return client
}

func ClientOption(source oauth2.TokenSource) option.ClientOption {
	return option.WithTokenSource(source)
}
