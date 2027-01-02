package googleapi

import (
	"bytes"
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
const defaultJSONTimeout = 2 * time.Minute
const maxRetryDelay = 30 * time.Second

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
		httpClient = &http.Client{}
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

// DoBytes sends a binary or text request and optionally decodes a JSON
// response. It is used for Drive media and resumable upload paths where a
// JSON-only request helper cannot preserve payload bytes.
func (c *Client) DoBytes(ctx context.Context, method, path string, query url.Values, contentType string, body []byte, output any) error {
	requestURL, err := c.endpoint(path, query)
	if err != nil {
		return fmt.Errorf("build request URL: %w", err)
	}
	return c.doBytesURL(ctx, method, requestURL, contentType, body, output)
}

func (c *Client) DoBytesAt(ctx context.Context, method, endpoint string, query url.Values, contentType string, body []byte, output any) error {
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
	return c.doBytesURL(ctx, method, u.String(), contentType, body, output)
}

// ResumableUpload performs a Drive-style resumable upload. The initial
// metadata request returns an upload session URL, then data is sent in one or
// more chunks. Explicit 429 and 5xx responses are retried with bounded
// backoff. The method is intentionally generic so Drive create, update, and
// replacement handlers share the same integrity path.
func (c *Client) ResumableUpload(ctx context.Context, method, endpoint string, query url.Values, metadata any, contentType string, data []byte) (map[string]any, error) {
	return c.ResumableUploadReader(ctx, method, endpoint, query, metadata, contentType, bytes.NewReader(data), int64(len(data)))
}

// ResumableUploadReader is the streaming variant of ResumableUpload. It keeps
// only one upload chunk in memory, which prevents large Drive uploads from
// multiplying the MCP daemon's resident set.
func (c *Client) ResumableUploadReader(ctx context.Context, method, endpoint string, query url.Values, metadata any, contentType string, reader io.Reader, size int64) (map[string]any, error) {
	if reader == nil {
		return nil, errors.New("upload reader is required")
	}
	if size < 0 {
		return nil, errors.New("upload size must be non-negative")
	}
	startQuery := cloneValues(query)
	startQuery.Set("uploadType", "resumable")
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("encode resumable metadata: %w", err)
	}
	startURL, err := c.endpoint(endpoint, startQuery)
	if err != nil {
		return nil, fmt.Errorf("build resumable URL: %w", err)
	}
	var location string
	var startErr error
	for attempt := 0; attempt < 4; attempt++ {
		startReq, err := http.NewRequestWithContext(ctx, method, startURL, bytes.NewReader(encoded))
		if err != nil {
			return nil, fmt.Errorf("build resumable request: %w", err)
		}
		startReq.Header.Set("Accept", "application/json")
		startReq.Header.Set("Content-Type", "application/json; charset=UTF-8")
		startReq.Header.Set("X-Upload-Content-Type", contentType)
		startReq.Header.Set("X-Upload-Content-Length", strconv.FormatInt(size, 10))
		if c.UserAgent != "" {
			startReq.Header.Set("User-Agent", c.UserAgent)
		}
		startResponse, err := c.HTTP.Do(startReq)
		if err != nil {
			startErr = err
		} else if startResponse.StatusCode >= 200 && startResponse.StatusCode < 300 {
			location = strings.TrimSpace(startResponse.Header.Get("Location"))
			_ = startResponse.Body.Close()
			startErr = nil
			break
		} else {
			body, readErr := io.ReadAll(startResponse.Body)
			_ = startResponse.Body.Close()
			if readErr != nil {
				startErr = readErr
			} else {
				startErr = newAPIError(startResponse, body)
			}
		}
		if !retryableUploadError(startErr) || attempt == 3 {
			return nil, startErr
		}
		if err := waitRetry(ctx, retryAfter(startErr, attempt)); err != nil {
			return nil, err
		}
	}
	if location == "" {
		return nil, errors.New("Drive did not return a resumable upload session URL")
	}

	if size == 0 {
		return c.uploadChunk(ctx, location, contentType, nil, "bytes */0")
	}
	const chunkSize = 8 << 20
	bufSize := int64(chunkSize)
	if size < bufSize {
		bufSize = size
	}
	chunkBuf := make([]byte, bufSize)
	for offset := int64(0); offset < size; {
		chunkLength := int64(chunkSize)
		if remaining := size - offset; remaining < chunkLength {
			chunkLength = remaining
		}
		chunk := chunkBuf[:chunkLength]
		if _, err := io.ReadFull(reader, chunk); err != nil {
			return nil, fmt.Errorf("read upload chunk at offset %d: %w", offset, err)
		}
		for len(chunk) > 0 {
			result, nextOffset, done, err := c.uploadResumableChunk(ctx, location, contentType, chunk, int(offset), int(size))
			if err != nil {
				return nil, err
			}
			if done {
				return result, nil
			}
			if int64(nextOffset) < offset || int64(nextOffset) > offset+int64(len(chunk)) || int64(nextOffset) > size {
				return nil, fmt.Errorf("invalid resumable upload range %d", nextOffset)
			}
			if int64(nextOffset) == offset {
				// A 308 without Range does not report progress. Query the
				// session before deciding that the upload is stuck.
				statusResult, statusOffset, statusDone, statusErr := c.uploadResumableChunk(ctx, location, contentType, nil, int(offset), int(size))
				if statusErr != nil {
					return nil, statusErr
				}
				if statusDone {
					return statusResult, nil
				}
				if statusOffset <= int(offset) || int64(statusOffset) > size {
					return nil, fmt.Errorf("resumable upload made no progress at offset %d", offset)
				}
				nextOffset = statusOffset
			}
			consumed := int64(nextOffset) - offset
			if consumed > int64(len(chunk)) {
				return nil, fmt.Errorf("resumable upload range skipped buffered data at offset %d", nextOffset)
			}
			chunk = chunk[consumed:]
			offset = int64(nextOffset)
		}
	}
	// A server may acknowledge the final chunk with 308 before returning the
	// completion resource. Query the session once so a fully persisted upload
	// is not reported as an ambiguous failure.
	result, _, done, err := c.uploadResumableChunk(ctx, location, contentType, nil, int(size), int(size))
	if err != nil {
		return nil, err
	}
	if done {
		return result, nil
	}
	return nil, errors.New("resumable upload ended without a completion response")
}

