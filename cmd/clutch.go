package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gecko-iac/gecko/internal/core"
	"github.com/gecko-iac/gecko/internal/fsx"
	"github.com/gecko-iac/gecko/internal/lang"
	"github.com/gecko-iac/gecko/internal/state"
	"github.com/gecko-iac/gecko/internal/ui"
)

// ─── gecko clutch ─────────────────────────────────────────────────────────────

var clutchCmd = &Command{
	Name:    "clutch",
	Short:   "Manage stacks, workspaces and their state",
	Aliases: []string{"stack", "stacks", "workspace"},
	Long: `gecko clutch manages the states of a project.
Like a gecko clutch of eggs — each one is a distinct, isolated environment.

A project can hold any number of stacks (subdirectories, each with its own
workspaces), and every stack/workspace pair has its own state file.

  gecko clutch list                 list every state in this project
  gecko clutch show                 where the current state lives and what it holds
  gecko clutch new <workspace>      create a workspace directory
  gecko clutch select <workspace>   make a workspace the default for this project
  gecko clutch remove <workspace>   delete a workspace's (empty) state
  gecko clutch forget <resource>    stop tracking a resource without destroying it
  gecko clutch pull                 print the current state as JSON
  gecko clutch push <file>          replace the current state from a file
  gecko clutch adopt                take over state left in the old shared location
  gecko clutch unlock               release a lock left by a crashed run

Use --stack and --workspace to choose which state a subcommand acts on.`,
	Args: []string{"subcommand"},
	Flags: []Flag{
		{Name: "name", Short: "n", Default: "", Usage: "Workspace name (same as the positional argument)"},
		{Name: "workspace", Short: "w", Default: "", Usage: "Workspace to act on"},
		{Name: "stack", Short: "s", Default: "", Usage: "Stack to act on"},
		{Name: "force", Short: "f", Default: "false", Usage: "Allow removing non-empty state or pushing a different lineage"},
		{Name: "yes", Short: "y", Default: "false", Usage: "Skip confirmation"},
	},
	Run: runClutch,
}

func runClutch(args []string, flags map[string]string) error {
	sub := "list"
	if len(args) > 0 {
		sub = args[0]
	}
	arg := flagVal(flags, "name", "")
	if arg == "" && len(args) > 1 {
		arg = args[1]
	}

	// `pull` writes only JSON so it can be redirected to a file.
	if sub != "pull" {
		ui.PrintBannerSmall("clutch")
	}

	var err error
	switch sub {
	case "list", "ls":
		err = clutchList(flags)
	case "show", "status":
		err = clutchShow(flags)
	case "new", "create":
		err = clutchNew(flags, arg)
	case "select", "use":
		err = clutchSelect(flags, arg)
	case "remove", "rm":
		err = clutchRemove(flags, arg)
	case "forget":
		err = clutchForget(flags, arg)
	case "pull":
		err = clutchPull(flags)
	case "push":
		err = clutchPush(flags, arg)
	case "adopt":
		err = clutchAdopt(flags)
	case "unlock":
		err = clutchUnlock(flags)
	default:
		err = fmt.Errorf("unknown subcommand %q; run 'gecko clutch --help'", sub)
	}
	if err != nil {
		if sub == "pull" {
			fmt.Fprintf(os.Stderr, "gecko clutch: %s\n", err)
		} else {
			ui.Error(err.Error())
			fmt.Println()
		}
	}
	return err
}

// clutchTarget is one state a subcommand acts on.
type clutchTarget struct {
	projectDir string
	stack      string
	stackDir   string
	workspace  string
	backend    core.StateBackend
	desc       string
}

