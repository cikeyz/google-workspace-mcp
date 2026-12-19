package auth

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"golang.org/x/oauth2"
)

type testRefreshSource struct {
	token     *oauth2.Token
	refreshed *oauth2.Token
	refreshes int
}

func (s *testRefreshSource) Token() (*oauth2.Token, error) { return s.token, nil }

func (s *testRefreshSource) ForceRefresh(context.Context) (*oauth2.Token, error) {
	s.refreshes++
	s.token = s.refreshed
	return s.token, nil
}

type testAuthRoundTripper struct {
	calls int
}

func (t *testAuthRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	t.calls++
	status := http.StatusUnauthorized
	if request.Header.Get("Authorization") == "Bearer fresh" {
		status = http.StatusOK
	}
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("{}")),
		Request:    request,
	}, nil
}

func TestRefreshOnUnauthorizedRetriesIdempotentRequest(t *testing.T) {
	source := &testRefreshSource{
		token:     &oauth2.Token{AccessToken: "stale", TokenType: "Bearer"},
		refreshed: &oauth2.Token{AccessToken: "fresh", TokenType: "Bearer"},
	}
	base := &oauth2.Transport{Source: source, Base: &testAuthRoundTripper{}}
	client := &http.Client{Transport: &refreshOnUnauthorizedTransport{base: base, source: source}}
	response, err := client.Get("https://example.test/read")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || source.refreshes != 1 || base.Base.(*testAuthRoundTripper).calls != 2 {
		t.Fatalf("status=%d refreshes=%d calls=%d", response.StatusCode, source.refreshes, base.Base.(*testAuthRoundTripper).calls)
	}
}

func TestRefreshOnUnauthorizedDoesNotRetryMutatingRequest(t *testing.T) {
	source := &testRefreshSource{
		token:     &oauth2.Token{AccessToken: "stale", TokenType: "Bearer"},
		refreshed: &oauth2.Token{AccessToken: "fresh", TokenType: "Bearer"},
	}
	transport := &testAuthRoundTripper{}
	base := &oauth2.Transport{Source: source, Base: transport}
	client := &http.Client{Transport: &refreshOnUnauthorizedTransport{base: base, source: source}}
	request, err := http.NewRequest(http.MethodPost, "https://example.test/write", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized || source.refreshes != 0 || transport.calls != 1 {
		t.Fatalf("status=%d refreshes=%d calls=%d", response.StatusCode, source.refreshes, transport.calls)
	}
}
