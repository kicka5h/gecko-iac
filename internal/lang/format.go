package lang

import (
	"fmt"
	"reflect"
	"strings"
)

// Format rewrites a .scute source file in canonical style. Called by
// `gecko fmt`.
//
// Formatting must never change what a file means or lose anything in it. Two
// checks enforce that: every comment has to be placed in the output, and the
// output has to parse back to the same program. If either fails, Format
// returns an error and the caller keeps the original file.
func Format(src, filename string) (string, []error) {
	prog, errs := ParseFile(src, filename)
	if len(errs) > 0 {
		return src, errs
	}
	f := newFormatter(prog)
	f.writeProgram(prog)
	out := f.sb.String()

	if f.placed != len(prog.Comments) {
		return src, []error{fmt.Errorf(
			"%s: not formatted: %d comment(s) sit where gecko fmt cannot keep them yet (for example inside a "+
				"multi-line list or a signal block). The file was left unchanged", filename, len(prog.Comments)-f.placed)}
	}
	again, errs := ParseFile(out, filename)
	if len(errs) > 0 || !sameProgram(prog, again) {
		return src, []error{fmt.Errorf(
			"%s: not formatted: the formatted text would not mean the same as the original. "+
				"This is a bug in gecko fmt; the file was left unchanged", filename)}
	}
	return out, nil
}

type formatter struct {
	sb    strings.Builder
	depth int

	// Comments indexed by where they go back.
	before   map[int][]Comment // own-line comments, by the line of the code that follows
	trailing map[int][]Comment // comments at the end of a code line, by that line
	atEnd    []Comment         // comments after the last code in the file
	placed   int
}

func newFormatter(prog *Program) *formatter {
	f := &formatter{before: map[int][]Comment{}, trailing: map[int][]Comment{}}
	for _, c := range prog.Comments {
		switch {
		case !c.OwnLine:
			f.trailing[c.PrevLine] = append(f.trailing[c.PrevLine], c)
		case c.NextLine == 0:
			f.atEnd = append(f.atEnd, c)
		default:
			f.before[c.NextLine] = append(f.before[c.NextLine], c)
		}
	}
	return f
}

func (f *formatter) pad() string { return strings.Repeat("  ", f.depth) }

func commentText(c Comment) string {
	if c.Block {
		return "/* " + c.Text + " */"
	}
	return c.Text
}

// line writes one line of code that started on source line srcLine, with any
// comment that trailed that line.
func (f *formatter) line(srcLine int, s string) {
	f.sb.WriteString(f.pad() + s)
	for _, c := range f.take(f.trailing, srcLine) {
		f.sb.WriteString("  " + commentText(c))
	}
	f.sb.WriteString("\n")
}

func (f *formatter) take(m map[int][]Comment, line int) []Comment {
	cs := m[line]
	if len(cs) > 0 {
		delete(m, line)
		f.placed += len(cs)
	}
	return cs
}

// leading writes the own-line comments that precede the code on srcLine.
func (f *formatter) leading(srcLine int) {
	for _, c := range f.take(f.before, srcLine) {
		f.sb.WriteString(f.pad() + commentText(c) + "\n")
	}
}

// end closes a block whose `end` was on source line endLine, keeping the
// comments written just above it and after it.
func (f *formatter) end(endLine int) {
	f.depth++
	f.leading(endLine)
	f.depth--
	f.line(endLine, "end")
}

func (f *formatter) blank() { f.sb.WriteString("\n") }

func (f *formatter) writeProgram(prog *Program) {
	for i, stmt := range prog.Statements {
		if i > 0 {
			// Marks written on consecutive lines stay together as a group.
			prev := prog.Statements[i-1]
			_, prevMark := prev.(*MarkDecl)
			_, thisMark := stmt.(*MarkDecl)
			adjacent := stmt.nodePos().Line-prev.nodePos().Line == 1
			if !(prevMark && thisMark && adjacent) {
				f.blank()
			}
		}
		f.leading(stmt.nodePos().Line)
		f.writeNode(prog.Statements, i)
	}
	if len(f.atEnd) > 0 {
		if len(prog.Statements) > 0 {
			f.blank()
		}
		for _, c := range f.atEnd {
			f.sb.WriteString(commentText(c) + "\n")
			f.placed++
		}
	}
}

// block writes "header ... end" around body.
func (f *formatter) block(srcLine, endLine int, header string, body func()) {
	f.line(srcLine, header)
	f.depth++
	body()
	f.depth--
	f.end(endLine)
}

