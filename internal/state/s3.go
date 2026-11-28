package state

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/gecko-iac/gecko/internal/core"
)

// S3Backend keeps state in any S3-compatible object store (MinIO, Ceph RGW,
// Garage, SeaweedFS, AWS S3, ...). It speaks the S3 REST API directly, so
// Gecko needs no SDK and no vendor account.
//
// Objects:
//
//	<prefix><stack>.<workspace>.json        the state
//	<prefix><stack>.<workspace>.json.lock   the lock
//
// The lock is created with a conditional write (If-None-Match: *), which the
// store performs atomically: of two runs that ask at once, exactly one gets
// the lock.
type S3Backend struct {
	endpoint     *url.URL
	bucket       string
	prefix       string
	region       string
	accessKey    string
	secretKey    string
	sessionToken string
	pathStyle    bool
	client       *http.Client
	now          func() time.Time
}

// NewS3Backend builds an S3 backend from a store block.
func NewS3Backend(config map[string]interface{}) (*S3Backend, error) {
	str := func(key string) (string, error) {
		raw, ok := config[key]
		if !ok {
			return "", nil
		}
		s, isString := raw.(string)
		if !isString {
			return "", fmt.Errorf(`store "s3": %s must be a string`, key)
		}
		return strings.TrimSpace(s), nil
	}
	var (
		b   = &S3Backend{pathStyle: true, now: time.Now}
		err error
	)
	endpoint, err := str("endpoint")
	if err != nil {
		return nil, err
	}
	if endpoint == "" {
		return nil, errors.New(`store "s3": endpoint is required, for example endpoint: "https://minio.example.internal:9000". ` +
			`Gecko has no default endpoint`)
	}
	if b.endpoint, err = url.Parse(endpoint); err != nil || b.endpoint.Host == "" {
		return nil, fmt.Errorf(`store "s3": endpoint %q is not a valid URL`, endpoint)
	}
	insecure, _ := config["allow_insecure_http"].(bool)
	switch b.endpoint.Scheme {
	case "https":
	case "http":
		if !insecure {
			return nil, fmt.Errorf(`store "s3": %s is plain HTTP, which sends state unencrypted.`+"\n"+
				`  Use https://, or set allow_insecure_http: true for a trusted network`, endpoint)
		}
	default:
		return nil, fmt.Errorf(`store "s3": endpoint %q must be an http(s) URL`, endpoint)
	}
	if b.bucket, err = str("bucket"); err != nil {
		return nil, err
	}
	if b.bucket == "" {
		return nil, errors.New(`store "s3": bucket is required`)
	}
	if b.prefix, err = str("prefix"); err != nil {
		return nil, err
	}
	b.prefix = strings.TrimLeft(b.prefix, "/")
	if b.prefix != "" && !strings.HasSuffix(b.prefix, "/") {
		b.prefix += "/"
	}
	if b.region, err = str("region"); err != nil {
		return nil, err
	}
	if b.region == "" {
		b.region = "us-east-1"
	}
	if b.accessKey, err = str("access_key"); err != nil {
		return nil, err
	}
	if b.secretKey, err = str("secret_key"); err != nil {
		return nil, err
	}
	if b.sessionToken, err = str("session_token"); err != nil {
		return nil, err
	}
	// The conventional variables are honored so existing tooling works.
	if b.accessKey == "" {
		b.accessKey = os.Getenv("AWS_ACCESS_KEY_ID")
	}
	if b.secretKey == "" {
		b.secretKey = os.Getenv("AWS_SECRET_ACCESS_KEY")
	}
	if b.sessionToken == "" && config["access_key"] == nil {
		b.sessionToken = os.Getenv("AWS_SESSION_TOKEN")
	}
	if b.accessKey == "" || b.secretKey == "" {
		return nil, errors.New(`store "s3": access_key and secret_key are required ` +
			`(set them in the store block with secret() or env(), or in AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY)`)
	}
	if raw, ok := config["path_style"]; ok {
		v, isBool := raw.(bool)
		if !isBool {
			return nil, errors.New(`store "s3": path_style must be true or false`)
		}
		b.pathStyle = v
	}
	timeout := 60 * time.Second
	if raw, ok := config["timeout_seconds"]; ok {
		secs, ok := asNumber(raw)
		if !ok || secs <= 0 {
			return nil, errors.New(`store "s3": timeout_seconds must be a positive number`)
		}
		timeout = time.Duration(secs * float64(time.Second))
	}
	b.client = &http.Client{Timeout: timeout}
	return b, nil
}

