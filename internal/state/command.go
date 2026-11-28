package state

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gecko-iac/gecko/internal/core"
)

// Exit codes with a meaning in the command backend protocol.
const (
	// CommandExitLocked is returned by the `lock` operation when someone
	// else holds the lock.
	CommandExitLocked = 3
)

// CommandBackend keeps state wherever a customer-supplied program puts it.
// Gecko runs the program once per operation:
//
//	<program> [args...] load   <stack> <workspace>     state JSON on stdout; empty stdout means "no state yet"
//	<program> [args...] save   <stack> <workspace>     state JSON on stdin
//	<program> [args...] delete <stack> <workspace>
//	<program> [args...] list                           one "<stack>.<workspace>" per line on stdout
//	<program> [args...] lock   <stack> <workspace>     lock info JSON on stdin; exit 3 when already locked
//	<program> [args...] unlock <stack> <workspace> <lock-id>
//	<program> [args...] force-unlock <stack> <workspace>
//
// Exit status 0 means success. Any other status fails the operation, and
// what the program wrote to stderr is shown to the user. The same values are
// also passed in GECKO_STATE_OP, GECKO_STACK, GECKO_WORKSPACE, GECKO_LOCK_ID
// and GECKO_PROJECT_DIR.
type CommandBackend struct {
	program    string
	args       []string
	projectDir string
	timeout    time.Duration
}

