package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gecko-iac/gecko/internal/lang"
	"github.com/gecko-iac/gecko/internal/ui"
)

// snackCmd is the top-level `gecko snack` command group
var snackCmd = &Command{
	Name:    "snack",
	Short:   "Manage Snack modules — Gecko's reusable infrastructure building blocks",
	Aliases: []string{},
	Long: `Snacks are reusable, parameterized infrastructure modules. A .snack file
exports named templates of spawn blocks that any .scute file can consume:

  snack "monitoring" from "./modules/monitoring.snack"
    namespace: "observability"
    replicas:  3
  end

Sources can be local paths, HTTPS URLs, a file in any git repository
(git+https://host/repo.git//path.snack@ref), or a registry you configure with
GECKO_SNACK_REGISTRY (snack:org/name@version).

Subcommands:
  gecko snack add <source>    — fetch a remote snack and pin it in gecko.lock
  gecko snack list            — list local and pinned snacks
  gecko snack update <source> — re-fetch a pinned snack and move its pin
  gecko snack new <name>      — scaffold a new .snack file
  gecko snack info <source>   — show params, emits, and spawns
  gecko snack verify          — check snacks against gecko.lock

Remote snacks are pinned by content hash in gecko.lock, which belongs in
version control. Set GECKO_FROZEN_LOCK=1 in CI to refuse unpinned snacks.`,
	Flags: []Flag{},
	Run:   runSnackHelp,
	Subcommands: map[string]*Command{
		"add":    snackAddCmd,
		"list":   snackListCmd,
		"update": snackUpdateCmd,
		"new":    snackNewCmd,
		"info":   snackInfoCmd,
		"verify": snackVerifyCmd,
	},
}

func runSnackHelp(args []string, flags map[string]string) error {
	// Route to subcommand if first arg matches
	if len(args) > 0 {
		subs := map[string]*Command{
			"add":    snackAddCmd,
			"list":   snackListCmd,
			"update": snackUpdateCmd,
			"new":    snackNewCmd,
			"info":   snackInfoCmd,
			"verify": snackVerifyCmd,
		}
		if sub, ok := subs[args[0]]; ok {
			remaining, parsedFlags, _ := parseFlags(args[1:], sub.Flags)
			return sub.Run(remaining, parsedFlags)
		}
	}
	ui.PrintBannerSmall("snack")
	fmt.Printf(`Snacks are reusable, parameterized infrastructure modules.

  gecko snack add <source>    fetch a remote snack and pin it in gecko.lock
  gecko snack list            list local and pinned snacks
  gecko snack update <source> re-fetch a pinned snack and move its pin
  gecko snack new <name>      scaffold a new .snack file
  gecko snack info <source>   show params, emits, and spawns
  gecko snack verify          check snacks against gecko.lock
`)
	fmt.Println()
	return nil
}

// ─── gecko snack add ──────────────────────────────────────────────────────────

var snackAddCmd = &Command{
	Name:  "add",
	Short: "Fetch a remote snack and pin it in gecko.lock",
	Long: `gecko snack add <source>

Fetches a .snack file, shows what it exports, and records its content hash in
gecko.lock. From then on Gecko only accepts that exact content for the source
until you run 'gecko snack update'. Commit gecko.lock.

Sources:
  ./path/to/module.snack             local file (never pinned; it is your code)
  https://example.com/module.snack   direct HTTPS URL
  git+https://host/repo.git//path/module.snack@v1.0.0
                                     a file in any git repository (https, ssh or file)
  snack:org/name@v1.0.0              the registry named by GECKO_SNACK_REGISTRY`,
	Flags: []Flag{},
	Run:   runSnackAdd,
}

// snackFetcher returns the fetcher for the project in the current directory.
func snackFetcher() *lang.SnackFetcher {
	cwd, _ := os.Getwd()
	return &lang.SnackFetcher{CacheDir: lang.CacheDir(), LockPath: lang.LockPathFor(cwd)}
}

func shortHash(sum string) string {
	if len(sum) > 12 {
		return sum[:12]
	}
	return sum
}