func (b *S3Backend) describe() string {
	return fmt.Sprintf("s3 (%s, bucket %s, prefix %q)", b.endpoint.Host, b.bucket, b.prefix)
}

func (b *S3Backend) key(stackName, workspace string) string {
	return b.prefix + fileName(stackName, workspace)
}

// objectURL returns the URL of an object ("" addresses the bucket itself).
func (b *S3Backend) objectURL(key string, query url.Values) *url.URL {
	u := *b.endpoint
	base := strings.TrimRight(u.Path, "/")
	if b.pathStyle {
		u.Path = base + "/" + b.bucket
	} else {
		u.Host = b.bucket + "." + u.Host
		u.Path = base
	}
	if key != "" {
		u.Path += "/" + key
	} else if u.Path == "" {
		u.Path = "/"
	}
	u.RawPath = ""
	u.RawQuery = query.Encode()
	return &u
}

// s3Escape percent-encodes as SigV4 requires: everything except unreserved
// characters, and "/" too unless it separates path segments.
func s3Escape(s string, keepSlash bool) string {
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~':
			sb.WriteByte(c)
		case c == '/' && keepSlash:
			sb.WriteByte(c)
		default:
			fmt.Fprintf(&sb, "%%%02X", c)
		}
	}
	return sb.String()
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

// sign adds AWS Signature Version 4 headers to req. Every header already on
// the request is signed along with the ones added here.
func (b *S3Backend) sign(req *http.Request, body []byte) {
	now := b.now().UTC()
	amzDate := now.Format("20060102T150405Z")
	date := now.Format("20060102")
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])

	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	if b.sessionToken != "" {
		req.Header.Set("x-amz-security-token", b.sessionToken)
	}

	headers := map[string]string{"host": req.URL.Host}
	for name, values := range req.Header {
		headers[strings.ToLower(name)] = strings.Join(strings.Fields(strings.Join(values, ",")), " ")
	}
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	sort.Strings(names)
	var canonicalHeaders strings.Builder
	for _, name := range names {
		canonicalHeaders.WriteString(name + ":" + headers[name] + "\n")
	}
	signedHeaders := strings.Join(names, ";")

	query := req.URL.Query()
	keys := make([]string, 0, len(query))
	for k := range query {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var pairs []string
	for _, k := range keys {
		values := query[k]
		sort.Strings(values)
		for _, v := range values {
			pairs = append(pairs, s3Escape(k, false)+"="+s3Escape(v, false))
		}
	}
	canonicalQuery := strings.Join(pairs, "&")
	canonicalURI := s3Escape(req.URL.Path, true)
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	// Send exactly what was signed.
	req.URL.RawPath = canonicalURI
	req.URL.RawQuery = canonicalQuery

	canonicalRequest := strings.Join([]string{
		req.Method, canonicalURI, canonicalQuery, canonicalHeaders.String(), signedHeaders, payloadHash,
	}, "\n")
	scope := date + "/" + b.region + "/s3/aws4_request"
	requestHash := sha256.Sum256([]byte(canonicalRequest))
	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(requestHash[:])

	signingKey := hmacSHA256(hmacSHA256(hmacSHA256(hmacSHA256([]byte("AWS4"+b.secretKey), date), b.region), "s3"), "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(signingKey, stringToSign))
	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s,SignedHeaders=%s,Signature=%s", b.accessKey, scope, signedHeaders, signature))
}

type s3Error struct {
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

func (b *S3Backend) do(ctx context.Context, method, key string, query url.Values, body []byte, headers map[string]string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, b.objectURL(key, query).String(), bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	b.sign(req, body)
	resp, err := b.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return 0, nil, fmt.Errorf("%s %s: %w", method, b.describe(), err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxStateBytes+1))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("%s %s: reading response: %w", method, b.describe(), err)
	}
	if len(data) > maxStateBytes {
		return resp.StatusCode, nil, fmt.Errorf("%s %s: response is larger than %d MiB", method, b.describe(), maxStateBytes>>20)
	}
	return resp.StatusCode, data, nil
}

