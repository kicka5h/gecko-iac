package lang

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gecko-iac/gecko/internal/core"
)

// SnackInstance holds the evaluated result of a single snack import —
// its spawned resources and emitted signal values.
type SnackInstance struct {
	Name      string           // local alias used in the .scute file
	Resources []ResourceResult // resources this snack contributes
	Signals   map[string]Value // emitted values accessible as snack_name.signal
}

// grantField is the reserved field of a snack import that lists the
// capabilities the importer hands to the snack:
//
//	snack "db" from "https://example.com/postgres.snack"
//	  grant: ["env", "secret"]
//	end
const grantField = "grant"

// snackCapabilities are the builtins that read from the machine running
// Gecko. Everything else in Scute is a pure function of its arguments.
var snackCapabilities = []string{"env", "file", "secret"}

// snackSandbox limits what code inside a snack may read.
//
// A snack never sees the importer's marks, camouflage or resources: it gets
// its declared params and nothing else. Snacks loaded from the local disk are
// the user's own code and may call env(), file() and secret(), with file()
// confined to the snack's directory. Snacks fetched from anywhere else get
// none of the three unless the import grants them by name.
type snackSandbox struct {
	source   string
	remote   bool
	granted  map[string]bool
	fileRoot string
}

func (s *snackSandbox) allows(capability string) bool {
	return !s.remote || s.granted[capability]
}

// sandboxAllows reports whether the code being evaluated may use a
// capability, recording an error at pos when it may not. Outside a snack
// everything is allowed.
func (e *Evaluator) sandboxAllows(pos Pos, capability string) bool {
	if e.sandbox == nil || e.sandbox.allows(capability) {
		return true
	}
	e.err(pos,
		"%s() is not available inside the remote snack %s. Remote snacks cannot read this machine's "+
			"environment, files or secrets unless the import grants it: add `grant: [%q]` to the snack block",
		capability, e.sandbox.source, capability)
	return false
}

// confineToRoot resolves path and rejects it unless it stays inside root.
// Symlinks are resolved first so a link cannot be used to step outside.
func confineToRoot(root, path string) (string, error) {
	if root == "" {
		return "", fmt.Errorf("no directory is available to read files from in this snack")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = r
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		abs = r
	}
	rel, err := filepath.Rel(absRoot, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("%q is outside %s; a snack may only read files in its own directory", path, absRoot)
	}
	return abs, nil
}

