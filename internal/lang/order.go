package lang

import (
	"fmt"
	"strings"
)

// Scute is declarative: the order of blocks in a file, and which file of a
// workspace a block lives in, must not matter. orderStatements arranges
// top-level statements so that every block is evaluated after the blocks it
// refers to, keeping source order wherever dependencies leave a choice.

// provided lists the names a statement makes available to others. Resources
// live in their own namespace (@name); camouflage keys and snack aliases are
// plain identifiers.
func provided(stmt Node) (resources, idents []string) {
	switch n := stmt.(type) {
	case *SpawnBlock:
		resources = append(resources, n.Name)
	case *CamouflageBlock:
		for _, f := range n.Fields {
			idents = append(idents, f.Key)
		}
		idents = append(idents, "camouflage")
	case *SnackImport:
		idents = append(idents, n.Name)
	}
	return resources, idents
}

// uses collects every resource reference and identifier root that appears in
// a statement's expressions.
type uses struct {
	resources map[string]bool
	idents    map[string]bool
}

func newUses() *uses { return &uses{resources: map[string]bool{}, idents: map[string]bool{}} }

func (u *uses) fields(fields []*Field) {
	for _, f := range fields {
		u.expr(f.Value)
	}
}

func (u *uses) expr(node Node) {
	switch n := node.(type) {
	case nil:
	case *ResourceRef:
		u.resources[n.Name] = true
	case *Reference:
		if len(n.Parts) > 0 {
			u.idents[n.Parts[0]] = true
			// camouflage.key names the key explicitly.
			if n.Parts[0] == "camouflage" && len(n.Parts) > 1 {
				u.idents[n.Parts[1]] = true
			}
		}
	case *StringLiteral:
		for _, part := range n.Parts {
			if part.IsInterp {
				u.expr(part.Expr)
			}
		}
	case *ArrayLiteral:
		for _, el := range n.Elements {
			u.expr(el)
		}
	case *SubBlock:
		u.fields(n.Fields)
	case *FunctionCall:
		for _, a := range n.Args {
			u.expr(a)
		}
	case *BinaryExpr:
		u.expr(n.Left)
		u.expr(n.Right)
	case *UnaryExpr:
		u.expr(n.Expr)
	case *ParenExpr:
		u.expr(n.Expr)
	case *TernaryExpr:
		u.expr(n.Condition)
		u.expr(n.Then)
		u.expr(n.Else)
	case *PipeExpr:
		u.expr(n.Left)
		u.expr(n.Right)
	case *RangeExpr:
		u.expr(n.Start)
		u.expr(n.End)
	}
}

func usesOf(stmt Node) *uses {
	u := newUses()
	switch n := stmt.(type) {
	case *TerritoryBlock:
		u.fields(n.Fields)
	case *HabitatBlock:
		u.fields(n.Fields)
	case *StoreBlock:
		u.fields(n.Fields)
	case *CamouflageBlock:
		u.fields(n.Fields)
	case *SignalBlock:
		u.expr(n.Value)
	case *SnackImport:
		u.fields(n.Params)
	case *SpawnBlock:
		u.expr(n.Across)
		u.fields(n.Fields)
		for _, need := range n.Needs {
			u.expr(need)
		}
		for _, w := range n.Whens {
			u.expr(w.Condition)
			u.fields(w.Then)
			u.fields(w.Else)
		}
	}
	return u
}

// orderStatements returns stmts in an order where every statement follows the
// statements that provide what it uses. It reports a cycle as an error.
func orderStatements(stmts []Node) ([]Node, error) {
	resourceOwner := map[string]int{}
	identOwner := map[string]int{}
	for i, stmt := range stmts {
		resources, idents := provided(stmt)
		for _, name := range resources {
			if _, taken := resourceOwner[name]; !taken {
				resourceOwner[name] = i
			}
		}
		for _, name := range idents {
			// Several camouflage blocks may exist; "camouflage" itself then
			// points at the first, and each key at the block that defines it.
			if _, taken := identOwner[name]; !taken {
				identOwner[name] = i
			}
		}
	}

	deps := make([][]int, len(stmts))
	for i, stmt := range stmts {
		u := usesOf(stmt)
		seen := map[int]bool{}
		add := func(owner int) {
			if owner != i && !seen[owner] {
				seen[owner] = true
				deps[i] = append(deps[i], owner)
			}
		}
		for name := range u.resources {
			if owner, ok := resourceOwner[name]; ok {
				add(owner)
			}
		}
		for name := range u.idents {
			if owner, ok := identOwner[name]; ok {
				add(owner)
			}
		}
	}

	const (
		unvisited = iota
		visiting
		done
	)
	state := make([]int, len(stmts))
	var out []Node
	var path []int
	var visit func(i int) error
	visit = func(i int) error {
		switch state[i] {
		case done:
			return nil
		case visiting:
			// Report the cycle from where it starts.
			start := 0
			for k, p := range path {
				if p == i {
					start = k
				}
			}
			var names []string
			for _, p := range append(path[start:], i) {
				names = append(names, stmts[p].nodeString())
			}
			return &EvalError{
				Pos:     stmts[i].nodePos(),
				Message: fmt.Sprintf("these blocks depend on each other in a cycle: %s", strings.Join(names, " → ")),
			}
		}
		state[i] = visiting
		path = append(path, i)
		// Visit dependencies in source order to keep the result stable.
		ordered := append([]int(nil), deps[i]...)
		sortInts(ordered)
		for _, d := range ordered {
			if err := visit(d); err != nil {
				return err
			}
		}
		path = path[:len(path)-1]
		state[i] = done
		out = append(out, stmts[i])
		return nil
	}
	for i := range stmts {
		if err := visit(i); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func sortInts(a []int) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j-1] > a[j]; j-- {
			a[j-1], a[j] = a[j], a[j-1]
		}
	}
}