func (f *formatter) writeNode(stmts []Node, i int) {
	switch n := stmts[i].(type) {

	case *TerritoryBlock:
		header := "territory"
		if n.Name != "" {
			header = fmt.Sprintf("territory %s", quote(n.Name))
		}
		f.block(n.Pos.Line, n.EndLine, header, func() { f.writeFields(n.Fields) })

	case *HabitatBlock:
		f.block(n.Pos.Line, n.EndLine, "habitat "+quote(n.Name), func() { f.writeFields(n.Fields) })

	case *StoreBlock:
		f.block(n.Pos.Line, n.EndLine, "store "+quote(n.Type), func() { f.writeFields(n.Fields) })

	case *MarkDecl:
		// Align names and types across a run of marks on consecutive lines.
		lo, hi := i, i
		for lo > 0 && isAdjacentMark(stmts[lo-1], stmts[lo]) {
			lo--
		}
		for hi+1 < len(stmts) && isAdjacentMark(stmts[hi], stmts[hi+1]) {
			hi++
		}
		nameW, typeW := 0, 0
		for _, s := range stmts[lo : hi+1] {
			m := s.(*MarkDecl)
			if len(m.Name) > nameW {
				nameW = len(m.Name)
			}
			if m.TypeHint != 0 && len(typeHintName(m.TypeHint)) > typeW {
				typeW = len(typeHintName(m.TypeHint))
			}
		}
		text := "mark " + n.Name
		typeName := ""
		if n.TypeHint != 0 {
			typeName = typeHintName(n.TypeHint)
		}
		switch {
		case n.Default != nil && typeName != "":
			text = fmt.Sprintf("mark %-*s %s:%s %s", nameW, n.Name, typeName,
				strings.Repeat(" ", typeW-len(typeName)), f.expr(n.Default))
		case n.Default != nil:
			text = fmt.Sprintf("mark %s: %s", n.Name, f.expr(n.Default))
		case typeName != "":
			text = fmt.Sprintf("mark %-*s %s", nameW, n.Name, typeName)
		}
		f.line(n.Pos.Line, text)

	case *CamouflageBlock:
		f.block(n.Pos.Line, n.EndLine, "camouflage", func() { f.writeFields(n.Fields) })

	case *SpawnBlock:
		keyword := "spawn"
		if n.Protected {
			keyword = "spawn!"
		}
		header := fmt.Sprintf("%s %s as %s", keyword, quote(n.TypeStr), quote(n.Name))
		if n.Across != nil {
			header += " across " + f.expr(n.Across)
		}
		f.block(n.Pos.Line, n.EndLine, header, func() {
			// Needs written on one source line stay on one line.
			for k := 0; k < len(n.Needs); {
				line := n.Needs[k].nodePos().Line
				parts := []string{f.expr(n.Needs[k])}
				k++
				for k < len(n.Needs) && n.Needs[k].nodePos().Line == line {
					parts = append(parts, f.expr(n.Needs[k]))
					k++
				}
				f.leading(line)
				f.line(line, "needs: "+strings.Join(parts, ", "))
			}
			f.writeFields(n.Fields)
			for _, w := range n.Whens {
				f.leading(w.Pos.Line)
				keyword := "when"
				if w.Negate {
					keyword = "unless"
				}
				f.line(w.Pos.Line, keyword+" "+f.expr(w.Condition))
				f.depth++
				f.writeFields(w.Then)
				f.depth--
				if len(w.Else) > 0 {
					f.depth++
					f.leading(w.ElseLine)
					f.depth--
					f.line(w.ElseLine, "else")
					f.depth++
					f.writeFields(w.Else)
					f.depth--
				}
				f.end(w.EndLine)
			}
		})

	case *SnackImport:
		header := fmt.Sprintf("snack %s from %s", quote(n.Name), quote(n.Source))
		if n.Export != "" {
			header += " export " + quote(n.Export)
		}
		f.block(n.Pos.Line, n.EndLine, header, func() { f.writeFields(n.Params) })

	case *SignalBlock:
		f.block(n.Pos.Line, n.EndLine, "signal "+quote(n.Name), func() {
			if n.Value != nil {
				f.sb.WriteString(f.pad() + "value:       " + f.expr(n.Value) + "\n")
			}
			if n.Description != "" {
				f.sb.WriteString(f.pad() + "description: " + quote(n.Description) + "\n")
			}
			if n.Sensitive {
				f.sb.WriteString(f.pad() + "sensitive:   true\n")
			}
		})
	}
}

func isAdjacentMark(a, b Node) bool {
	_, aOK := a.(*MarkDecl)
	_, bOK := b.(*MarkDecl)
	return aOK && bOK && b.nodePos().Line-a.nodePos().Line == 1
}

// writeFields writes sibling fields with their ':' aligned.
func (f *formatter) writeFields(fields []*Field) {
	width := 0
	for _, field := range fields {
		if _, nested := field.Value.(*SubBlock); !nested && len(field.Key) > width {
			width = len(field.Key)
		}
	}
	for _, field := range fields {
		line := field.Pos.Line
		f.leading(line)
		if sub, nested := field.Value.(*SubBlock); nested {
			f.line(line, field.Key+":")
			f.depth++
			f.writeFields(sub.Fields)
			f.depth--
			f.end(sub.EndLine)
			continue
		}
		f.line(line, fmt.Sprintf("%s:%s %s", field.Key, strings.Repeat(" ", width-len(field.Key)), f.expr(field.Value)))
	}
}

