package cmd

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/gecko-iac/gecko/internal/lang"
)

// activeWorkspaceFile records the workspace chosen with `gecko clutch select`.
var activeWorkspaceFile = filepath.Join(".gecko", "workspace")

// currentWorkspace decides which workspace a command acts on: the
// --workspace flag, then $GECKO_WORKSPACE, then the workspace selected for
// this project, then "dev".
func currentWorkspace(flags map[string]string) string {
	if w := flagVal(flags, "workspace", ""); w != "" {
		return w
	}
	if w := strings.TrimSpace(os.Getenv("GECKO_WORKSPACE")); w != "" {
		return w
	}
	if root, err := lang.FindProjectRoot(); err == nil {
		if data, err := os.ReadFile(filepath.Join(root, activeWorkspaceFile)); err == nil {
			if w := strings.TrimSpace(string(data)); w != "" {
				return w
			}
		}
	}
	return "dev"
}

// currentStack decides which stack a command acts on: the --stack flag, then
// $GECKO_STACK, then the default stack at the project root.
func currentStack(flags map[string]string) string {
	if s := flagVal(flags, "stack", ""); s != "" {
		return s
	}
	return strings.TrimSpace(os.Getenv("GECKO_STACK"))
}

// loadOptions builds the options every project-loading command uses.
func loadOptions(flags map[string]string, workspace string) lang.LoadOptions {
	return lang.LoadOptions{Workspace: workspace, Stack: currentStack(flags)}
}