// EvalSnack resolves a SnackImport: fetches the .snack file, finds the right
// export block, binds caller-supplied params over defaults, evaluates all
// spawn and emit blocks in an isolated scope, and returns the instance.
func (e *Evaluator) EvalSnack(si *SnackImport) (*SnackInstance, error) {
	if si.Name == "" {
		return nil, fmt.Errorf("snack import needs an alias: snack \"name\" from \"source\"")
	}
	if e.snackAliases == nil {
		e.snackAliases = make(map[string]Pos)
	}
	if first, dup := e.snackAliases[si.Name]; dup {
		return nil, fmt.Errorf(
			"snack alias %q is already used at %s. Each import needs its own alias; to instantiate the "+
				"same export twice, write: snack \"other-alias\" from %q export %q",
			si.Name, first, si.Source, exportNameFor(si))
	}
	e.snackAliases[si.Name] = si.Pos

	callerDir := filepath.Dir(e.filename)
	fetcher := e.snackFetcher
	if fetcher == nil {
		fetcher = NewSnackFetcher(LockPathFor(callerDir))
	}

	// 1. Fetch the snack source. Remote sources are checked against, or
	// recorded in, the project's lock file.
	data, src, err := fetcher.Fetch(si.Source, callerDir)
	if err != nil {
		return nil, fmt.Errorf("snack %q: %w", si.Name, err)
	}
	if src != nil && src.Pinned {
		e.result.SnacksPinned = append(e.result.SnacksPinned, si.Source)
	}

	// 2. Parse the .snack file
	snackFile, parseErrs := ParseSnackFile(string(data), si.Source)
	if len(parseErrs) > 0 {
		return nil, fmt.Errorf("snack %q parse error: %v", si.Name, parseErrs[0])
	}

	// 3. Find the export: the one named in the import, else the one matching
	// the alias, else the only one in the file.
	var export *ExportBlock
	switch {
	case si.Export != "":
		export = findExport(snackFile, si.Export)
	default:
		export = findExport(snackFile, si.Name)
		if export == nil && len(snackFile.Exports) == 1 {
			export = snackFile.Exports[0]
		}
	}
	if export == nil {
		return nil, fmt.Errorf(
			"snack %q: no export named %q in %s\n  Available exports: %v",
			si.Name, exportNameFor(si), si.Source, exportNames(snackFile),
		)
	}

	// 4. Split the import's fields into the capability grant and the params.
	sandbox := &snackSandbox{source: si.Source, granted: map[string]bool{}}
	if src != nil {
		sandbox.remote = src.Kind != "local"
		if !sandbox.remote {
			sandbox.fileRoot = filepath.Dir(src.RawURL)
		}
	}
	overrides := make(map[string]*Field)
	for _, f := range si.Params {
		if f.Key == grantField {
			if err := e.readGrant(f, sandbox); err != nil {
				return nil, fmt.Errorf("snack %q: %w", si.Name, err)
			}
			continue
		}
		if _, dup := overrides[f.Key]; dup {
			return nil, fmt.Errorf("snack %q: param %q is set twice", si.Name, f.Key)
		}
		overrides[f.Key] = f
	}

	// 5. Build a child evaluator with an empty scope. The snack sees its
	// params and the workspace name, never the importer's variables.
	sourcePath := si.Source
	if src != nil && !sandbox.remote {
		sourcePath = src.RawURL
	}
	child := NewEvaluator(sourcePath)
	child.result.Workspace = e.result.Workspace
	child.namePrefix = e.namePrefix + si.Name + "-"
	child.sandbox = sandbox
	if sandbox.remote {
		// No directory of its own: relative file() paths resolve against the
		// granted root, or nowhere.
		child.baseDir = sandbox.fileRoot
	}

	// 6. Bind params. Overrides are the importer's expressions and are
	// evaluated in the importer's scope; defaults belong to the snack and are
	// evaluated inside it, so a default cannot reach the importer's data.
	declared := make(map[string]bool, len(export.Params))
	var paramDeps []core.ResourceID
	for _, pd := range export.Params {
		declared[pd.Name] = true
		var val Value
		if override, ok := overrides[pd.Name]; ok {
			val = e.evalExpr(override.Value)
			e.gatherDeps(override.Value, &paramDeps)
		} else if pd.Default != nil {
			val = child.evalExpr(pd.Default)
		} else {
			return nil, fmt.Errorf("snack %q: param %q has no default and was not set", si.Name, pd.Name)
		}
		child.marks[pd.Name] = val
		child.scope.set(pd.Name, val)
	}
	var unknown []string
	for k := range overrides {
		if !declared[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, fmt.Errorf("snack %q: %s does not declare param(s) %s (declared: %s)",
			si.Name, si.Source, strings.Join(unknown, ", "), strings.Join(paramNames(export), ", "))
	}

	// 7. Evaluate internal camouflage, then the spawn blocks. Resources get
	// the "<alias>-" prefix; references inside the snack use the short names.
	if export.Camo != nil {
		child.evalCamouflage(export.Camo)
	}
	for _, sb := range export.Spawns {
		child.evalSpawn(sb)
	}

	// 8. Evaluate emit blocks — these become the snack's signal surface
	signals := make(map[string]Value)
	for _, eb := range export.Emits {
		if eb.Value != nil {
			signals[eb.Name] = child.evalExpr(eb.Value)
		}
	}

	// 9. Anything that went wrong inside the snack is the importer's problem
	// too: report it rather than handing back resources with null fields.
	if len(child.errors) > 0 {
		e.errors = append(e.errors, child.errors...)
		return nil, fmt.Errorf("snack %q (%s) has %d error(s), listed above", si.Name, si.Source, len(child.errors))
	}

	// 10. Resources of this snack depend on whatever the importer's param
	// expressions referenced.
	resources := child.result.Resources
	if len(paramDeps) > 0 {
		for i := range resources {
			for _, dep := range paramDeps {
				if !containsID(resources[i].DependsOn, dep) {
					resources[i].DependsOn = append(resources[i].DependsOn, dep)
				}
			}
			resources[i].Args.DependsOn = resources[i].DependsOn
		}
	}

	return &SnackInstance{Name: si.Name, Resources: resources, Signals: signals}, nil
}

// readGrant parses `grant: ["env", "file", "secret"]` from a snack import.
func (e *Evaluator) readGrant(f *Field, sandbox *snackSandbox) error {
	val := e.evalExpr(f.Value)
	var names []Value
	switch v := val.(type) {
	case ListVal:
		names = v.V
	case StringVal:
		names = []Value{v}
	default:
		return fmt.Errorf("grant must be a list of capability names (%s)", strings.Join(snackCapabilities, ", "))
	}
	for _, n := range names {
		name := n.String()
		known := false
		for _, c := range snackCapabilities {
			if c == name {
				known = true
			}
		}
		if !known {
			return fmt.Errorf("unknown capability %q in grant (known: %s)", name, strings.Join(snackCapabilities, ", "))
		}
		sandbox.granted[name] = true
	}
	// A remote snack has no directory of its own; when file() is granted it
	// reads from the importing project's directory.
	if sandbox.remote && sandbox.granted["file"] {
		if dir, err := os.Getwd(); err == nil {
			sandbox.fileRoot = dir
		}
		if e.baseDir != "" {
			sandbox.fileRoot = e.baseDir
		}
	}
	return nil
}

func exportNameFor(si *SnackImport) string {
	if si.Export != "" {
		return si.Export
	}
	return si.Name
}

// findExport returns the export with the given name, or nil.
func findExport(sf *SnackFile, name string) *ExportBlock {
	for _, ex := range sf.Exports {
		if ex.Name == name {
			return ex
		}
	}
	return nil
}

func exportNames(sf *SnackFile) []string {
	names := make([]string, len(sf.Exports))
	for i, ex := range sf.Exports {
		names[i] = ex.Name
	}
	return names
}

func paramNames(ex *ExportBlock) []string {
	names := make([]string, len(ex.Params))
	for i, p := range ex.Params {
		names[i] = p.Name
	}
	return names
}
