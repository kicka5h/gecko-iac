package lang

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/gecko-iac/gecko/internal/core"
)

// ─── Values ───────────────────────────────────────────────────────────────────

type Value interface {
	valueType() string
	String() string
}

type (
	StringVal      struct{ V string }
	NumberVal      struct{ V float64 }
	BoolVal        struct{ V bool }
	NullVal        struct{}
	ListVal        struct{ V []Value }
	MapVal         struct{ V map[string]Value }
	ResourceRefVal struct {
		ID      core.ResourceID
		Outputs map[string]Value
	}
)

func (v StringVal) valueType() string      { return "string" }
func (v NumberVal) valueType() string      { return "number" }
func (v BoolVal) valueType() string        { return "bool" }
func (v NullVal) valueType() string        { return "null" }
func (v ListVal) valueType() string        { return "list" }
func (v MapVal) valueType() string         { return "map" }
func (v ResourceRefVal) valueType() string { return "resource" }

func (v StringVal) String() string      { return v.V }
func (v NumberVal) String() string      { return strconv.FormatFloat(v.V, 'f', -1, 64) }
func (v BoolVal) String() string        { return strconv.FormatBool(v.V) }
func (v NullVal) String() string        { return "null" }
func (v ResourceRefVal) String() string { return string(v.ID) }
func (v ListVal) String() string {
	parts := make([]string, len(v.V))
	for i, el := range v.V {
		parts[i] = el.String()
	}
	return "[" + strings.Join(parts, ", ") + "]"
}
func (v MapVal) String() string {
	var parts []string
	for k, val := range v.V {
		parts = append(parts, k+": "+val.String())
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// ─── Scope ────────────────────────────────────────────────────────────────────

type Scope struct {
	parent *Scope
	vars   map[string]Value
}

func newScope(parent *Scope) *Scope {
	return &Scope{parent: parent, vars: make(map[string]Value)}
}

func (s *Scope) set(name string, val Value) { s.vars[name] = val }

func (s *Scope) get(name string) (Value, bool) {
	if v, ok := s.vars[name]; ok {
		return v, true
	}
	if s.parent != nil {
		return s.parent.get(name)
	}
	return nil, false
}

// ─── Eval Result ──────────────────────────────────────────────────────────────

// EvalResult is the output of evaluating a .scute project
type EvalResult struct {
	ProjectName   string
	Workspace     string
	Providers     []ProviderResult
	Resources     []ResourceResult
	Outputs       map[string]Value
	Vars          map[string]Value
	BackendType   string                 // from store block, e.g. "local", "s3"
	BackendConfig map[string]interface{} // from store block fields
	// SnacksPinned lists remote snack sources this evaluation recorded in
	// the lock file for the first time.
	SnacksPinned []string
}

// ProviderResult is an evaluated provider configuration
type ProviderResult struct {
	Name   string
	Config map[string]interface{}
}

// ResourceResult is a fully-evaluated resource declaration
type ResourceResult struct {
	TypeStr   string
	Name      string
	Protected bool
	Args      core.ResourceArgs
	DependsOn []core.ResourceID
}

// ─── Evaluator ────────────────────────────────────────────────────────────────

// Evaluator walks a Scute AST and produces an EvalResult
type Evaluator struct {
	filename    string
	baseDir     string
	scope       *Scope
	errors      []error
	result      *EvalResult
	spawnByName map[string]*ResourceResult // for @ references
	marks       map[string]Value
	camouflage  map[string]Value

	// namePrefix is prepended to every resource this evaluator declares. A
	// snack instance sets it to "<alias>-" so its resources cannot collide
	// with the importer's, while references inside the snack keep using the
	// short names.
	namePrefix string
	// sandbox is non-nil while evaluating a snack and limits what its code
	// may read from the machine.
	sandbox *snackSandbox
	// snackAliases records the import aliases already used in this file.
	snackAliases map[string]Pos
	// snackFetcher overrides how snack sources are fetched and pinned.
	snackFetcher *SnackFetcher

	// overrides holds mark values given on the command line (--var). They
	// take precedence over GECKO_VAR_<NAME> and over defaults.
	overrides     map[string]string
	usedOverrides map[string]bool
	// declared remembers where each name was declared, to report duplicates.
	declared map[string]Pos
}

// SetSnackFetcher overrides how snack sources are fetched and pinned. By
// default they are pinned in the gecko.lock of the enclosing project.
func (e *Evaluator) SetSnackFetcher(f *SnackFetcher) { e.snackFetcher = f }

// SetOverrides supplies mark values from the command line.
func (e *Evaluator) SetOverrides(overrides map[string]string) {
	e.overrides = overrides
}

// declare records a declaration and reports an error when the same kind of
// thing was already declared under that name.
func (e *Evaluator) declare(kind, name string, pos Pos) bool {
	if e.declared == nil {
		e.declared = make(map[string]Pos)
	}
	key := kind + "\x00" + name
	if first, dup := e.declared[key]; dup {
		e.err(pos, "%s %q is already declared at %s", kind, name, first)
		return false
	}
	e.declared[key] = pos
	return true
}

// NewEvaluator creates an evaluator for a .scute file
func NewEvaluator(filename string) *Evaluator {
	scope := newScope(nil)
	return &Evaluator{
		filename:    filename,
		baseDir:     filepath.Dir(filename),
		scope:       scope,
		result:      &EvalResult{Outputs: make(map[string]Value), Vars: make(map[string]Value)},
		spawnByName: make(map[string]*ResourceResult),
		marks:       make(map[string]Value),
		camouflage:  make(map[string]Value),
	}
}

// Eval evaluates a Program and returns the result
func (e *Evaluator) Eval(prog *Program) (result *EvalResult, errs []error) {
	// Bad input must produce an error, never a crash.
	defer func() {
		if r := recover(); r != nil {
			e.errors = append(e.errors, &EvalError{
				Pos:     Pos{File: e.filename},
				Message: fmt.Sprintf("internal error while evaluating (%v). This is a bug in Gecko; please report it with the file that caused it", r),
			})
			result, errs = e.result, e.errors
		}
	}()

	// Pass 1: collect all mark declarations (so order doesn't matter)
	for _, stmt := range prog.Statements {
		if m, ok := stmt.(*MarkDecl); ok {
			e.evalMark(m)
		}
	}
	// Pass 2: evaluate everything else, each block after the blocks it
	// refers to, so declaration order does not matter.
	var rest []Node
	for _, stmt := range prog.Statements {
		if _, ok := stmt.(*MarkDecl); !ok {
			rest = append(rest, stmt)
		}
	}
	ordered, err := orderStatements(rest)
	if err != nil {
		e.errors = append(e.errors, err)
		return e.result, e.errors
	}
	for _, stmt := range ordered {
		e.evalTop(stmt)
	}
	e.reportUnusedOverrides()
	return e.result, e.errors
}

// reportUnusedOverrides flags --var names that match no mark, which is
// almost always a typo.
func (e *Evaluator) reportUnusedOverrides() {
	var unknown []string
	for name := range e.overrides {
		if !e.usedOverrides[name] {
			unknown = append(unknown, name)
		}
	}
	sort.Strings(unknown)
	for _, name := range unknown {
		e.err(Pos{File: e.filename}, "--var %s: no mark named %q is declared", name, name)
	}
}

func (e *Evaluator) err(pos Pos, format string, args ...interface{}) {
	e.errors = append(e.errors, &EvalError{Pos: pos, Message: fmt.Sprintf(format, args...)})
}

// ─── Top-Level ────────────────────────────────────────────────────────────────

func (e *Evaluator) evalTop(node Node) {
	switch n := node.(type) {
	case *TerritoryBlock:
		e.evalTerritory(n)
	case *HabitatBlock:
		e.evalHabitat(n)
	case *SpawnBlock:
		e.evalSpawn(n)
	case *CamouflageBlock:
		e.evalCamouflage(n)
	case *SignalBlock:
		e.evalSignal(n)
	case *StoreBlock:
		e.evalStore(n)
	case *SnackImport:
		inst, err := e.EvalSnack(n)
		if err != nil {
			e.errors = append(e.errors, &EvalError{Pos: n.Pos, Message: err.Error()})
			return
		}
		// Merge snack's resources into our result
		e.result.Resources = append(e.result.Resources, inst.Resources...)
		// Register snack's emitted signals as a map in scope: snack_name.signal
		sigMap := make(map[string]Value, len(inst.Signals))
		for k, v := range inst.Signals {
			sigMap[k] = v
		}
		e.scope.set(n.Name, MapVal{V: sigMap})
	}
}

func (e *Evaluator) evalTerritory(b *TerritoryBlock) {
	e.result.ProjectName = b.Name
	for _, f := range b.Fields {
		val := e.evalExpr(f.Value)
		if f.Key == "workspace" {
			e.result.Workspace = val.String()
			e.scope.set("workspace", val)
		}
	}
}

func (e *Evaluator) evalHabitat(b *HabitatBlock) {
	if !e.declare("habitat", b.Name, b.Pos) {
		return
	}
	config := make(map[string]interface{})
	for _, f := range b.Fields {
		config[f.Key] = toInterface(e.evalExpr(f.Value))
	}
	e.result.Providers = append(e.result.Providers, ProviderResult{
		Name:   b.Name,
		Config: config,
	})
}

func (e *Evaluator) evalStore(b *StoreBlock) {
	e.result.BackendType = b.Type
	cfg := make(map[string]interface{})
	for _, f := range b.Fields {
		cfg[f.Key] = toInterface(e.evalExpr(f.Value))
	}
	e.result.BackendConfig = cfg
}

func (e *Evaluator) evalMark(m *MarkDecl) {
	if !e.declare("mark", m.Name, m.Pos) {
		return
	}
	envKey := "GECKO_VAR_" + strings.ToUpper(strings.ReplaceAll(m.Name, "-", "_"))

	// Precedence: --var, then GECKO_VAR_<NAME>, then the default.
	var val Value = NullVal{}
	switch {
	case hasKey(e.overrides, m.Name):
		if e.usedOverrides == nil {
			e.usedOverrides = make(map[string]bool)
		}
		e.usedOverrides[m.Name] = true
		parsed, err := parseOverride(e.overrides[m.Name], m.TypeHint)
		if err != nil {
			e.err(m.Pos, "--var %s: %v", m.Name, err)
			return
		}
		val = parsed
	case os.Getenv(envKey) != "":
		parsed, err := parseOverride(os.Getenv(envKey), m.TypeHint)
		if err != nil {
			e.err(m.Pos, "%s: %v", envKey, err)
			return
		}
		val = parsed
	case m.Default != nil:
		val = e.evalExpr(m.Default)
		coerced, ok := coerceToHint(val, m.TypeHint)
		if !ok {
			e.err(m.Pos, "mark %q is declared as %s but its default is a %s", m.Name, typeHintName(m.TypeHint), val.valueType())
			return
		}
		val = coerced
	default:
		e.err(m.Pos, "mark %q has no value: give it a default, set %s, or pass --var %s=<value>", m.Name, envKey, m.Name)
		return
	}

	e.marks[m.Name] = val
	e.result.Vars[m.Name] = val
	e.scope.set(m.Name, val)
	e.scope.set("mark", MapVal{V: e.markMap()})
}

func hasKey(m map[string]string, k string) bool {
	_, ok := m[k]
	return ok
}

// coerceToHint checks a value against a mark's declared type. A string that
// reads as a number or boolean is accepted for those types, because values
// from env() arrive as strings. Null is accepted for any type.
func coerceToHint(v Value, hint TokenType) (Value, bool) {
	if _, isNull := v.(NullVal); isNull {
		return v, true
	}
	switch hint {
	case TYPE_STRING:
		_, ok := v.(StringVal)
		return v, ok
	case TYPE_NUMBER:
		switch t := v.(type) {
		case NumberVal:
			return v, true
		case StringVal:
			if f, err := strconv.ParseFloat(strings.TrimSpace(t.V), 64); err == nil {
				return NumberVal{V: f}, true
			}
		}
		return v, false
	case TYPE_BOOL:
		switch t := v.(type) {
		case BoolVal:
			return v, true
		case StringVal:
			if b, err := strconv.ParseBool(strings.TrimSpace(t.V)); err == nil {
				return BoolVal{V: b}, true
			}
		}
		return v, false
	case TYPE_LIST:
		_, ok := v.(ListVal)
		return v, ok
	case TYPE_MAP:
		_, ok := v.(MapVal)
		return v, ok
	}
	return v, true // any, or no type declared
}

// parseOverride turns text from --var or the environment into a value of the
// mark's declared type. Lists and maps are given as JSON.
func parseOverride(raw string, hint TokenType) (Value, error) {
	switch hint {
	case TYPE_NUMBER:
		f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil {
			return nil, fmt.Errorf("%q is not a number", raw)
		}
		return NumberVal{V: f}, nil
	case TYPE_BOOL:
		b, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("%q is not a boolean (use true or false)", raw)
		}
		return BoolVal{V: b}, nil
	case TYPE_LIST, TYPE_MAP:
		var decoded interface{}
		if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
			return nil, fmt.Errorf("%q is not valid JSON for a %s", raw, typeHintName(hint))
		}
		v := fromInterface(decoded)
		if _, ok := coerceToHint(v, hint); !ok {
			return nil, fmt.Errorf("%q is not a %s", raw, typeHintName(hint))
		}
		return v, nil
	}
	return StringVal{V: raw}, nil
}

