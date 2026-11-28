package cmd

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/gecko-iac/gecko/internal/core"
	"github.com/gecko-iac/gecko/internal/lang"
	"github.com/gecko-iac/gecko/internal/ui"
)

// ─── gecko shed ───────────────────────────────────────────────────────────────

var shedCmd = &Command{
	Name:    "shed",
	Short:   "Upgrade providers and the Gecko framework",
	Aliases: []string{"upgrade", "update"},
	Long: `gecko shed upgrades your provider plugins and the Gecko framework itself.
Like a gecko shedding old skin — out with the old, in with the new.

Checks for updates, shows a changelog, and applies upgrades with your approval.`,
	Flags: []Flag{
		{Name: "provider", Short: "p", Default: "", Usage: "Upgrade a specific provider only"},
		{Name: "self", Default: "false", Usage: "Upgrade the gecko CLI itself"},
		{Name: "yes", Short: "y", Default: "false", Usage: "Auto-approve all upgrades"},
		{Name: "check", Short: "c", Default: "false", Usage: "Only check for updates, don't install"},
	},
	Run: runShed,
}

func runShed(args []string, flags map[string]string) error {
	return notImplemented("shed",
		"Upgrade Gecko by installing a newer release; providers are compiled into the binary.")
}

// ─── gecko burrow ─────────────────────────────────────────────────────────────

var burrowCmd = &Command{
	Name:    "burrow",
	Short:   "Import existing resources into Gecko state",
	Aliases: []string{"import"},
	Long: `gecko burrow imports infrastructure that already exists outside of Gecko
into your state so it can be managed going forward.

Like a gecko burrowing into existing terrain — take control of what's already there.
You will still need to add the resource declaration to your stack file.`,
	Args: []string{"resource-type", "external-id"},
	Flags: []Flag{
		{Name: "workspace", Short: "w", Default: "", Usage: "Target workspace"},
		{Name: "name", Short: "n", Default: "", Usage: "Name to assign the imported resource", Required: true},
		{Name: "provider", Short: "p", Default: "", Usage: "Provider to use for import"},
		{Name: "dry-run", Default: "false", Usage: "Preview import without writing state"},
	},
	Run: runBurrow,
}

