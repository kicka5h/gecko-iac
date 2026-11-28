package lang

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// evalSrc evaluates one source string.
func evalSrc(t *testing.T, src string) (*EvalResult, []error) {
	t.Helper()
	return evalProject(t, map[string]string{"main.scute": src})
}

func TestBadBuiltinCallsAreErrorsNotPanics(t *testing.T) {
	for _, call := range []string{
		`fmt()`, `format()`, `range(1)`, `range("a", 3)`, `replace("a")`, `split()`, `join(",")`,
		`default(1)`, `pick()`, `max()`, `len()`, `first()`, `env()`, `"a".."b"`, `1..`,
	} {
		src := "spawn \"proxmox:vm\" as \"c\"\n  x: " + call + "\nend\n"
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s panicked: %v", call, r)
				}
			}()
			dir := t.TempDir()
			prog, perrs := ParseFile(src, dir+"/main.scute")
			if len(perrs) > 0 {
				return // a syntax error is a fine outcome
			}
			if _, errs := NewEvaluator(dir + "/main.scute").Eval(prog); len(errs) == 0 {
				t.Errorf("%s evaluated without an error", call)
			}
		}()
	}
}

func FuzzParseAndEval(f *testing.F) {
	for _, seed := range []string{
		"mark n number: 3\nspawn \"proxmox:vm\" as \"a\"\n  cores: n * 2\nend\n",
		"camouflage\n  x: fmt(\"%s-%s\", \"a\")\nend\n",
		"spawn \"p:t\" as \"w\" across 1..3\n  name: \"w-#{item}\"\n  when item > 1\n    big: true\n  end\nend\n",
		"signal \"s\"\n  value: [1, 2, {]\nend\n",
		"spawn! \"p:t\" as \"x\"\n  a: @x.b | env(\"Y\") ? 1 : -2\nend",
		"mark a\n\n\nend end end",
		"\"#{\n",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, src string) {
		prog, _ := ParseFile(src, "fuzz.scute")
		if prog == nil {
			return
		}
		e := NewEvaluator("fuzz.scute")
		e.sandbox = &snackSandbox{remote: true, granted: map[string]bool{}} // no env, file or secret access
		_, _ = e.Eval(prog)
		_, _ = Format(src, "fuzz.scute")
	})
}

func TestDuplicateDeclarationsAreErrors(t *testing.T) {
	cases := map[string]string{
		"resource": "spawn \"proxmox:pool\" as \"ns\"\n  name: \"one\"\nend\nspawn \"proxmox:vm\" as \"ns\"\n  name: \"two\"\nend\n",
		"mark":     "mark n number: 1\nmark n number: 2\n",
		"signal":   "signal \"s\"\n  value: 1\nend\nsignal \"s\"\n  value: 2\nend\n",
		"habitat":  "habitat \"proxmox\"\n  endpoint: \"a\"\nend\nhabitat \"proxmox\"\n  endpoint: \"b\"\nend\n",
		"across":   "spawn \"proxmox:vm\" as \"w\" across [\"a\", \"a\"]\n  name: item\nend\n",
	}
	for kind, src := range cases {
		_, errs := evalSrc(t, src)
		if len(errs) == 0 {
			t.Errorf("duplicate %s accepted", kind)
			continue
		}
		if !strings.Contains(errs[0].Error(), "already declared at") {
			t.Errorf("duplicate %s: error does not point at the first declaration: %v", kind, errs[0])
		}
	}
}

func TestMarkTypesAndValues(t *testing.T) {
	bad := map[string]string{
		"wrong default type": "mark replicas number: \"three\"\n",
		"list for a string":  "mark name string: [1]\n",
		"no value":           "mark token string\n",
	}
	for name, src := range bad {
		if _, errs := evalSrc(t, src); len(errs) == 0 {
			t.Errorf("%s: accepted", name)
		}
	}

	// A numeric string is accepted for a number, since env() returns strings.
	res, errs := evalSrc(t, "mark replicas number: \"3\"\nspawn \"proxmox:vm\" as \"a\"\n  cores: replicas * 2\nend\n")
	mustNoErrors(t, errs)
	if got := resource(t, res, "a").Args.Inputs["cores"]; got != 6 {
		t.Errorf("cores = %v, want 6", got)
	}
}