// fromInterface converts decoded JSON into a Value.
func fromInterface(v interface{}) Value {
	switch t := v.(type) {
	case nil:
		return NullVal{}
	case string:
		return StringVal{V: t}
	case float64:
		return NumberVal{V: t}
	case bool:
		return BoolVal{V: t}
	case []interface{}:
		out := make([]Value, len(t))
		for i, el := range t {
			out[i] = fromInterface(el)
		}
		return ListVal{V: out}
	case map[string]interface{}:
		out := make(map[string]Value, len(t))
		for k, el := range t {
			out[k] = fromInterface(el)
		}
		return MapVal{V: out}
	}
	return NullVal{}
}

func (e *Evaluator) markMap() map[string]Value {
	m := make(map[string]Value, len(e.marks))
	for k, v := range e.marks {
		m[k] = v
	}
	return m
}

func (e *Evaluator) evalCamouflage(b *CamouflageBlock) {
	for _, f := range b.Fields {
		val := e.evalExpr(f.Value)
		e.camouflage[f.Key] = val
		e.scope.set(f.Key, val) // camouflage values are directly in scope
	}
	e.scope.set("camouflage", MapVal{V: e.camouflageMap()})
}

func (e *Evaluator) camouflageMap() map[string]Value {
	m := make(map[string]Value, len(e.camouflage))
	for k, v := range e.camouflage {
		m[k] = v
	}
	return m
}