func runSnackAdd(args []string, flags map[string]string) error {
	ui.PrintBannerSmall("snack add")

	if len(args) == 0 {
		ui.Error("Usage: gecko snack add <source>")
		return fmt.Errorf("source required")
	}

	source := args[0]
	fetcher := snackFetcher()
	cwd, _ := os.Getwd()

	sp := ui.NewSpinner(fmt.Sprintf("Fetching %s", source))
	sp.Start()
	data, src, err := fetcher.Fetch(source, cwd)
	sp.Stop(err == nil)

	if err != nil {
		ui.Error(fmt.Sprintf("Failed to fetch snack: %v", err))
		return err
	}

	// Parse to validate and extract export names
	sf, parseErrs := lang.ParseSnackFile(string(data), source)
	if len(parseErrs) > 0 {
		ui.Warn("Snack fetched but has parse errors:")
		for _, e := range parseErrs {
			fmt.Printf("  %s\n", e.Error())
		}
	}

	switch {
	case src.Kind == "local":
		ui.Success(fmt.Sprintf("%s is a local snack; local snacks are read directly and not pinned", source))
	case src.Pinned:
		ui.Success(fmt.Sprintf("Pinned %s", source))
		ui.Label("sha256", src.SHA256)
		ui.Label("Lock file", fetcher.LockPath)
		ui.Indent("Review the snack before using it, then commit the lock file.")
	default:
		ui.Success(fmt.Sprintf("%s is already pinned and matches (sha256:%s)", source, shortHash(src.SHA256)))
	}
	fmt.Println()

	if sf != nil && len(sf.Exports) > 0 {
		ui.Header(fmt.Sprintf("Exports (%d)", len(sf.Exports)))
		for _, ex := range sf.Exports {
			fmt.Printf("  %s%s%s", ui.GeckoGreen+ui.Bold, ex.Name, ui.Reset)
			if len(ex.Params) > 0 {
				params := make([]string, len(ex.Params))
				for i, p := range ex.Params {
					params[i] = p.Name
				}
				fmt.Printf("  %s(%s)%s", ui.GeckoMuted, strings.Join(params, ", "), ui.Reset)
			}
			fmt.Println()
			for _, s := range ex.Spawns {
				fmt.Printf("    %s+ %s%s  %s\n", ui.GeckoTeal, s.TypeStr, ui.Reset, s.Name)
			}
			for _, em := range ex.Emits {
				fmt.Printf("    %s↑ emit %s%s\n", ui.GeckoWarning, em.Name, ui.Reset)
			}
		}
		fmt.Println()
	}

	return nil
}

// ─── gecko snack list ─────────────────────────────────────────────────────────

var snackListCmd = &Command{
	Name:  "list",
	Short: "List local snacks and the remote snacks pinned in gecko.lock",
	Flags: []Flag{},
	Run:   runSnackList,
}

// localSnackFiles returns the .snack files under dir, relative to it.
func localSnackFiles(dir string) []string {
	var out []string
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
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
		if strings.HasSuffix(path, ".snack") {
			if rel, err := filepath.Rel(dir, path); err == nil {
				out = append(out, rel)
			}
		}
		return nil
	})
	return out
}

func runSnackList(args []string, flags map[string]string) error {
	ui.PrintBannerSmall("snack list")
	fetcher := snackFetcher()
	lock, err := lang.ReadLockFile(fetcher.LockPath)
	if err != nil {
		ui.Error(err.Error())
		return err
	}

	cwd, _ := os.Getwd()
	if local := localSnackFiles(cwd); len(local) > 0 {
		ui.Header(fmt.Sprintf("Local Snacks (%d)", len(local)))
		for _, f := range local {
			fmt.Printf("  %s\n", f)
		}
		fmt.Println()
	}

	ui.Header(fmt.Sprintf("Pinned Remote Snacks (%d)", len(lock.Snacks)))
	if len(lock.Snacks) == 0 {
		ui.Indent("None. Use: gecko snack add <source>")
		fmt.Println()
		return nil
	}
	ui.TableHeader("Source", "sha256", "Size")
	for _, source := range lock.Sources() {
		e := lock.Snacks[source]
		ui.TableRow(source, shortHash(e.SHA256), fmt.Sprintf("%d B", e.Size))
	}
	fmt.Println()
	ui.Indent(fmt.Sprintf("Lock file: %s", fetcher.LockPath))
	fmt.Println()
	return nil
}

