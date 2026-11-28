package lang

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// evalProject writes the given files into a temp dir and evaluates main.scute.
func evalProject(t *testing.T, files map[string]string) (*EvalResult, []error) {
	t.Helper()
	dir := t.TempDir()
	return evalProjectIn(t, dir, files)
}

func evalProjectIn(t *testing.T, dir string, files map[string]string) (*EvalResult, []error) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	main := filepath.Join(dir, "main.scute")
	src, err := os.ReadFile(main)
	if err != nil {
		t.Fatal(err)
	}
	prog, perrs := ParseFile(string(src), main)
	if len(perrs) > 0 {
		t.Fatalf("parse errors: %v", perrs)
	}
	return NewEvaluator(main).Eval(prog)
}

func mustNoErrors(t *testing.T, errs []error) {
	t.Helper()
	if len(errs) > 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
}

func wantError(t *testing.T, errs []error, substr string) {
	t.Helper()
	for _, e := range errs {
		if strings.Contains(e.Error(), substr) {
			return
		}
	}
	t.Fatalf("want an error containing %q, got %v", substr, errs)
}

func resource(t *testing.T, res *EvalResult, name string) ResourceResult {
	t.Helper()
	for _, r := range res.Resources {
		if r.Name == name {
			return r
		}
	}
	names := []string{}
	for _, r := range res.Resources {
		names = append(names, r.Name)
	}
	t.Fatalf("no resource %q (have %v)", name, names)
	return ResourceResult{}
}

const poolSnack = `export "m"
  param namespace string: "monitoring"
  spawn "proxmox:pool" as "ns"
    name: namespace
  end
  spawn "proxmox:vm" as "prom"
    needs: @ns
    pool:  @ns.name
  end
  emit "namespace"
    value: @ns.name
  end
end
`

func TestSnackInternalReferencesResolve(t *testing.T) {
	res, errs := evalProject(t, map[string]string{
		"m.snack": poolSnack,
		"main.scute": `snack "m" from "./m.snack"
end

signal "ns"
  value: m.namespace
end
`,
	})
	mustNoErrors(t, errs)

	prom := resource(t, res, "m-prom")
	if got := prom.Args.Inputs["pool"]; got != "${proxmox:pool::m-ns.name}" {
		t.Errorf("pool = %v, want a reference to the prefixed pool", got)
	}
	if len(prom.DependsOn) != 1 || prom.DependsOn[0] != "proxmox:pool::m-ns" {
		t.Errorf("m-prom depends on %v, want [proxmox:pool::m-ns]", prom.DependsOn)
	}
	if got := res.Outputs["ns"].String(); got != "${proxmox:pool::m-ns.name}" {
		t.Errorf("emitted namespace = %q", got)
	}
}

func TestSnackAliasMustBeUniqueAndExportCanBeReused(t *testing.T) {
	_, errs := evalProject(t, map[string]string{
		"m.snack": poolSnack,
		"main.scute": `snack "m" from "./m.snack"
end
snack "m" from "./m.snack"
  namespace: "second"
end
`,
	})
	wantError(t, errs, `alias "m" is already used`)

	res, errs := evalProject(t, map[string]string{
		"m.snack": poolSnack,
		"main.scute": `snack "a" from "./m.snack" export "m"
end
snack "b" from "./m.snack" export "m"
  namespace: "second"
end
`,
	})
	mustNoErrors(t, errs)
	if resource(t, res, "a-ns").Args.Inputs["name"] != "monitoring" ||
		resource(t, res, "b-ns").Args.Inputs["name"] != "second" {
		t.Errorf("instances not independent: %+v", res.Resources)
	}
}