func (e *Evaluator) evalSignal(b *SignalBlock) {
	if !e.declare("signal", b.Name, b.Pos) {
		return
	}
	if b.Value != nil {
		e.result.Outputs[b.Name] = e.evalExpr(b.Value)
	}
}

// ─── Spawn Evaluation ─────────────────────────────────────────────────────────

func (e *Evaluator) evalSpawn(b *SpawnBlock) {
	if b.Across != nil {
		e.evalSpawnAcross(b)
		return
	}

	// Evaluate explicit needs declarations
	var deps []core.ResourceID
	e.collectNeeds(b, &deps)

	inputs := make(core.Inputs)
	e.collectFields(b.Fields, b.Whens, inputs, &deps)

	// A resource is referred to by name alone (@name), so names must be
	// unique whatever the type.
	if !e.declare("resource", b.Name, b.Pos) {
		return
	}
	fullName := e.namePrefix + b.Name
	rr := &ResourceResult{
		TypeStr:   b.TypeStr,
		Name:      fullName,
		Protected: b.Protected,
		DependsOn: deps,
		Args: core.ResourceArgs{
			Type:      core.ResourceType(b.TypeStr),
			Name:      fullName,
			Inputs:    inputs,
			DependsOn: deps,
			Protected: b.Protected,
		},
	}

	// References use the name as written in this file; the resource itself
	// carries the prefixed name.
	e.spawnByName[b.Name] = rr
	// Register the spawn in scope so future @name references resolve
	e.scope.set(b.Name, ResourceRefVal{
		ID:      core.ResourceID(fmt.Sprintf("%s::%s", b.TypeStr, fullName)),
		Outputs: make(map[string]Value),
	})

	e.result.Resources = append(e.result.Resources, *rr)
}

