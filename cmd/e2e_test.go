package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gecko-iac/gecko/internal/core"
	"github.com/gecko-iac/gecko/internal/ui"
)

// With GECKO_TEST_STATE_DIR set, this test binary acts as the customer's
// state program for the command backend.
func TestMain(m *testing.M) {
	if dir := os.Getenv("GECKO_TEST_STATE_DIR"); dir != "" && len(os.Args) > 1 && isStateOp(os.Args[1]) {
		os.Exit(testStateProgram(dir, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func isStateOp(op string) bool {
	switch op {
	case "load", "save", "delete", "list", "lock", "unlock", "force-unlock":
		return true
	}
	return false
}

func testStateProgram(dir string, args []string) int {
	logf, _ := os.OpenFile(filepath.Join(dir, "ops.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if logf != nil {
		fmt.Fprintln(logf, strings.Join(args, " "))
		_ = logf.Close()
	}
	file := func(suffix string) string { return filepath.Join(dir, args[1]+"."+args[2]+suffix) }
	switch args[0] {
	case "load":
		data, err := os.ReadFile(file(".json"))
		if err == nil {
			_, _ = os.Stdout.Write(data)
		}
	case "save":
		data, _ := io.ReadAll(os.Stdin)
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
		f, err := os.OpenFile(file(".lock"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return 3
		}
		_ = f.Close()
	case "unlock", "force-unlock":
		_ = os.Remove(file(".lock"))
	}
	return 0
}

// memProvider is an in-memory provider for end-to-end tests.
type memProvider struct {
	mu        sync.Mutex
	resources map[string]core.Inputs
}

func (p *memProvider) Name() string                        { return "fake" }
func (p *memProvider) Version() string                     { return "test" }
func (p *memProvider) SupportedTypes() []core.ResourceType { return []core.ResourceType{"fake:thing"} }
func (p *memProvider) Configure(context.Context, map[string]interface{}) error {
	return nil
}
func (p *memProvider) Validate(context.Context, core.ResourceArgs) error { return nil }

func (p *memProvider) Create(_ context.Context, a core.ResourceArgs) (*core.ResourceState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resources[a.Name] = a.Inputs
	return &core.ResourceState{
		ID: core.ResourceID(fmt.Sprintf("%s::%s", a.Type, a.Name)), Type: a.Type, Name: a.Name,
		Status: core.StatusRunning, Inputs: a.Inputs, Outputs: core.Outputs{"id": "ext-" + a.Name},
		CreatedAt: time.Now(), UpdatedAt: time.Now(), ProviderID: "fake", ExternalID: a.Name,
	}, nil
}

func (p *memProvider) Read(_ context.Context, id core.ResourceID, externalID string) (*core.ResourceState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	in, ok := p.resources[externalID]
	if !ok {
		return nil, nil
	}
	return &core.ResourceState{ID: id, Inputs: in, ExternalID: externalID, Status: core.StatusRunning, ProviderID: "fake"}, nil
}

func (p *memProvider) Update(_ context.Context, cur *core.ResourceState, a core.ResourceArgs) (*core.ResourceState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resources[cur.ExternalID] = a.Inputs
	u := *cur
	u.Inputs = a.Inputs
	u.UpdatedAt = time.Now()
	return &u, nil
}

func (p *memProvider) Delete(_ context.Context, s *core.ResourceState) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.resources, s.ExternalID)
	return nil
}

func (p *memProvider) Import(ctx context.Context, _ core.ResourceType, externalID string) (*core.ResourceState, error) {
	return p.Read(ctx, "", externalID)
}

func (p *memProvider) Diff(_ context.Context, cur *core.ResourceState, a core.ResourceArgs) (*core.Diff, error) {
	id := core.ResourceID(fmt.Sprintf("%s::%s", a.Type, a.Name))
	if cur == nil {
		return &core.Diff{ResourceID: id, Kind: core.ChangeAdd}, nil
	}
	var changes []core.FieldChange
	for k, v := range a.Inputs {
		if old, ok := cur.Inputs[k]; !ok || fmt.Sprint(old) != fmt.Sprint(v) {
			changes = append(changes, core.FieldChange{Field: k, Kind: core.ChangeUpdate, OldValue: old, NewValue: v})
		}
	}
	kind := core.ChangeNoOp
	if len(changes) > 0 {
		kind = core.ChangeUpdate
	}
	return &core.Diff{ResourceID: id, Kind: kind, Changes: changes}, nil
}

func (p *memProvider) names() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.resources))
	for name := range p.resources {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// runGecko runs one CLI command in-process and returns what it printed.
func runGecko(t *testing.T, args ...string) (string, error) {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "out-*")
	if err != nil {
		t.Fatal(err)
	}
	oldArgs, oldStdout, oldStderr := os.Args, os.Stdout, os.Stderr
	os.Args = append([]string{"gecko"}, args...)
	os.Stdout, os.Stderr = out, out
	ui.SetOutput(out)
	runErr := Execute()
	os.Args, os.Stdout, os.Stderr = oldArgs, oldStdout, oldStderr
	ui.SetOutput(oldStdout)

	_ = out.Close()
	data, _ := os.ReadFile(out.Name())
	return string(data), runErr
}

func mustGecko(t *testing.T, args ...string) string {
	t.Helper()
	out, err := runGecko(t, args...)
	if err != nil {
		t.Fatalf("gecko %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// Gecko needs nothing but Scute files and a place to keep state. This runs
// the whole lifecycle with no home directory, no project marker, no
// gecko.json, and state held by a customer-supplied program.
func TestLifecycleNeedsOnlyScuteFilesAndAStateStore(t *testing.T) {
	provider := &memProvider{resources: map[string]core.Inputs{}}
	providerFactories["fake"] = func(map[string]interface{}) core.Provider { return provider }
	t.Cleanup(func() { delete(providerFactories, "fake") })

	stateDir := t.TempDir()
	t.Setenv("GECKO_TEST_STATE_DIR", stateDir)
	// No home directory and no user cache or config directory.
	for _, name := range []string{"HOME", "USERPROFILE", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "LocalAppData", "AppData"} {
		t.Setenv(name, "")
	}
	t.Setenv("NO_COLOR", "1")

	project := t.TempDir()
	scute := fmt.Sprintf(`territory "site"
end

store "command"
  program: %q
end

habitat "fake"
end

spawn "fake:thing" as "db"
  size: 1
end

spawn "fake:thing" as "web"
  needs: @db
  size: 2
end
`, os.Args[0])
	if err := os.WriteFile(filepath.Join(project, "main.scute"), []byte(scute), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)

	mustGecko(t, "check")
	if got := provider.names(); len(got) != 0 {
		t.Fatalf("check must not create anything, provider has %v", got)
	}

	plan := mustGecko(t, "crawl")
	if !strings.Contains(plan, "db") || !strings.Contains(plan, "web") {
		t.Errorf("plan should list both resources:\n%s", plan)
	}
	if got := provider.names(); len(got) != 0 {
		t.Fatalf("crawl must not create anything, provider has %v", got)
	}

	mustGecko(t, "grip", "--auto-approve")
	if got := strings.Join(provider.names(), ","); got != "db,web" {
		t.Fatalf("after grip the provider has %q, want db,web", got)
	}

	// State went to the customer's program and nowhere else.
	raw, err := os.ReadFile(filepath.Join(stateDir, "main.dev.json"))
	if err != nil {
		t.Fatalf("state was not handed to the state program: %v", err)
	}
	var st core.StackState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Resources) != 2 || st.Lineage == "" || st.FormatVersion != core.StateFormatVersion {
		t.Errorf("stored state is incomplete: %d resources, lineage %q, format %d", len(st.Resources), st.Lineage, st.FormatVersion)
	}
	if _, err := os.Stat(filepath.Join(project, ".gecko", "state")); err == nil {
		t.Error("state was also written inside the project although the store is a command")
	}
	if _, err := os.Stat(filepath.Join(stateDir, "main.dev.lock")); err == nil {
		t.Error("the state lock was not released after grip")
	}
	ops, _ := os.ReadFile(filepath.Join(stateDir, "ops.log"))
	if !strings.Contains(string(ops), "lock main dev") || !strings.Contains(string(ops), "unlock main dev") {
		t.Errorf("grip should lock and unlock through the state program; it ran:\n%s", ops)
	}

	// A second apply finds nothing to do.
	again := mustGecko(t, "grip", "--auto-approve")
	if got := strings.Join(provider.names(), ","); got != "db,web" {
		t.Errorf("second grip changed the provider: %q\n%s", got, again)
	}

	list := mustGecko(t, "clutch", "list")
	if !strings.Contains(list, "main") || !strings.Contains(list, "dev") {
		t.Errorf("clutch list should show the state held by the program:\n%s", list)
	}

	mustGecko(t, "molt", "--auto-approve")
	if got := provider.names(); len(got) != 0 {
		t.Errorf("after molt the provider still has %v", got)
	}
	raw, err = os.ReadFile(filepath.Join(stateDir, "main.dev.json"))
	if err == nil {
		st = core.StackState{}
		if json.Unmarshal(raw, &st) == nil && len(st.Resources) != 0 {
			t.Errorf("after molt the state still lists %d resources", len(st.Resources))
		}
	}
}