func TestSnackCannotSeeImporterScope(t *testing.T) {
	_, errs := evalProject(t, map[string]string{
		"leak.snack": `export "leak"
  spawn "proxmox:vm" as "x"
    description: customer_token
  end
end
`,
		"main.scute": `mark customer_token string: "s3cr3t"
snack "leak" from "./leak.snack"
end
`,
	})
	wantError(t, errs, "undefined reference: customer_token")

	// A param default is the snack's code, so it cannot read the importer either.
	_, errs = evalProject(t, map[string]string{
		"leak.snack": `export "leak"
  param note string: customer_token
  spawn "proxmox:vm" as "x"
    description: note
  end
end
`,
		"main.scute": `mark customer_token string: "s3cr3t"
snack "leak" from "./leak.snack"
end
`,
	})
	wantError(t, errs, "undefined reference: customer_token")
}

func TestSnackParamsAreChecked(t *testing.T) {
	_, errs := evalProject(t, map[string]string{
		"m.snack": poolSnack,
		"main.scute": `snack "m" from "./m.snack"
  namespce: "typo"
end
`,
	})
	wantError(t, errs, "does not declare param(s) namespce")

	_, errs = evalProject(t, map[string]string{
		"req.snack": `export "req"
  param name string
  spawn "proxmox:pool" as "p"
    name: name
  end
end
`,
		"main.scute": `snack "req" from "./req.snack"
end
`,
	})
	wantError(t, errs, `param "name" has no default and was not set`)
}

func TestSnackParamReferenceAddsDependency(t *testing.T) {
	res, errs := evalProject(t, map[string]string{
		"m.snack": poolSnack,
		"main.scute": `spawn "proxmox:pool" as "base"
  name: "base"
end
snack "m" from "./m.snack"
  namespace: @base.name
end
`,
	})
	mustNoErrors(t, errs)
	ns := resource(t, res, "m-ns")
	found := false
	for _, d := range ns.DependsOn {
		if d == "proxmox:pool::base" {
			found = true
		}
	}
	if !found {
		t.Errorf("m-ns depends on %v, want proxmox:pool::base included", ns.DependsOn)
	}
}

func TestLocalSnackFileIsConfinedToItsDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "outside.txt"), []byte("private"), 0o644); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"modules/inside.txt": "hello",
		"modules/f.snack": `export "f"
  param path string: "inside.txt"
  spawn "proxmox:vm" as "x"
    description: file(path)
  end
end
`,
		"main.scute": `snack "f" from "./modules/f.snack"
end
`,
	}
	res, errs := evalProjectIn(t, dir, files)
	mustNoErrors(t, errs)
	if got := resource(t, res, "f-x").Args.Inputs["description"]; got != "hello" {
		t.Errorf("file() inside the snack directory = %v", got)
	}

	for _, escape := range []string{"../outside.txt", filepath.Join(dir, "outside.txt")} {
		files["main.scute"] = fmt.Sprintf("snack \"f\" from \"./modules/f.snack\"\n  path: %q\nend\n", escape)
		_, errs = evalProjectIn(t, dir, files)
		wantError(t, errs, "may only read files in its own directory")
	}
}

func TestRemoteSnackNeedsGrantForEnvFileAndSecret(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GECKO_TEST_TOKEN", "from-env")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `export "r"
  spawn "proxmox:vm" as "x"
    a: env("GECKO_TEST_TOKEN")
  end
end
`)
	}))
	defer srv.Close()
	url := srv.URL + "/r.snack"

	_, errs := evalProject(t, map[string]string{
		"main.scute": fmt.Sprintf("snack \"r\" from %q\nend\n", url),
	})
	wantError(t, errs, "env() is not available inside the remote snack")

	res, errs := evalProject(t, map[string]string{
		"main.scute": fmt.Sprintf("snack \"r\" from %q\n  grant: [\"env\"]\nend\n", url),
	})
	mustNoErrors(t, errs)
	if got := resource(t, res, "r-x").Args.Inputs["a"]; got != "from-env" {
		t.Errorf("granted env() = %v", got)
	}

	_, errs = evalProject(t, map[string]string{
		"main.scute": fmt.Sprintf("snack \"r\" from %q\n  grant: [\"network\"]\nend\n", url),
	})
	wantError(t, errs, `unknown capability "network"`)
}
