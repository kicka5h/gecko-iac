package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gecko-iac/gecko/internal/core"
)

// newFakeProject registers the in-memory provider, creates a project that
// uses it in a temp directory, and makes that the working directory.
func newFakeProject(t *testing.T, scute string) (*memProvider, string) {
	t.Helper()
	provider := &memProvider{resources: map[string]core.Inputs{}}
	providerFactories["fake"] = func(map[string]interface{}) core.Provider { return provider }
	t.Cleanup(func() { delete(providerFactories, "fake") })

	t.Setenv("NO_COLOR", "1")
	t.Setenv("GECKO_SECRETS_PASSPHRASE", "test-passphrase")
	t.Setenv("GECKO_IGNORE_LEGACY_STATE", "1")
	t.Setenv("GECKO_TEST_STATE_DIR", "")

	project := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, ".gecko"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "main.scute"), []byte(scute), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)
	return provider, project
}

const twoThings = `territory "site"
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
`

func TestPlanAsJSONIsOnlyJSON(t *testing.T) {
	newFakeProject(t, twoThings)

	// stdout must be a single JSON document; everything else goes to stderr.
	stdout, err := os.CreateTemp(t.TempDir(), "stdout-*")
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = stdout
	oldArgs := os.Args
	os.Args = []string{"gecko", "crawl", "--json"}
	runErr := Execute()
	os.Stdout, os.Args = old, oldArgs
	_ = stdout.Close()
	if runErr != nil {
		t.Fatal(runErr)
	}
	data, _ := os.ReadFile(stdout.Name())
	var plan map[string]interface{}
	if err := json.Unmarshal(data, &plan); err != nil {
		t.Fatalf("crawl --json wrote something that is not JSON: %v\n%s", err, data)
	}
}

