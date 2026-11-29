package foss

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// testRest returns a client for srv whose retry delays are recorded
// instead of slept.
func testRest(srv *httptest.Server, delays *[]time.Duration) *restClient {
	return &restClient{
		provider:  "test",
		http:      srv.Client(),
		baseURL:   srv.URL,
		authorize: func(r *http.Request) { r.Header.Set("Authorization", "Bearer s3cr3t-token") },
		sleep: func(_ context.Context, d time.Duration) error {
			if delays != nil {
				*delays = append(*delays, d)
			}
			return nil
		},
	}
}

func TestRestRetriesRateLimitsAndHonorsRetryAfter(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) < 3 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	var delays []time.Duration
	var out struct{ OK bool }
	// A 429 was not processed, so even a POST is retried.
	if err := testRest(srv, &delays).do(context.Background(), http.MethodPost, "/things", nil, map[string]int{"a": 1}, &out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || calls != 3 {
		t.Errorf("ok=%v calls=%d, want success on the third call", out.OK, calls)
	}
	if len(delays) != 2 || delays[0] != 7*time.Second {
		t.Errorf("delays = %v, want two waits of the Retry-After value", delays)
	}
}

func TestRestDoesNotRepeatAPostThatMayHaveTakenEffect(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	err := testRest(srv, nil).do(context.Background(), http.MethodPost, "/things", nil, map[string]int{"a": 1}, nil)
	if apiStatus(err) != http.StatusBadGateway {
		t.Fatalf("want the 502 reported, got %v", err)
	}
	if calls != 1 {
		t.Errorf("a POST answered 502 was sent %d times; repeating it could create a second resource", calls)
	}

	// A GET is safe to repeat, and gives up after the attempt limit.
	calls = 0
	err = testRest(srv, nil).do(context.Background(), http.MethodGet, "/things", nil, nil, nil)
	if apiStatus(err) != http.StatusBadGateway || calls != defaultAPIAttempts {
		t.Errorf("GET: err=%v calls=%d, want %d attempts then the error", err, calls, defaultAPIAttempts)
	}
}

func TestRestErrorsExplainWithoutLeakingCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer s3cr3t-token" {
			t.Errorf("credentials were not sent")
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"token expired"}`))
	}))
	defer srv.Close()

	err := testRest(srv, nil).do(context.Background(), http.MethodGet, "/apps/demo", nil, nil, nil)
	if err == nil {
		t.Fatal("want an error")
	}
	msg := err.Error()
	for _, want := range []string{"test API", "GET /apps/demo", "HTTP 401", "token expired", "credentials"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q should mention %q", msg, want)
		}
	}
	if strings.Contains(msg, "s3cr3t") {
		t.Errorf("error leaks the credential: %q", msg)
	}
	if !apiNotFound(&apiError{Status: 404}) || apiNotFound(err) {
		t.Error("apiNotFound must be true only for a 404")
	}
}

func TestRestStopsWhenTheContextIsCanceled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	c := testRest(srv, nil)
	c.sleep = func(ctx context.Context, _ time.Duration) error {
		cancel() // the user pressed Ctrl-C while Gecko was waiting to retry
		return ctx.Err()
	}
	if err := c.do(ctx, http.MethodGet, "/x", nil, nil, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("want context.Canceled, got %v", err)
	}
}

func TestRestReportsUnreadableSuccessBodies(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html>login page</html>"))
	}))
	defer srv.Close()
	var out struct{ ID string }
	err := testRest(srv, nil).do(context.Background(), http.MethodGet, "/x", nil, nil, &out)
	if err == nil || !strings.Contains(err.Error(), "not the expected JSON") {
		t.Errorf("a non-JSON success body must be an error, got %v", err)
	}
}
