package foss

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// maxAPIResponseBytes bounds a response body read from a provider API.
const maxAPIResponseBytes = 16 << 20

// restClient is the HTTP plumbing shared by the providers that talk to a
// JSON REST API: one place for timeouts, retries, rate-limit handling and
// error reporting, so every provider behaves the same way under failure.
type restClient struct {
	provider string       // name used in error messages, e.g. "fly"
	http     *http.Client // a zero Timeout is replaced by defaultAPITimeout
	baseURL  string
	// authorize adds credentials to a request. Credentials never appear in
	// errors: only the method, path and the API's own message do.
	authorize func(*http.Request)
	// errorMessage extracts the API's explanation from an error body.
	// Nil means the trimmed body is used.
	errorMessage func(body []byte) string

	maxAttempts int                                              // total tries; 0 means defaultAPIAttempts
	sleep       func(ctx context.Context, d time.Duration) error // replaced in tests
}

const (
	defaultAPITimeout  = 60 * time.Second
	defaultAPIAttempts = 4
	retryBaseDelay     = 500 * time.Millisecond
	retryMaxDelay      = 30 * time.Second
)

// apiError is a non-2xx answer from a provider API.
type apiError struct {
	Provider string
	Method   string
	Path     string
	Status   int
	Message  string
}

func (e *apiError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	hint := ""
	switch e.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		hint = " (check the provider's credentials in the habitat block)"
	case http.StatusTooManyRequests:
		hint = " (the API is rate limiting; try again later)"
	}
	return fmt.Sprintf("%s API: %s %s: HTTP %d: %s%s", e.Provider, e.Method, e.Path, e.Status, msg, hint)
}

// apiNotFound reports whether err is a 404 from a provider API.
func apiNotFound(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

// apiStatus returns the HTTP status carried by err, or 0.
func apiStatus(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// retryable decides whether a failed attempt may be repeated.
//
// A 429 means the request was not processed, so any method may be retried.
// A 502, 503 or 504, or a transport error, leaves it unknown whether the
// request took effect, so only methods that are safe to repeat are retried:
// repeating a POST could create a second resource.
func retryable(method string, status int, transportErr bool) bool {
	if status == http.StatusTooManyRequests {
		return true
	}
	idempotent := method == http.MethodGet || method == http.MethodHead ||
		method == http.MethodPut || method == http.MethodDelete
	if !idempotent {
		return false
	}
	return transportErr || status == http.StatusBadGateway ||
		status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

// retryDelay is exponential backoff with jitter, overridden by Retry-After.
func retryDelay(attempt int, retryAfter string) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && secs >= 0 {
		d := time.Duration(secs) * time.Second
		if d > retryMaxDelay {
			d = retryMaxDelay
		}
		return d
	}
	d := retryBaseDelay << uint(attempt)
	if d > retryMaxDelay {
		d = retryMaxDelay
	}
	// Up to 25% jitter so parallel operations do not retry in step.
	return d + time.Duration(rand.Int63n(int64(d)/4+1))
}

// do sends one API call. in, when not nil, is sent as the JSON body; out,
// when not nil, receives the decoded JSON response. A non-2xx answer is
// returned as *apiError.
func (c *restClient) do(ctx context.Context, method, path string, query url.Values, in, out interface{}) error {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return fmt.Errorf("%s API: encoding request for %s %s: %w", c.provider, method, path, err)
		}
	}
	target := strings.TrimRight(c.baseURL, "/") + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}

	client := c.http
	if client == nil {
		client = &http.Client{}
	}
	if client.Timeout == 0 {
		withTimeout := *client
		withTimeout.Timeout = defaultAPITimeout
		client = &withTimeout
	}
	attempts := c.maxAttempts
	if attempts <= 0 {
		attempts = defaultAPIAttempts
	}
	sleep := c.sleep
	if sleep == nil {
		sleep = sleepContext
	}

	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload))
		if err != nil {
			return fmt.Errorf("%s API: %s %s: %w", c.provider, method, path, err)
		}
		req.Header.Set("Accept", "application/json")
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if c.authorize != nil {
			c.authorize(req)
		}

		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// url.Error repeats the full URL; keep to method and path.
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err
			}
			lastErr = fmt.Errorf("%s API: %s %s: %w", c.provider, method, path, err)
			if attempt+1 < attempts && retryable(method, 0, true) {
				if serr := sleep(ctx, retryDelay(attempt, "")); serr != nil {
					return serr
				}
				continue
			}
			return lastErr
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes+1))
		_ = resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("%s API: %s %s: reading response: %w", c.provider, method, path, readErr)
		}
		if len(body) > maxAPIResponseBytes {
			return fmt.Errorf("%s API: %s %s: response is larger than %d MiB", c.provider, method, path, maxAPIResponseBytes>>20)
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if out == nil || len(bytes.TrimSpace(body)) == 0 {
				return nil
			}
			if err := json.Unmarshal(body, out); err != nil {
				return fmt.Errorf("%s API: %s %s: the response is not the expected JSON: %w", c.provider, method, path, err)
			}
			return nil
		}

		message := ""
		if c.errorMessage != nil {
			message = c.errorMessage(body)
		}
		if message == "" {
			message = strings.TrimSpace(string(body))
		}
		if len(message) > 500 {
			message = message[:500] + "..."
		}
		lastErr = &apiError{Provider: c.provider, Method: method, Path: path, Status: resp.StatusCode, Message: message}
		if attempt+1 < attempts && retryable(method, resp.StatusCode, false) {
			if serr := sleep(ctx, retryDelay(attempt, resp.Header.Get("Retry-After"))); serr != nil {
				return serr
			}
			continue
		}
		return lastErr
	}
	return lastErr
}

// newAPIHTTPClient returns an HTTP client for a provider API. caFile trusts
// a private certificate authority, which on-premises installations usually
// have. insecure turns certificate checking off and is only for a lab.
func newAPIHTTPClient(provider, caFile string, insecure bool) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if caFile != "" || insecure {
		tlsConfig := &tls.Config{InsecureSkipVerify: insecure} //nolint:gosec // explicit lab-only opt-in
		if caFile != "" {
			pem, err := os.ReadFile(caFile)
			if err != nil {
				return nil, fmt.Errorf("%s: cannot read ca_file %s: %w", provider, caFile, err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("%s: ca_file %s contains no certificates", provider, caFile)
			}
			tlsConfig.RootCAs = pool
		}
		transport.TLSClientConfig = tlsConfig
	}
	return &http.Client{Transport: transport, Timeout: defaultAPITimeout}, nil
}