func runBurrow(args []string, flags map[string]string) error {
	ctx := context.Background()
	ui.PrintBannerSmall("burrow")

	if len(args) < 2 {
		ui.Error("Usage: gecko burrow <resource-type> <external-id> --name <local-name>")
		ui.Indent("Example: gecko burrow proxmox:vm 100 --name web-01")
		fmt.Println()
		return fmt.Errorf("resource-type and external-id required")
	}

	resourceType := core.ResourceType(args[0])
	externalID := args[1]
	name := flagVal(flags, "name", "")
	workspace := currentWorkspace(flags)
	dryRun := flagSet(flags, "dry-run")

	if name == "" {
		ui.Error("--name is required")
		return fmt.Errorf("--name is required")
	}

	ui.Label("Resource Type", string(resourceType))
	ui.Label("External ID", externalID)
	ui.Label("Local Name", name)
	ui.Label("Workspace", workspace)
	if dryRun {
		ui.Label("Mode", ui.GeckoWarning+"dry-run (no state will be written)"+ui.Reset)
	}
	fmt.Println()

	// Load the project so provider credentials come from the stack config.
	spin := ui.NewSpinner("Loading Scute project")
	spin.Start()
	loaded, err := lang.LoadProject(loadOptions(flags, workspace))
	if err != nil {
		spin.Stop(false)
		ui.Error(fmt.Sprintf("Failed to load project: %s", err))
		return err
	}
	spin.Stop(true)
	if err := resolveHabitatSecrets(loaded, secretResolverFor(loaded)); err != nil {
		return err
	}
	warnings := registerProviders(ctx, loaded)
	for _, w := range warnings {
		ui.Warn(w)
	}

	providerName := flagVal(flags, "provider", "")
	if providerName == "" {
		providerName = providerNameForResourceType(resourceType)
	}
	p, ok := loaded.Stack.GetProvider(providerName)
	if !ok {
		ui.Error(fmt.Sprintf("Provider %q is not configured in this project", providerName))
		ui.Indent("Add a provider block to your stack file so gecko can reach it.")
		fmt.Println()
		return fmt.Errorf("provider %q not configured", providerName)
	}

	supported := false
	for _, t := range p.SupportedTypes() {
		if t == resourceType {
			supported = true
			break
		}
	}
	if !supported {
		ui.Error(fmt.Sprintf("Provider %q does not support resource type %q", providerName, resourceType))
		return fmt.Errorf("unsupported resource type %q", resourceType)
	}

	spin = ui.NewSpinner(fmt.Sprintf("Reading %s from provider %s", externalID, providerName))
	spin.Start()
	imported, err := p.Import(ctx, resourceType, externalID)
	if err != nil {
		spin.Stop(false)
		ui.Error(fmt.Sprintf("Import failed: %s", err))
		return err
	}
	spin.Stop(true)

	if imported == nil {
		ui.Error(fmt.Sprintf("No %s with external ID %q found at the provider", resourceType, externalID))
		fmt.Println()
		return fmt.Errorf("resource not found")
	}

	// Rebind the discovered state to the requested local identity.
	id := core.ResourceID(fmt.Sprintf("%s::%s", resourceType, name))
	imported.ID = id
	imported.Type = resourceType
	imported.Name = name
	if imported.ExternalID == "" {
		imported.ExternalID = externalID
	}
	if imported.CreatedAt.IsZero() {
		imported.CreatedAt = time.Now()
	}
	imported.UpdatedAt = time.Now()

	ui.Header("Discovered Resource State")
	ui.Label("status", string(imported.Status))
	ui.Label("external_id", imported.ExternalID)
	keys := make([]string, 0, len(imported.Inputs))
	for k := range imported.Inputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		ui.Label(k, fmt.Sprintf("%v", imported.Inputs[k]))
	}
	fmt.Println()

	if dryRun {
		fmt.Printf("  %s%s(dry-run) Import would succeed — no state written.%s\n\n",
			ui.GeckoWarning, ui.Italic, ui.Reset)
		return nil
	}

	spin = ui.NewSpinner("Writing resource to Gecko state")
	spin.Start()

	backend, backendType, err := loadBackend(loaded)
	if err != nil {
		spin.Stop(false)
		ui.Error(fmt.Sprintf("Cannot open state: %s", err))
		return err
	}
	stackName := loaded.Stack.Name
	lockID, err := backend.Lock(ctx, stackName, workspace)
	if err != nil {
		spin.Stop(false)
		ui.Error(err.Error())
		return err
	}
	defer func() { _ = backend.Unlock(ctx, stackName, workspace, lockID) }()

	st, err := backend.Load(ctx, stackName, workspace)
	if err != nil {
		spin.Stop(false)
		ui.Error(fmt.Sprintf("Cannot read state: %s", err))
		return err
	}
	if st == nil {
		st = &core.StackState{StackName: stackName, Workspace: workspace}
	}
	if err := core.CheckStateOwner(st, loaded.Stack.Project); err != nil {
		spin.Stop(false)
		ui.Error(err.Error())
		return err
	}
	st.Project = loaded.Stack.Project
	if st.Resources == nil {
		st.Resources = make(map[core.ResourceID]*core.ResourceState)
	}
	if existing, exists := st.Resources[id]; exists {
		spin.Stop(false)
		ui.Error(fmt.Sprintf("Resource %s already exists in state (external ID %s)", id, existing.ExternalID))
		ui.Indent("Choose a different --name or remove the existing resource first.")
		fmt.Println()
		return fmt.Errorf("resource %s already in state", id)
	}

	st.Resources[id] = imported
	st.UpdatedAt = time.Now()
	core.StampState(st)
	if err := backend.Save(ctx, stackName, workspace, st); err != nil {
		spin.Stop(false)
		ui.Error(fmt.Sprintf("Failed to write state: %s", err))
		return err
	}
	spin.Stop(true)

	fmt.Println()
	fmt.Printf("  %s🕳️  Burrowed in!%s Resource %s%s/%s%s imported into %s state.\n\n",
		ui.GeckoGreen+ui.Bold, ui.Reset,
		ui.GeckoTeal, resourceType, name, ui.Reset, backendType)

	ui.Warn("Remember to add this resource to your stack file to avoid it being planned for destroy.")
	ui.Indent(fmt.Sprintf("resource %q %q { ... }", resourceType, name))
	fmt.Println()

	return nil
}

// ─── gecko scale ──────────────────────────────────────────────────────────────

var scaleCmd = &Command{
	Name:    "scale",
	Short:   "Scale a resource up or down",
	Aliases: []string{"resize"},
	Long: `gecko scale adjusts the scale of a resource (e.g. replica count, VM CPU/memory).
Like adjusting gecko scales — fine-tune resource sizing on the fly.

This is a targeted operation and does not require a full plan/apply cycle.`,
	Args: []string{"resource"},
	Flags: []Flag{
		{Name: "workspace", Short: "w", Default: "", Usage: "Target workspace"},
		{Name: "replicas", Short: "r", Default: "", Usage: "Desired replica count"},
		{Name: "cpu", Default: "", Usage: "CPU request (e.g. 500m, 2)"},
		{Name: "memory", Default: "", Usage: "Memory limit (e.g. 512Mi, 2Gi)"},
		{Name: "auto-approve", Short: "y", Default: "false", Usage: "Skip confirmation"},
	},
	Run: runScale,
}

func runScale(args []string, flags map[string]string) error {
	return notImplemented("scale",
		"Change the size in your .scute file and run 'gecko grip', optionally with --target <resource>.")
}
