package lang

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/gecko-iac/gecko/internal/core"
)

// LoadOptions configures how a Scute project is loaded
type LoadOptions struct {
	ProjectDir string
	// Stack selects a stack: a subdirectory of the project with its own
	// workspaces and its own state. Empty or "main" means the project root.
	Stack        string
	Workspace    string
	VarOverrides map[string]string // --var name=value from CLI
}

// LoadedStack holds the result of evaluating a Scute project
type LoadedStack struct {
	Stack         *core.Stack
	ProviderHints []ProviderResult
	Outputs       map[string]Value
	Errors        []error
	BackendType   string                 // "local", "s3", "etcd", "postgres" — from store block
	BackendConfig map[string]interface{} // backend-specific config fields
	ProjectDir    string                 // absolute path to the project root
	StackDir      string                 // directory the stack's files were loaded from
	SnacksPinned  []string               // remote snacks recorded in gecko.lock by this load
}

// LoadProject finds, parses, and evaluates all .scute files for a workspace,
// returning a populated core.Stack ready for planning and applying.
func LoadProject(opts LoadOptions) (*LoadedStack, error) {
	dir := opts.ProjectDir
	if dir == "" {
		var err error
		dir, err = FindProjectRoot()
		if err != nil {
			return nil, err
		}
	}

	workspace := opts.Workspace
	if workspace == "" {
		workspace = "dev"
	}

	stackName, stackDir, err := ResolveStack(dir, opts.Stack)
	if err != nil {
		return nil, err
	}

	files, err := FindScuteFiles(stackDir, workspace)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf(
			"no .scute files found in %s (workspace: %s)\n"+
				"  Try: gecko hatch <name> --providers proxmox",
			stackDir, workspace,
		)
	}

	merged, allErrors := evalFiles(files, workspace, opts.VarOverrides, filepath.Join(dir, LockFileName))

	if countHardErrors(allErrors) > 0 {
		return nil, combineErrors(allErrors)
	}

	if opts.Workspace != "" {
		merged.Workspace = opts.Workspace
	}
	if merged.Workspace == "" {
		merged.Workspace = "dev"
	}
	if merged.ProjectName == "" {
		merged.ProjectName = filepath.Base(dir)
	}

	stack := core.NewStack(merged.ProjectName, stackName, merged.Workspace)
	for _, rr := range merged.Resources {
		stack.Resource(rr.Args)
	}

	return &LoadedStack{
		Stack:         stack,
		ProviderHints: merged.Providers,
		Outputs:       merged.Outputs,
		BackendType:   merged.BackendType,
		BackendConfig: merged.BackendConfig,
		ProjectDir:    dir,
		StackDir:      stackDir,
		SnacksPinned:  merged.SnacksPinned,
	}, nil
}

// evalFiles parses every file of a workspace and evaluates them as one
// program, so a mark, camouflage value or resource declared in one file can
// be used in any other.
func evalFiles(files []string, workspace string, overrides map[string]string, lockPath string) (*EvalResult, []error) {
	empty := &EvalResult{Outputs: make(map[string]Value), Vars: make(map[string]Value)}
	if len(files) == 0 {
		return empty, nil
	}

	var errs []error
	program := &Program{Pos: Pos{File: files[0], Line: 1}}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			errs = append(errs, fmt.Errorf("cannot read %s: %w", f, err))
			continue
		}
		prog, parseErrs := ParseFile(string(src), f)
		errs = append(errs, parseErrs...)
		if prog != nil {
			program.Statements = append(program.Statements, prog.Statements...)
		}
	}
	if len(errs) > 0 {
		return empty, errs
	}

	// All files of a workspace share a directory, which is where file()
	// paths are resolved from.
	eval := NewEvaluator(files[0])
	eval.result.Workspace = workspace
	eval.scope.set("workspace", StringVal{V: workspace})
	eval.SetOverrides(overrides)
	if lockPath != "" {
		eval.SetSnackFetcher(NewSnackFetcher(lockPath))
	}
	return eval.Eval(program)
}

// FindProjectRoot locates the Gecko project root from the current working directory.
// It searches in two passes:
//  1. Walk UP the directory tree — handles running gecko from inside a project subtree.
//  2. Walk DOWN into subdirectories — handles running gecko from a parent directory.
//
// A directory is a project root if it contains a .gecko/ directory, a gecko.json
// (legacy), or any *.scute file directly inside it.
func FindProjectRoot() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return FindProjectRootFrom(cwd)
}

