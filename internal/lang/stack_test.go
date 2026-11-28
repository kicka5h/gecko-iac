package lang

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gecko-iac/gecko/internal/core"
)

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

const onePool = `spawn "proxmox:pool" as "%s"
  name: "x"
end
`

func TestStacksLoadFromTheirOwnDirectoryAndCarryTheirName(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"dev/main.scute":            strings.Replace(onePool, "%s", "root", 1),
		"customer-a/dev/main.scute": strings.Replace(onePool, "%s", "a", 1),
		"customer-b/dev/main.scute": strings.Replace(onePool, "%s", "b", 1),
	})

	for stack, want := range map[string]string{"": "root", "main": "root", "customer-a": "a", "customer-b": "b"} {
		loaded, err := LoadProject(LoadOptions{ProjectDir: root, Stack: stack, Workspace: "dev"})
		if err != nil {
			t.Fatalf("stack %q: %v", stack, err)
		}
		wantName := stack
		if wantName == "" {
			wantName = DefaultStack
		}
		if loaded.Stack.Name != wantName {
			t.Errorf("stack %q loaded with name %q", stack, loaded.Stack.Name)
		}
		if _, ok := loaded.Stack.Graph.Nodes[core.ResourceID("proxmox:pool::"+want)]; !ok || len(loaded.Stack.Graph.Nodes) != 1 {
			t.Errorf("stack %q loaded the wrong files: %v", stack, loaded.Stack.Graph.Nodes)
		}
	}

	if _, err := LoadProject(LoadOptions{ProjectDir: root, Stack: "nope", Workspace: "dev"}); err == nil {
		t.Error("missing stack accepted")
	}
	if _, err := LoadProject(LoadOptions{ProjectDir: root, Stack: "../etc", Workspace: "dev"}); err == nil {
		t.Error("stack name with a path separator accepted")
	}
}

func TestAmbiguousStacksAreNotGuessed(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"customer-a/dev/main.scute": strings.Replace(onePool, "%s", "a", 1),
		"customer-b/dev/main.scute": strings.Replace(onePool, "%s", "b", 1),
	})
	_, err := LoadProject(LoadOptions{ProjectDir: root, Workspace: "dev"})
	if err == nil || !strings.Contains(err.Error(), "--stack") {
		t.Fatalf("want an error asking for --stack, got %v", err)
	}

	// A single nested directory keeps working without --stack (stacks/dev/).
	single := t.TempDir()
	writeFiles(t, single, map[string]string{"stacks/dev/main.scute": strings.Replace(onePool, "%s", "s", 1)})
	loaded, err := LoadProject(LoadOptions{ProjectDir: single, Workspace: "dev"})
	if err != nil || loaded.Stack.Name != DefaultStack {
		t.Errorf("single nested layout: %v", err)
	}
}

func TestProjectRootIsTheSameFromAnywhereInsideTheProject(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		".gecko/workspace":          "dev\n",
		"dev/main.scute":            strings.Replace(onePool, "%s", "root", 1),
		"customer-a/dev/main.scute": strings.Replace(onePool, "%s", "a", 1),
	})
	root, _ = filepath.EvalSymlinks(root)
	for _, from := range []string{"", "dev", "customer-a", filepath.Join("customer-a", "dev")} {
		got, err := FindProjectRootFrom(filepath.Join(root, from))
		if err != nil || got != root {
			t.Errorf("from %q: root = %q, %v; want %q", from, got, err, root)
		}
	}
}

func TestProjectRootIsNotGuessedAmongSeveralCandidates(t *testing.T) {
	parent := t.TempDir()
	writeFiles(t, parent, map[string]string{
		"customer-a/dev/main.scute": strings.Replace(onePool, "%s", "a", 1),
		"customer-b/dev/main.scute": strings.Replace(onePool, "%s", "b", 1),
	})
	if _, err := FindProjectRootFrom(parent); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("want an ambiguity error, got %v", err)
	}

	// With no marker anywhere, a single project below is still found.
	single := t.TempDir()
	writeFiles(t, single, map[string]string{"proj/main.scute": strings.Replace(onePool, "%s", "s", 1)})
	if got, err := FindProjectRootFrom(single); err != nil || filepath.Base(got) != "proj" {
		t.Errorf("single project below: %q, %v", got, err)
	}
}
