package state

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gecko-iac/gecko/internal/core"
)

// maxStateBytes bounds a state document read from an HTTP store.
const maxStateBytes = 256 << 20

// HTTPBackend keeps state behind any HTTP service:
//
//	GET    <address>          200 with the state, or 404/204 when there is none
//	PUT    <address>          body is the state (update_method changes the verb)
//	DELETE <address>
//	LOCK   <lock_address>     body is lock info JSON; 409 or 423 when already locked
//	UNLOCK <unlock_address>   body is lock info JSON
//
// {stack}, {workspace} and {project} in an address are replaced per request.
// The lock verbs are configurable so services that use POST and DELETE work
// too.
type HTTPBackend struct {
	address       string
	lockAddress   string
	unlockAddress string
	listAddress   string
	updateMethod  string
	lockMethod    string
	unlockMethod  string
	headers       map[string]string
	username      string
	password      string
	project       string
	client        *http.Client
}

// NewHTTPBackend builds an HTTP backend from a store block.
func NewHTTPBackend(config map[string]interface{}, project string) (*HTTPBackend, error) {
	str := func(key, def string) (string, error) {
		raw, ok := config[key]
		if !ok {
			return def, nil
		}
		s, isString := raw.(string)
		if !isString {
			return "", fmt.Errorf(`store "http": %s must be a string`, key)
		}
		return s, nil
	}
	b := &HTTPBackend{headers: map[string]string{}, project: project}
	var err error
	if b.address, err = str("address", ""); err != nil {
		return nil, err
	}
	if b.address == "" {
		return nil, errors.New(`store "http": address is required, for example address: "https://state.example.internal/{stack}/{workspace}"`)
	}
	if !strings.Contains(b.address, "{stack}") || !strings.Contains(b.address, "{workspace}") {
		return nil, errors.New(`store "http": address must contain {stack} and {workspace}, ` +
			`otherwise every stack and workspace would overwrite the same state`)
	}
	if b.lockAddress, err = str("lock_address", ""); err != nil {
		return nil, err
	}
	if b.unlockAddress, err = str("unlock_address", b.lockAddress); err != nil {
		return nil, err
	}
	if b.listAddress, err = str("list_address", ""); err != nil {
		return nil, err
	}
	if b.updateMethod, err = str("update_method", http.MethodPut); err != nil {
		return nil, err
	}
	if b.lockMethod, err = str("lock_method", "LOCK"); err != nil {
		return nil, err
	}
	if b.unlockMethod, err = str("unlock_method", "UNLOCK"); err != nil {
		return nil, err
	}
	if b.username, err = str("username", ""); err != nil {
		return nil, err
	}
	if b.password, err = str("password", ""); err != nil {
		return nil, err
	}

	if b.lockAddress == "" {
		locking, set := config["locking"].(bool)
		if !set || locking {
			return nil, errors.New(`store "http": lock_address is required so two runs cannot write state at once.` + "\n" +
				`  If the service cannot lock and you accept that risk, set locking: false`)
		}
	}

	insecure, _ := config["allow_insecure_http"].(bool)
	for _, addr := range []string{b.address, b.lockAddress, b.unlockAddress, b.listAddress} {
		if addr == "" {
			continue
		}
		u, perr := url.Parse(addr)
		if perr != nil || u.Host == "" {
			return nil, fmt.Errorf(`store "http": %q is not a valid URL`, addr)
		}
		switch u.Scheme {
		case "https":
		case "http":
			if !insecure {
				return nil, fmt.Errorf(`store "http": %s is plain HTTP, which sends state and credentials unencrypted.`+"\n"+
					`  Use https://, or set allow_insecure_http: true for a trusted network`, addr)
			}
		default:
			return nil, fmt.Errorf(`store "http": %q must be an http(s) URL`, addr)
		}
	}

	if raw, ok := config["headers"]; ok {
		m, isMap := raw.(map[string]interface{})
		if !isMap {
			return nil, errors.New(`store "http": headers must be a map of header name to value`)
		}
		for k, v := range m {
			s, isString := v.(string)
			if !isString {
				return nil, fmt.Errorf(`store "http": header %s must be a string`, k)
			}
			b.headers[k] = s
		}
	}

	timeout := 60 * time.Second
	if raw, ok := config["timeout_seconds"]; ok {
		secs, ok := asNumber(raw)
		if !ok || secs <= 0 {
			return nil, errors.New(`store "http": timeout_seconds must be a positive number`)
		}
		timeout = time.Duration(secs * float64(time.Second))
	}
	b.client = &http.Client{Timeout: timeout}
	return b, nil
}

func (b *HTTPBackend) describe() string {
	u, err := url.Parse(b.address)
	if err != nil {
		return "http"
	}
	u.User = nil
	u.RawQuery = ""
	return "http (" + u.String() + ")"
}

func (b *HTTPBackend) expand(addr, stackName, workspace string) string {
	r := strings.NewReplacer(
		"{stack}", url.PathEscape(stackName),
		"{workspace}", url.PathEscape(workspace),
		"{project}", url.PathEscape(b.project),
	)
	return r.Replace(addr)
}