func (c *Client) uploadResumableChunk(ctx context.Context, location, contentType string, data []byte, offset, total int) (map[string]any, int, bool, error) {
	rangeHeader := fmt.Sprintf("bytes %d-%d/%d", offset, offset+len(data)-1, total)
	if len(data) == 0 {
		rangeHeader = fmt.Sprintf("bytes */%d", total)
	}
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, location, bytes.NewReader(data))
		if err != nil {
			return nil, 0, false, err
		}
		req.Header.Set("Content-Length", strconv.Itoa(len(data)))
		req.Header.Set("Content-Range", rangeHeader)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Accept", "application/json")
		if c.UserAgent != "" {
			req.Header.Set("User-Agent", c.UserAgent)
		}
		response, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = err
		} else {
			body, readErr := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if readErr != nil {
				lastErr = readErr
			} else if response.StatusCode >= 200 && response.StatusCode < 300 {
				var result map[string]any
				if len(body) > 0 {
					if err := json.Unmarshal(body, &result); err != nil {
						return nil, 0, false, fmt.Errorf("decode resumable upload response: %w", err)
					}
				}
				return result, total, true, nil
			} else if response.StatusCode == http.StatusPermanentRedirect {
				next := parseUploadRange(response.Header.Get("Range"))
				return nil, next, false, nil
			} else {
				lastErr = newAPIError(response, body)
			}
		}
		if !retryableUploadError(lastErr) || attempt == 3 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, 0, false, ctx.Err()
		case <-time.After(time.Duration(1<<attempt) * 250 * time.Millisecond):
		}
	}
	return nil, 0, false, lastErr
}

