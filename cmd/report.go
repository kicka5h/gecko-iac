package cmd

import (
	"fmt"

	"github.com/gecko-iac/gecko/internal/core"
	"github.com/gecko-iac/gecko/internal/lang"
	"github.com/gecko-iac/gecko/internal/ui"
)

// resourceLabel turns "proxmox:vm::web-01" into "proxmox:vm.web-01".
func resourceLabel(id core.ResourceID) string {
	rType, rName := splitResourceID(string(id))
	return rType + "." + rName
}

// printBlocked lists the changes in a plan that protection will refuse.
func printBlocked(plan *core.PlanResult) {
	if plan.Blocked == 0 {
		return
	}
	ui.Warn(fmt.Sprintf("%d change(s) would destroy a protected resource and will be refused:", plan.Blocked))
	for _, d := range plan.Diffs {
		if !d.Protected {
			continue
		}
		what := "destroy"
		if d.Kind == core.ChangeReplace {
			what = "destroy and recreate"
		}
		ui.Indent(fmt.Sprintf("%s (%s)", resourceLabel(d.ResourceID), what))
	}
	ui.Indent("Lift protection first: declare the resource with `spawn` instead of `spawn!` and apply.")
	fmt.Println()
}

// printApplyProblems reports everything that did not go to plan in an apply
// or destroy: failures with the provider's reason, skipped resources, and
// state that could not be saved.
func printApplyProblems(result *core.ApplyResult) {
	if len(result.Failures) > 0 {
		ui.Header("Failed Resources")
		for _, f := range result.Failures {
			ui.Error(fmt.Sprintf("%s: %s", resourceLabel(f.ID), f.Err))
		}
		fmt.Println()
	}
	if len(result.Skipped) > 0 {
		ui.Header("Skipped Resources")
		for _, s := range result.Skipped {
			ui.Warn(fmt.Sprintf("%s: not attempted because %s", resourceLabel(s.ID), s.Reason))
		}
		fmt.Println()
	}
	if result.StateError != "" {
		ui.Error("State could not be saved: " + result.StateError)
		ui.Indent("Changes made before the failure may be missing from state. Fix the cause, then run")
		ui.Indent("'gecko crawl --refresh' and review the plan before applying again.")
		fmt.Println()
	}
	if result.Canceled {
		ui.Warn("Interrupted. Resources already changed are recorded in state; the rest were not touched.")
		fmt.Println()
	}
}

// notImplemented fails a command that exists in the CLI but has no real
// behavior yet. Printing plausible-looking output for work that was not done
// would be worse than saying so.
func notImplemented(name, instead string) error {
	ui.PrintBannerSmall(name)
	ui.Error(fmt.Sprintf("'gecko %s' is not implemented yet.", name))
	if instead != "" {
		ui.Indent(instead)
	}
	fmt.Println()
	return fmt.Errorf("gecko %s is not implemented", name)
}

// notePinnedSnacks tells the user when loading the project recorded remote
// snacks in gecko.lock for the first time, since that is a trust decision.
func notePinnedSnacks(loaded *lang.LoadedStack) {
	for _, source := range loaded.SnacksPinned {
		ui.Warn(fmt.Sprintf("Pinned new remote snack %s in %s. Review it and commit the lock file.", source, lang.LockFileName))
	}
}
