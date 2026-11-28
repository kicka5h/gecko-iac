package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gecko-iac/gecko/internal/core"
	"github.com/gecko-iac/gecko/internal/fsx"
	"github.com/gecko-iac/gecko/internal/lang"
	"github.com/gecko-iac/gecko/internal/state"
	"github.com/gecko-iac/gecko/internal/ui"
)

var crawlCmd = &Command{
	Name:    "crawl",
	Short:   "Preview infrastructure changes (plan)",
	Aliases: []string{"plan", "preview"},
	Long: `gecko crawl computes the difference between your declared infrastructure
and the current real-world state, showing exactly what would change.

Like a gecko crawling cautiously before striking — survey the terrain before
committing. No changes are made during a crawl.`,
	Flags: []Flag{
		{Name: "workspace", Short: "w", Default: "", Usage: "Target workspace"},
		{Name: "stack", Short: "s", Default: "", Usage: "Specific stack to plan"},
		{Name: "target", Short: "t", Default: "", Usage: "Plan only this resource (type::name)"},
		{Name: "save", Default: "false", Usage: "Save plan to .gecko/plans/ for later use with gecko grip"},
		{Name: "json", Default: "false", Usage: "Output plan as JSON"},
		{Name: "diff", Default: "true", Usage: "Show field-level diffs"},
		{Name: "compact", Default: "false", Usage: "Compact output (no field diffs)"},
		{Name: "refresh", Short: "r", Default: "false", Usage: "Read live state back from providers and report drift before planning"},
	},
	Run: runCrawl,
}

