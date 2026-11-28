package state

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gecko-iac/gecko/internal/core"
)

func withHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

func open(t *testing.T, opts Options) core.StateBackend {
	t.Helper()
	b, _, err := Open(opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return b
}

func saveOne(t *testing.T, b core.StateBackend, id string) {
	t.Helper()
	st := &core.StackState{Resources: map[core.ResourceID]*core.ResourceState{
		core.ResourceID(id): {ID: core.ResourceID(id)},
	}}
	if err := b.Save(context.Background(), "main", "dev", st); err != nil {
		t.Fatalf("Save: %v", err)
	}
}

func TestOpenKeepsProjectsSeparate(t *testing.T) {
	withHome(t)
	projA, projB := t.TempDir(), t.TempDir()

	a := open(t, Options{ProjectDir: projA, StackName: "main", Workspace: "dev"})
	b := open(t, Options{ProjectDir: projB, StackName: "main", Workspace: "dev"})
	saveOne(t, a, "proxmox:vm::a")

	got, err := b.Load(context.Background(), "main", "dev")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(got.Resources) != 0 {
		t.Fatalf("project B sees project A's resources: %v", got.Resources)
	}
	if _, err := os.Stat(filepath.Join(projA, ".gecko", "state", "main.dev.json")); err != nil {
		t.Fatalf("state not written inside project A: %v", err)
	}
}

func TestOpenDoesNotCreateDirectoryUntilWrite(t *testing.T) {
	withHome(t)
	proj := t.TempDir()
	b := open(t, Options{ProjectDir: proj, StackName: "main", Workspace: "dev"})
	if _, err := b.Load(context.Background(), "main", "dev"); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, err := os.Stat(filepath.Join(proj, ".gecko")); !os.IsNotExist(err) {
		t.Fatalf("reading state created .gecko (err=%v)", err)
	}
}

func TestOpenHonorsStorePath(t *testing.T) {
	withHome(t)
	proj := t.TempDir()
	abs := filepath.Join(t.TempDir(), "elsewhere")

	rel := open(t, Options{ProjectDir: proj, Config: map[string]interface{}{"path": "state-here"}})
	saveOne(t, rel, "proxmox:vm::a")
	if _, err := os.Stat(filepath.Join(proj, "state-here", "main.dev.json")); err != nil {
		t.Fatalf("relative path not honored: %v", err)
	}

	ab := open(t, Options{ProjectDir: proj, Config: map[string]interface{}{"path": abs}})
	saveOne(t, ab, "proxmox:vm::a")
	if _, err := os.Stat(filepath.Join(abs, "main.dev.json")); err != nil {
		t.Fatalf("absolute path not honored: %v", err)
	}

	if _, _, err := Open(Options{ProjectDir: proj, Config: map[string]interface{}{"path": 7}}); err == nil {
		t.Fatal("non-string path accepted")
	}
}

func TestOpenRejectsUnsupportedBackend(t *testing.T) {
	withHome(t)
	for _, typ := range []string{"s3", "etcd", "postgres", "locl"} {
		if _, _, err := Open(Options{Type: typ, ProjectDir: t.TempDir()}); err == nil {
			t.Errorf("backend %q accepted; it must be an error, not a silent fallback", typ)
		}
	}
}

func TestOpenRefusesToGuessAboutLegacyState(t *testing.T) {
	home := withHome(t)
	legacyDir := filepath.Join(home, ".gecko", "state")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "main.dev.json"), []byte(`{"Resources":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	proj := t.TempDir()
	opts := Options{ProjectDir: proj, StackName: "main", Workspace: "dev"}

	_, _, err := Open(opts)
	var legacy *ErrLegacyState
	if !errors.As(err, &legacy) {
		t.Fatalf("want ErrLegacyState, got %v", err)
	}
	if !strings.Contains(err.Error(), "cp ") {
		t.Errorf("error does not explain how to adopt the file: %v", err)
	}

	// A different workspace has no legacy file, so it opens normally.
	if _, _, err := Open(Options{ProjectDir: proj, StackName: "main", Workspace: "prod"}); err != nil {
		t.Errorf("unrelated workspace blocked: %v", err)
	}

	// An explicit store path is the project's own decision; no legacy check.
	if _, _, err := Open(Options{ProjectDir: proj, StackName: "main", Workspace: "dev",
		Config: map[string]interface{}{"path": "custom"}}); err != nil {
		t.Errorf("explicit path blocked by legacy check: %v", err)
	}

	// Opting out starts the project empty.
	t.Setenv(EnvIgnoreLegacy, "1")
	if _, _, err := Open(opts); err != nil {
		t.Errorf("opt-out not honored: %v", err)
	}
	t.Setenv(EnvIgnoreLegacy, "")

	// Once the project has its own state, the legacy file is irrelevant.
	if err := os.MkdirAll(filepath.Join(proj, ".gecko", "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, ".gecko", "state", "main.dev.json"), []byte(`{"Resources":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Open(opts); err != nil {
		t.Errorf("project with its own state still blocked: %v", err)
	}
}

func TestLoadFailsOnCorruptState(t *testing.T) {
	dir := t.TempDir()
	b, err := NewLocalBackend(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.dev.json"), []byte(`{"Resources": {`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Load(context.Background(), "main", "dev"); err == nil {
		t.Fatal("corrupt state file loaded without error")
	}
}

func TestNamesCannotEscapeStateDirectory(t *testing.T) {
	b, err := NewLocalBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, bad := range []string{"", "..", "../x", "a/b", `a\b`, "a.b", "a b"} {
		if _, err := b.Load(ctx, "main", bad); err == nil {
			t.Errorf("workspace %q accepted", bad)
		}
		if err := b.Save(ctx, bad, "dev", &core.StackState{}); err == nil {
			t.Errorf("stack %q accepted", bad)
		}
	}
	if _, err := b.Load(ctx, "main", "prod-eu_1"); err != nil {
		t.Errorf("valid name rejected: %v", err)
	}
}