func (e *Evaluator) evalSpawnAcross(b *SpawnBlock) {
	iter := e.evalExpr(b.Across)

	var items []Value
	switch iv := iter.(type) {
	case ListVal:
		items = iv.V
	case MapVal:
		// Sorted, so the order of instances is the same on every run.
		keys := make([]string, 0, len(iv.V))
		for k := range iv.V {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			items = append(items, MapVal{V: map[string]Value{"key": StringVal{k}, "value": iv.V[k]}})
		}
	default:
		e.err(b.Pos, "across requires a list or map, got %s", iter.valueType())
		return
	}

	for _, item := range items {
		child := newScope(e.scope)
		// item is the direct element; item.key/item.value for maps
		child.set("item", item)
		if mv, ok := item.(MapVal); ok {
			if k, ok2 := mv.V["key"]; ok2 {
				child.set("item.key", k)
			}
			if v, ok2 := mv.V["value"]; ok2 {
				child.set("item.value", v)
			}
		}

		savedScope := e.scope
		e.scope = child

		// An instance is identified by its item, never by its position, so
		// adding or removing an item leaves the other instances alone.
		key, keyErr := acrossKey(item)
		if keyErr != nil {
			e.err(b.Pos, "spawn %q across: %v", b.Name, keyErr)
			e.scope = savedScope
			continue
		}
		suffix := "-" + key
		instanceName := e.namePrefix + b.Name + suffix
		if !e.declare("resource", b.Name+suffix, b.Pos) {
			e.scope = savedScope
			continue
		}

		var deps []core.ResourceID
		e.collectNeeds(b, &deps)
		inputs := make(core.Inputs)
		e.collectFields(b.Fields, b.Whens, inputs, &deps)

		rr := ResourceResult{
			TypeStr:   b.TypeStr,
			Name:      instanceName,
			Protected: b.Protected,
			DependsOn: deps,
			Args: core.ResourceArgs{
				Type:      core.ResourceType(b.TypeStr),
				Name:      instanceName,
				Inputs:    inputs,
				DependsOn: deps,
				Protected: b.Protected,
			},
		}
		e.result.Resources = append(e.result.Resources, rr)
		e.scope = savedScope
	}
}

// collectFields evaluates fields and when blocks into inputs map
func (e *Evaluator) collectFields(fields []*Field, whens []*WhenBlock, inputs core.Inputs, deps *[]core.ResourceID) {
	for _, f := range fields {
		val := e.evalExpr(f.Value)
		inputs[f.Key] = toInterface(val)
		e.gatherDeps(f.Value, deps)
	}
	for _, w := range whens {
		cond := e.evalExpr(w.Condition)
		active := isTruthy(cond)
		if w.Negate {
			active = !active
		}
		chosen := w.Then
		if !active {
			chosen = w.Else
		}
		for _, f := range chosen {
			val := e.evalExpr(f.Value)
			inputs[f.Key] = toInterface(val)
			e.gatherDeps(f.Value, deps)
		}
	}
}

// gatherDeps walks an expression looking for @resource references to auto-dep
func (e *Evaluator) gatherDeps(node Node, deps *[]core.ResourceID) {
	if node == nil {
		return
	}
	// Walk the whole expression: a reference counts wherever it appears,
	// including inside function calls, conditionals and parentheses.
	u := newUses()
	u.expr(node)
	names := make([]string, 0, len(u.resources))
	for name := range u.resources {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		rr, ok := e.spawnByName[name]
		if !ok {
			continue
		}
		id := core.ResourceID(fmt.Sprintf("%s::%s", rr.TypeStr, rr.Name))
		if !containsID(*deps, id) {
			*deps = append(*deps, id)
		}
	}
}

// ─── Expression Evaluation ────────────────────────────────────────────────────

func (e *Evaluator) evalExpr(node Node) Value {
	if node == nil {
		return NullVal{}
	}
	switch n := node.(type) {
	case *StringLiteral:
		return e.evalString(n)
	case *NumberLiteral:
		return NumberVal{V: n.Value}
	case *BoolLiteral:
		return BoolVal{V: n.Value}
	case *NullLiteral:
		return NullVal{}
	case *ArrayLiteral:
		vals := make([]Value, len(n.Elements))
		for i, el := range n.Elements {
			vals[i] = e.evalExpr(el)
		}
		return ListVal{V: vals}
	case *SubBlock:
		m := make(map[string]Value)
		for _, f := range n.Fields {
			m[f.Key] = e.evalExpr(f.Value)
		}
		return MapVal{V: m}
	case *ResourceRef:
		return e.evalResourceRef(n)
	case *Reference:
		return e.evalRef(n)
	case *FunctionCall:
		return e.evalFn(n)
	case *BinaryExpr:
		return e.evalBinary(n)
	case *UnaryExpr:
		return e.evalUnary(n)
	case *TernaryExpr:
		if isTruthy(e.evalExpr(n.Condition)) {
			return e.evalExpr(n.Then)
		}
		return e.evalExpr(n.Else)
	case *PipeExpr:
		left := e.evalExpr(n.Left)
		if _, isNull := left.(NullVal); isNull {
			return e.evalExpr(n.Right)
		}
		if sv, ok := left.(StringVal); ok && sv.V == "" {
			return e.evalExpr(n.Right)
		}
		return left
	case *ParenExpr:
		return e.evalExpr(n.Expr)
	case *RangeExpr:
		sv := e.evalExpr(n.Start)
		ev := e.evalExpr(n.End)
		sn, sok := sv.(NumberVal)
		en, eok := ev.(NumberVal)
		if !sok || !eok {
			e.err(n.Pos, "range expression requires numbers, got %s..%s", sv.valueType(), ev.valueType())
			return NullVal{}
		}
		start, end := int(sn.V), int(en.V)
		if end-start >= maxRangeLen {
			e.err(n.Pos, "range %d..%d has more than %d elements", start, end, maxRangeLen)
			return NullVal{}
		}
		var vals []Value
		for i := start; i <= end; i++ {
			vals = append(vals, NumberVal{V: float64(i)})
		}
		return ListVal{V: vals}
	}
	return NullVal{}
}

func (e *Evaluator) evalString(n *StringLiteral) Value {
	var sb strings.Builder
	for _, p := range n.Parts {
		if p.IsInterp {
			sb.WriteString(e.evalExpr(p.Expr).String())
		} else {
			sb.WriteString(p.Text)
		}
	}
	return StringVal{V: sb.String()}
}