// ─── gecko snack update ───────────────────────────────────────────────────────

var snackUpdateCmd = &Command{
	Name:  "update",
	Short: "Re-fetch pinned snacks and move their pins in gecko.lock",
	Long: `gecko snack update [source...]

Re-fetches the named sources, or every source in gecko.lock with --all, and
records the new content hash. This is the only command that changes an
existing pin. Review the difference before committing gecko.lock.`,
	Flags: []Flag{
		{Name: "all", Short: "a", Default: "false", Usage: "Update every pinned snack"},
	},
	Run: runSnackUpdate,
}

func runSnackUpdate(args []string, flags map[string]string) error {
	ui.PrintBannerSmall("snack update")
	fetcher := snackFetcher()
	lock, err := lang.ReadLockFile(fetcher.LockPath)
	if err != nil {
		ui.Error(err.Error())
		return err
	}

	sources := args
	if len(sources) == 0 {
		if !flagSet(flags, "all") {
			ui.Error("Name the snack to update, or pass --all to update every pinned snack")
			return fmt.Errorf("source required")
		}
		sources = lock.Sources()
	}
	if len(sources) == 0 {
		ui.Info("No pinned snacks to update.")
		return nil
	}

	fetcher.Update = true
	cwd, _ := os.Getwd()
	failed := 0
	for _, source := range sources {
		old, wasPinned := lock.Snacks[source]
		if !wasPinned {
			ui.Error(fmt.Sprintf("%s is not pinned in %s (use 'gecko snack add')", source, fetcher.LockPath))
			failed++
			continue
		}
		_, src, err := fetcher.Fetch(source, cwd)
		switch {
		case err != nil:
			ui.Error(fmt.Sprintf("%s: %v", source, err))
			failed++
		case src.SHA256 == old.SHA256:
			fmt.Printf("  = %s  unchanged (sha256:%s)\n", source, shortHash(old.SHA256))
		default:
			fmt.Printf("  ~ %s  sha256:%s -> sha256:%s\n", source, shortHash(old.SHA256), shortHash(src.SHA256))
		}
	}
	fmt.Println()
	if failed > 0 {
		return fmt.Errorf("%d snack(s) could not be updated", failed)
	}
	ui.Success("Lock file is up to date. Review changed snacks before committing it.")
	fmt.Println()
	return nil
}

// ─── gecko snack new ──────────────────────────────────────────────────────────

var snackNewCmd = &Command{
	Name:  "new",
	Short: "Scaffold a new .snack file",
	Flags: []Flag{
		{Name: "dir", Short: "d", Default: ".", Usage: "Directory to create snack in"},
	},
	Run: runSnackNew,
}

func runSnackNew(args []string, flags map[string]string) error {
	ui.PrintBannerSmall("snack new")

	name := "my-module"
	if len(args) > 0 {
		name = args[0]
	}
	dir := flagVal(flags, "dir", ".")

	filename := filepath.Join(dir, name+".snack")
	if _, err := os.Stat(filename); err == nil {
		ui.Error(fmt.Sprintf("%s already exists", filename))
		return fmt.Errorf("file exists")
	}

	content := generateSnackTemplate(name)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if err := os.WriteFile(filename, []byte(content), 0644); err != nil {
		return err
	}

	ui.Success(fmt.Sprintf("Scaffolded: %s", filename))
	fmt.Println()
	ui.Header("Usage in your .scute file")
	fmt.Printf("  %ssnack %q from \"./%s\"%s\n", ui.GeckoTeal, name, name+".snack", ui.Reset)
	fmt.Printf("  %s  param_name: value%s\n", ui.GeckoMuted, ui.Reset)
	fmt.Printf("  %send%s\n", ui.GeckoTeal, ui.Reset)
	fmt.Println()
	return nil
}

// ─── gecko snack info ─────────────────────────────────────────────────────────

var snackInfoCmd = &Command{
	Name:  "info",
	Short: "Show parameters, emits, and spawns of a snack",
	Flags: []Flag{},
	Run:   runSnackInfo,
}

