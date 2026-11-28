package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gecko-iac/gecko/internal/core"
)

// StateDirName is the directory, relative to a project root, where the local
// backend keeps state unless the store block says otherwise.
var StateDirName = filepath.Join(".gecko", "state")

// EnvIgnoreLegacy, when set to a non-empty value, tells Open to ignore state
// left behind in the old machine-wide location (~/.gecko/state).
const EnvIgnoreLegacy = "GECKO_IGNORE_LEGACY_STATE"

// Options describes which backend a project wants and where it lives.
type Options struct {
	// Type is the store block type ("" and "local" both mean local disk).
	Type string
	// Config holds the store block fields.
	Config map[string]interface{}
	// ProjectDir is the absolute project root. Relative local paths resolve
	// against it.
	ProjectDir string
	// StackName and Workspace identify the state being opened. They are only
	// used to detect state stranded in the legacy shared location.
	StackName string
	Workspace string
}

// ErrLegacyState is returned when a project has no state at its own location
// but a file exists at the old machine-wide path that every project shared.
// Gecko refuses to guess whether that file belongs to this project.
type ErrLegacyState struct {
	LegacyPath string
	NewPath    string
}

func (e *ErrLegacyState) Error() string {
	return fmt.Sprintf(
		"found state at the old shared location %s, which every project on this machine used to write to.\n"+
			"  State now lives per project, at %s.\n"+
			"  If the old file belongs to this project, adopt it with 'gecko clutch adopt', or by hand:\n"+
			"      mkdir -p %q && cp %q %q\n"+
			"  If it belongs to another project, set %s=1 to start this project with empty state.",
		e.LegacyPath, e.NewPath,
		filepath.Dir(e.NewPath), e.LegacyPath, e.NewPath,
		EnvIgnoreLegacy,
	)
}

// Open returns the state backend a project asked for.
//
// The local backend stores state inside the project (<project>/.gecko/state)
// unless the store block sets `path`, so separate projects never share a
// state file. Any backend type that is not implemented is an error: silently
// substituting a backend that discards state would make the next apply
// recreate everything.
func Open(opts Options) (core.StateBackend, string, error) {
	switch strings.ToLower(strings.TrimSpace(opts.Type)) {
	case "", "local":
		dir, custom, err := localDir(opts)
		if err != nil {
			return nil, "", err
		}
		if !custom {
			if err := checkLegacy(opts, dir); err != nil {
				return nil, "", err
			}
		}
		b, err := NewLocalBackend(dir)
		if err != nil {
			return nil, "", err
		}
		return b, "local (" + dir + ")", nil
	default:
		return nil, "", fmt.Errorf(
			"state backend %q is not supported by this version of Gecko (supported: local).\n"+
				"  Refusing to continue: running without a working backend would lose track of everything that is applied",
			opts.Type)
	}
}

// localDir resolves the directory the local backend should use and reports
// whether the project chose it explicitly.
func localDir(opts Options) (dir string, custom bool, err error) {
	if raw, ok := opts.Config["path"]; ok {
		p, isString := raw.(string)
		if !isString || strings.TrimSpace(p) == "" {
			return "", false, fmt.Errorf("store \"local\": path must be a non-empty string")
		}
		p = expandHome(p)
		if !filepath.IsAbs(p) {
			if opts.ProjectDir == "" {
				return "", false, fmt.Errorf("store \"local\": relative path %q needs a project directory", p)
			}
			p = filepath.Join(opts.ProjectDir, p)
		}
		return filepath.Clean(p), true, nil
	}
	if opts.ProjectDir == "" {
		return "", false, errors.New("cannot locate state: no project directory and no store path configured")
	}
	return filepath.Join(opts.ProjectDir, StateDirName), false, nil
}

// checkLegacy refuses to proceed when this project has no state of its own
// but the old shared file for the same stack and workspace exists.
func checkLegacy(opts Options, dir string) error {
	if os.Getenv(EnvIgnoreLegacy) != "" || opts.StackName == "" || opts.Workspace == "" {
		return nil
	}
	name := fileName(opts.StackName, opts.Workspace)
	newPath := filepath.Join(dir, name)
	if _, err := os.Stat(newPath); err == nil {
		return nil // project already has its own state
	}
	legacyDir, err := LegacyDir()
	if err != nil {
		return nil // no home directory, so no legacy location to worry about
	}
	legacyPath := filepath.Join(legacyDir, name)
	if sameFile(legacyDir, dir) {
		return nil
	}
	if _, err := os.Stat(legacyPath); err == nil {
		return &ErrLegacyState{LegacyPath: legacyPath, NewPath: newPath}
	}
	return nil
}

// LegacyDir is the machine-wide directory older versions wrote all state to.
func LegacyDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gecko", "state"), nil
}

func sameFile(a, b string) bool {
	ai, errA := os.Stat(a)
	bi, errB := os.Stat(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return os.SameFile(ai, bi)
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[1:])
		}
	}
	return p
}

// ValidateName rejects stack and workspace names that could escape the state
// directory or collide once joined into a file name.
func ValidateName(kind, name string) error {
	if name == "" {
		return fmt.Errorf("%s name is empty", kind)
	}
	if name == "." || name == ".." {
		return fmt.Errorf("%s name %q is not allowed", kind, name)
	}
	for _, r := range name {
		ok := r == '-' || r == '_' ||
			(r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !ok {
			return fmt.Errorf("%s name %q may only contain letters, digits, '-' and '_'", kind, name)
		}
	}
	return nil
}

func fileName(stackName, workspace string) string {
	return fmt.Sprintf("%s.%s.json", stackName, workspace)
}