func TestOverridePrecedenceAndValidation(t *testing.T) {
	src := "mark n number: 2\nmark tags list: []\nspawn \"proxmox:vm\" as \"a\"\n  cores: n\n  tags: tags\nend\n"
	eval := func(env string, overrides map[string]string) (*EvalResult, []error) {
		t.Setenv("GECKO_VAR_N", env)
		dir := t.TempDir()
		prog, perrs := ParseFile(src, dir+"/main.scute")
		if len(perrs) > 0 {
			t.Fatal(perrs)
		}
		e := NewEvaluator(dir + "/main.scute")
		e.SetOverrides(overrides)
		return e.Eval(prog)
	}

	res, errs := eval("", nil)
	mustNoErrors(t, errs)
	if resource(t, res, "a").Args.Inputs["cores"] != 2 {
		t.Error("default not used")
	}
	res, errs = eval("5", nil)
	mustNoErrors(t, errs)
	if resource(t, res, "a").Args.Inputs["cores"] != 5 {
		t.Error("environment does not override the default")
	}
	res, errs = eval("5", map[string]string{"n": "9", "tags": `["x","y"]`})
	mustNoErrors(t, errs)
	in := resource(t, res, "a").Args.Inputs
	if in["cores"] != 9 || len(in["tags"].([]interface{})) != 2 {
		t.Errorf("--var does not win: %v", in)
	}

	if _, errs := eval("five", nil); len(errs) == 0 {
		t.Error("non-numeric environment value accepted for a number")
	}
	if _, errs := eval("", map[string]string{"n": "nine"}); len(errs) == 0 {
		t.Error("non-numeric --var accepted for a number")
	}
	_, errs = eval("", map[string]string{"m": "1"})
	wantError(t, errs, `no mark named "m"`)
}

func TestArithmeticOnWrongTypesIsAnError(t *testing.T) {
	for _, expr := range []string{`"a" * 2`, `[1] - 1`, `true / 2`, `null + 1`, `4 / 0`, `4 % 0`} {
		_, errs := evalSrc(t, "spawn \"proxmox:vm\" as \"a\"\n  x: "+expr+"\nend\n")
		if len(errs) == 0 {
			t.Errorf("%s evaluated without an error", expr)
		}
	}
	res, errs := evalSrc(t, "spawn \"proxmox:vm\" as \"a\"\n  x: \"n\" + 1\n  y: 7 % 4\nend\n")
	mustNoErrors(t, errs)
	if in := resource(t, res, "a").Args.Inputs; in["x"] != "n1" || in["y"] != 3 {
		t.Errorf("inputs = %v", in)
	}
}

func TestHyphenatedNameErrorExplainsSubtraction(t *testing.T) {
	_, errs := evalSrc(t, "mark replicas number: 3\nspawn \"proxmox:vm\" as \"a\"\n  cores: replicas-1\nend\n")
	wantError(t, errs, "replicas - 1")

	res, errs := evalSrc(t, "mark replicas number: 3\nspawn \"proxmox:vm\" as \"a\"\n  cores: replicas - 1\nend\n")
	mustNoErrors(t, errs)
	if resource(t, res, "a").Args.Inputs["cores"] != 2 {
		t.Error("spaced subtraction broken")
	}
}

func TestDeclarationOrderDoesNotMatter(t *testing.T) {
	res, errs := evalSrc(t, `signal "pool"
  value: @api.pool
end

spawn "proxmox:vm" as "api"
  pool: @ns.name
  name: prefix
end

camouflage
  prefix: "#{app}-vm"
end

spawn "proxmox:pool" as "ns"
  name: app
end

mark app string: "web"
`)
	mustNoErrors(t, errs)
	api := resource(t, res, "api")
	if api.Args.Inputs["name"] != "web-vm" || len(api.DependsOn) != 1 || api.DependsOn[0] != "proxmox:pool::ns" {
		t.Errorf("api = %+v", api)
	}
}

func TestDependencyCyclesAreReported(t *testing.T) {
	_, errs := evalSrc(t, `spawn "proxmox:vm" as "a"
  x: @b.x
end
spawn "proxmox:vm" as "b"
  x: @a.x
end
`)
	wantError(t, errs, "cycle")
}