// openClutchTarget finds the project and opens the backend for one stack and
// workspace. It does not evaluate the project's resources, so state can be
// inspected and repaired even when the configuration has errors, but it does
// read the store block so the right backend is used.
func openClutchTarget(flags map[string]string, workspace string) (*clutchTarget, error) {
	root, err := lang.FindProjectRoot()
	if err != nil {
		return nil, err
	}
	stack, stackDir, err := lang.ResolveStack(root, currentStack(flags))
	if err != nil {
		return nil, err
	}
	if workspace == "" {
		workspace = currentWorkspace(flags)
	}
	if err := state.ValidateName("workspace", workspace); err != nil {
		return nil, err
	}

	// Where state lives is declared in the project's store block, so the
	// project has to load. Falling back to local state when it does not
	// would silently operate on the wrong state for a project that keeps
	// its state elsewhere.
	var (
		backend core.StateBackend
		desc    string
	)
	loaded, loadErr := lang.LoadProject(lang.LoadOptions{ProjectDir: root, Stack: stack, Workspace: workspace})
	switch {
	case loadErr == nil:
		backend, desc, err = loadBackend(loaded)
	case os.Getenv(state.EnvStoreType) != "" || !declaresStore(stackDir):
		// The store is named by the environment, or no file declares one,
		// so it is the default local store.
		backend, desc, err = state.Open(state.Options{ProjectDir: root})
	default:
		return nil, fmt.Errorf("cannot tell where this project keeps its state because the project does not load:\n  %w\n"+
			"  Fix the error, or name the store with %s", loadErr, state.EnvStoreType)
	}
	if err != nil {
		return nil, err
	}
	return &clutchTarget{projectDir: root, stack: stack, stackDir: stackDir, workspace: workspace, backend: backend, desc: desc}, nil
}

func (t *clutchTarget) load(ctx context.Context) (*core.StackState, error) {
	return t.backend.Load(ctx, t.stack, t.workspace)
}

// withLock runs fn while holding this state's lock.
func (t *clutchTarget) withLock(ctx context.Context, fn func() error) error {
	id, err := t.backend.Lock(ctx, t.stack, t.workspace)
	if err != nil {
		return err
	}
	defer func() { _ = t.backend.Unlock(ctx, t.stack, t.workspace, id) }()
	return fn()
}

func clutchList(flags map[string]string) error {
	ctx := context.Background()
	t, err := openClutchTarget(flags, "")
	if err != nil {
		return err
	}
	names, err := t.backend.List(ctx)
	if err != nil {
		return err
	}
	sort.Strings(names)
	active := currentWorkspace(flags)

	ui.Header("States")
	ui.Label("Project", t.projectDir)
	ui.Label("Backend", t.desc)
	fmt.Println()
	if len(names) == 0 {
		ui.Indent("No state yet. It is created by the first 'gecko grip'.")
		fmt.Println()
		return nil
	}
	ui.TableHeader("Stack", "Workspace", "Resources", "Last Change")
	for _, name := range names {
		stack, workspace, ok := strings.Cut(name, ".")
		if !ok {
			continue
		}
		count, changed := "?", "unreadable"
		if st, err := t.backend.Load(ctx, stack, workspace); err == nil && st != nil {
			count = fmt.Sprintf("%d", len(st.Resources))
			changed = "never"
			if !st.UpdatedAt.IsZero() {
				changed = st.UpdatedAt.Local().Format("2006-01-02 15:04")
			}
		}
		marker := ""
		if stack == t.stack && workspace == active {
			marker = " (current)"
		}
		ui.TableRow(stack, workspace+marker, count, changed)
	}
	fmt.Println()
	return nil
}