// FindProjectRootFrom locates the project root starting at dir.
//
// A directory holding .gecko/ (or a legacy gecko.json) is an explicit project
// root and wins over anything else, so the same root, and therefore the same
// state, is found from any directory inside the project. Only when no such
// marker exists does a directory that merely contains .scute files count.
func FindProjectRootFrom(start string) (string, error) {
	// Pass 1: walk up to the nearest explicit marker.
	for dir := start; ; {
		if hasProjectMarker(dir) {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	// Pass 2: walk up to the nearest directory with .scute files.
	for dir := start; ; {
		if isProjectRoot(dir) {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	// Pass 3: walk down. Several candidates mean several projects (or one
	// project's stacks without a marker); picking one would be a guess.
	var found []string
	_ = filepath.WalkDir(start, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() || path == start {
			return nil
		}
		// Skip directories that are never project roots
		switch d.Name() {
		case ".git", ".github", "node_modules", "vendor", "dist", "build",
			"__pycache__", ".cache", ".idea", ".vscode", "target", "out":
			return filepath.SkipDir
		}
		if isProjectRoot(path) {
			found = append(found, path)
			return filepath.SkipDir
		}
		return nil
	})
	switch len(found) {
	case 0:
		return "", fmt.Errorf("no Gecko project found in %s or any subdirectory\n  Run 'gecko hatch <name>' to create one", start)
	case 1:
		return found[0], nil
	default:
		shown := found
		if len(shown) > 5 {
			shown = shown[:5]
		}
		return "", fmt.Errorf(
			"%d directories below %s contain .scute files (%s, ...), so the project root is ambiguous.\n"+
				"  cd into one of them, or mark %s as the project root by creating a .gecko directory in it",
			len(found), start, strings.Join(shown, ", "), start)
	}
}

// hasProjectMarker reports whether dir is explicitly marked as a project
// root.
func hasProjectMarker(dir string) bool {
	// Older versions kept machine-wide files in ~/.gecko. That directory
	// must not turn the home directory into a project that swallows every
	// unmarked directory below it.
	if info, err := os.Stat(filepath.Join(dir, ".gecko")); err == nil && info.IsDir() && !isHomeDir(dir) {
		return true
	}
	_, err := os.Stat(filepath.Join(dir, "gecko.json"))
	return err == nil
}

func isHomeDir(dir string) bool {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	return filepath.Clean(home) == filepath.Clean(dir)
}

func isProjectRoot(dir string) bool {
	// .gecko/ (created by gecko hatch) or a legacy gecko.json
	if hasProjectMarker(dir) {
		return true
	}
	// Any .scute file directly in this directory
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".scute") {
			return true
		}
	}
	return false
}

// DefaultStack is the name of the stack rooted at the project directory.
const DefaultStack = "main"

// ResolveStack turns a --stack value into a stack name and the directory its
// files live in. The default stack is the project root; any other stack is
// the subdirectory of that name.
func ResolveStack(projectDir, stack string) (name, dir string, err error) {
	if stack == "" || stack == DefaultStack {
		return DefaultStack, projectDir, nil
	}
	for _, r := range stack {
		ok := r == '-' || r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !ok {
			return "", "", fmt.Errorf("stack name %q may only contain letters, digits, '-' and '_'", stack)
		}
	}
	dir = filepath.Join(projectDir, stack)
	info, statErr := os.Stat(dir)
	if statErr != nil || !info.IsDir() {
		return "", "", fmt.Errorf("stack %q not found: %s is not a directory", stack, dir)
	}
	return stack, dir, nil
}

// FindScuteFiles returns the ordered list of .scute files to evaluate for
// the given workspace. It searches only immediate subdirectories of the
// project root for a directory whose name matches the workspace, then falls
// back to .scute files directly in the project root.
func FindScuteFiles(projectDir, workspace string) ([]string, error) {
	entries, err := os.ReadDir(projectDir)
	if err != nil {
		return nil, err
	}

	// Pass 1: look for a subdirectory named after the workspace, either
	// directly (dev/) or one level down (stacks/dev/, envs/dev/).
	var nested [][]string
	var nestedIn []string
	for _, e := range entries {
		if !e.IsDir() || e.Name() == ".gecko" {
			continue
		}
		candidate := filepath.Join(projectDir, e.Name())
		// Direct match: <projectDir>/dev/
		if e.Name() == workspace {
			return scuteFilesIn(candidate), nil
		}
		// One level deeper: <projectDir>/<parent>/dev/
		if files := scuteFilesIn(filepath.Join(candidate, workspace)); len(files) > 0 {
			nested = append(nested, files)
			nestedIn = append(nestedIn, e.Name())
		}
	}
	switch len(nested) {
	case 0:
	case 1:
		return nested[0], nil
	default:
		// Several subdirectories each hold this workspace: they are separate
		// stacks. Loading one of them by accident would plan it against the
		// wrong state, so refuse to guess.
		return nil, fmt.Errorf(
			"workspace %q exists in several stacks (%s). Choose one with --stack <name>",
			workspace, strings.Join(nestedIn, ", "))
	}

	// Pass 2: fall back to .scute files directly in the project root.
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".scute") {
			files = append(files, filepath.Join(projectDir, e.Name()))
		}
	}
	return files, nil
}