func TestFilesOfAWorkspaceShareOneScope(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"dev/b_main.scute": "spawn \"proxmox:vm\" as \"api\"\n  pool: @ns.name\n  name: app\nend\n",
		"dev/a_vars.scute": "mark app string: \"web\"\nspawn \"proxmox:pool\" as \"ns\"\n  name: app\nend\n",
	})
	loaded, err := LoadProject(LoadOptions{ProjectDir: root, Workspace: "dev", VarOverrides: map[string]string{"app": "shop"}})
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	api := loaded.Stack.Graph.Nodes["proxmox:vm::api"]
	if api == nil || api.Args.Inputs["name"] != "shop" || len(api.Deps) != 1 {
		t.Errorf("api = %+v", api)
	}

	// The same resource name in two files is a duplicate.
	writeFiles(t, root, map[string]string{"dev/c_dup.scute": "spawn \"proxmox:pool\" as \"ns\"\n  name: \"x\"\nend\n"})
	if _, err := LoadProject(LoadOptions{ProjectDir: root, Workspace: "dev"}); err == nil || !strings.Contains(err.Error(), "already declared") {
		t.Errorf("cross-file duplicate: %v", err)
	}
}

func TestCheckEvaluates(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"dev/main.scute":    "spawn \"proxmox:vm\" as \"c\"\n  x: nope\nend\n",
		"modules/bad.snack": "export \"m\"\n  spawn \"p:t\" as\nend\n",
	})
	result := Check(root, "dev")
	var all []string
	for _, e := range result.Errors {
		all = append(all, e.Error())
	}
	joined := strings.Join(all, "\n")
	if !strings.Contains(joined, "undefined reference: nope") {
		t.Errorf("Check missed the undefined reference:\n%s", joined)
	}
	if !strings.Contains(joined, "bad.snack") {
		t.Errorf("Check did not parse the snack file:\n%s", joined)
	}
}

func TestNeedsAcceptsSeveralResources(t *testing.T) {
	for name, needs := range map[string]string{
		"comma list": "needs: @a, @b",
		"array":      "needs: [@a, @b]",
		"two lines":  "needs: @a\n  needs: @b",
	} {
		res, errs := evalSrc(t, "spawn \"p:t\" as \"a\"\n  x: 1\nend\nspawn \"p:t\" as \"b\"\n  x: 1\nend\nspawn \"p:t\" as \"c\"\n  "+needs+"\n  x: 1\nend\n")
		mustNoErrors(t, errs)
		if deps := resource(t, res, "c").DependsOn; len(deps) != 2 {
			t.Errorf("%s: c depends on %v, want a and b", name, deps)
		}
	}
	_, errs := evalSrc(t, "spawn \"p:t\" as \"c\"\n  needs: \"a\"\n  x: 1\nend\n")
	wantError(t, errs, "needs takes resources")
}

// Every example shipped in the repository must parse and evaluate.
func TestShippedExamplesEvaluate(t *testing.T) {
	matches, err := filepath.Glob(filepath.Join("..", "..", "examples", "*", "*.scute"))
	if err != nil || len(matches) == 0 {
		t.Skipf("no examples found (%v)", err)
	}
	for _, file := range matches {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		prog, perrs := ParseFile(string(src), file)
		if len(perrs) > 0 {
			t.Errorf("%s: %v", file, perrs[0])
			continue
		}
		if _, errs := NewEvaluator(file).Eval(prog); len(errs) > 0 {
			t.Errorf("%s: %v", file, errs[0])
		}
	}
}