// NewCommandBackend builds a command backend from a store block.
func NewCommandBackend(config map[string]interface{}, projectDir string) (*CommandBackend, error) {
	program, _ := config["program"].(string)
	if strings.TrimSpace(program) == "" {
		return nil, errors.New(`store "command": program is required, for example program: "./state.sh"`)
	}
	args, err := stringList(config["args"])
	if err != nil {
		return nil, fmt.Errorf(`store "command": args %w`, err)
	}
	timeout := 60 * time.Second
	if raw, ok := config["timeout_seconds"]; ok {
		secs, ok := asNumber(raw)
		if !ok || secs <= 0 {
			return nil, errors.New(`store "command": timeout_seconds must be a positive number`)
		}
		timeout = time.Duration(secs * float64(time.Second))
	}
	// A path with a separator is relative to the project, so the same store
	// block works from any directory. A bare name is looked up on PATH.
	if strings.ContainsAny(program, `/\`) && !filepath.IsAbs(program) && projectDir != "" {
		program = filepath.Join(projectDir, program)
	}
	return &CommandBackend{program: program, args: args, projectDir: projectDir, timeout: timeout}, nil
}

func (b *CommandBackend) describe() string {
	return "command (" + strings.Join(append([]string{b.program}, b.args...), " ") + ")"
}

type commandResult struct {
	stdout []byte
	stderr string
	code   int
}

func (b *CommandBackend) run(ctx context.Context, stdin []byte, op, stackName, workspace, lockID string) (commandResult, error) {
	ctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()

	argv := append([]string{}, b.args...)
	argv = append(argv, op)
	if op != "list" {
		argv = append(argv, stackName, workspace)
	}
	if op == "unlock" {
		argv = append(argv, lockID)
	}
	cmd := exec.CommandContext(ctx, b.program, argv...)
	cmd.Dir = b.projectDir
	cmd.Env = append(os.Environ(),
		"GECKO_STATE_OP="+op,
		"GECKO_STACK="+stackName,
		"GECKO_WORKSPACE="+workspace,
		"GECKO_LOCK_ID="+lockID,
		"GECKO_PROJECT_DIR="+b.projectDir,
	)
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	res := commandResult{stdout: stdout.Bytes(), stderr: strings.TrimSpace(stderr.String())}
	if err == nil {
		return res, nil
	}
	if ctx.Err() == context.DeadlineExceeded {
		return res, fmt.Errorf("state command %q did not finish %s within %s", b.program, op, b.timeout)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.code = exitErr.ExitCode()
		return res, nil
	}
	return res, fmt.Errorf("cannot run state command %q: %w", b.program, err)
}

func (b *CommandBackend) fail(op string, res commandResult) error {
	detail := res.stderr
	if detail == "" {
		detail = "(the program wrote nothing to stderr)"
	}
	return fmt.Errorf("state command %q failed to %s (exit %d): %s", b.program, op, res.code, detail)
}

// Load asks the program for the state.
func (b *CommandBackend) Load(ctx context.Context, stackName, workspace string) (*core.StackState, error) {
	if err := checkNames(stackName, workspace); err != nil {
		return nil, err
	}
	res, err := b.run(ctx, nil, "load", stackName, workspace, "")
	if err != nil {
		return nil, err
	}
	if res.code != 0 {
		return nil, b.fail("load", res)
	}
	return decodeState(res.stdout, stackName, workspace, "the state command")
}

// Save hands the state to the program.
func (b *CommandBackend) Save(ctx context.Context, stackName, workspace string, state *core.StackState) error {
	if err := checkNames(stackName, workspace); err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	res, err := b.run(ctx, data, "save", stackName, workspace, "")
	if err != nil {
		return err
	}
	if res.code != 0 {
		return b.fail("save", res)
	}
	return nil
}

// Delete asks the program to remove the state.
func (b *CommandBackend) Delete(ctx context.Context, stackName, workspace string) error {
	if err := checkNames(stackName, workspace); err != nil {
		return err
	}
	res, err := b.run(ctx, nil, "delete", stackName, workspace, "")
	if err != nil {
		return err
	}
	if res.code != 0 {
		return b.fail("delete", res)
	}
	return nil
}

// List asks the program which states exist.
func (b *CommandBackend) List(ctx context.Context) ([]string, error) {
	res, err := b.run(ctx, nil, "list", "", "", "")
	if err != nil {
		return nil, err
	}
	if res.code != 0 {
		return nil, b.fail("list", res)
	}
	var names []string
	for _, line := range strings.Split(string(res.stdout), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			names = append(names, line)
		}
	}
	return names, nil
}

// Lock asks the program to take the lock.
func (b *CommandBackend) Lock(ctx context.Context, stackName, workspace string) (string, error) {
	if err := checkNames(stackName, workspace); err != nil {
		return "", err
	}
	info, err := newLockInfo()
	if err != nil {
		return "", err
	}
	data, _ := json.Marshal(info)
	res, err := b.run(ctx, data, "lock", stackName, workspace, info.ID)
	if err != nil {
		return "", err
	}
	switch res.code {
	case 0:
		return info.ID, nil
	case CommandExitLocked:
		// The program may describe the holder as lock info JSON on stdout.
		var holder LockInfo
		_ = json.Unmarshal(bytes.TrimSpace(res.stdout), &holder)
		return "", &ErrLocked{Path: b.describe(), Info: holder, Detail: res.stderr}
	default:
		return "", b.fail("lock", res)
	}
}

// Unlock asks the program to release the lock.
func (b *CommandBackend) Unlock(ctx context.Context, stackName, workspace, lockID string) error {
	if err := checkNames(stackName, workspace); err != nil {
		return err
	}
	res, err := b.run(ctx, nil, "unlock", stackName, workspace, lockID)
	if err != nil {
		return err
	}
	if res.code != 0 {
		return b.fail("unlock", res)
	}
	return nil
}

// LockHolder is not part of the command protocol.
func (b *CommandBackend) LockHolder(string, string) (*LockInfo, error) {
	return nil, ErrHolderUnknown
}

// ForceUnlock asks the program to release the lock whoever holds it.
func (b *CommandBackend) ForceUnlock(stackName, workspace string) (*LockInfo, error) {
	if err := checkNames(stackName, workspace); err != nil {
		return nil, err
	}
	res, err := b.run(context.Background(), nil, "force-unlock", stackName, workspace, "")
	if err != nil {
		return nil, err
	}
	if res.code != 0 {
		return nil, b.fail("force-unlock", res)
	}
	return &LockInfo{}, nil
}

// decodeState parses state returned by a remote store. Empty content means
// no state has been written yet.
func decodeState(data []byte, stackName, workspace, source string) (*core.StackState, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return &core.StackState{
			StackName: stackName,
			Workspace: workspace,
			Resources: make(map[core.ResourceID]*core.ResourceState),
		}, nil
	}
	var st core.StackState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("%s returned state that is not valid JSON (%w).\n"+
			"  Gecko will not continue with state it cannot read", source, err)
	}
	if st.Resources == nil {
		st.Resources = make(map[core.ResourceID]*core.ResourceState)
	}
	return &st, nil
}

func stringList(raw interface{}) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	// From GECKO_STORE_ARGS the value is one string; split it on spaces.
	if s, ok := raw.(string); ok {
		return strings.Fields(s), nil
	}
	items, ok := raw.([]interface{})
	if !ok {
		if ss, ok := raw.([]string); ok {
			return ss, nil
		}
		return nil, errors.New("must be a list of strings")
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, ok := item.(string)
		if !ok {
			return nil, errors.New("must be a list of strings")
		}
		out = append(out, s)
	}
	return out, nil
}

func asNumber(raw interface{}) (float64, bool) {
	switch v := raw.(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case string:
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f, true
		}
	}
	return 0, false
}