func (b *S3Backend) statusErr(what string, code int, body []byte) error {
	var e s3Error
	detail := ""
	if xml.Unmarshal(body, &e) == nil && e.Code != "" {
		detail = fmt.Sprintf(": %s (%s)", e.Message, e.Code)
	}
	hint := ""
	switch code {
	case http.StatusForbidden:
		hint = "\n  Check the access key, the secret key, the region, and the machine's clock"
	case http.StatusMovedPermanently, http.StatusTemporaryRedirect:
		hint = "\n  The bucket is in another region or needs a different endpoint; check region and path_style"
	}
	return fmt.Errorf("state store %s could not %s: HTTP %d%s%s", b.describe(), what, code, detail, hint)
}

// Load fetches the state.
func (b *S3Backend) Load(ctx context.Context, stackName, workspace string) (*core.StackState, error) {
	if err := checkNames(stackName, workspace); err != nil {
		return nil, err
	}
	code, body, err := b.do(ctx, http.MethodGet, b.key(stackName, workspace), nil, nil, nil)
	if err != nil {
		return nil, err
	}
	switch {
	case code == http.StatusNotFound:
		// A missing bucket also answers 404; that must not look like an
		// empty state.
		var e s3Error
		if xml.Unmarshal(body, &e) == nil && e.Code == "NoSuchBucket" {
			return nil, b.statusErr("load state", code, body)
		}
		return decodeState(nil, stackName, workspace, "")
	case ok2xx(code):
		return decodeState(body, stackName, workspace, "the state store "+b.describe())
	default:
		return nil, b.statusErr("load state", code, body)
	}
}

// Save uploads the state.
func (b *S3Backend) Save(ctx context.Context, stackName, workspace string, state *core.StackState) error {
	if err := checkNames(stackName, workspace); err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	code, body, err := b.do(ctx, http.MethodPut, b.key(stackName, workspace), nil, data,
		map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return err
	}
	if !ok2xx(code) {
		return b.statusErr("save state", code, body)
	}
	return nil
}

// Delete removes the state.
func (b *S3Backend) Delete(ctx context.Context, stackName, workspace string) error {
	if err := checkNames(stackName, workspace); err != nil {
		return err
	}
	code, body, err := b.do(ctx, http.MethodDelete, b.key(stackName, workspace), nil, nil, nil)
	if err != nil {
		return err
	}
	if !ok2xx(code) && code != http.StatusNotFound {
		return b.statusErr("delete state", code, body)
	}
	return nil
}

// List returns every "<stack>.<workspace>" stored under the prefix.
func (b *S3Backend) List(ctx context.Context) ([]string, error) {
	var names []string
	token := ""
	for {
		query := url.Values{"list-type": {"2"}}
		if b.prefix != "" {
			query.Set("prefix", b.prefix)
		}
		if token != "" {
			query.Set("continuation-token", token)
		}
		code, body, err := b.do(ctx, http.MethodGet, "", query, nil, nil)
		if err != nil {
			return nil, err
		}
		if !ok2xx(code) {
			return nil, b.statusErr("list states", code, body)
		}
		var page struct {
			Contents []struct {
				Key string `xml:"Key"`
			} `xml:"Contents"`
			IsTruncated           bool   `xml:"IsTruncated"`
			NextContinuationToken string `xml:"NextContinuationToken"`
		}
		if err := xml.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("state store %s returned a listing that cannot be read: %w", b.describe(), err)
		}
		for _, obj := range page.Contents {
			name := strings.TrimPrefix(obj.Key, b.prefix)
			if strings.Contains(name, "/") || !strings.HasSuffix(name, ".json") {
				continue
			}
			names = append(names, strings.TrimSuffix(name, ".json"))
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			break
		}
		token = page.NextContinuationToken
	}
	sort.Strings(names)
	return names, nil
}