func TestAcrossNamesInstancesByItemNotPosition(t *testing.T) {
	names := func(src string) []string {
		t.Helper()
		res, errs := evalSrc(t, src)
		mustNoErrors(t, errs)
		var out []string
		for _, r := range res.Resources {
			out = append(out, r.Name)
		}
		return out
	}
	join := func(s []string) string { return strings.Join(s, ",") }

	if got := join(names("spawn \"p:t\" as \"w\" across 1..3\n  n: item\nend\n")); got != "w-1,w-2,w-3" {
		t.Errorf("range: %s", got)
	}
	// Shifting the range keeps the surviving instances' names.
	if got := join(names("spawn \"p:t\" as \"w\" across 2..4\n  n: item\nend\n")); got != "w-2,w-3,w-4" {
		t.Errorf("shifted range: %s", got)
	}
	if got := join(names("camouflage\n  sizes:\n    web: 2\n    db: 4\n  end\nend\nspawn \"p:t\" as \"vm\" across sizes\n  cores: item.value\nend\n")); got != "vm-db,vm-web" {
		t.Errorf("map: %s", got)
	}

	for name, src := range map[string]string{
		"list of lists": "spawn \"p:t\" as \"w\" across [[1], [2]]\n  n: 1\nend\n",
		"bad character": "spawn \"p:t\" as \"w\" across [\"a b\"]\n  n: 1\nend\n",
	} {
		if _, errs := evalSrc(t, src); len(errs) == 0 {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A token that is not a field must be an error. It used to be skipped, so a
// block with a forgotten 'end' silently swallowed whatever followed it,
// including the store block that says where state lives.
func TestStrayTokensInABlockAreErrors(t *testing.T) {
	_, errs := ParseFile("territory \"site\"\n\nstore \"command\"\n  program: \"./state\"\nend\n", "main.scute")
	if len(errs) == 0 {
		t.Fatal("a store block swallowed by an unterminated territory block must be reported")
	}
	if !strings.Contains(errs[0].Error(), "Is an 'end' missing") {
		t.Errorf("error should point at the missing end, got: %v", errs[0])
	}
}

// Files saved on Windows have CRLF line endings. They must evaluate to
// exactly what the LF version evaluates to, with no stray carriage returns
// in values.
func TestCRLFLineEndingsAreEquivalentToLF(t *testing.T) {
	lf := "mark region: \"eu\"\n\nhabitat \"proxmox\"\n  endpoint: \"https://pve.example.internal:8006\"\nend\n\n" +
		"# a comment\nspawn \"proxmox:vm\" as \"web\"\n  name: \"web-#{region}\"\n  tags:\n    role: \"front\"\n  end\n  cores: 2\nend\n"
	crlf := strings.ReplaceAll(lf, "\n", "\r\n")

	want, errs := evalProject(t, map[string]string{"main.scute": lf})
	mustNoErrors(t, errs)
	got, errs := evalProject(t, map[string]string{"main.scute": crlf})
	mustNoErrors(t, errs)

	if len(got.Resources) != len(want.Resources) {
		t.Fatalf("CRLF file yields %d resources, LF file %d", len(got.Resources), len(want.Resources))
	}
	gotInputs := fmt.Sprintf("%v", resource(t, got, "web").Args.Inputs)
	wantInputs := fmt.Sprintf("%v", resource(t, want, "web").Args.Inputs)
	if gotInputs != wantInputs {
		t.Errorf("CRLF changes the result:\n  LF:   %s\n  CRLF: %s", wantInputs, gotInputs)
	}
	if strings.Contains(gotInputs, "\r") {
		t.Errorf("carriage return leaked into a value: %q", gotInputs)
	}

	// The same holds for a snack file.
	snack := strings.ReplaceAll("export \"r\"\n  param size number: 1\n  spawn \"proxmox:vm\" as \"x\"\n    a: size\n  end\nend\n", "\n", "\r\n")
	res, errs := evalProject(t, map[string]string{
		"main.scute": "snack \"r\" from \"./r.snack\"\r\n  size: 4\r\nend\r\n",
		"r.snack":    snack,
	})
	mustNoErrors(t, errs)
	if got := resource(t, res, "r-x").Args.Inputs["a"]; fmt.Sprint(got) != "4" {
		t.Errorf("CRLF snack: a = %v", got)
	}
}

// A snack can be imported by absolute path on every operating system,
// including drive-letter paths on Windows.
func TestSnackImportByAbsolutePath(t *testing.T) {
	dir := t.TempDir()
	snackPath := filepath.Join(dir, "modules", "r.snack")
	if err := os.MkdirAll(filepath.Dir(snackPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snackPath, []byte(snackV1), 0o644); err != nil {
		t.Fatal(err)
	}
	res, errs := evalProject(t, map[string]string{
		"main.scute": fmt.Sprintf("snack \"r\" from %q\nend\n", snackPath),
	})
	mustNoErrors(t, errs)
	if got := resource(t, res, "r-x").Args.Inputs["a"]; fmt.Sprint(got) != "1" {
		t.Errorf("a = %v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, LockFileName)); err == nil {
		t.Error("a local snack must not be pinned")
	}
}
