package auth

import (
	"context"
	"net/http"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/option"
)

// HTTPClient uses only an explicitly supplied token source. It never reads credentials.
func HTTPClient(ctx context.Context, source oauth2.TokenSource) *http.Client {
	client := oauth2.NewClient(ctx, source)
	client.Timeout = 60 * time.Second
	return client
}

func ClientOption(source oauth2.TokenSource) option.ClientOption {
	return option.WithTokenSource(source)
}