func TestSecretsCommandsAndSecretsStayOutOfState(t *testing.T) {
	provider, project := newFakeProject(t, `territory "site"
end

habitat "fake"
end

spawn "fake:thing" as "db"
  password: secret("db.password")
end
`)

	mustGecko(t, "hide", "set", "db.password", "--value", "hunter2")
	if out := mustGecko(t, "hide", "list"); !strings.Contains(out, "db.password") || strings.Contains(out, "hunter2") {
		t.Errorf("hide list must show keys and never values:\n%s", out)
	}
	if out := mustGecko(t, "hide", "get", "db.password"); !strings.Contains(out, "hunter2") {
		t.Errorf("hide get did not return the value:\n%s", out)
	}
	stored, err := os.ReadFile(filepath.Join(project, ".gecko", "secrets.gecko"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stored), "hunter2") {
		t.Error("the secret is stored in plain text")
	}

	mustGecko(t, "grip", "--auto-approve")
	if got := fmt.Sprint(provider.resources["db"]["password"]); got != "hunter2" {
		t.Errorf("the provider should receive the real secret, got %q", got)
	}
	state, err := os.ReadFile(filepath.Join(project, ".gecko", "state", "main.dev.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(state), "hunter2") {
		t.Error("the secret value was written to the state file")
	}

	// A wrong passphrase must fail, not apply with an empty secret.
	t.Setenv("GECKO_SECRETS_PASSPHRASE", "wrong")
	if _, err := runGecko(t, "hide", "get", "db.password"); err == nil {
		t.Error("a wrong passphrase must be an error")
	}
	t.Setenv("GECKO_SECRETS_PASSPHRASE", "test-passphrase")

	mustGecko(t, "hide", "delete", "db.password", "--yes")
	if out := mustGecko(t, "hide", "list"); strings.Contains(out, "db.password") {
		t.Errorf("deleted secret is still listed:\n%s", out)
	}
}

func TestStateCommands(t *testing.T) {
	provider, project := newFakeProject(t, twoThings)
	mustGecko(t, "grip", "--auto-approve")

	if out := mustGecko(t, "clutch", "show"); !strings.Contains(out, "fake:thing") {
		t.Errorf("clutch show should list the resources:\n%s", out)
	}
	if out := mustGecko(t, "lick", "fake:thing::db"); !strings.Contains(out, "size") {
		t.Errorf("lick should show the resource's fields:\n%s", out)
	}
	if _, err := runGecko(t, "lick", "fake:thing::nope"); err == nil {
		t.Error("lick of a resource that is not in state must be an error")
	}
	mustGecko(t, "bask")

	// pull prints the state; push refuses a state of a different lineage.
	pulled := mustGecko(t, "clutch", "pull")
	start := strings.Index(pulled, "{")
	if start < 0 {
		t.Fatalf("clutch pull printed no JSON:\n%s", pulled)
	}
	var st core.StackState
	if err := json.Unmarshal([]byte(pulled[start:]), &st); err != nil {
		t.Fatalf("clutch pull output is not the state: %v", err)
	}
	if len(st.Resources) != 2 {
		t.Fatalf("pulled state has %d resources", len(st.Resources))
	}
	st.Lineage = "someone-elses-lineage"
	foreign, _ := json.Marshal(st)
	foreignFile := filepath.Join(project, "foreign.json")
	if err := os.WriteFile(foreignFile, foreign, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := runGecko(t, "clutch", "push", foreignFile, "--yes"); err == nil {
		t.Errorf("pushing state with a different lineage must be refused:\n%s", out)
	}

	// forget stops tracking without destroying.
	mustGecko(t, "clutch", "forget", "fake:thing::web", "--yes")
	if got := strings.Join(provider.names(), ","); got != "db,web" {
		t.Errorf("forget must not destroy anything, provider has %q", got)
	}
	if out := mustGecko(t, "clutch", "show"); strings.Contains(out, "web") {
		t.Errorf("forgotten resource is still in state:\n%s", out)
	}

	// A lock left by a crashed run blocks an apply until it is removed.
	lock := filepath.Join(project, ".gecko", "state", "main.dev.json.lock")
	if err := os.WriteFile(lock, []byte(`{"id":"gecko-dead","pid":0,"host":"elsewhere","command":"grip"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := runGecko(t, "grip", "--auto-approve"); err == nil || !strings.Contains(out+err.Error(), "locked") {
		t.Errorf("grip must stop on a held lock; err=%v\n%s", err, out)
	}
	mustGecko(t, "clutch", "unlock", "--yes")
	mustGecko(t, "grip", "--auto-approve")

	// The grip above created web again, since state no longer knew it.
	mustGecko(t, "molt", "--auto-approve")
	if got := provider.names(); len(got) != 0 {
		t.Errorf("after molt the provider has %v", got)
	}
}

func TestWorkspacesAndStacksHaveSeparateState(t *testing.T) {
	_, project := newFakeProject(t, twoThings)

	mustGecko(t, "grip", "--auto-approve", "--workspace", "dev")
	mustGecko(t, "grip", "--auto-approve", "--workspace", "prod")
	for _, name := range []string{"main.dev.json", "main.prod.json"} {
		if _, err := os.Stat(filepath.Join(project, ".gecko", "state", name)); err != nil {
			t.Errorf("each workspace needs its own state file: %v", err)
		}
	}

	// A stack is a subdirectory with its own files and its own state.
	stackDir := filepath.Join(project, "customer-a")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stackScute := strings.ReplaceAll(twoThings, `as "web"`, `as "portal"`)
	if err := os.WriteFile(filepath.Join(stackDir, "main.scute"), []byte(stackScute), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGecko(t, "grip", "--auto-approve", "--stack", "customer-a")
	if _, err := os.Stat(filepath.Join(project, ".gecko", "state", "customer-a.dev.json")); err != nil {
		t.Errorf("the stack needs its own state file: %v", err)
	}
	if out := mustGecko(t, "clutch", "list"); !strings.Contains(out, "customer-a") || !strings.Contains(out, "prod") {
		t.Errorf("clutch list should show every state:\n%s", out)
	}

	// Destroying one stack leaves the others' state alone.
	mustGecko(t, "molt", "--auto-approve", "--stack", "customer-a")
	raw, err := os.ReadFile(filepath.Join(project, ".gecko", "state", "main.prod.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st core.StackState
	if err := json.Unmarshal(raw, &st); err != nil || len(st.Resources) != 2 {
		t.Errorf("destroying one stack changed another's state: %d resources, %v", len(st.Resources), err)
	}
}

func TestApplyFailureIsReportedAndRecorded(t *testing.T) {
	provider, project := newFakeProject(t, twoThings)
	mustGecko(t, "grip", "--auto-approve")

	// An unknown resource type cannot be applied; the command must fail
	// with a non-zero result and keep what is already recorded.
	broken := twoThings + "\nspawn \"nosuch:thing\" as \"x\"\nend\n"
	if err := os.WriteFile(filepath.Join(project, "main.scute"), []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runGecko(t, "check"); err == nil {
		t.Errorf("check must reject a resource of an unknown provider:\n%s", out)
	}
	if out, err := runGecko(t, "grip", "--auto-approve"); err == nil {
		t.Errorf("grip must fail when a resource cannot be applied:\n%s", out)
	}
	raw, err := os.ReadFile(filepath.Join(project, ".gecko", "state", "main.dev.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st core.StackState
	if err := json.Unmarshal(raw, &st); err != nil || len(st.Resources) != 2 {
		t.Errorf("a failed apply must keep the recorded resources: %d, %v", len(st.Resources), err)
	}
	if got := strings.Join(provider.names(), ","); got != "db,web" {
		t.Errorf("provider has %q", got)
	}
}

func TestFormatAndScaffoldCommands(t *testing.T) {
	_, project := newFakeProject(t, "territory   \"site\"\nend\nhabitat \"fake\"\nend\nspawn \"fake:thing\" as \"db\"\n      size:   1\nend\n")

	if _, err := runGecko(t, "fmt", "--check"); err == nil {
		t.Error("fmt --check must fail on an unformatted file")
	}
	mustGecko(t, "fmt")
	mustGecko(t, "fmt", "--check")
	formatted, _ := os.ReadFile(filepath.Join(project, "main.scute"))
	if !strings.Contains(string(formatted), "  size: 1") {
		t.Errorf("file was not formatted:\n%s", formatted)
	}
	mustGecko(t, "check")

	mustGecko(t, "snack", "new", "web")
	if _, err := os.Stat(filepath.Join(project, "web.snack")); err != nil {
		t.Fatalf("snack new did not create the file: %v", err)
	}
	mustGecko(t, "snack", "verify")
	mustGecko(t, "snack", "info", "./web.snack")
	if out := mustGecko(t, "snack", "list"); !strings.Contains(out, "web.snack") {
		t.Errorf("snack list should show the local snack:\n%s", out)
	}

	// Commands that are not implemented say so and fail, rather than
	// printing invented results.
	for _, args := range [][]string{{"shed"}, {"tail"}} {
		if out, err := runGecko(t, args...); err == nil {
			t.Errorf("gecko %s is not implemented and must not report success:\n%s", args[0], out)
		}
	}
	if _, err := runGecko(t, "no-such-command"); err == nil {
		t.Error("an unknown command must be an error")
	}
	mustGecko(t, "help")
	mustGecko(t, "--version")
}

func TestHatchCreatesAProjectThatChecks(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("GECKO_TEST_STATE_DIR", "")
	dir := t.TempDir()
	t.Chdir(dir)
	mustGecko(t, "hatch", "demo", "--providers", "proxmox")
	if _, err := os.Stat(filepath.Join(dir, ".gecko")); err != nil {
		t.Fatalf("hatch did not mark the project: %v", err)
	}
	ignore, err := os.ReadFile(filepath.Join(dir, ".gecko", ".gitignore"))
	if err != nil || !strings.Contains(string(ignore), "state/") || !strings.Contains(string(ignore), "secrets.gecko") {
		t.Errorf("hatch must keep state and secrets out of version control: %q, %v", ignore, err)
	}
	mustGecko(t, "check")
}
