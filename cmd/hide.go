package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/gecko-iac/gecko/internal/lang"
	"github.com/gecko-iac/gecko/internal/secrets"
	"github.com/gecko-iac/gecko/internal/ui"
)

// ─── gecko hide ───────────────────────────────────────────────────────────────

var hideCmd = &Command{
	Name:    "hide",
	Short:   "Manage secrets and sensitive configuration",
	Aliases: []string{"secrets", "secret"},
	Long: `gecko hide manages this project's encrypted secrets.
Like a gecko hiding in a crevice — keep sensitive values out of plain sight.

Each project has its own store (.gecko/secrets.gecko, or $GECKO_SECRETS_FILE)
with its own passphrase. A secret is project-wide unless --workspace scopes it
to one workspace; a workspace value overrides the project-wide one.

  gecko hide set <key>       store a secret (value from stdin or a prompt)
  gecko hide get <key>       print a secret's value
  gecko hide delete <key>    remove a secret
  gecko hide list            list keys and their scope (never values)
  gecko hide rekey           change the store's passphrase

The passphrase comes from $GECKO_SECRETS_PASSPHRASE, the first line of
$GECKO_SECRETS_PASSPHRASE_FILE, or a prompt. Reference secrets in Scute with
secret("key").`,
	Args: []string{"subcommand", "key"},
	Flags: []Flag{
		{Name: "workspace", Short: "w", Default: "", Usage: "Scope the secret to one workspace (default: project-wide)"},
		{Name: "key", Short: "k", Default: "", Usage: "Secret key name"},
		{Name: "value", Short: "v", Default: "", Usage: "Secret value. Prefer stdin or the prompt: this is visible in shell history"},
		{Name: "yes", Short: "y", Default: "false", Usage: "Skip the delete confirmation"},
	},
	Run: runHide,
}

func runHide(args []string, flags map[string]string) error {
	sub := "list"
	if len(args) > 0 {
		sub = args[0]
	}
	key := flagVal(flags, "key", "")
	if key == "" && len(args) > 1 {
		key = args[1]
	}
	workspace := flagVal(flags, "workspace", "")

	// `get` prints the value and nothing else so it can be piped.
	if sub != "get" {
		ui.PrintBannerSmall("hide")
	}

	fail := func(msg string) error {
		ui.Error(msg)
		fmt.Println()
		return errors.New(msg)
	}

	switch sub {
	case "set", "get", "delete", "rm", "remove":
		if key == "" {
			return fail(fmt.Sprintf("a key is required: gecko hide %s <key>", sub))
		}
	case "list", "ls", "rekey":
	default:
		return fail(fmt.Sprintf("unknown subcommand %q (set, get, delete, list, rekey)", sub))
	}

	store, err := openSecretStore(sub == "set")
	if err != nil {
		return fail(err.Error())
	}
	scopeLabel := "project-wide"
	if workspace != "" {
		scopeLabel = "workspace " + workspace
	}

	switch sub {
	case "set":
		value, err := secretValue(flags)
		if err != nil {
			return fail(err.Error())
		}
		if err := store.Set(workspace, key, value); err != nil {
			return fail(fmt.Sprintf("could not store %q: %s", key, err))
		}
		ui.Success(fmt.Sprintf("Secret %q stored (%s)", key, scopeLabel))
		ui.Label("Store", store.Path())

	case "get":
		value, err := store.Get(workspace, key)
		if err != nil {
			fmt.Fprintf(os.Stderr, "gecko hide: %s\n", err)
			return err
		}
		fmt.Println(value)
		return nil

	case "delete", "rm", "remove":
		if !flagSet(flags, "yes") && !ui.Confirm(fmt.Sprintf("Delete secret %q (%s)?", key, scopeLabel)) {
			ui.Info("Nothing deleted.")
			fmt.Println()
			return nil
		}
		existed, err := store.Delete(workspace, key)
		if err != nil {
			return fail(fmt.Sprintf("could not delete %q: %s", key, err))
		}
		if !existed {
			return fail(fmt.Sprintf("no secret %q in scope: %s", key, scopeLabel))
		}
		ui.Success(fmt.Sprintf("Secret %q deleted (%s)", key, scopeLabel))

	case "rekey":
		next, err := readNewPassphrase("New passphrase")
		if err != nil {
			return fail(err.Error())
		}
		if err := store.Rekey(next); err != nil {
			return fail(fmt.Sprintf("could not change the passphrase: %s", err))
		}
		ui.Success("Passphrase changed.")
		ui.Label("Store", store.Path())

	default: // list
		entries, err := store.List()
		if err != nil {
			return fail(err.Error())
		}
		ui.Header("Stored Secrets")
		ui.Label("Store", store.Path())
		fmt.Println()
		if len(entries) == 0 {
			ui.Indent("No secrets stored. Add one with: gecko hide set <key>")
			break
		}
		ui.TableHeader("Key", "Scope")
		for _, e := range entries {
			scope := "project-wide"
			if e.Workspace != "" {
				scope = "workspace " + e.Workspace
			}
			ui.TableRow(e.Key, scope)
		}
	}

	fmt.Println()
	return nil
}