func clutchShow(flags map[string]string) error {
	ctx := context.Background()
	t, err := openClutchTarget(flags, "")
	if err != nil {
		return err
	}
	st, err := t.load(ctx)
	if err != nil {
		return err
	}
	ui.Header("State")
	ui.Label("Stack", t.stack)
	ui.Label("Workspace", t.workspace)
	ui.Label("Backend", t.desc)
	if st.Lineage == "" {
		ui.Label("Lineage", "(not written yet)")
	} else {
		ui.Label("Lineage", st.Lineage)
		ui.Label("Serial", fmt.Sprintf("%d", st.Version))
		ui.Label("Last change", st.UpdatedAt.Local().Format(time.RFC1123))
	}
	if st.Project != "" {
		ui.Label("Project", st.Project)
	}
	if holder, ok := t.backend.(interface {
		LockHolder(string, string) (*state.LockInfo, error)
	}); ok {
		if info, err := holder.LockHolder(t.stack, t.workspace); err == nil && info != nil {
			ui.Label("Locked by", fmt.Sprintf("process %d on %s (gecko %s)", info.PID, info.Host, info.Command))
		}
	}
	fmt.Println()

	ids := make([]string, 0, len(st.Resources))
	for id := range st.Resources {
		ids = append(ids, string(id))
	}
	sort.Strings(ids)
	ui.Header(fmt.Sprintf("Resources (%d)", len(ids)))
	for _, id := range ids {
		rs := st.Resources[core.ResourceID(id)]
		note := string(rs.Status)
		if rs.Protected {
			note += ", protected"
		}
		ui.Indent(fmt.Sprintf("%s  [%s]", id, note))
	}
	fmt.Println()
	return nil
}

func clutchNew(flags map[string]string, name string) error {
	if name == "" {
		return errors.New("a workspace name is required: gecko clutch new <workspace>")
	}
	if err := state.ValidateName("workspace", name); err != nil {
		return err
	}
	root, err := lang.FindProjectRoot()
	if err != nil {
		return err
	}
	_, stackDir, err := lang.ResolveStack(root, currentStack(flags))
	if err != nil {
		return err
	}
	dir := filepath.Join(stackDir, name)
	if _, err := os.Stat(dir); err == nil {
		return fmt.Errorf("workspace directory %s already exists", dir)
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	ui.Success(fmt.Sprintf("Workspace %q created at %s", name, dir))
	ui.Indent("Add .scute files there, then: gecko crawl --workspace " + name)
	fmt.Println()
	return nil
}

func clutchSelect(flags map[string]string, name string) error {
	if name == "" {
		return errors.New("a workspace name is required: gecko clutch select <workspace>")
	}
	if err := state.ValidateName("workspace", name); err != nil {
		return err
	}
	root, err := lang.FindProjectRoot()
	if err != nil {
		return err
	}
	path := filepath.Join(root, activeWorkspaceFile)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(name+"\n"), 0644); err != nil {
		return err
	}
	ui.Success(fmt.Sprintf("Commands in this project now default to workspace %q.", name))
	ui.Indent("--workspace and $GECKO_WORKSPACE still override it.")
	fmt.Println()
	return nil
}

func clutchRemove(flags map[string]string, name string) error {
	if name == "" {
		return errors.New("a workspace name is required: gecko clutch remove <workspace>")
	}
	ctx := context.Background()
	t, err := openClutchTarget(flags, name)
	if err != nil {
		return err
	}
	return t.withLock(ctx, func() error {
		st, err := t.load(ctx)
		if err != nil {
			return err
		}
		if n := len(st.Resources); n > 0 && !flagSet(flags, "force") {
			return fmt.Errorf(
				"workspace %q still tracks %d resource(s). Destroy them first with 'gecko molt --workspace %s', "+
					"or use --force to delete the state and leave the resources running untracked", name, n, name)
		}
		if !flagSet(flags, "yes") && !ui.Confirm(fmt.Sprintf("Delete the state of %s/%s?", t.stack, name)) {
			ui.Info("Nothing deleted.")
			return nil
		}
		if err := t.backend.Delete(ctx, t.stack, name); err != nil {
			return err
		}
		ui.Success(fmt.Sprintf("State of %s/%s deleted. Its .scute files were left in place.", t.stack, name))
		fmt.Println()
		return nil
	})
}

