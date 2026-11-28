package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"time"

	"github.com/gecko-iac/gecko/internal/core"
	"github.com/gecko-iac/gecko/internal/lang"
	"github.com/gecko-iac/gecko/internal/ui"
)

// ─── gecko molt ───────────────────────────────────────────────────────────────

var moltCmd = &Command{
	Name:    "molt",
	Short:   "Destroy all managed infrastructure",
	Aliases: []string{"destroy", "teardown"},
	Long: `gecko molt destroys all infrastructure managed by Gecko in the target workspace.
Like a gecko shedding its entire skin — everything goes.

⚠️  This is a destructive operation. All resources will be permanently deleted.
Protected resources will be skipped unless --force is used.`,
	Flags: []Flag{
		{Name: "workspace", Short: "w", Default: "", Usage: "Target workspace to destroy"},
		{Name: "stack", Short: "s", Default: "", Usage: "Specific stack to destroy"},
		{Name: "target", Short: "t", Default: "", Usage: "Destroy only this resource"},
		{Name: "auto-approve", Short: "y", Default: "false", Usage: "Skip confirmation prompt"},
		{Name: "force", Short: "f", Default: "false", Usage: "Destroy protected resources too"},
	},
	Run: runMolt,
}

func runMolt(args []string, flags map[string]string) error {
	// Ctrl-C stops the run between resources; what was already destroyed is
	// saved to state first.
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stopSignals()

	ui.PrintBannerSmall("molt")

	workspace := currentWorkspace(flags)
	autoApprove := flagSet(flags, "auto-approve") || flagSet(flags, "y")
	target := flagVal(flags, "target", "")

	fmt.Printf("  %s%s⚠  WARNING: This will destroy all infrastructure in workspace %q%s\n\n",
		ui.GeckoDanger, ui.Bold, workspace, ui.Reset)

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

	// 2. Configure providers
	if err := resolveHabitatSecrets(loaded, secretResolverFor(loaded)); err != nil {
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
	stateBackend, _, err := loadBackend(loaded)
	if err != nil {
		spin.Stop(false)
		ui.Error(fmt.Sprintf("Cannot open state: %s", err))
		return err
	}
	spin.Stop(true)

	// 4. Build the destroy plan from state, so resources whose declaration
	// was already removed are destroyed too. Dependents go first.
	spin = ui.NewSpinner("Building destroy plan")
	spin.Start()
	engine := core.NewEngine(loaded.Stack, stateBackend)
	engine.SetForce(flagSet(flags, "force") || flagSet(flags, "f"))
	plan, err := engine.PlanDestroy(ctx, target)
	if err != nil {
		spin.Stop(false)
		ui.Error(fmt.Sprintf("Could not build the destroy plan: %s", err))
		return err
	}
	spin.Stop(true)
	diffs := plan.Diffs

	if len(plan.Kept) > 0 {
		fmt.Println()
		ui.Header("Kept")
		for _, k := range plan.Kept {
			ui.Indent(fmt.Sprintf("%s (%s)", resourceLabel(k.ID), k.Reason))
		}
		ui.Indent("Use --force to destroy protected resources too.")
	}

	if len(diffs) == 0 {
		fmt.Println()
		ui.Info("No resources to destroy.")
		fmt.Println()
		return nil
	}

	// 5. Show what will be destroyed
	fmt.Println()
	ui.Header("Resources to Destroy")
	fmt.Println()
	for _, d := range diffs {
		rType, rName := splitResourceID(string(d.ResourceID))
		ui.PlanDestroy(rType, rName)
	}
	fmt.Println()
	ui.PlanSummary(0, 0, len(diffs))

	// 6. Confirm
	if !autoApprove {
		fmt.Printf("  %sType %s%q%s to confirm destruction: ",
			ui.GeckoMuted, ui.GeckoDanger+ui.Bold, workspace, ui.Reset)
		var confirm string
		_, _ = fmt.Scanln(&confirm)
		if confirm != workspace {
			fmt.Println()
			ui.Info("Destruction cancelled. Your infrastructure is intact.")
			fmt.Println()
			return nil
		}
	}

	fmt.Println()
	ui.Header("Destroying Resources")
	fmt.Println()

	// 7. Apply destroy plan
	applyStart := time.Now()
	applyResult, applyErr := engine.Apply(ctx, plan, func(id core.ResourceID, status core.ResourceStatus) {
		rType, rName := splitResourceID(string(id))
		label := fmt.Sprintf("%s.%s", rType, rName)
		if status == core.StatusPending {
			s := ui.NewSpinner(fmt.Sprintf("  %sdestroying%s  %-50s", ui.GeckoDanger, ui.Reset, label))
			s.Start()
			// spinner runs until next status update; since Apply is sequential we stop inline
			s.Stop(true)
		}
	})

	if applyResult == nil {
		ui.Error(fmt.Sprintf("Destroy could not start: %s", applyErr))
		return applyErr
	}
	elapsed := time.Since(applyStart)
	fmt.Println()
	ui.Divider()
	fmt.Println()

	succeeded := len(applyResult.Succeeded)

	if applyErr == nil {
		fmt.Printf("  %s💀 Molted.%s Destroyed %s%d resource(s)%s in %s%.1fs%s\n\n",
			ui.GeckoDanger+ui.Bold, ui.Reset,
			ui.GeckoSuccess+ui.Bold, succeeded, ui.Reset,
			ui.GeckoTeal+ui.Bold, elapsed.Seconds(), ui.Reset)
		return nil
	}

	fmt.Printf("  %s⚠ Destroy did not complete%s — %s%d destroyed%s, %s%d failed%s, %s%d skipped%s in %s%.1fs%s\n\n",
		ui.GeckoWarning+ui.Bold, ui.Reset,
		ui.GeckoSuccess, succeeded, ui.Reset,
		ui.GeckoDanger, len(applyResult.Failures), ui.Reset,
		ui.GeckoWarning, len(applyResult.Skipped), ui.Reset,
		ui.GeckoTeal, elapsed.Seconds(), ui.Reset)
	printApplyProblems(applyResult)
	return applyErr
}

// ─── gecko tail ───────────────────────────────────────────────────────────────

var tailCmd = &Command{
	Name:    "tail",
	Short:   "Stream live logs from infrastructure",
	Aliases: []string{"logs", "log", "watch"},
	Long: `gecko tail streams live logs from your infrastructure resources.
Like following a gecko's tail through the dark — track what's happening in real time.

Supports filtering by resource, log level, and time range.`,
	Flags: []Flag{
		{Name: "workspace", Short: "w", Default: "", Usage: "Target workspace"},
		{Name: "resource", Short: "r", Default: "", Usage: "Filter to specific resource (type::name)"},
		{Name: "level", Short: "l", Default: "info", Usage: "Minimum log level: debug, info, warn, error"},
		{Name: "since", Default: "5m", Usage: "Show logs from this duration ago: 5m, 1h, 24h"},
		{Name: "follow", Short: "f", Default: "true", Usage: "Follow log output"},
		{Name: "timestamps", Default: "true", Usage: "Show timestamps"},
		{Name: "json", Default: "false", Usage: "Output raw JSON log entries"},
		{Name: "grep", Short: "g", Default: "", Usage: "Filter log lines by pattern"},
	},
	Run: runTail,
}

func runTail(args []string, flags map[string]string) error {
	return notImplemented("tail",
		"Use your provider's own log tooling for now.")
}

// ─── gecko lick ───────────────────────────────────────────────────────────────

var lickCmd = &Command{
	Name:    "lick",
	Short:   "Inspect a resource in detail",
	Aliases: []string{"inspect", "show", "describe"},
	Long: `gecko lick inspects a resource's current state, configuration, and metadata.
Like a gecko licking its eyes to see more clearly — get full visibility into any resource.

Shows inputs, outputs, dependencies, drift status, and recent events.`,
	Args: []string{"resource"},
	Flags: []Flag{
		{Name: "workspace", Short: "w", Default: "", Usage: "Target workspace"},
		{Name: "output", Short: "o", Default: "pretty", Usage: "Output format: pretty, json, yaml"},
		{Name: "events", Default: "true", Usage: "Show recent events"},
	},
	Run: runLick,
}

func runLick(args []string, flags map[string]string) error {
	ui.PrintBannerSmall("lick")
	if len(args) == 0 {
		err := fmt.Errorf("a resource is required: gecko lick <type::name>")
		ui.Error(err.Error())
		return err
	}
	want := args[0]

	t, err := openClutchTarget(flags, "")
	if err != nil {
		ui.Error(err.Error())
		return err
	}
	st, err := t.load(context.Background())
	if err != nil {
		ui.Error(fmt.Sprintf("Cannot read state: %s", err))
		return err
	}
	var matches []*core.ResourceState
	for id, rs := range st.Resources {
		// Accept type::name, the bare name, and the type.name form other
		// commands print.
		rType, rName := splitResourceID(string(id))
		if string(id) == want || rName == want || rType+"."+rName == want {
			matches = append(matches, rs)
		}
	}
	switch len(matches) {
	case 0:
		err := fmt.Errorf("no resource %q in the state of %s/%s. 'gecko clutch show' lists what is tracked", want, t.stack, t.workspace)
		ui.Error(err.Error())
		return err
	case 1:
	default:
		err := fmt.Errorf("%q matches %d resources; use the full type::name", want, len(matches))
		ui.Error(err.Error())
		return err
	}
	rs := matches[0]

	ui.Header("Resource")
	ui.Label("ID", string(rs.ID))
	ui.Label("Status", string(rs.Status))
	if rs.Error != "" {
		ui.Label("Last error", rs.Error)
	}
	if rs.ExternalID != "" {
		ui.Label("External ID", rs.ExternalID)
	}
	if rs.Protected {
		ui.Label("Protected", "yes")
	}
	if !rs.CreatedAt.IsZero() {
		ui.Label("Created", rs.CreatedAt.Local().Format(time.RFC1123))
	}
	if !rs.UpdatedAt.IsZero() {
		ui.Label("Updated", rs.UpdatedAt.Local().Format(time.RFC1123))
	}
	for _, dep := range rs.DependsOn {
		ui.Label("Depends on", string(dep))
	}
	fmt.Println()

	printValues := func(title string, values map[string]interface{}) {
		if len(values) == 0 {
			return
		}
		keys := make([]string, 0, len(values))
		for k := range values {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		ui.Header(title)
		for _, k := range keys {
			ui.Label(k, fmt.Sprintf("%v", values[k]))
		}
		fmt.Println()
	}
	printValues("Inputs (as declared; secrets are shown as placeholders)", rs.Inputs)
	printValues("Outputs (from the provider)", rs.Outputs)
	ui.Info("This is the recorded state. Run 'gecko crawl --refresh' to compare it with the provider.")
	fmt.Println()
	return nil
}

// ─── gecko bask ───────────────────────────────────────────────────────────────

var baskCmd = &Command{
	Name:    "bask",
	Short:   "Show infrastructure status dashboard",
	Aliases: []string{"status", "dash", "dashboard"},
	Long: `gecko bask shows a full dashboard of all managed infrastructure.
Like a gecko basking in the sun — take stock of everything under your control.

Displays resource health, provider statuses, recent changes, and workspace info.`,
	Flags: []Flag{
		{Name: "workspace", Short: "w", Default: "", Usage: "Target workspace (default: all)"},
		{Name: "watch", Default: "false", Usage: "Continuously refresh the dashboard"},
		{Name: "interval", Default: "10", Usage: "Refresh interval in seconds (with --watch)"},
	},
	Run: runBask,
}

func runBask(args []string, flags map[string]string) error {
	ctx := context.Background()

	ui.PrintBannerSmall("bask")

	workspace := currentWorkspace(flags)

	// 1. Load project for name/workspace info
	loaded, err := lang.LoadProject(loadOptions(flags, workspace))
	if err != nil {
		ui.Error(fmt.Sprintf("No Gecko project found: %s", err))
		return err
	}

	// 2. Load state
	stateBackend, backendType, err := loadBackend(loaded)
	if err != nil {
		ui.Error(fmt.Sprintf("Cannot open state: %s", err))
		return err
	}
	stackState, err := stateBackend.Load(ctx, loaded.Stack.Name, workspace)
	if err != nil {
		ui.Error(fmt.Sprintf("Cannot read state: %s", err))
		return err
	}
	if err := core.CheckStateOwner(stackState, loaded.Stack.Project); err != nil {
		ui.Error(err.Error())
		return err
	}
	if stackState == nil {
		stackState = &core.StackState{Resources: make(map[core.ResourceID]*core.ResourceState)}
	}
	fmt.Println()

	// 3. Project info
	ui.Header("Project")
	ui.Label("Name", loaded.Stack.Name)
	ui.Label("Directory", loaded.ProjectDir)
	ui.Label("Active Workspace", workspace)
	ui.Label("State Backend", backendType)
	fmt.Println()

	// 4. Resources
	if len(stackState.Resources) == 0 {
		ui.Info("No resources in state. Run 'gecko grip' to apply your infrastructure.")
		fmt.Println()
		return nil
	}

	// Count by provider
	providerCounts := make(map[string]int)
	for _, rs := range stackState.Resources {
		providerCounts[rs.ProviderID]++
	}

	ui.Header("Providers")
	ui.TableHeader("Provider", "Status", "Resources")
	for provider, count := range providerCounts {
		ui.TableRow(provider, ui.StatusTag("healthy"), fmt.Sprintf("%d managed", count))
	}
	fmt.Println()

	// 5. Resource table
	ui.Header(fmt.Sprintf("Resources — %s workspace", workspace))
	ui.TableHeader("Resource", "Provider", "Status")

	healthy, failed, drifted := 0, 0, 0
	for id, rs := range stackState.Resources {
		rType, rName := splitResourceID(string(id))
		label := fmt.Sprintf("%s.%s", rType, rName)
		statusStr := string(rs.Status)
		switch rs.Status {
		case core.StatusRunning:
			healthy++
		case core.StatusFailed:
			failed++
			statusStr = "failed"
		case core.StatusDrifted:
			drifted++
			statusStr = "drifted"
		default:
			healthy++
		}
		ui.TableRow(label, rs.ProviderID, ui.StatusTag(statusStr))
	}
	fmt.Println()

	// 6. Summary
	ui.Divider()
	fmt.Printf("  %s%d resource(s)%s   %s%d healthy%s   %s%d drifted%s   %s%d failed%s\n\n",
		ui.BrightWhite+ui.Bold, len(stackState.Resources), ui.Reset,
		ui.GeckoSuccess+ui.Bold, healthy, ui.Reset,
		ui.GeckoWarning+ui.Bold, drifted, ui.Reset,
		ui.GeckoDanger+ui.Bold, failed, ui.Reset)

	return nil
}
