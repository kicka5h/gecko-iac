package foss

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gecko-iac/gecko/internal/core"
)

func TestAPIOptionsAreReadFromTheHabitat(t *testing.T) {
	opts, err := parseAPIOptions("fly", map[string]interface{}{"timeout_seconds": 2.5, "max_retries": 0})
	if err != nil {
		t.Fatal(err)
	}
	if opts.timeout() != 2500*time.Millisecond || opts.attempts() != 1 {
		t.Errorf("opts = %+v", opts)
	}
	if def := (apiOptions{}); def.timeout() != defaultAPITimeout || def.attempts() != defaultAPIAttempts {
		t.Errorf("defaults = %s, %d", def.timeout(), def.attempts())
	}
	for _, bad := range []map[string]interface{}{
		{"timeout_seconds": 0}, {"timeout_seconds": -1}, {"timeout_seconds": "soon"},
		{"max_retries": -1}, {"max_retries": 1.5}, {"max_retries": 50}, {"max_retries": "many"},
	} {
		if _, err := parseAPIOptions("fly", bad); err == nil {
			t.Errorf("%v should be rejected", bad)
		}
	}
}

// A bad setting must stop the provider before it calls anything, on every
// provider that takes the settings.
func TestBadResilienceSettingsStopEveryProvider(t *testing.T) {
	ctx := context.Background()
	bad := func(extra map[string]interface{}) map[string]interface{} {
		extra["timeout_seconds"] = -5
		return extra
	}
	providers := map[string]core.Provider{
		"fly":        NewFlyProvider(bad(map[string]interface{}{"api_token": "t"})),
		"ubicloud":   NewUbicloudProvider(bad(map[string]interface{}{"api_token": "t", "project_id": "p"})),
		"openstack":  NewOpenStackProvider(bad(map[string]interface{}{"auth_url": "http://127.0.0.1:1"})),
		"opennebula": NewOpenNebulaProvider(bad(map[string]interface{}{"username": "u", "password": "p"})),
	}
	for name, p := range providers {
		_, err := p.Read(ctx, core.ResourceID(name+":x::y"), "1")
		if err == nil || !strings.Contains(err.Error(), "timeout_seconds") {
			t.Errorf("%s: want an error naming timeout_seconds, got %v", name, err)
		}
	}
}

func TestRequestTimeoutAndRetryCountAreHonored(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if r.URL.Path == "/slow" {
			select {
			case <-time.After(2 * time.Second):
			case <-r.Context().Done():
			}
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	// A request that outlives timeout_seconds is abandoned.
	c := testRest(srv, nil)
	c.configure(apiOptions{Timeout: 100 * time.Millisecond, Attempts: 1})
	start := time.Now()
	err := c.do(context.Background(), http.MethodGet, "/slow", nil, nil, nil)
	if err == nil {
		t.Fatal("a request slower than the timeout must fail")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("the timeout was not applied: the call took %s", elapsed)
	}

	// max_retries: 0 means one attempt; 2 means three.
	for retries, want := range map[int]int32{0: 1, 2: 3} {
		atomic.StoreInt32(&calls, 0)
		c := testRest(srv, nil)
		c.configure(apiOptions{Attempts: retries + 1})
		if err := c.do(context.Background(), http.MethodGet, "/busy", nil, nil, nil); apiStatus(err) != http.StatusServiceUnavailable {
			t.Fatalf("want the 503, got %v", err)
		}
		if got := atomic.LoadInt32(&calls); got != want {
			t.Errorf("max_retries %d made %d attempts, want %d", retries, got, want)
		}
	}
}

func TestOpenStackLoginIsRetried(t *testing.T) {
	fake := newFakeOpenStack(t)
	// A proxy in front of the cloud that fails the first two logins.
	var logins int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/auth/tokens") && atomic.AddInt32(&logins, 1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fake.ServeHTTP(w, r)
	}))
	defer front.Close()

	p := openstackProviderFor(t, fake, map[string]interface{}{"auth_url": front.URL + "/identity"})
	if _, err := p.Create(context.Background(), osArgs("openstack:network", "n", nil)); err != nil {
		t.Fatalf("login should have been retried: %v", err)
	}
	if logins != 3 {
		t.Errorf("login attempts = %d, want 3", logins)
	}
}