func (e *Evaluator) evalResourceRef(n *ResourceRef) Value {
	// Resolve @name against known spawns
	if rr, ok := e.spawnByName[n.Name]; ok {
		id := core.ResourceID(fmt.Sprintf("%s::%s", rr.TypeStr, rr.Name))
		if n.Field == "" {
			return ResourceRefVal{ID: id, Outputs: make(map[string]Value)}
		}
		// Return a lazy output placeholder — real value resolved post-apply
		return StringVal{V: fmt.Sprintf("${%s.%s}", string(id), n.Field)}
	}
	// Not yet defined — return a forward-reference placeholder
	ref := "@" + n.Name
	if n.Field != "" {
		ref += "." + n.Field
	}
	e.err(n.Pos, "undefined resource reference: %s (resource %q not declared yet)", ref, n.Name)
	return NullVal{}
}

func (e *Evaluator) evalRef(n *Reference) Value {
	if len(n.Parts) == 0 {
		return NullVal{}
	}
	root := n.Parts[0]

	// item — only valid inside across
	if root == "item" {
		if v, ok := e.scope.get("item"); ok {
			return navPath(v, n.Parts[1:])
		}
		e.err(n.Pos, "'item' is only available inside an 'across' block")
		return NullVal{}
	}

	// env.NAME
	if root == "env" && len(n.Parts) > 1 {
		if !e.sandboxAllows(n.Pos, "env") {
			return NullVal{}
		}
		return StringVal{V: os.Getenv(n.Parts[1])}
	}

	// workspace shorthand
	if root == "workspace" {
		return StringVal{V: e.result.Workspace}
	}

	// Camouflage access: camouflage.is_prod or just is_prod (if in scope)
	if root == "camouflage" && len(n.Parts) > 1 {
		if v, ok := e.camouflage[n.Parts[1]]; ok {
			return navPath(v, n.Parts[2:])
		}
		e.err(n.Pos, "undefined camouflage value: %s", n.Parts[1])
		return NullVal{}
	}

	// Direct mark access: replicas, app_name, etc.
	if v, ok := e.scope.get(root); ok {
		return navPath(v, n.Parts[1:])
	}

	// Names may contain '-', so `replicas-1` is one name, not a subtraction.
	if i := strings.Index(root, "-"); i > 0 {
		if _, defined := e.scope.get(root[:i]); defined {
			e.err(n.Pos, "undefined reference: %s. Names may contain '-', so this is read as one name; "+
				"for subtraction put spaces around the operator: %s - %s",
				joinDots(n.Parts), root[:i], root[i+1:])
			return NullVal{}
		}
	}
	e.err(n.Pos, "undefined reference: %s", joinDots(n.Parts))
	return NullVal{}
}

func navPath(v Value, path []string) Value {
	for _, key := range path {
		switch mv := v.(type) {
		case MapVal:
			if sub, ok := mv.V[key]; ok {
				v = sub
			} else {
				return NullVal{}
			}
		case ResourceRefVal:
			if sub, ok := mv.Outputs[key]; ok {
				v = sub
			} else {
				return StringVal{V: fmt.Sprintf("${ref.%s}", key)}
			}
		default:
			return NullVal{}
		}
	}
	return v
}

func (e *Evaluator) evalBinary(n *BinaryExpr) Value {
	l := e.evalExpr(n.Left)
	r := e.evalExpr(n.Right)
	switch n.Op {
	case "+":
		if lv, ok := l.(NumberVal); ok {
			if rv, ok := r.(NumberVal); ok {
				return NumberVal{V: lv.V + rv.V}
			}
		}
		if isNull(l) || isNull(r) {
			e.err(n.Pos, "operator + cannot be applied to null (%s + %s)", l.valueType(), r.valueType())
			return NullVal{}
		}
		return StringVal{V: l.String() + r.String()}
	case "-", "*", "/", "%":
		lv, lok := l.(NumberVal)
		rv, rok := r.(NumberVal)
		if !lok || !rok {
			e.err(n.Pos, "operator %s needs two numbers, got %s and %s", n.Op, l.valueType(), r.valueType())
			return NullVal{}
		}
		switch n.Op {
		case "-":
			return NumberVal{V: lv.V - rv.V}
		case "*":
			return NumberVal{V: lv.V * rv.V}
		case "/":
			if rv.V == 0 {
				e.err(n.Pos, "division by zero")
				return NullVal{}
			}
			return NumberVal{V: lv.V / rv.V}
		default:
			if rv.V == 0 {
				e.err(n.Pos, "modulo by zero")
				return NullVal{}
			}
			return NumberVal{V: math.Mod(lv.V, rv.V)}
		}
	case "==":
		return BoolVal{V: valEq(l, r)}
	case "!=":
		return BoolVal{V: !valEq(l, r)}
	case "<":
		return BoolVal{V: cmpNum(l, r) < 0}
	case ">":
		return BoolVal{V: cmpNum(l, r) > 0}
	case "<=":
		return BoolVal{V: cmpNum(l, r) <= 0}
	case ">=":
		return BoolVal{V: cmpNum(l, r) >= 0}
	case "&&":
		return BoolVal{V: isTruthy(l) && isTruthy(r)}
	case "||":
		return BoolVal{V: isTruthy(l) || isTruthy(r)}
	}
	return NullVal{}
}

func (e *Evaluator) evalUnary(n *UnaryExpr) Value {
	v := e.evalExpr(n.Expr)
	switch n.Op {
	case "!", "not":
		return BoolVal{V: !isTruthy(v)}
	case "-":
		if nv, ok := v.(NumberVal); ok {
			return NumberVal{V: -nv.V}
		}
	}
	return NullVal{}
}

// ─── Built-in Functions ───────────────────────────────────────────────────────