func clutchForget(flags map[string]string, resource string) error {
	if resource == "" {
		return errors.New("a resource is required: gecko clutch forget <type::name>")
	}
	ctx := context.Background()
	t, err := openClutchTarget(flags, "")
	if err != nil {
		return err
	}
	return t.withLock(ctx, func() error {
		st, err := t.load(ctx)
		if err != nil {
			return err
		}
		var match []core.ResourceID
		for id := range st.Resources {
			if string(id) == resource || strings.HasSuffix(string(id), "::"+resource) {
				match = append(match, id)
			}
		}
		switch len(match) {
		case 0:
			return fmt.Errorf("no resource %q in the state of %s/%s", resource, t.stack, t.workspace)
		case 1:
		default:
			return fmt.Errorf("%q matches %d resources; use the full type::name", resource, len(match))
		}
		id := match[0]
		ui.Warn(fmt.Sprintf("%s will stay as it is at the provider but Gecko will no longer manage it.", id))
		if !flagSet(flags, "yes") && !ui.Confirm("Forget it?") {
			ui.Info("Nothing changed.")
			return nil
		}
		delete(st.Resources, id)
		core.StampState(st)
		if err := t.backend.Save(ctx, t.stack, t.workspace, st); err != nil {
			return err
		}
		ui.Success(fmt.Sprintf("%s removed from state.", id))
		fmt.Println()
		return nil
	})
}

func clutchPull(flags map[string]string) error {
	t, err := openClutchTarget(flags, "")
	if err != nil {
		return err
	}
	st, err := t.load(context.Background())
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(data))
	return nil
}