func runCrawl(args []string, flags map[string]string) error {
	ctx := context.Background()

	workspace := currentWorkspace(flags)
	target := flagVal(flags, "target", "")
	showDiff := !flagSet(flags, "compact")
	outputJSON := flagSet(flags, "json")
	if outputJSON {
		// Only the plan goes to stdout; progress and warnings go to stderr.
		ui.SetOutput(os.Stderr)
	}

	ui.PrintBannerSmall("crawl")

	if !outputJSON {
		ui.Info(fmt.Sprintf("Planning workspace %s%q%s...", ui.GeckoTeal, workspace, ui.Reset))
		if target != "" {
			ui.Info(fmt.Sprintf("Target: %s", target))
		}
		fmt.Println()
	}

	// 1. Load project
	spin := ui.NewSpinner("Loading Scute project")
	spin.Start()
	loaded, err := lang.LoadProject(loadOptions(flags, workspace))
	if err != nil {
		spin.Stop(false)
		ui.Error(fmt.Sprintf("Failed to load project: %s", err))
		return err
	}
	spin.Stop(true)
	notePinnedSnacks(loaded)

	// 2. Instantiate and configure providers
	secretResolver := secretResolverFor(loaded)
	if err := resolveHabitatSecrets(loaded, secretResolver); err != nil {
		return err
	}
	spin = ui.NewSpinner("Configuring providers")
	spin.Start()
	warnings := registerProviders(ctx, loaded)
	spin.Stop(true)
	for _, w := range warnings {
		ui.Warn(w)
	}

	// 3. Load state backend
	spin = ui.NewSpinner("Loading current state")
	spin.Start()
	stateBackend, stateDesc, err := loadBackend(loaded)
	if err != nil {
		spin.Stop(false)
		ui.Error(fmt.Sprintf("Cannot open state: %s", err))
		return err
	}
	spin.Stop(true)
	if !outputJSON {
		ui.Label("State", fmt.Sprintf("%s/%s in %s", loaded.Stack.Name, loaded.Stack.Workspace, stateDesc))
	}

	// 4. Create engine and run plan
	spin = ui.NewSpinner("Computing resource dependency graph")
	spin.Start()
	engine := core.NewEngine(loaded.Stack, stateBackend)
	spin.Stop(true)

	// 4b. Optionally refresh state from providers and report drift
	if flagSet(flags, "refresh") {
		spin = ui.NewSpinner("Refreshing state from providers")
		spin.Start()
		refresh, err := engine.Refresh(ctx)
		if err != nil {
			spin.Stop(false)
			ui.Error(fmt.Sprintf("Refresh failed: %s", err))
			return err
		}
		spin.Stop(true)

		if !outputJSON {
			fmt.Println()
			if len(refresh.Drifted) == 0 && len(refresh.Errors) == 0 {
				ui.Info(fmt.Sprintf("No drift detected across %d resource(s) — state matches reality.", refresh.Checked))
			}
			if len(refresh.Drifted) > 0 {
				ui.Header("Drift Detected")
				fmt.Println()
				for _, d := range refresh.Drifted {
					rType, rName := splitResourceID(string(d.ResourceID))
					resource := rType + "." + rName
					if d.Missing {
						fmt.Printf("  %s%s%s %smissing from provider%s\n",
							ui.BrightWhite+ui.Bold, resource, ui.Reset,
							ui.GeckoDanger, ui.Reset)
						continue
					}
					fmt.Printf("  %s%s%s\n", ui.BrightWhite+ui.Bold, resource, ui.Reset)
					for _, fc := range d.Changes {
						if fc.Kind == core.ChangeDelete {
							fmt.Printf("     %s%-45s%s %s%v%s → %s(unset)%s\n",
								ui.GeckoMuted, fc.Field, ui.Reset,
								ui.GeckoDanger, fc.OldValue, ui.Reset,
								ui.GeckoWarning+ui.Italic, ui.Reset)
							continue
						}
						fmt.Printf("     %s%-45s%s %s%v%s → %s%v%s\n",
							ui.GeckoMuted, fc.Field, ui.Reset,
							ui.GeckoDanger, fc.OldValue, ui.Reset,
							ui.GeckoSuccess, fc.NewValue, ui.Reset)
					}
					fmt.Println()
				}
				ui.Info("Drifted resources are marked in state; run 'gecko grip' to reconcile them.")
			}
			for _, e := range refresh.Errors {
				ui.Warn(fmt.Sprintf("refresh: %s", e))
			}
			fmt.Println()
		}
	}

	spin = ui.NewSpinner("Calculating diffs")
	spin.Start()
	plan, err := engine.Plan(ctx)
	if err != nil {
		spin.Stop(false)
		ui.Error(fmt.Sprintf("Plan failed: %s", err))
		return err
	}
	spin.Stop(true)

	if !plan.Filter(target) {
		err := fmt.Errorf("no resource matches --target %q", target)
		ui.Error(err.Error())
		return err
	}

	// 5. Output results

	// JSON output mode
	if outputJSON {
		data, err := json.MarshalIndent(plan, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal plan to JSON: %w", err)
		}
		fmt.Println(string(data))
		return nil
	}

	fmt.Println()
	ui.Header("Resource Changes")
	fmt.Println()

	// Render diffs grouped by kind
	for _, diff := range plan.Diffs {
		// Extract type and name from ResourceID ("proxmox:vm::web-01")
		rType, rName := splitResourceID(string(diff.ResourceID))

		switch diff.Kind {
		case core.ChangeAdd:
			ui.PlanAdd(rType, rName)
		case core.ChangeUpdate, core.ChangeReplace:
			ui.PlanChange(rType, rName)
		case core.ChangeDelete:
			ui.PlanDestroy(rType, rName)
		case core.ChangeNoOp:
			ui.PlanNoChange(rType, rName)
		}
	}

	// Field-level diffs
	if showDiff {
		hasDiffs := false
		for _, diff := range plan.Diffs {
			if len(diff.Changes) > 0 {
				hasDiffs = true
				break
			}
		}

		if hasDiffs {
			fmt.Println()
			ui.Header("Field-Level Diffs")
			fmt.Println()

			for _, diff := range plan.Diffs {
				if len(diff.Changes) == 0 {
					continue
				}
				rType, rName := splitResourceID(string(diff.ResourceID))
				resource := rType + "." + rName
				fmt.Printf("  %s%s%s\n", ui.BrightWhite+ui.Bold, resource, ui.Reset)

				for _, fc := range diff.Changes {
					oldStr := fmt.Sprintf("%v", fc.OldValue)
					newStr := fmt.Sprintf("%v", fc.NewValue)
					if fc.Computed {
						fmt.Printf("     %s%-45s%s %s(known after apply)%s\n",
							ui.GeckoMuted, fc.Field, ui.Reset,
							ui.GeckoWarning+ui.Italic, ui.Reset)
					} else {
						fmt.Printf("     %s%-45s%s %s%s%s → %s%s%s\n",
							ui.GeckoMuted, fc.Field, ui.Reset,
							ui.GeckoDanger, oldStr, ui.Reset,
							ui.GeckoSuccess, newStr, ui.Reset)
					}
				}
				fmt.Println()
			}
		}
	}

	// Summary
	ui.PlanSummary(plan.Adds, plan.Updates, plan.Destroys)
	printBlocked(plan)

	fmt.Printf("  %s%sNote:%s Gecko will make the changes above when you run %sgecko grip%s\n\n",
		ui.GeckoMuted, ui.Italic, ui.Reset,
		ui.GeckoTeal, ui.Reset)

	// 6. Save plan if requested
	if flagSet(flags, "save") {
		planDir := ".gecko/plans"
		if err := os.MkdirAll(planDir, 0750); err != nil {
			ui.Warn(fmt.Sprintf("Could not create plan directory: %s", err))
		} else {
			planFile := filepath.Join(planDir, fmt.Sprintf("plan-%d.json", time.Now().Unix()))
			data, err := json.MarshalIndent(plan, "", "  ")
			if err == nil {
				if err := fsx.WriteFileAtomic(planFile, data); err != nil {
					ui.Warn(fmt.Sprintf("Could not save plan: %s", err))
				} else {
					ui.Success(fmt.Sprintf("Plan saved to %s", planFile))
					fmt.Println()
				}
			}
		}
	}

	return nil
}

// splitResourceID splits "proxmox:vm::web-01" into ("proxmox:vm", "web-01")
func splitResourceID(id string) (resourceType, name string) {
	idx := strings.LastIndex(id, "::")
	if idx < 0 {
		return id, id
	}
	return id[:idx], id[idx+2:]
}

// loadBackend opens the state backend the project's store block asks for.
// It returns an error instead of falling back to anything else: planning or
// applying without the real state would treat existing resources as new.
func loadBackend(loaded *lang.LoadedStack) (core.StateBackend, string, error) {
	config := loaded.BackendConfig
	// Credentials for a remote store may come from secret().
	if core.ContainsSecret(config) {
		resolved, err := core.ResolveSecrets(config, secretResolverFor(loaded))
		if err != nil {
			return nil, "", fmt.Errorf("store %q: %w", loaded.BackendType, err)
		}
		config = resolved.(map[string]interface{})
	}
	return state.Open(state.Options{
		Type:       loaded.BackendType,
		Config:     config,
		ProjectDir: loaded.ProjectDir,
		Project:    loaded.Stack.Project,
		StackName:  loaded.Stack.Name,
		Workspace:  loaded.Stack.Workspace,
	})
}