func TestOpenNebulaRetriesWhatIsSafeToRepeat(t *testing.T) {
	fake, backend := newFakeOpenNebula(t)
	_ = backend
	var failures int32 // how many calls the proxy still fails
	var status int32
	var seen int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&seen, 1)
		if atomic.LoadInt32(&failures) > 0 {
			atomic.AddInt32(&failures, -1)
			w.WriteHeader(int(atomic.LoadInt32(&status)))
			return
		}
		fake.ServeHTTP(w, r)
	}))
	defer front.Close()

	p := NewOpenNebulaProvider(map[string]interface{}{"endpoint": front.URL, "username": "oneadmin", "password": "pw"})
	api := newRealOpenNebulaAPI(front.Client(), front.URL, "oneadmin", "pw")
	api.sleep = func(context.Context, time.Duration) error { return nil }
	p.api = api
	ctx := context.Background()

	vnet, err := p.Create(ctx, oneArgs("opennebula:vnet", "n", core.Inputs{"bridge": "br0"}))
	if err != nil {
		t.Fatal(err)
	}

	// Reading is safe to repeat after a gateway error.
	atomic.StoreInt32(&status, http.StatusBadGateway)
	atomic.StoreInt32(&failures, 2)
	if read, err := p.Read(ctx, vnet.ID, vnet.ExternalID); err != nil || read == nil {
		t.Errorf("a read should be retried through a gateway error: %+v, %v", read, err)
	}

	// Creating is not: the first attempt may have worked.
	atomic.StoreInt32(&failures, 1)
	atomic.StoreInt32(&seen, 0)
	if _, err := p.Create(ctx, oneArgs("opennebula:vnet", "n2", core.Inputs{"bridge": "br0"})); err == nil {
		t.Error("a create that hit a gateway error must fail rather than be repeated")
	}
	if seen != 1 {
		t.Errorf("the create was sent %d times; a repeat could make a second network", seen)
	}

	// A rate limit means the call never reached OpenNebula, so even a
	// create is repeated.
	atomic.StoreInt32(&status, http.StatusTooManyRequests)
	atomic.StoreInt32(&failures, 1)
	if _, err := p.Create(ctx, oneArgs("opennebula:vnet", "n3", core.Inputs{"bridge": "br0"})); err != nil {
		t.Errorf("a rate-limited create should be retried: %v", err)
	}

	// Cancellation stops the waiting.
	atomic.StoreInt32(&status, http.StatusBadGateway)
	atomic.StoreInt32(&failures, 100)
	cctx, cancel := context.WithCancel(ctx)
	api.sleep = func(c context.Context, _ time.Duration) error { cancel(); return c.Err() }
	if _, err := p.Read(cctx, vnet.ID, vnet.ExternalID); err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Errorf("want cancellation, got %v", err)
	}
}

// retryTransport gives a library-driven client (Proxmox) the same rules.
func TestRetryTransport(t *testing.T) {
	var gets, posts, limited int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/limited":
			if atomic.AddInt32(&limited, 1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			body := make([]byte, 16)
			n, _ := r.Body.Read(body)
			_, _ = w.Write(body[:n])
		case r.Method == http.MethodGet:
			if atomic.AddInt32(&gets, 1) < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte("ok"))
		default:
			atomic.AddInt32(&posts, 1)
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer srv.Close()

	var waits int32
	client := &http.Client{Transport: &retryTransport{
		base:  http.DefaultTransport,
		sleep: func(context.Context, time.Duration) error { atomic.AddInt32(&waits, 1); return nil },
	}}

	resp, err := client.Get(srv.URL + "/thing")
	if err != nil || resp.StatusCode != http.StatusOK || gets != 3 {
		t.Fatalf("a GET should be retried to success: %v, gets=%d", err, gets)
	}
	_ = resp.Body.Close()

	// A POST that may have taken effect is sent once and its answer returned.
	resp, err = client.Post(srv.URL+"/thing", "application/json", strings.NewReader(`{"a":1}`))
	if err != nil || resp.StatusCode != http.StatusBadGateway || posts != 1 {
		t.Fatalf("a POST answered 502 must not be repeated: %v, posts=%d", err, posts)
	}
	_ = resp.Body.Close()

	// A rate-limited POST is repeated, with its body intact.
	resp, err = client.Post(srv.URL+"/limited", "text/plain", strings.NewReader("payload"))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("a rate-limited POST should be retried: %v", err)
	}
	echoed := make([]byte, 16)
	n, _ := resp.Body.Read(echoed)
	_ = resp.Body.Close()
	if string(echoed[:n]) != "payload" {
		t.Errorf("the retried request carried body %q", echoed[:n])
	}

	// Cancellation ends the retries.
	ctx, cancel := context.WithCancel(context.Background())
	atomic.StoreInt32(&gets, -100)
	stopping := &http.Client{Transport: &retryTransport{
		base:  http.DefaultTransport,
		sleep: func(c context.Context, _ time.Duration) error { cancel(); return c.Err() },
	}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/thing", nil)
	if _, err := stopping.Do(req); err == nil {
		t.Error("a canceled request must fail")
	}
}
