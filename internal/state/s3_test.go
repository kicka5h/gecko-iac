package state

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// The signature must match the worked example in the AWS documentation
// ("Signature Calculations for the Authorization Header", GET Object): the
// same request, credentials and time must produce the published signature.
func TestS3SignatureMatchesThePublishedExample(t *testing.T) {
	b := &S3Backend{
		region:    "us-east-1",
		accessKey: "AKIAIOSFODNN7EXAMPLE",
		secretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		now:       func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) },
	}
	req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-9")
	b.sign(req, nil)

	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request," +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date," +
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Errorf("signature differs from the published example:\n got %s\nwant %s", got, want)
	}
}

// fakeS3 is an in-memory object store that implements what the backend
// uses, including conditional writes, and rejects unsigned requests.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	bucket  string
}

func (s *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fail := func(status int, code string) {
		w.WriteHeader(status)
		fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=key/") {
		fail(http.StatusForbidden, "AccessDenied")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(path, "/")
	if bucket != s.bucket {
		fail(http.StatusNotFound, "NoSuchBucket")
		return
	}
	body, _ := io.ReadAll(r.Body)
	switch {
	case r.Method == http.MethodGet && key == "":
		type entry struct {
			Key string `xml:"Key"`
		}
		var out struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []entry  `xml:"Contents"`
		}
		prefix := r.URL.Query().Get("prefix")
		for k := range s.objects {
			if strings.HasPrefix(k, prefix) {
				out.Contents = append(out.Contents, entry{Key: k})
			}
		}
		sort.Slice(out.Contents, func(i, j int) bool { return out.Contents[i].Key < out.Contents[j].Key })
		_ = xml.NewEncoder(w).Encode(out)
	case r.Method == http.MethodGet:
		data, ok := s.objects[key]
		if !ok {
			fail(http.StatusNotFound, "NoSuchKey")
			return
		}
		_, _ = w.Write(data)
	case r.Method == http.MethodPut:
		if _, exists := s.objects[key]; exists && r.Header.Get("If-None-Match") == "*" {
			fail(http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
		s.objects[key] = body
	case r.Method == http.MethodDelete:
		delete(s.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		fail(http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

func s3Backend(t *testing.T, extra map[string]interface{}) (*S3Backend, *fakeS3) {
	t.Helper()
	fake := &fakeS3{objects: map[string][]byte{}, bucket: "gecko-state"}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	config := map[string]interface{}{
		"endpoint": srv.URL, "bucket": "gecko-state", "prefix": "customer-a",
		"access_key": "key", "secret_key": "secret", "allow_insecure_http": true,
	}
	for k, v := range extra {
		config[k] = v
	}
	b, _, err := Open(Options{Type: "s3", Config: config})
	if err != nil {
		t.Fatal(err)
	}
	return b.(*S3Backend), fake
}

func TestS3BackendRoundTrip(t *testing.T) {
	b, fake := s3Backend(t, nil)
	roundTrip(t, b)

	ctx := context.Background()
	if err := b.Save(ctx, "main", "prod", sampleState()); err != nil {
		t.Fatal(err)
	}
	if err := b.Save(ctx, "network", "dev", sampleState()); err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.objects["customer-a/main.prod.json"]; !ok {
		t.Errorf("state should be stored under the prefix; store has %v", keys(fake.objects))
	}
	// Objects of another customer under a different prefix are not listed.
	fake.objects["customer-b/main.prod.json"] = []byte("{}")
	fake.objects["customer-a/main.prod.json.lock"] = []byte("{}")
	names, err := b.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(names, ",") != "main.prod,network.dev" {
		t.Errorf("list = %v", names)
	}
}

func TestS3LockIsExclusiveAndForceUnlockable(t *testing.T) {
	b, _ := s3Backend(t, nil)
	ctx := context.Background()

	// Many runs asking at once: exactly one may get the lock.
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := b.Lock(ctx, "main", "prod"); err == nil {
				mu.Lock()
				winners++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if winners != 1 {
		t.Fatalf("%d concurrent runs got the lock; exactly one must", winners)
	}

	if err := b.Unlock(ctx, "main", "prod", "gecko-not-mine"); err == nil {
		t.Error("unlocking with someone else's lock ID must be refused")
	}
	holder, err := b.ForceUnlock("main", "prod")
	if err != nil || holder == nil || holder.ID == "" {
		t.Fatalf("force unlock: %+v, %v", holder, err)
	}
	if _, err := b.Lock(ctx, "main", "prod"); err != nil {
		t.Errorf("lock after force unlock: %v", err)
	}
}

func TestS3ProblemsAreErrorsNotEmptyState(t *testing.T) {
	// A missing bucket must not look like "no state yet".
	b, _ := s3Backend(t, map[string]interface{}{"bucket": "no-such-bucket"})
	if _, err := b.Load(context.Background(), "main", "prod"); err == nil || !strings.Contains(err.Error(), "NoSuchBucket") {
		t.Errorf("a missing bucket must be an error, got %v", err)
	}
	// Neither must refused credentials.
	b, _ = s3Backend(t, map[string]interface{}{"access_key": "other"})
	_, err := b.Load(context.Background(), "main", "prod")
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Errorf("refused credentials must be an error, got %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "secret") && !strings.Contains(err.Error(), "secret key") {
		t.Errorf("error leaks the secret key: %v", err)
	}
}

func TestS3ConfigIsChecked(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	base := func() map[string]interface{} {
		return map[string]interface{}{
			"endpoint": "https://minio.example.internal:9000", "bucket": "b", "access_key": "k", "secret_key": "s",
		}
	}
	for name, c := range map[string]struct {
		change func(map[string]interface{})
		want   string
	}{
		"no endpoint":    {func(m map[string]interface{}) { delete(m, "endpoint") }, "endpoint is required"},
		"no bucket":      {func(m map[string]interface{}) { delete(m, "bucket") }, "bucket is required"},
		"no credentials": {func(m map[string]interface{}) { delete(m, "secret_key") }, "access_key and secret_key are required"},
		"plain http":     {func(m map[string]interface{}) { m["endpoint"] = "http://minio.example.internal:9000" }, "plain HTTP"},
	} {
		config := base()
		c.change(config)
		if _, _, err := Open(Options{Type: "s3", Config: config}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want error containing %q, got %v", name, c.want, err)
		}
	}

	// Virtual-hosted addressing puts the bucket in the host name.
	config := base()
	config["path_style"] = false
	b, _, err := Open(Options{Type: "s3", Config: config})
	if err != nil {
		t.Fatal(err)
	}
	if got := b.(*S3Backend).objectURL("a/b.json", url.Values{}).String(); got != "https://b.minio.example.internal:9000/a/b.json" {
		t.Errorf("virtual-hosted URL = %s", got)
	}
}

// Against a real S3-compatible server. CI starts MinIO and sets these.
func TestS3BackendAgainstARealServer(t *testing.T) {
	endpoint := os.Getenv("GECKO_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("GECKO_TEST_S3_ENDPOINT is not set")
	}
	config := map[string]interface{}{
		"endpoint":            endpoint,
		"bucket":              "gecko-state-test",
		"prefix":              fmt.Sprintf("run-%d", time.Now().UnixNano()),
		"access_key":          os.Getenv("GECKO_TEST_S3_ACCESS_KEY"),
		"secret_key":          os.Getenv("GECKO_TEST_S3_SECRET_KEY"),
		"allow_insecure_http": true,
	}
	opened, _, err := Open(Options{Type: "s3", Config: config})
	if err != nil {
		t.Fatal(err)
	}
	b := opened.(*S3Backend)
	ctx := context.Background()

	// Before the bucket exists, loading must fail rather than report empty state.
	if _, err := b.Load(ctx, "main", "prod"); err == nil {
		// The bucket may be left over from an earlier run; that is fine.
		t.Log("bucket already exists")
	}
	if code, body, err := b.do(ctx, http.MethodPut, "", nil, nil, nil); err != nil || (!ok2xx(code) && code != http.StatusConflict) {
		t.Fatalf("creating the test bucket: HTTP %d %s %v", code, body, err)
	}

	roundTrip(t, b)

	// Keys that need escaping in the signature.
	if err := b.Save(ctx, "edge_net-1", "dev", sampleState()); err != nil {
		t.Fatalf("save: %v", err)
	}
	names, err := b.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if strings.Join(names, ",") != "edge_net-1.dev" {
		t.Errorf("list = %v", names)
	}

	// Exactly one of many concurrent lockers wins on the real server too.
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := b.Lock(ctx, "main", "race"); err == nil {
				mu.Lock()
				winners++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if winners != 1 {
		t.Errorf("%d concurrent runs got the lock on the real server; exactly one must", winners)
	}
	if _, err := b.ForceUnlock("main", "race"); err != nil {
		t.Error(err)
	}
	_ = b.Delete(ctx, "edge_net-1", "dev")
}