// openSecretStore opens the current project's secrets store, obtaining the
// passphrase from the environment or a prompt. creating says the caller is
// about to write, which makes a new store ask for the passphrase twice.
func openSecretStore(creating bool) (*secrets.Store, error) {
	projectDir := ""
	if os.Getenv(secrets.EnvFile) == "" {
		dir, err := lang.FindProjectRoot()
		if err != nil {
			return nil, fmt.Errorf("%s (or set %s)", err, secrets.EnvFile)
		}
		projectDir = dir
	}
	path, err := secrets.DefaultPath(projectDir)
	if err != nil {
		return nil, err
	}

	pass, ok, err := secrets.PassphraseFromEnv()
	if err != nil {
		return nil, err
	}
	if !ok {
		_, statErr := os.Stat(path)
		if creating && os.IsNotExist(statErr) {
			pass, err = readNewPassphrase("Choose a passphrase for this project's secrets")
		} else {
			pass, err = promptHidden("Secrets passphrase: ")
		}
		if err != nil {
			return nil, err
		}
	}
	return secrets.Open(path, pass)
}

// secretValue returns the value for `hide set`: --value, else piped stdin,
// else a hidden prompt.
func secretValue(flags map[string]string) (string, error) {
	if v := flagVal(flags, "value", ""); v != "" && v != "-" {
		return v, nil
	}
	if !stdinIsTerminal() {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return "", fmt.Errorf("could not read the value from stdin: %w", err)
		}
		v := strings.TrimRight(string(data), "\r\n")
		if v == "" {
			return "", errors.New("the value read from stdin is empty")
		}
		return v, nil
	}
	v, err := promptHidden("Secret value: ")
	if err != nil {
		return "", err
	}
	if v == "" {
		return "", errors.New("the value is empty")
	}
	return v, nil
}

func readNewPassphrase(label string) (string, error) {
	first, err := promptHidden(label + ": ")
	if err != nil {
		return "", err
	}
	if first == "" {
		return "", errors.New("the passphrase is empty")
	}
	second, err := promptHidden("Repeat it: ")
	if err != nil {
		return "", err
	}
	if first != second {
		return "", errors.New("the two passphrases do not match")
	}
	return first, nil
}

// stdinIsTerminal reports whether a person can type into stdin. A character
// device is not enough: /dev/null is one too, so on Unix stty must also be
// able to read the terminal settings.
func stdinIsTerminal() bool {
	info, err := os.Stdin.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	c := exec.Command("stty", "-g")
	c.Stdin = os.Stdin
	return c.Run() == nil
}

// promptHidden asks on stderr and reads one line from the terminal without
// echoing it where the platform allows. Without a terminal there is nobody to
// ask, so it fails and names the environment variables instead.
func promptHidden(label string) (string, error) {
	if !stdinIsTerminal() {
		return "", fmt.Errorf("no terminal to ask for the secrets passphrase; set %s or %s",
			secrets.EnvPassphrase, secrets.EnvPassphraseFile)
	}
	fmt.Fprint(os.Stderr, "  "+label)
	hidden := setEcho(false)
	if !hidden {
		fmt.Fprint(os.Stderr, "(input will be visible) ")
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if hidden {
		setEcho(true)
		fmt.Fprintln(os.Stderr)
	}
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// setEcho turns terminal echo on or off using stty, and reports whether it
// worked. Where stty is missing (for example on Windows) input stays visible.
func setEcho(on bool) bool {
	arg := "-echo"
	if on {
		arg = "echo"
	}
	c := exec.Command("stty", arg)
	c.Stdin = os.Stdin
	return c.Run() == nil
}