func runSnackInfo(args []string, flags map[string]string) error {
	ui.PrintBannerSmall("snack info")

	if len(args) == 0 {
		ui.Error("Usage: gecko snack info <source>")
		return fmt.Errorf("source required")
	}

	source := args[0]
	cwd, _ := os.Getwd()

	// Inspection does not pin: looking at a snack is not a decision to trust it.
	data, src, err := lang.FetchSnack(source, cwd, lang.CacheDir())
	if err != nil {
		ui.Error(fmt.Sprintf("Cannot fetch snack: %v", err))
		return err
	}

	sf, parseErrs := lang.ParseSnackFile(string(data), source)
	if len(parseErrs) > 0 {
		ui.Header("Parse Errors")
		for _, e := range parseErrs {
			ui.Error(e.Error())
		}
		return fmt.Errorf("parse failed")
	}

	ui.Label("Source", source)
	ui.Label("Kind", src.Kind)
	ui.Label("Exports", fmt.Sprintf("%d", len(sf.Exports)))
	fmt.Println()

	for _, ex := range sf.Exports {
		fmt.Printf("  %s%s%s\n", ui.GeckoGreen+ui.Bold+ui.BrightWhite, ex.Name, ui.Reset)
		fmt.Println()

		if len(ex.Params) > 0 {
			ui.Header("  Parameters")
			for _, p := range ex.Params {
				typeStr := tokenTypeStr(p.TypeHint)
				defStr := ""
				if p.Default != nil {
					defStr = fmt.Sprintf("  %s(default)%s", ui.GeckoMuted, ui.Reset)
				} else {
					defStr = fmt.Sprintf("  %s(required)%s", ui.GeckoDanger, ui.Reset)
				}
				fmt.Printf("    %s%-20s%s %s%-8s%s%s\n",
					ui.BrightWhite, p.Name, ui.Reset,
					ui.GeckoTeal, typeStr, ui.Reset,
					defStr)
			}
			fmt.Println()
		}

		if len(ex.Spawns) > 0 {
			ui.Header("  Spawns")
			for _, s := range ex.Spawns {
				prot := ""
				if s.Protected {
					prot = " 🛡"
				}
				fmt.Printf("    %s+ %s%s  as  %s%s%s%s\n",
					ui.GeckoGreen, s.TypeStr, ui.Reset,
					ui.BrightWhite, s.Name, ui.Reset, prot)
			}
			fmt.Println()
		}

		if len(ex.Emits) > 0 {
			ui.Header("  Emits")
			for _, em := range ex.Emits {
				fmt.Printf("    %s↑ %s%s\n", ui.GeckoWarning+ui.Bold, em.Name, ui.Reset)
			}
			fmt.Println()
		}
	}

	return nil
}

// ─── gecko snack verify ───────────────────────────────────────────────────────

var snackVerifyCmd = &Command{
	Name:  "verify",
	Short: "Check that snacks are well-formed and that pinned snacks match gecko.lock",
	Long: `gecko snack verify [file...]

Parses the given .snack files (or every local .snack file) and checks each
remote snack in gecko.lock against its pinned hash. With --fetch, pinned
snacks are downloaded again and compared, which detects a source whose
content has changed since it was pinned.`,
	Flags: []Flag{
		{Name: "fetch", Default: "false", Usage: "Download pinned snacks again and compare with the lock"},
	},
	Run: runSnackVerify,
}