func (b *S3Backend) lockKey(stackName, workspace string) string {
	return b.key(stackName, workspace) + ".lock"
}

// Lock takes the lock with a conditional write.
func (b *S3Backend) Lock(ctx context.Context, stackName, workspace string) (string, error) {
	if err := checkNames(stackName, workspace); err != nil {
		return "", err
	}
	info, err := newLockInfo()
	if err != nil {
		return "", err
	}
	data, _ := json.Marshal(info)
	code, body, err := b.do(ctx, http.MethodPut, b.lockKey(stackName, workspace), nil, data,
		map[string]string{"Content-Type": "application/json", "If-None-Match": "*"})
	if err != nil {
		return "", err
	}
	switch {
	case ok2xx(code):
		return info.ID, nil
	case code == http.StatusPreconditionFailed || code == http.StatusConflict:
		holder, _ := b.LockHolder(stackName, workspace)
		locked := &ErrLocked{Path: b.describe()}
		if holder != nil {
			locked.Info = *holder
		}
		return "", locked
	case code == http.StatusNotImplemented:
		return "", fmt.Errorf("state store %s does not support conditional writes (If-None-Match), which Gecko needs to lock state safely.\n"+
			"  Upgrade the object store, or keep state with store \"command\" or \"http\" and a lock you control", b.describe())
	default:
		return "", b.statusErr("lock state", code, body)
	}
}

// LockHolder returns who holds the lock, or nil when the state is unlocked.
func (b *S3Backend) LockHolder(stackName, workspace string) (*LockInfo, error) {
	if err := checkNames(stackName, workspace); err != nil {
		return nil, err
	}
	code, body, err := b.do(context.Background(), http.MethodGet, b.lockKey(stackName, workspace), nil, nil, nil)
	if err != nil {
		return nil, err
	}
	if code == http.StatusNotFound {
		return nil, nil
	}
	if !ok2xx(code) {
		return nil, b.statusErr("read the lock", code, body)
	}
	var info LockInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, fmt.Errorf("the lock object in %s is not valid: %w", b.describe(), err)
	}
	return &info, nil
}

// Unlock releases a lock taken with Lock. It refuses to remove a lock that
// belongs to someone else.
func (b *S3Backend) Unlock(ctx context.Context, stackName, workspace, lockID string) error {
	holder, err := b.LockHolder(stackName, workspace)
	if err != nil {
		return err
	}
	if holder == nil {
		return nil
	}
	if holder.ID != lockID {
		return fmt.Errorf("cannot unlock: the lock in %s is held by %s, not by this process", b.describe(), holder.ID)
	}
	return b.deleteLock(ctx, stackName, workspace)
}

// ForceUnlock removes the lock whoever holds it.
func (b *S3Backend) ForceUnlock(stackName, workspace string) (*LockInfo, error) {
	holder, err := b.LockHolder(stackName, workspace)
	if err != nil {
		holder = &LockInfo{} // an unreadable lock still has to be removable
	} else if holder == nil {
		return nil, nil
	}
	if err := b.deleteLock(context.Background(), stackName, workspace); err != nil {
		return nil, err
	}
	return holder, nil
}

func (b *S3Backend) deleteLock(ctx context.Context, stackName, workspace string) error {
	code, body, err := b.do(ctx, http.MethodDelete, b.lockKey(stackName, workspace), nil, nil, nil)
	if err != nil {
		return err
	}
	if !ok2xx(code) && code != http.StatusNotFound {
		return b.statusErr("unlock state", code, body)
	}
	return nil
}