func (c *Client) uploadChunk(ctx context.Context, location, contentType string, data []byte, contentRange string) (map[string]any, error) {
	result, _, done, err := c.uploadResumableChunk(ctx, location, contentType, data, 0, len(data))
	if err != nil {
		return nil, err
	}
	if !done {
		return nil, fmt.Errorf("resumable upload incomplete for %s", contentRange)
	}
	return result, nil
}

func parseUploadRange(value string) int {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	parts := strings.Split(value, "-")
	if len(parts) != 2 {
		return 0
	}
	end, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil || end < 0 {
		return 0
	}
	return end + 1
}

func retryableUploadError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status == http.StatusTooManyRequests || apiErr.Status >= 500
	}
	return err != nil
}

func cloneValues(values url.Values) url.Values {
	cloned := make(url.Values, len(values))
	for key, items := range values {
		cloned[key] = append([]string(nil), items...)
	}
	return cloned
}

func (c *Client) doJSONURL(ctx context.Context, method, requestURL string, input, output any) error {
	ctx, cancel := requestContext(ctx)
	defer cancel()
	var encoded []byte
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		encoded = data
	}
	const maxAttempts = 3
	var last error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		var body io.Reader
		if encoded != nil {
			body = bytes.NewReader(encoded)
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
			if ctx.Err() != nil {
				return ctx.Err()
			}
			last = err
			if !IsReadOnlyMethod(method) || !IsRetryableTransport(err) || attempt == maxAttempts-1 {
				return err
			}
			if err := waitRetry(ctx, retryAfter(last, attempt)); err != nil {
				return err
			}
			continue
		}
		data, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if readErr != nil {
			return fmt.Errorf("read response: %w", readErr)
		}
		if response.StatusCode >= 200 && response.StatusCode < 300 {
			if output == nil || len(data) == 0 {
				return nil
			}
			if err := json.Unmarshal(data, output); err != nil {
				return fmt.Errorf("decode response: %w", err)
			}
			return nil
		}
		last = newAPIError(response, data)
		if !IsReadOnlyMethod(method) || !retryableReadError(last) || attempt == maxAttempts-1 {
			return last
		}
		if err := waitRetry(ctx, retryAfter(last, attempt)); err != nil {
			return err
		}
	}
	return last
}

func retryableReadError(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.Status == http.StatusTooManyRequests || apiErr.Status >= 500
}

func retryAfter(err error, attempt int) time.Duration {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
		return minRetryDelay(apiErr.RetryAfter)
	}
	return time.Duration(1<<attempt) * 250 * time.Millisecond
}

func waitRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Client) doBytesURL(ctx context.Context, method, requestURL, contentType string, body []byte, output any) error {
	ctx, cancel := requestContext(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, requestURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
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

func requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultJSONTimeout)
}

// DoStream returns a successful response body to the caller. The caller owns
// the body and must close it. Error responses are fully consumed and typed.
func (c *Client) DoStream(ctx context.Context, method, path string, query url.Values) (*http.Response, error) {
	return c.DoStreamWithHeaders(ctx, method, path, query, nil)
}

// DoStreamWithHeaders is DoStream with optional request headers such as Range.
func (c *Client) DoStreamWithHeaders(ctx context.Context, method, path string, query url.Values, headers http.Header) (*http.Response, error) {
	requestURL, err := c.endpoint(path, query)
	if err != nil {
		return nil, fmt.Errorf("build request URL: %w", err)
	}
	return c.doStreamURL(ctx, method, requestURL, headers)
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
	return c.doStreamURL(ctx, method, u.String(), nil)
}

func (c *Client) doStreamURL(ctx context.Context, method, requestURL string, headers http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, requestURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/octet-stream, application/json")
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	for key, values := range headers {
		for _, value := range values {
			req.Header.Add(key, value)
		}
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
		return minRetryDelay(time.Duration(seconds) * time.Second)
	}
	if when, err := http.ParseTime(value); err == nil {
		if delay := time.Until(when); delay > 0 {
			return minRetryDelay(delay)
		}
	}
	return 0
}

func minRetryDelay(delay time.Duration) time.Duration {
	if delay > maxRetryDelay {
		return maxRetryDelay
	}
	return delay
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