func (b *HTTPBackend) do(ctx context.Context, method, addr string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, addr, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range b.headers {
		req.Header.Set(k, v)
	}
	if b.username != "" || b.password != "" {
		req.SetBasicAuth(b.username, b.password)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		// url.Error includes the URL, which may embed credentials in a query.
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

func (b *HTTPBackend) statusErr(what string, code int, body []byte) error {
	detail := strings.TrimSpace(string(body))
	if len(detail) > 300 {
		detail = detail[:300] + "..."
	}
	if detail != "" {
		detail = ": " + detail
	}
	return fmt.Errorf("state store %s could not %s: HTTP %d%s", b.describe(), what, code, detail)
}

func ok2xx(code int) bool { return code >= 200 && code < 300 }

// Load fetches the state.
func (b *HTTPBackend) Load(ctx context.Context, stackName, workspace string) (*core.StackState, error) {
	if err := checkNames(stackName, workspace); err != nil {
		return nil, err
	}
	code, body, err := b.do(ctx, http.MethodGet, b.expand(b.address, stackName, workspace), nil)
	if err != nil {
		return nil, err
	}
	switch {
	case code == http.StatusNotFound || code == http.StatusNoContent:
		return decodeState(nil, stackName, workspace, "")
	case ok2xx(code):
		return decodeState(body, stackName, workspace, "the state store "+b.describe())
	default:
		return nil, b.statusErr("load state", code, body)
	}
}

// Save uploads the state.
func (b *HTTPBackend) Save(ctx context.Context, stackName, workspace string, state *core.StackState) error {
	if err := checkNames(stackName, workspace); err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	code, body, err := b.do(ctx, b.updateMethod, b.expand(b.address, stackName, workspace), data)
	if err != nil {
		return err
	}
	if !ok2xx(code) {
		return b.statusErr("save state", code, body)
	}
	return nil
}

// Delete removes the state.
func (b *HTTPBackend) Delete(ctx context.Context, stackName, workspace string) error {
	if err := checkNames(stackName, workspace); err != nil {
		return err
	}
	code, body, err := b.do(ctx, http.MethodDelete, b.expand(b.address, stackName, workspace), nil)
	if err != nil {
		return err
	}
	if !ok2xx(code) && code != http.StatusNotFound {
		return b.statusErr("delete state", code, body)
	}
	return nil
}

// List returns the states the service reports at list_address, which must
// answer with a JSON array of "<stack>.<workspace>" strings.
func (b *HTTPBackend) List(ctx context.Context) ([]string, error) {
	if b.listAddress == "" {
		return nil, errors.New(`this http state store cannot list states; set list_address in the store block if the service supports it`)
	}
	code, body, err := b.do(ctx, http.MethodGet, b.expand(b.listAddress, "", ""), nil)
	if err != nil {
		return nil, err
	}
	if !ok2xx(code) {
		return nil, b.statusErr("list states", code, body)
	}
	var names []string
	if err := json.Unmarshal(body, &names); err != nil {
		return nil, fmt.Errorf("list_address must return a JSON array of \"<stack>.<workspace>\" strings: %w", err)
	}
	return names, nil
}

// Lock takes the lock, when the store is configured with one.
func (b *HTTPBackend) Lock(ctx context.Context, stackName, workspace string) (string, error) {
	if err := checkNames(stackName, workspace); err != nil {
		return "", err
	}
	info, err := newLockInfo()
	if err != nil {
		return "", err
	}
	if b.lockAddress == "" {
		return info.ID, nil // locking: false was set explicitly
	}
	data, _ := json.Marshal(info)
	code, body, err := b.do(ctx, b.lockMethod, b.expand(b.lockAddress, stackName, workspace), data)
	if err != nil {
		return "", err
	}
	switch {
	case ok2xx(code):
		return info.ID, nil
	case code == http.StatusConflict || code == http.StatusLocked:
		var holder LockInfo
		_ = json.Unmarshal(body, &holder)
		return "", &ErrLocked{Path: b.describe(), Info: holder}
	default:
		return "", b.statusErr("lock state", code, body)
	}
}

// Unlock releases the lock.
func (b *HTTPBackend) Unlock(ctx context.Context, stackName, workspace, lockID string) error {
	if err := checkNames(stackName, workspace); err != nil {
		return err
	}
	if b.unlockAddress == "" {
		return nil
	}
	data, _ := json.Marshal(LockInfo{ID: lockID})
	code, body, err := b.do(ctx, b.unlockMethod, b.expand(b.unlockAddress, stackName, workspace), data)
	if err != nil {
		return err
	}
	if !ok2xx(code) && code != http.StatusNotFound {
		return b.statusErr("unlock state", code, body)
	}
	return nil
}

// LockHolder is not part of the HTTP protocol.
func (b *HTTPBackend) LockHolder(string, string) (*LockInfo, error) {
	return nil, ErrHolderUnknown
}

// ForceUnlock sends an unlock with no lock ID and the X-Gecko-Force header,
// asking the service to release the lock whoever holds it.
func (b *HTTPBackend) ForceUnlock(stackName, workspace string) (*LockInfo, error) {
	if err := checkNames(stackName, workspace); err != nil {
		return nil, err
	}
	if b.unlockAddress == "" {
		return nil, nil
	}
	forced := *b
	forced.headers = map[string]string{"X-Gecko-Force": "true"}
	for k, v := range b.headers {
		forced.headers[k] = v
	}
	code, body, err := forced.do(context.Background(), b.unlockMethod, b.expand(b.unlockAddress, stackName, workspace), []byte("{}"))
	if err != nil {
		return nil, err
	}
	if !ok2xx(code) && code != http.StatusNotFound {
		return nil, b.statusErr("force-unlock state", code, body)
	}
	return &LockInfo{}, nil
}