func (e *Evaluator) evalFn(n *FunctionCall) Value {
	arg := func(i int) Value {
		if i < len(n.Args) {
			return e.evalExpr(n.Args[i])
		}
		return NullVal{}
	}
	argStr := func(i int) string { return arg(i).String() }

	if ar, known := builtinArity[n.Name]; known {
		if len(n.Args) < ar.min || (ar.max >= 0 && len(n.Args) > ar.max) {
			e.err(n.Pos, "%s() takes %s, got %d", n.Name, ar.describe(), len(n.Args))
			return NullVal{}
		}
	}

	switch n.Name {
	// ── Environment & Secrets ──────────────────────────────────────────────
	case "env":
		if !e.sandboxAllows(n.Pos, "env") {
			return NullVal{}
		}
		return StringVal{V: os.Getenv(argStr(0))}

	case "secret":
		if !e.sandboxAllows(n.Pos, "secret") {
			return NullVal{}
		}
		// Resolved by secrets backend at apply-time; return a typed sentinel
		return StringVal{V: fmt.Sprintf("${secret:%s}", argStr(0))}

	case "file":
		if !e.sandboxAllows(n.Pos, "file") {
			return NullVal{}
		}
		path := argStr(0)
		if !filepath.IsAbs(path) {
			path = filepath.Join(e.baseDir, path)
		}
		if e.sandbox != nil {
			confined, err := confineToRoot(e.sandbox.fileRoot, path)
			if err != nil {
				e.err(n.Pos, "file(): %v", err)
				return NullVal{}
			}
			path = confined
		}
		data, err := os.ReadFile(path)
		if err != nil {
			e.err(n.Pos, "file(): cannot read %q: %v", path, err)
			return NullVal{}
		}
		return StringVal{V: string(data)}

	// ── Type Conversions ───────────────────────────────────────────────────
	case "str", "tostring":
		return StringVal{V: argStr(0)}
	case "num", "tonumber":
		f, err := strconv.ParseFloat(argStr(0), 64)
		if err != nil {
			e.err(n.Pos, "num(): %q is not a number", argStr(0))
			return NullVal{}
		}
		return NumberVal{V: f}
	case "flag", "tobool":
		v := arg(0)
		return BoolVal{V: isTruthy(v)}

	// ── String Functions ───────────────────────────────────────────────────
	case "upper":
		return StringVal{V: strings.ToUpper(argStr(0))}
	case "lower":
		return StringVal{V: strings.ToLower(argStr(0))}
	case "trim":
		return StringVal{V: strings.TrimSpace(argStr(0))}
	case "replace":
		return StringVal{V: strings.ReplaceAll(argStr(0), argStr(1), argStr(2))}
	case "split":
		parts := strings.Split(argStr(1), argStr(0))
		vals := make([]Value, len(parts))
		for i, p := range parts {
			vals[i] = StringVal{V: p}
		}
		return ListVal{V: vals}
	case "join":
		if lv, ok := arg(1).(ListVal); ok {
			parts := make([]string, len(lv.V))
			for i, v := range lv.V {
				parts[i] = v.String()
			}
			return StringVal{V: strings.Join(parts, argStr(0))}
		}
		return NullVal{}
	case "contains":
		s := argStr(0)
		sub := argStr(1)
		return BoolVal{V: strings.Contains(s, sub)}
	case "starts_with":
		return BoolVal{V: strings.HasPrefix(argStr(0), argStr(1))}
	case "ends_with":
		return BoolVal{V: strings.HasSuffix(argStr(0), argStr(1))}
	case "fmt", "format":
		iargs := make([]interface{}, len(n.Args)-1)
		for i := range iargs {
			iargs[i] = argStr(i + 1)
		}
		return StringVal{V: fmt.Sprintf(argStr(0), iargs...)}

	// ── List Functions ─────────────────────────────────────────────────────
	case "len", "length":
		switch v := arg(0).(type) {
		case StringVal:
			return NumberVal{V: float64(len(v.V))}
		case ListVal:
			return NumberVal{V: float64(len(v.V))}
		case MapVal:
			return NumberVal{V: float64(len(v.V))}
		}
		return NumberVal{}
	case "range":
		a0, a1 := arg(0), arg(1)
		sn, sok := a0.(NumberVal)
		en, eok := a1.(NumberVal)
		if !sok || !eok {
			e.err(n.Pos, "range() requires numbers, got %s and %s", a0.valueType(), a1.valueType())
			return NullVal{}
		}
		start, end := int(sn.V), int(en.V)
		if end-start > maxRangeLen {
			e.err(n.Pos, "range(%d, %d) has more than %d elements", start, end, maxRangeLen)
			return NullVal{}
		}
		var vals []Value
		for i := start; i < end; i++ {
			vals = append(vals, NumberVal{V: float64(i)})
		}
		return ListVal{V: vals}
	case "concat":
		var result []Value
		for _, a := range n.Args {
			if lv, ok := e.evalExpr(a).(ListVal); ok {
				result = append(result, lv.V...)
			}
		}
		return ListVal{V: result}
	case "flatten":
		var result []Value
		flattenInto(arg(0), &result)
		return ListVal{V: result}
	case "unique":
		seen := make(map[string]bool)
		var result []Value
		if lv, ok := arg(0).(ListVal); ok {
			for _, v := range lv.V {
				k := v.String()
				if !seen[k] {
					seen[k] = true
					result = append(result, v)
				}
			}
		}
		return ListVal{V: result}
	case "first":
		if lv, ok := arg(0).(ListVal); ok && len(lv.V) > 0 {
			return lv.V[0]
		}
		return NullVal{}
	case "last":
		if lv, ok := arg(0).(ListVal); ok && len(lv.V) > 0 {
			return lv.V[len(lv.V)-1]
		}
		return NullVal{}
	case "in_list":
		target := arg(0)
		if lv, ok := arg(1).(ListVal); ok {
			for _, v := range lv.V {
				if valEq(v, target) {
					return BoolVal{V: true}
				}
			}
		}
		return BoolVal{V: false}

	// ── Map Functions ──────────────────────────────────────────────────────
	case "keys":
		if mv, ok := arg(0).(MapVal); ok {
			var keys []Value
			for k := range mv.V {
				keys = append(keys, StringVal{V: k})
			}
			return ListVal{V: keys}
		}
		return NullVal{}
	case "values":
		if mv, ok := arg(0).(MapVal); ok {
			var vals []Value
			for _, v := range mv.V {
				vals = append(vals, v)
			}
			return ListVal{V: vals}
		}
		return NullVal{}
	case "merge":
		result := make(map[string]Value)
		for _, a := range n.Args {
			if mv, ok := e.evalExpr(a).(MapVal); ok {
				for k, v := range mv.V {
					result[k] = v
				}
			}
		}
		return MapVal{V: result}
	case "pick":
		// pick(map, key1, key2, ...) → new map with only those keys
		if mv, ok := arg(0).(MapVal); ok {
			result := make(map[string]Value)
			for _, a := range n.Args[1:] {
				k := e.evalExpr(a).String()
				if v, ok := mv.V[k]; ok {
					result[k] = v
				}
			}
			return MapVal{V: result}
		}
		return NullVal{}

	// ── Encoding ───────────────────────────────────────────────────────────
	case "json":
		return StringVal{V: jsonVal(arg(0))}
	case "base64":
		return StringVal{V: simpleB64(argStr(0))}
	case "yaml_label":
		// Formats a map as k: v YAML labels for proxmox
		if mv, ok := arg(0).(MapVal); ok {
			var lines []string
			for k, v := range mv.V {
				lines = append(lines, fmt.Sprintf("%s: %s", k, v.String()))
			}
			return StringVal{V: strings.Join(lines, "\n")}
		}
		return StringVal{V: ""}

	// ── Math ───────────────────────────────────────────────────────────────
	case "max":
		if len(n.Args) == 0 {
			return NullVal{}
		}
		best := e.evalExpr(n.Args[0])
		for _, a := range n.Args[1:] {
			v := e.evalExpr(a)
			if cmpNum(v, best) > 0 {
				best = v
			}
		}
		return best
	case "min":
		if len(n.Args) == 0 {
			return NullVal{}
		}
		best := e.evalExpr(n.Args[0])
		for _, a := range n.Args[1:] {
			v := e.evalExpr(a)
			if cmpNum(v, best) < 0 {
				best = v
			}
		}
		return best
	case "abs":
		if nv, ok := arg(0).(NumberVal); ok {
			return NumberVal{V: math.Abs(nv.V)}
		}
		return NullVal{}
	case "ceil":
		if nv, ok := arg(0).(NumberVal); ok {
			return NumberVal{V: math.Ceil(nv.V)}
		}
		return NullVal{}
	case "floor":
		if nv, ok := arg(0).(NumberVal); ok {
			return NumberVal{V: math.Floor(nv.V)}
		}
		return NullVal{}

	// ── Nullability ────────────────────────────────────────────────────────
	case "coalesce":
		for _, a := range n.Args {
			v := e.evalExpr(a)
			if _, isNull := v.(NullVal); !isNull {
				if sv, ok := v.(StringVal); ok && sv.V == "" {
					continue
				}
				return v
			}
		}
		return NullVal{}
	case "defined":
		v := arg(0)
		_, isNull := v.(NullVal)
		return BoolVal{V: !isNull}
	case "default":
		v := arg(0)
		if _, isNull := v.(NullVal); isNull {
			return arg(1)
		}
		if sv, ok := v.(StringVal); ok && sv.V == "" {
			return arg(1)
		}
		return v
	}

	e.err(n.Pos, "unknown function: %s() — check the Scute standard library", n.Name)
	return NullVal{}
}

