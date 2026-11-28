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
	t.Setenv("GECKO_TEST_TOKEN", "from-env")

	url := serveSnack(t, func() string {
		return `export "r"
  spawn "proxmox:vm" as "x"
    a: env("GECKO_TEST_TOKEN")
  end
end
`
	})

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

// serveSnack serves whatever body() returns over HTTPS, points the snack
// HTTP client at the test server, and isolates the snack cache.
func serveSnack(t *testing.T, body func() string) string {
	t.Helper()
	t.Setenv(EnvSnackCache, t.TempDir())
	t.Setenv(EnvFrozenLock, "")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, body())
	}))
	prev := snackHTTPClient
	snackHTTPClient = srv.Client()
	t.Cleanup(func() {
		snackHTTPClient = prev
		srv.Close()
	})
	return srv.URL + "/r.snack"
}

const snackV1 = "export \"r\"\n  spawn \"proxmox:vm\" as \"x\"\n    a: 1\n  end\nend\n"
const snackV2 = "export \"r\"\n  spawn \"proxmox:vm\" as \"x\"\n    a: 2\n  end\nend\n"

func TestRemoteSnackIsPinnedAndChangedContentIsRefused(t *testing.T) {
	content := snackV1
	fetches := 0
	url := serveSnack(t, func() string { fetches++; return content })

	dir := t.TempDir()
	files := map[string]string{"main.scute": fmt.Sprintf("snack \"r\" from %q\nend\n", url)}

	// First use records the hash.
	res, errs := evalProjectIn(t, dir, files)
	mustNoErrors(t, errs)
	if len(res.SnacksPinned) != 1 {
		t.Fatalf("first use should report the new pin, got %v", res.SnacksPinned)
	}
	lock, err := ReadLockFile(filepath.Join(dir, LockFileName))
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := lock.Snacks[url]
	if !ok || entry.SHA256 != hashBytes([]byte(snackV1)) || entry.Size != len(snackV1) {
		t.Fatalf("lock entry = %+v", entry)
	}

	// Second use is served from the cache: no network, no new pin.
	res, errs = evalProjectIn(t, dir, files)
	mustNoErrors(t, errs)
	if fetches != 1 || len(res.SnacksPinned) != 0 {
		t.Errorf("pinned snack should come from the cache: fetches=%d pinned=%v", fetches, res.SnacksPinned)
	}

	// The source now serves different content. With the cache gone (another
	// machine, a fresh CI runner) the fetch must be refused, not trusted.
	content = snackV2
	t.Setenv(EnvSnackCache, t.TempDir())
	_, errs = evalProjectIn(t, dir, files)
	wantError(t, errs, "has changed since it was locked")

	// A tampered cache entry is not trusted either: it is re-fetched and the
	// re-fetched content is checked against the pin.
	content = snackV1
	cache := t.TempDir()
	t.Setenv(EnvSnackCache, cache)
	if err := os.WriteFile(filepath.Join(cache, entry.SHA256+".snack"), []byte(snackV2), 0o644); err != nil {
		t.Fatal(err)
	}
	res, errs = evalProjectIn(t, dir, files)
	mustNoErrors(t, errs)
	if got := resource(t, res, "r-x").Args.Inputs["a"]; fmt.Sprint(got) != "1" {
		t.Errorf("tampered cache content was used: a = %v", got)
	}

	// Only an explicit update moves the pin.
	content = snackV2
	f := &SnackFetcher{CacheDir: t.TempDir(), LockPath: filepath.Join(dir, LockFileName), Update: true}
	if _, src, err := f.Fetch(url, dir); err != nil || !src.Pinned {
		t.Fatalf("update: err=%v src=%+v", err, src)
	}
	lock, _ = ReadLockFile(filepath.Join(dir, LockFileName))
	if lock.Snacks[url].SHA256 != hashBytes([]byte(snackV2)) {
		t.Errorf("update did not move the pin: %+v", lock.Snacks[url])
	}
}

func TestFrozenLockRefusesUnpinnedSnack(t *testing.T) {
	url := serveSnack(t, func() string { return snackV1 })
	t.Setenv(EnvFrozenLock, "1")
	dir := t.TempDir()
	_, errs := evalProjectIn(t, dir, map[string]string{
		"main.scute": fmt.Sprintf("snack \"r\" from %q\nend\n", url),
	})
	wantError(t, errs, "is not in")
	if _, err := os.Stat(filepath.Join(dir, LockFileName)); err == nil {
		t.Error("a frozen run must not create a lock file")
	}
}

func TestPlainHTTPSnackIsRefused(t *testing.T) {
	_, errs := evalProject(t, map[string]string{
		"main.scute": "snack \"r\" from \"http://example.invalid/r.snack\"\nend\n",
	})
	wantError(t, errs, "plain HTTP")
}

func TestOversizedSnackIsRefused(t *testing.T) {
	big := strings.Repeat("#", maxSnackBytes+10)
	url := serveSnack(t, func() string { return big })
	_, errs := evalProject(t, map[string]string{
		"main.scute": fmt.Sprintf("snack \"r\" from %q\nend\n", url),
	})
	wantError(t, errs, "larger than")
}

func TestLockFileIsSharedByTheWholeProject(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".gecko"), 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "network", "prod")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, want := LockPathFor(sub), filepath.Join(root, LockFileName); got != want {
		t.Errorf("LockPathFor = %s, want %s", got, want)
	}
}