func clutchPush(flags map[string]string, file string) error {
	if file == "" {
		return errors.New("a file is required: gecko clutch push <file> (use - for stdin)")
	}
	var data []byte
	var err error
	if file == "-" {
		data, err = io.ReadAll(os.Stdin)
	} else {
		data, err = os.ReadFile(file)
	}
	if err != nil {
		return err
	}
	var incoming core.StackState
	if err := json.Unmarshal(data, &incoming); err != nil {
		return fmt.Errorf("%s is not a state file: %w", file, err)
	}
	if incoming.Resources == nil {
		incoming.Resources = map[core.ResourceID]*core.ResourceState{}
	}
	if incoming.FormatVersion > core.StateFormatVersion {
		return fmt.Errorf("%s was written by a newer Gecko (format %d)", file, incoming.FormatVersion)
	}

	ctx := context.Background()
	t, err := openClutchTarget(flags, "")
	if err != nil {
		return err
	}
	return t.withLock(ctx, func() error {
		current, err := t.load(ctx)
		if err != nil {
			return err
		}
		force := flagSet(flags, "force")
		if current.Lineage != "" && incoming.Lineage != current.Lineage && !force {
			return fmt.Errorf(
				"the file's lineage (%s) is not this state's (%s): it is the history of a different state. "+
					"Use --force to replace this state anyway", orNone(incoming.Lineage), current.Lineage)
		}
		if incoming.Version < current.Version && !force {
			return fmt.Errorf("the file is older (serial %d) than the current state (serial %d). Use --force to roll back",
				incoming.Version, current.Version)
		}
		ui.Label("Target", fmt.Sprintf("%s/%s in %s", t.stack, t.workspace, t.desc))
		ui.Label("Current", fmt.Sprintf("%d resource(s), serial %d", len(current.Resources), current.Version))
		ui.Label("Incoming", fmt.Sprintf("%d resource(s), serial %d", len(incoming.Resources), incoming.Version))
		if !flagSet(flags, "yes") && !ui.Confirm("Replace the current state?") {
			ui.Info("Nothing changed.")
			return nil
		}
		// Continue the current state's serial so the push is its newest version.
		if incoming.Version < current.Version {
			incoming.Version = current.Version
		}
		incoming.StackName, incoming.Workspace = t.stack, t.workspace
		core.StampState(&incoming)
		if err := t.backend.Save(ctx, t.stack, t.workspace, &incoming); err != nil {
			return err
		}
		ui.Success("State replaced.")
		fmt.Println()
		return nil
	})
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// clutchAdopt copies state from the machine-wide directory older versions
// used into this project.
func clutchAdopt(flags map[string]string) error {
	root, err := lang.FindProjectRoot()
	if err != nil {
		return err
	}
	stack, _, err := lang.ResolveStack(root, currentStack(flags))
	if err != nil {
		return err
	}
	workspace := currentWorkspace(flags)
	if err := state.ValidateName("workspace", workspace); err != nil {
		return err
	}
	legacyDir, err := state.LegacyDir()
	if err != nil {
		return err
	}
	name := fmt.Sprintf("%s.%s.json", stack, workspace)
	src := filepath.Join(legacyDir, name)
	dst := filepath.Join(root, state.StateDirName, name)

	data, err := os.ReadFile(src)
	if os.IsNotExist(err) {
		return fmt.Errorf("nothing to adopt: %s does not exist", src)
	}
	if err != nil {
		return err
	}
	var st core.StackState
	if err := json.Unmarshal(data, &st); err != nil {
		return fmt.Errorf("%s is not a readable state file: %w", src, err)
	}
	if _, err := os.Stat(dst); err == nil {
		return fmt.Errorf("this project already has state at %s; not overwriting it", dst)
	}

	ui.Label("From", src)
	ui.Label("To", dst)
	ui.Label("Resources", fmt.Sprintf("%d", len(st.Resources)))
	ui.Warn("Every project on this machine used to share that file. Adopt it only if these resources belong to this project.")
	if !flagSet(flags, "yes") && !ui.Confirm("Adopt this state?") {
		ui.Info("Nothing changed.")
		return nil
	}
	if err := fsx.MkdirPrivate(filepath.Dir(dst)); err != nil {
		return err
	}
	if err := fsx.WriteFileAtomic(dst, data); err != nil {
		return err
	}
	ui.Success("State adopted. The old file was left in place; delete it once every project that used it has moved.")
	fmt.Println()
	return nil
}

// clutchUnlock removes a state lock left behind by a gecko process that did
// not exit cleanly.
func clutchUnlock(flags map[string]string) error {
	t, err := openClutchTarget(flags, "")
	if err != nil {
		return err
	}
	unlocker, ok := t.backend.(interface {
		LockHolder(stackName, workspace string) (*state.LockInfo, error)
		ForceUnlock(stackName, workspace string) (*state.LockInfo, error)
	})
	if !ok {
		return errors.New("this state backend does not support removing a lock by hand")
	}

	holder, err := unlocker.LockHolder(t.stack, t.workspace)
	if errors.Is(err, state.ErrHolderUnknown) {
		ui.Info(fmt.Sprintf("State store: %s. It does not report who holds the lock.", t.desc))
		fmt.Println()
	} else if err != nil {
		ui.Warn(fmt.Sprintf("The lock could not be read: %s", err))
	} else if holder == nil {
		ui.Info(fmt.Sprintf("%s/%s is not locked.", t.stack, t.workspace))
		fmt.Println()
		return nil
	} else {
		ui.Header("Current Lock")
		ui.Label("State", t.stack+"/"+t.workspace)
		ui.Label("Held by", fmt.Sprintf("process %d on %s", holder.PID, holder.Host))
		ui.Label("Command", "gecko "+holder.Command)
		ui.Label("Since", holder.Acquired.Local().Format(time.RFC1123))
		fmt.Println()
	}

	ui.Warn("Removing the lock while that process is still running can corrupt state.")
	if !flagSet(flags, "yes") && !ui.Confirm("Remove the lock?") {
		ui.Info("Lock left in place.")
		fmt.Println()
		return nil
	}
	if _, err := unlocker.ForceUnlock(t.stack, t.workspace); err != nil {
		return fmt.Errorf("could not remove the lock: %w", err)
	}
	ui.Success(fmt.Sprintf("Lock removed for %s/%s.", t.stack, t.workspace))
	fmt.Println()
	return nil
}

// declaresStore reports whether a Scute file in dir, or in a directory
// directly below it, contains a store block.
func declaresStore(dir string) bool {
	for _, pattern := range []string{"*.scute", filepath.Join("*", "*.scute")} {
		matches, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, file := range matches {
			data, err := os.ReadFile(file)
			if err != nil {
				continue
			}
			for _, line := range strings.Split(string(data), "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "store ") {
					return true
				}
			}
		}
	}
	return false
}