func (f *formatter) expr(node Node) string {
	switch n := node.(type) {
	case nil:
		return "null"
	case *StringLiteral:
		return formatString(n, f)
	case *NumberLiteral:
		return n.Raw
	case *BoolLiteral:
		if n.Value {
			return "true"
		}
		return "false"
	case *NullLiteral:
		return "null"
	case *ResourceRef:
		if n.Field != "" {
			return "@" + n.Name + "." + n.Field
		}
		return "@" + n.Name
	case *Reference:
		return joinDots(n.Parts)
	case *ParenExpr:
		return "(" + f.expr(n.Expr) + ")"
	case *FunctionCall:
		args := make([]string, len(n.Args))
		for i, a := range n.Args {
			args[i] = f.expr(a)
		}
		return n.Name + "(" + strings.Join(args, ", ") + ")"
	case *BinaryExpr:
		return f.expr(n.Left) + " " + n.Op + " " + f.expr(n.Right)
	case *UnaryExpr:
		if n.Op == "not" {
			return "not " + f.expr(n.Expr)
		}
		return n.Op + f.expr(n.Expr)
	case *TernaryExpr:
		return f.expr(n.Condition) + " ? " + f.expr(n.Then) + " : " + f.expr(n.Else)
	case *PipeExpr:
		return f.expr(n.Left) + " | " + f.expr(n.Right)
	case *RangeExpr:
		return f.expr(n.Start) + ".." + f.expr(n.End)
	case *ArrayLiteral:
		if len(n.Elements) == 0 {
			return "[]"
		}
		parts := make([]string, len(n.Elements))
		total := 0
		for i, el := range n.Elements {
			parts[i] = f.expr(el)
			total += len(parts[i]) + 2
		}
		if total <= 80 {
			return "[" + strings.Join(parts, ", ") + "]"
		}
		var sb strings.Builder
		sb.WriteString("[\n")
		for _, part := range parts {
			sb.WriteString(f.pad() + "  " + part + ",\n")
		}
		sb.WriteString(f.pad() + "]")
		return sb.String()
	}
	return "null"
}

// formatString writes a string literal back with its interpolations and the
// escapes needed for it to read the same.
func formatString(n *StringLiteral, f *formatter) string {
	var sb strings.Builder
	sb.WriteByte('"')
	for _, part := range n.Parts {
		if part.IsInterp {
			sb.WriteString("#{" + f.expr(part.Expr) + "}")
			continue
		}
		sb.WriteString(escapeText(part.Text))
	}
	sb.WriteByte('"')
	return sb.String()
}

func quote(s string) string { return `"` + escapeText(s) + `"` }

func escapeText(s string) string {
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\\':
			sb.WriteString(`\\`)
		case '"':
			sb.WriteString(`\"`)
		case '\n':
			sb.WriteString(`\n`)
		case '\t':
			sb.WriteString(`\t`)
		case '\r':
			sb.WriteString(`\r`)
		case '#':
			// "#{" would start an interpolation.
			if i+1 < len(s) && s[i+1] == '{' {
				sb.WriteString(`\#`)
			} else {
				sb.WriteByte('#')
			}
		default:
			sb.WriteByte(c)
		}
	}
	return sb.String()
}

// sameProgram reports whether two parsed programs are the same apart from
// source positions.
func sameProgram(a, b *Program) bool {
	if len(a.Statements) != len(b.Statements) || len(a.Comments) != len(b.Comments) {
		return false
	}
	for i := range a.Statements {
		if !sameValue(reflect.ValueOf(a.Statements[i]), reflect.ValueOf(b.Statements[i])) {
			return false
		}
	}
	for i := range a.Comments {
		if a.Comments[i].Text != b.Comments[i].Text {
			return false
		}
	}
	return true
}

var posType = reflect.TypeOf(Pos{})

func sameValue(a, b reflect.Value) bool {
	if a.IsValid() != b.IsValid() {
		return false
	}
	if !a.IsValid() {
		return true
	}
	if a.Type() != b.Type() {
		return false
	}
	switch a.Kind() {
	case reflect.Interface, reflect.Ptr:
		if a.IsNil() || b.IsNil() {
			return a.IsNil() == b.IsNil()
		}
		return sameValue(a.Elem(), b.Elem())
	case reflect.Struct:
		if a.Type() == posType {
			return true
		}
		for i := 0; i < a.NumField(); i++ {
			// Raw is the lexer's spelling of a literal; the parsed parts
			// carry the meaning.
			switch a.Type().Field(i).Name {
			case "Raw", "EndLine", "ElseLine":
				continue
			}
			if !sameValue(a.Field(i), b.Field(i)) {
				return false
			}
		}
		return true
	case reflect.Slice:
		if a.Len() != b.Len() {
			return false
		}
		for i := 0; i < a.Len(); i++ {
			if !sameValue(a.Index(i), b.Index(i)) {
				return false
			}
		}
		return true
	default:
		return a.Interface() == b.Interface()
	}
}