// ─── Helpers ──────────────────────────────────────────────────────────────────

func isTruthy(v Value) bool {
	switch vv := v.(type) {
	case BoolVal:
		return vv.V
	case NullVal:
		return false
	case NumberVal:
		return vv.V != 0
	case StringVal:
		return vv.V != ""
	case ListVal:
		return len(vv.V) > 0
	case MapVal:
		return len(vv.V) > 0
	}
	return false
}

func valEq(a, b Value) bool {
	switch av := a.(type) {
	case StringVal:
		bv, ok := b.(StringVal)
		return ok && av.V == bv.V
	case NumberVal:
		bv, ok := b.(NumberVal)
		return ok && av.V == bv.V
	case BoolVal:
		bv, ok := b.(BoolVal)
		return ok && av.V == bv.V
	case NullVal:
		_, ok := b.(NullVal)
		return ok
	}
	return false
}

func cmpNum(a, b Value) int {
	an, aok := a.(NumberVal)
	bn, bok := b.(NumberVal)
	if aok && bok {
		if an.V < bn.V {
			return -1
		}
		if an.V > bn.V {
			return 1
		}
		return 0
	}
	return strings.Compare(a.String(), b.String())
}

func toInterface(v Value) interface{} {
	switch vv := v.(type) {
	case StringVal:
		return vv.V
	case NumberVal:
		if vv.V == math.Trunc(vv.V) {
			return int(vv.V)
		}
		return vv.V
	case BoolVal:
		return vv.V
	case NullVal:
		return nil
	case ListVal:
		r := make([]interface{}, len(vv.V))
		for i, el := range vv.V {
			r[i] = toInterface(el)
		}
		return r
	case MapVal:
		r := make(map[string]interface{}, len(vv.V))
		for k, val := range vv.V {
			r[k] = toInterface(val)
		}
		return r
	case ResourceRefVal:
		return string(vv.ID)
	}
	return nil
}

func containsID(ids []core.ResourceID, id core.ResourceID) bool {
	for _, existing := range ids {
		if existing == id {
			return true
		}
	}
	return false
}

