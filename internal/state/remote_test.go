package state

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gecko-iac/gecko/internal/core"
)

// The command backend tests use this test binary as the customer-supplied
// program: with GECKO_TEST_STATE_DIR set, it stores state as files there.
func TestMain(m *testing.M) {
	if dir := os.Getenv("GECKO_TEST_STATE_DIR"); dir != "" {
		os.Exit(stateHelper(dir, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func stateHelper(dir string, args []string) int {
	if len(args) == 0 {
		return 2
	}
	op := args[0]
	file := func(suffix string) string { return filepath.Join(dir, args[1]+"."+args[2]+suffix) }
	switch op {
	case "load":
		data, err := os.ReadFile(file(".json"))
		if os.IsNotExist(err) {
			return 0
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		_, _ = os.Stdout.Write(data)
	case "save":
		data, _ := io.ReadAll(os.Stdin)
		if os.Getenv("GECKO_TEST_STATE_FAIL_SAVE") != "" {
			fmt.Fprintln(os.Stderr, "disk is full")
			return 1
		}
		if err := os.WriteFile(file(".json"), data, 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	case "delete":
		_ = os.Remove(file(".json"))
	case "list":
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".json") {
				fmt.Println(strings.TrimSuffix(e.Name(), ".json"))
			}
		}
	case "lock":
		data, _ := io.ReadAll(os.Stdin)
		f, err := os.OpenFile(file(".lock"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			held, _ := os.ReadFile(file(".lock"))
			_, _ = os.Stdout.Write(held)
			fmt.Fprintln(os.Stderr, "held by the nightly job")
			return CommandExitLocked
		}
		_, _ = f.Write(data)
		_ = f.Close()
	case "unlock":
		var info LockInfo
		data, _ := os.ReadFile(file(".lock"))
		_ = json.Unmarshal(data, &info)
		if info.ID != args[3] {
			fmt.Fprintln(os.Stderr, "not your lock")
			return 1
		}
		_ = os.Remove(file(".lock"))
	case "force-unlock":
		_ = os.Remove(file(".lock"))
	default:
		return 2
	}
	return 0
}

func commandBackend(t *testing.T) (core.StateBackend, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("GECKO_TEST_STATE_DIR", dir)
	b, desc, err := Open(Options{
		Type:       "command",
		Config:     map[string]interface{}{"program": os.Args[0]},
		ProjectDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(desc, "command (") {
		t.Errorf("description = %q", desc)
	}
	return b, dir
}

func sampleState() *core.StackState {
	return &core.StackState{
		FormatVersion: core.StateFormatVersion,
		Lineage:       "lineage-1",
		StackName:     "main",
		Workspace:     "prod",
		Version:       4,
		Resources: map[core.ResourceID]*core.ResourceState{
			"proxmox:vm::web": {ID: "proxmox:vm::web", Type: "proxmox:vm", Name: "web"},
		},
	}
}

// roundTrip exercises the whole backend contract.
func roundTrip(t *testing.T, b core.StateBackend) {
	t.Helper()
	ctx := context.Background()

	empty, err := b.Load(ctx, "main", "prod")
	if err != nil {
		t.Fatalf("load before any save: %v", err)
	}
	if len(empty.Resources) != 0 || empty.Lineage != "" {
		t.Fatalf("state before any save should be empty: %+v", empty)
	}

	id, err := b.Lock(ctx, "main", "prod")
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	var locked *ErrLocked
	if _, err := b.Lock(ctx, "main", "prod"); !errors.As(err, &locked) {
		t.Fatalf("second lock should report ErrLocked, got %v", err)
	}
	if locked.Info.ID != id {
		t.Errorf("ErrLocked should name the holder %s, got %+v", id, locked.Info)
	}
	// Another state is not affected by this lock.
	otherID, err := b.Lock(ctx, "main", "dev")
	if err != nil {
		t.Fatalf("lock of another workspace: %v", err)
	}
	if err := b.Unlock(ctx, "main", "dev", otherID); err != nil {
		t.Fatal(err)
	}

	if err := b.Save(ctx, "main", "prod", sampleState()); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := b.Load(ctx, "main", "prod")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got.Lineage != "lineage-1" || got.Version != 4 || got.Resources["proxmox:vm::web"] == nil {
		t.Fatalf("loaded state differs from saved: %+v", got)
	}

	if err := b.Unlock(ctx, "main", "prod", id); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	id, err = b.Lock(ctx, "main", "prod")
	if err != nil {
		t.Fatalf("lock after unlock: %v", err)
	}
	if err := b.Unlock(ctx, "main", "prod", id); err != nil {
		t.Fatal(err)
	}

	if err := b.Delete(ctx, "main", "prod"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got, err := b.Load(ctx, "main", "prod"); err != nil || len(got.Resources) != 0 {
		t.Fatalf("state after delete: %+v, %v", got, err)
	}
	if _, err := b.Load(ctx, "../etc", "prod"); err == nil {
		t.Error("an unsafe stack name must be rejected before it reaches the store")
	}
}

func TestCommandBackendRoundTrip(t *testing.T) {
	b, _ := commandBackend(t)
	roundTrip(t, b)
}

func TestCommandBackendListsAndForceUnlocks(t *testing.T) {
	b, _ := commandBackend(t)
	ctx := context.Background()
	if err := b.Save(ctx, "main", "prod", sampleState()); err != nil {
		t.Fatal(err)
	}
	if err := b.Save(ctx, "network", "dev", sampleState()); err != nil {
		t.Fatal(err)
	}
	names, err := b.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(names, ",") != "main.prod,network.dev" {
		t.Errorf("list = %v", names)
	}

	if _, err := b.Lock(ctx, "main", "prod"); err != nil {
		t.Fatal(err)
	}
	_, err = b.Lock(ctx, "main", "prod")
	if err == nil || !strings.Contains(err.Error(), "held by the nightly job") {
		t.Errorf("the program's explanation should reach the user, got: %v", err)
	}
	forcer := b.(interface {
		ForceUnlock(string, string) (*LockInfo, error)
	})
	if _, err := forcer.ForceUnlock("main", "prod"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Lock(ctx, "main", "prod"); err != nil {
		t.Errorf("lock after force-unlock: %v", err)
	}
}

func TestCommandBackendReportsFailures(t *testing.T) {
	b, _ := commandBackend(t)
	t.Setenv("GECKO_TEST_STATE_FAIL_SAVE", "1")
	err := b.Save(context.Background(), "main", "prod", sampleState())
	if err == nil || !strings.Contains(err.Error(), "disk is full") {
		t.Errorf("a failed save must be an error carrying the program's stderr, got: %v", err)
	}

	if _, _, err := Open(Options{Type: "command", Config: map[string]interface{}{}}); err == nil {
		t.Error("a command store without a program must be rejected")
	}
	missing, _, err := Open(Options{Type: "command", Config: map[string]interface{}{"program": "./no-such-program"}, ProjectDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := missing.Load(context.Background(), "main", "prod"); err == nil {
		t.Error("a program that cannot be started must fail the load, not look like empty state")
	}
}

// fakeStateServer is a minimal HTTP state service.
type fakeStateServer struct {
	mu     sync.Mutex
	states map[string][]byte
	locks  map[string][]byte
	auth   string
}

func (s *fakeStateServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.auth != "" && r.Header.Get("Authorization") != s.auth {
		http.Error(w, "who are you", http.StatusUnauthorized)
		return
	}
	key := r.URL.Path
	body, _ := io.ReadAll(r.Body)
	switch r.Method {
	case http.MethodGet:
		if data, ok := s.states[key]; ok {
			_, _ = w.Write(data)
			return
		}
		http.NotFound(w, r)
	case http.MethodPut:
		s.states[key] = body
	case http.MethodDelete:
		delete(s.states, key)
	case "LOCK":
		if held, ok := s.locks[key]; ok {
			w.WriteHeader(http.StatusLocked)
			_, _ = w.Write(held)
			return
		}
		s.locks[key] = body
	case "UNLOCK":
		delete(s.locks, key)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func httpBackend(t *testing.T, extra map[string]interface{}) (core.StateBackend, *fakeStateServer) {
	t.Helper()
	fake := &fakeStateServer{states: map[string][]byte{}, locks: map[string][]byte{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	config := map[string]interface{}{
		"address":             srv.URL + "/state/{project}/{stack}/{workspace}",
		"lock_address":        srv.URL + "/state/{project}/{stack}/{workspace}",
		"allow_insecure_http": true,
	}
	for k, v := range extra {
		config[k] = v
	}
	b, _, err := Open(Options{Type: "http", Config: config, Project: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	return b, fake
}

func TestHTTPBackendRoundTrip(t *testing.T) {
	b, fake := httpBackend(t, nil)
	roundTrip(t, b)

	if err := b.Save(context.Background(), "main", "prod", sampleState()); err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.states["/state/acme/main/prod"]; !ok {
		t.Errorf("state should be stored per project, stack and workspace; server has %v", keys(fake.states))
	}
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestHTTPBackendSendsCredentialsAndReportsRefusal(t *testing.T) {
	b, fake := httpBackend(t, map[string]interface{}{
		"headers": map[string]interface{}{"Authorization": "Bearer t0ken"},
	})
	fake.auth = "Bearer t0ken"
	if err := b.Save(context.Background(), "main", "prod", sampleState()); err != nil {
		t.Fatalf("save with the right token: %v", err)
	}

	fake.auth = "Bearer other"
	_, err := b.Load(context.Background(), "main", "prod")
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Errorf("a refused load must be an error, never empty state; got %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "t0ken") {
		t.Errorf("error leaks the credential: %v", err)
	}
}

func TestHTTPBackendConfigIsChecked(t *testing.T) {
	cases := []struct {
		name   string
		config map[string]interface{}
		want   string
	}{
		{"no address", map[string]interface{}{}, "address is required"},
		{"shared address", map[string]interface{}{"address": "https://s.example/state", "lock_address": "https://s.example/lock"}, "{stack} and {workspace}"},
		{"no locking", map[string]interface{}{"address": "https://s.example/{stack}/{workspace}"}, "lock_address is required"},
		{"plain http", map[string]interface{}{"address": "http://s.example/{stack}/{workspace}", "locking": false}, "plain HTTP"},
	}
	for _, c := range cases {
		_, _, err := Open(Options{Type: "http", Config: c.config})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want error containing %q, got %v", c.name, c.want, err)
		}
	}
	if _, _, err := Open(Options{Type: "http", Config: map[string]interface{}{
		"address": "https://s.example/{stack}/{workspace}", "locking": false,
	}}); err != nil {
		t.Errorf("locking: false should be accepted when chosen explicitly: %v", err)
	}
}

func TestStoreCanBeChosenFromTheEnvironment(t *testing.T) {
	project := t.TempDir()
	elsewhere := t.TempDir()

	t.Setenv("GECKO_STORE_PATH", elsewhere)
	_, desc, err := Open(Options{ProjectDir: project})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(desc, elsewhere) {
		t.Errorf("GECKO_STORE_PATH should move local state, got %s", desc)
	}

	// Choosing another backend drops the block's fields, which were written
	// for the block's backend.
	t.Setenv("GECKO_STORE_PATH", "")
	t.Setenv("GECKO_STORE_TYPE", "command")
	t.Setenv("GECKO_STORE_PROGRAM", os.Args[0])
	_, desc, err = Open(Options{Type: "local", Config: map[string]interface{}{"path": "/somewhere"}, ProjectDir: project})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(desc, "command (") {
		t.Errorf("GECKO_STORE_TYPE should select the backend, got %s", desc)
	}

	t.Setenv("GECKO_STORE_TYPE", "carrier-pigeon")
	if _, _, err := Open(Options{ProjectDir: project}); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Errorf("an unknown backend must be an error, got %v", err)
	}
}