func runSnackVerify(args []string, flags map[string]string) error {
	ui.PrintBannerSmall("snack verify")

	cwd, _ := os.Getwd()
	sources := args
	if len(sources) == 0 {
		sources = localSnackFiles(cwd)
	}

	bad := 0
	fail := func(format string, a ...interface{}) {
		fmt.Printf("  x "+format+"\n", a...)
		bad++
	}
	pass := func(format string, a ...interface{}) {
		fmt.Printf("  ok "+format+"\n", a...)
	}

	for _, source := range sources {
		data, err := os.ReadFile(source)
		if err != nil {
			fail("%s: cannot read: %v", source, err)
			continue
		}
		if _, parseErrs := lang.ParseSnackFile(string(data), source); len(parseErrs) > 0 {
			fail("%s", source)
			for _, e := range parseErrs {
				fmt.Printf("      %s\n", e.Error())
			}
			continue
		}
		pass("%s", source)
	}

	fetcher := snackFetcher()
	lock, err := lang.ReadLockFile(fetcher.LockPath)
	if err != nil {
		ui.Error(err.Error())
		return err
	}
	refetch := flagSet(flags, "fetch")
	for _, source := range lock.Sources() {
		entry := lock.Snacks[source]
		if refetch {
			// Bypass the cache: an empty cache directory forces a download,
			// which Fetch compares with the pin.
			tmp, err := os.MkdirTemp("", "gecko-verify-*")
			if err != nil {
				return err
			}
			fresh := &lang.SnackFetcher{CacheDir: tmp, LockPath: fetcher.LockPath}
			_, _, ferr := fresh.Fetch(source, cwd)
			_ = os.RemoveAll(tmp)
			if ferr != nil {
				fail("%s: %v", source, ferr)
				continue
			}
			pass("%s  matches lock (sha256:%s)", source, shortHash(entry.SHA256))
			continue
		}
		cached, err := fetcher.VerifyCached(entry)
		switch {
		case err != nil:
			fail("%s: %v", source, err)
		case cached:
			pass("%s  cached copy matches lock (sha256:%s)", source, shortHash(entry.SHA256))
		default:
			fmt.Printf("  -  %s  not cached; it is fetched and checked on next use (or run with --fetch)\n", source)
		}
	}

	if len(sources) == 0 && len(lock.Snacks) == 0 {
		ui.Info("No .snack files or pinned snacks found.")
		return nil
	}

	fmt.Println()
	if bad > 0 {
		ui.Error(fmt.Sprintf("%d snack(s) failed verification.", bad))
		return fmt.Errorf("verification failed")
	}
	ui.Success("All snacks verified.")
	fmt.Println()
	return nil
}

// ─── Template Generator ───────────────────────────────────────────────────────

func generateSnackTemplate(name string) string {
	return fmt.Sprintf(`# %s.snack — Gecko Snack Module
#
# A snack is a reusable, parameterized bundle of spawn blocks.
# Consume this snack in any .scute file:
#
#   snack "%s" from "./%s.snack"
#     namespace: "my-namespace"
#     replicas:  3
#   end
#
# Then access emitted values:
#   signal "endpoint"
#     value: %s.endpoint
#   end

export "%s"
  # ── Parameters ───────────────────────────────────────────────────────────────
  # Parameters let callers customize this module.
  # Declare types and defaults; callers override in their snack block.
  param namespace  string: "%s"
  param replicas   number: 2
  param image      string: "nginx:latest"
  param port       number: 8080

  # ── Computed locals ───────────────────────────────────────────────────────────
  camouflage
    labels:
      app:        "%s"
      managed-by: "gecko"
    end
  end

  # ── Resources this snack spawns ───────────────────────────────────────────────
  spawn "proxmox:vm" as "web"
    node:   "pve"
    name:   namespace
    cores:  2
    memory: 4096
    clone:  image
    tags:   labels
  end

  spawn "proxmox:network" as "net"
    needs: @web
    node:  "pve"
    iface: "vmbr1"
    cidr:  "10.10.10.1/24"
  end

  spawn "fly:app" as "app"
    name:   namespace
    org:    "personal"
  end

  # ── Emitted values (accessible as %s.signal_name) ─────────────────────────────
  emit "namespace"
    value: @ns.name
  end

  emit "endpoint"
    value: "http://#{namespace}.svc.cluster.local:#{port}"
  end

  emit "service_name"
    value: @svc.name
  end
end
`, name, name, name, name, name, name, name, name)
}

// ─── Helpers ──────────────────────────────────────────────────────────────────

func tokenTypeStr(tt lang.TokenType) string {
	switch tt {
	case lang.TYPE_STRING:
		return "string"
	case lang.TYPE_NUMBER:
		return "number"
	case lang.TYPE_BOOL:
		return "bool"
	case lang.TYPE_LIST:
		return "list"
	case lang.TYPE_MAP:
		return "map"
	case lang.TYPE_ANY:
		return "any"
	}
	return "any"
}

func init() {
	snackCmd.Subcommands = map[string]*Command{
		"add":    snackAddCmd,
		"list":   snackListCmd,
		"update": snackUpdateCmd,
		"new":    snackNewCmd,
		"info":   snackInfoCmd,
		"verify": snackVerifyCmd,
	}
}
