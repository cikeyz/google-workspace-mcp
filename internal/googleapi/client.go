package googleapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const defaultBaseURL = "https://www.googleapis.com"

// Client provides the shared HTTP behavior used by local Workspace handlers.
// Authentication is injected through the supplied http.Client so credential
// values never enter this package or its logs.
type Client struct {
	HTTP      *http.Client
	BaseURL   string
	UserAgent string
}

func New(httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{HTTP: httpClient, BaseURL: defaultBaseURL}
}

type APIError struct {
	Status     int
	Reason     string
	Message    string
	RetryAfter time.Duration
	Body       json.RawMessage
}

func (e *APIError) Error() string {
	if e == nil {
		return "google api error"
	}
	if e.Reason == "" {
		return fmt.Sprintf("google api status %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("google api status %d (%s): %s", e.Status, e.Reason, e.Message)
}

func (c *Client) endpoint(path string, query url.Values) (string, error) {
	if strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://") {
		u, err := url.Parse(path)
		if err != nil {
			return "", err
		}
		q := u.Query()
		for key, values := range query {
			for _, value := range values {
				q.Add(key, value)
			}
		}
		u.RawQuery = q.Encode()
		return u.String(), nil
	}
	base := strings.TrimRight(c.BaseURL, "/")
	if path == "" {
		path = "/"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u, err := url.Parse(base + path)
	if err != nil {
		return "", err
	}
	u.RawQuery = query.Encode()
	return u.String(), nil
}

// DoJSON sends a JSON request and decodes a successful JSON response. A nil
// output is valid for successful empty responses.
func (c *Client) DoJSON(ctx context.Context, method, path string, query url.Values, input, output any) error {
	requestURL, err := c.endpoint(path, query)
	if err != nil {
		return fmt.Errorf("build request URL: %w", err)
	}
	return c.doJSONURL(ctx, method, requestURL, input, output)
}

// DoJSONAt is the same operation as DoJSON with a service-specific absolute
// URL. Google Workspace services use separate API hosts, so callers should use
// this method when the default www.googleapis.com host is not authoritative.
func (c *Client) DoJSONAt(ctx context.Context, method, endpoint string, query url.Values, input, output any) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("parse request URL: %w", err)
	}
	values := u.Query()
	for key, items := range query {
		for _, item := range items {
			values.Add(key, item)
		}
	}
	u.RawQuery = values.Encode()
	return c.doJSONURL(ctx, method, u.String(), input, output)
}

func (c *Client) doJSONURL(ctx context.Context, method, requestURL string, input, output any) error {
	var body io.Reader
	if input != nil {
		encoded, err := json.Marshal(input)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		body = strings.NewReader(string(encoded))
	}
	req, err := http.NewRequestWithContext(ctx, method, requestURL, body)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	response, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, readErr := io.ReadAll(response.Body)
	if readErr != nil {
		return fmt.Errorf("read response: %w", readErr)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return newAPIError(response, data)
	}
	if output == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, output); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// DoStream returns a successful response body to the caller. The caller owns
// the body and must close it. Error responses are fully consumed and typed.
func (c *Client) DoStream(ctx context.Context, method, path string, query url.Values) (*http.Response, error) {
	requestURL, err := c.endpoint(path, query)
	if err != nil {
		return nil, fmt.Errorf("build request URL: %w", err)
	}
	return c.doStreamURL(ctx, method, requestURL)
}

func (c *Client) DoStreamAt(ctx context.Context, method, endpoint string, query url.Values) (*http.Response, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("parse request URL: %w", err)
	}
	values := u.Query()
	for key, items := range query {
		for _, item := range items {
			values.Add(key, item)
		}
	}
	u.RawQuery = values.Encode()
	return c.doStreamURL(ctx, method, u.String())
}

func (c *Client) doStreamURL(ctx context.Context, method, requestURL string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, requestURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/octet-stream, application/json")
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	response, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return response, nil
	}
	defer response.Body.Close()
	data, readErr := io.ReadAll(response.Body)
	if readErr != nil {
		return nil, fmt.Errorf("read error response: %w", readErr)
	}
	return nil, newAPIError(response, data)
}

func newAPIError(response *http.Response, body []byte) error {
	apiErr := &APIError{Status: response.StatusCode, RetryAfter: RetryAfter(response.Header), Body: append([]byte(nil), body...)}
	var envelope struct {
		Error struct {
			Message string `json:"message"`
			Errors  []struct {
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"errors"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) == nil {
		apiErr.Message = envelope.Error.Message
		if len(envelope.Error.Errors) > 0 {
			apiErr.Reason = envelope.Error.Errors[0].Reason
			if apiErr.Message == "" {
				apiErr.Message = envelope.Error.Errors[0].Message
			}
		}
	}
	if apiErr.Message == "" {
		apiErr.Message = strings.TrimSpace(string(body))
	}
	return apiErr
}

func RetryAfter(header http.Header) time.Duration {
	value := strings.TrimSpace(header.Get("Retry-After"))
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		if delay := time.Until(when); delay > 0 {
			return delay
		}
	}
	return 0
}

func IsRetryableTransport(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status == http.StatusBadGateway || apiErr.Status == http.StatusServiceUnavailable || apiErr.Status == http.StatusGatewayTimeout
	}
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}

func IsReadOnlyMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}