// scuteFilesIn returns all .scute files directly inside dir.
func scuteFilesIn(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".scute") {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	return files
}

func typeHintName(tt TokenType) string {
	switch tt {
	case TYPE_STRING:
		return "string"
	case TYPE_NUMBER:
		return "number"
	case TYPE_BOOL:
		return "bool"
	case TYPE_LIST:
		return "list"
	case TYPE_MAP:
		return "map"
	case TYPE_ANY:
		return "any"
	}
	return "any"
}

// ─── Checker ──────────────────────────────────────────────────────────────────

// CheckResult is the output of `gecko check`
type CheckResult struct {
	Errors   []error
	Warnings []string
	Stats    CheckStats
	// Evaluated is the evaluated project when parsing succeeded, so callers
	// can run further checks (for example against providers).
	Evaluated *EvalResult
}

// CheckStats counts declarations in the project
type CheckStats struct {
	Files     int
	Spawns    int
	Habitats  int
	Marks     int
	Signals   int
}

// Check parses and validates all .scute files without running side effects.
func Check(projectDir, workspace string) *CheckResult {
	result := &CheckResult{}
	files, err := FindScuteFiles(projectDir, workspace)
	if err != nil {
		result.Errors = append(result.Errors, err)
		return result
	}
	result.Stats.Files = len(files)

	// Parse each file for statistics and syntax errors.
	parsedCleanly := true
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			result.Errors = append(result.Errors, err)
			parsedCleanly = false
			continue
		}
		prog, errs := ParseFile(string(src), f)
		if len(errs) > 0 {
			result.Errors = append(result.Errors, errs...)
			parsedCleanly = false
		}
		if prog == nil {
			continue
		}
		for _, stmt := range prog.Statements {
			switch stmt.(type) {
			case *SpawnBlock:
				result.Stats.Spawns++
			case *HabitatBlock:
				result.Stats.Habitats++
			case *MarkDecl:
				result.Stats.Marks++
			case *SignalBlock:
				result.Stats.Signals++
			}
		}
	}

	// Snack files that sit in the project are checked for syntax even when
	// nothing imports them yet.
	for _, f := range snackFilesUnder(projectDir) {
		src, err := os.ReadFile(f)
		if err != nil {
			result.Errors = append(result.Errors, err)
			continue
		}
		if _, errs := ParseSnackFile(string(src), f); len(errs) > 0 {
			result.Errors = append(result.Errors, errs...)
		}
	}

	// Then evaluate, which is what finds undefined references, wrong types,
	// duplicate names and broken snack imports. No provider is contacted.
	if parsedCleanly && len(files) > 0 {
		evaluated, errs := evalFiles(files, workspace, nil, "")
		result.Errors = append(result.Errors, errs...)
		result.Evaluated = evaluated
	}
	return result
}

// snackFilesUnder lists .snack files below dir, skipping tool directories.
func snackFilesUnder(dir string) []string {
	var files []string
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".gecko", "node_modules", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".snack") {
			files = append(files, path)
		}
		return nil
	})
	return files
}

// ─── Error Helpers ────────────────────────────────────────────────────────────

func countHardErrors(errs []error) int {
	count := 0
	for _, e := range errs {
		if e != nil {
			count++
		}
	}
	return count
}

func combineErrors(errs []error) error {
	var msgs []string
	for _, e := range errs {
		if e != nil {
			msgs = append(msgs, "  • "+e.Error())
		}
	}
	return fmt.Errorf("%d error(s) in Scute files:\n%s", len(msgs), strings.Join(msgs, "\n"))
}