func jsonVal(v Value) string {
	switch vv := v.(type) {
	case StringVal:
		return strconv.Quote(vv.V)
	case NumberVal:
		return vv.String()
	case BoolVal:
		return strconv.FormatBool(vv.V)
	case NullVal:
		return "null"
	case ListVal:
		parts := make([]string, len(vv.V))
		for i, el := range vv.V {
			parts[i] = jsonVal(el)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case MapVal:
		var parts []string
		for k, val := range vv.V {
			parts = append(parts, strconv.Quote(k)+":"+jsonVal(val))
		}
		return "{" + strings.Join(parts, ",") + "}"
	}
	return "null"
}

func flattenInto(v Value, out *[]Value) {
	if lv, ok := v.(ListVal); ok {
		for _, el := range lv.V {
			flattenInto(el, out)
		}
	} else {
		*out = append(*out, v)
	}
}

var b64chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

func simpleB64(s string) string {
	data := []byte(s)
	var sb strings.Builder
	for i := 0; i < len(data); i += 3 {
		b0 := data[i]
		var b1, b2 byte
		if i+1 < len(data) {
			b1 = data[i+1]
		}
		if i+2 < len(data) {
			b2 = data[i+2]
		}
		sb.WriteByte(b64chars[b0>>2])
		sb.WriteByte(b64chars[((b0&3)<<4)|(b1>>4)])
		if i+1 < len(data) {
			sb.WriteByte(b64chars[((b1&15)<<2)|(b2>>6)])
		} else {
			sb.WriteByte('=')
		}
		if i+2 < len(data) {
			sb.WriteByte(b64chars[b2&63])
		} else {
			sb.WriteByte('=')
		}
	}
	return sb.String()
}

// arity is the number of arguments a builtin accepts; max < 0 means any
// number at or above min.
type arity struct{ min, max int }

func (a arity) describe() string {
	plural := func(n int) string {
		if n == 1 {
			return "1 argument"
		}
		return fmt.Sprintf("%d arguments", n)
	}
	switch {
	case a.max < 0:
		return "at least " + plural(a.min)
	case a.min == a.max:
		return plural(a.min)
	default:
		return fmt.Sprintf("%d to %d arguments", a.min, a.max)
	}
}

var builtinArity = map[string]arity{
	"env": {1, 1}, "secret": {1, 1}, "file": {1, 1},
	"str": {1, 1}, "tostring": {1, 1}, "num": {1, 1}, "tonumber": {1, 1}, "flag": {1, 1}, "tobool": {1, 1},
	"upper": {1, 1}, "lower": {1, 1}, "trim": {1, 1}, "replace": {3, 3}, "split": {2, 2}, "join": {2, 2},
	"contains": {2, 2}, "starts_with": {2, 2}, "ends_with": {2, 2}, "fmt": {1, -1}, "format": {1, -1},
	"len": {1, 1}, "length": {1, 1}, "range": {2, 2}, "concat": {0, -1}, "flatten": {1, 1}, "unique": {1, 1},
	"first": {1, 1}, "last": {1, 1}, "in_list": {2, 2},
	"keys": {1, 1}, "values": {1, 1}, "merge": {0, -1}, "pick": {1, -1},
	"json": {1, 1}, "base64": {1, 1}, "yaml_label": {1, 1},
	"max": {1, -1}, "min": {1, -1}, "abs": {1, 1}, "ceil": {1, 1}, "floor": {1, 1},
	"coalesce": {0, -1}, "defined": {1, 1}, "default": {2, 2},
}

func isNull(v Value) bool {
	_, ok := v.(NullVal)
	return ok
}

// maxRangeLen bounds how many elements a range may produce. A typo such as
// 1..1000000000 would otherwise exhaust memory before any error appears.
const maxRangeLen = 100_000

// collectNeeds turns a spawn's `needs` entries into dependencies. Each entry
// is a resource (@name) or a list of them; anything else is an error, since
// a dependency that is silently ignored changes the order of an apply.
func (e *Evaluator) collectNeeds(b *SpawnBlock, deps *[]core.ResourceID) {
	var add func(v Value, pos Pos)
	add = func(v Value, pos Pos) {
		switch t := v.(type) {
		case ResourceRefVal:
			if !containsID(*deps, t.ID) {
				*deps = append(*deps, t.ID)
			}
		case ListVal:
			for _, el := range t.V {
				add(el, pos)
			}
		case NullVal:
			// evalExpr already reported why (for example an unknown resource)
		default:
			e.err(pos, "needs takes resources such as @name, got a %s", v.valueType())
		}
	}
	for _, expr := range b.Needs {
		add(e.evalExpr(expr), expr.nodePos())
	}
}

// acrossKey derives the stable part of an instance name from the item being
// iterated: the string or number itself, the key when iterating a map, or
// the `key` or `name` field of a map in a list.
func acrossKey(item Value) (string, error) {
	var key string
	switch t := item.(type) {
	case StringVal:
		key = t.V
	case NumberVal:
		key = t.String()
	case BoolVal:
		key = t.String()
	case MapVal:
		for _, field := range []string{"key", "name"} {
			if v, ok := t.V[field]; ok {
				switch v.(type) {
				case StringVal, NumberVal:
					key = v.String()
				}
				if key != "" {
					break
				}
			}
		}
		if key == "" {
			return "", fmt.Errorf("each item needs a `key` or `name` field to identify its instance")
		}
	default:
		return "", fmt.Errorf("cannot identify an instance from a %s item; use strings, numbers or maps with a `name`", item.valueType())
	}
	if key == "" {
		return "", fmt.Errorf("an item is empty, so its instance cannot be named")
	}
	for _, r := range key {
		ok := r == '-' || r == '_' || r == '.' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !ok {
			return "", fmt.Errorf("item %q cannot be used in a resource name (letters, digits, '-', '_' and '.' only); "+
				"iterate a map and use its keys instead", key)
		}
	}
	return key, nil
}
