# CLI Reference

Gecko's commands are named after gecko anatomy and behavior.

## Commands at a glance

| Command | Alias | What It Does |
|---|---|---|
| `gecko hatch` | `init` | Initialize a new project |
| `gecko crawl` | `plan` | Preview changes (dry run) |
| `gecko grip` | `apply` | Apply infrastructure changes |
| `gecko molt` | `destroy` | Tear down all infrastructure |
| `gecko bask` | `status` | Infrastructure status dashboard |
| `gecko tail` | `logs` | Stream live logs |
| `gecko lick` | `inspect` | Deep-inspect a resource |
| `gecko shed` | `upgrade` | Upgrade providers/framework |
| `gecko hide` | `secrets` | Manage encrypted secrets |
| `gecko burrow` | `import` | Import existing resources |
| `gecko scale` | `resize` | Scale resources up/down |
| `gecko clutch` | `workspace` | Manage stacks/workspaces |
| `gecko cross` | `bridge` | Import Terraform/Pulumi state |
| `gecko check` | `validate` | Validate .scute files |
| `gecko fmt` | — | Format .scute files |
| `gecko run` | — | Evaluate a .scute file (dry eval) |
| `gecko snack` | — | Manage Snack modules |
| `gecko version` | — | Show version information |

## Global flags

```
--help, -h      Show help
--version, -v   Show version
```

## gecko hatch

Initialize a new Gecko project.

```bash
gecko hatch <project-name> [flags]

Flags:
  --providers, -p   Comma-separated providers to configure (e.g. proxmox,fly)
  --workspace, -w   Initial workspace name (default: dev)
  --backend         State backend type: local, s3, etcd, postgres (default: local)
```

## gecko crawl

Preview what Gecko would do — no changes made.

```bash
gecko crawl [flags]

Flags:
  --workspace, -w   Target workspace (default: dev)
  --target, -t      Limit to a specific resource (e.g. fly:machine.web)
  --dir, -d         Project directory (default: .)
  --out             Save plan to file for use with gecko grip --plan
  --json            Output plan as JSON
```

## gecko grip

Apply infrastructure changes.

```bash
gecko grip [flags]

Flags:
  --workspace, -w   Target workspace (default: dev)
  --target, -t      Apply only a specific resource
  --plan            Path to a saved crawl plan
  --auto-approve    Skip confirmation prompt
  --dir, -d         Project directory (default: .)
```

## gecko molt

Destroy all managed infrastructure.

```bash
gecko molt [flags]

Flags:
  --workspace, -w   Target workspace (default: dev)
  --target, -t      Destroy only a specific resource
  --auto-approve    Skip confirmation prompt (dangerous!)
  --dir, -d         Project directory (default: .)
```

## gecko bask

Show infrastructure status dashboard. Gecko automatically discovers the project by searching up and down from the current directory — no need to be at the project root.

```bash
gecko bask [flags]

Flags:
  --workspace, -w   Target workspace (default: dev)
```

## gecko tail

> **Not implemented yet.** The command exits with an error instead of printing sample output.

Stream live logs from a resource.

```bash
gecko tail [flags]

Flags:
  --resource, -r    Resource to stream logs from (e.g. fly:machine.web)
  --workspace, -w   Target workspace (default: dev)
  --follow, -f      Keep streaming (default: false)
  --lines, -n       Number of past lines to show (default: 50)
```

## gecko lick

Deep-inspect a resource (show full state, attributes, drift).

```bash
gecko lick <resource-id> [flags]

Flags:
  --workspace, -w   Target workspace (default: dev)
  --dir, -d         Project directory (default: .)
```

## gecko hide

Manage this project's encrypted secrets.

```bash
# Store a secret. The value comes from stdin or a hidden prompt.
printf '%s' "$GRAFANA_PW" | gecko hide set grafana.admin.password

# Store a value that only applies in one workspace
gecko hide set db.password --workspace prod

# Print a secret (value only, so it can be piped)
gecko hide get grafana.admin.password

# List keys and scopes. Values are never listed.
gecko hide list

# Delete a secret
gecko hide delete grafana.admin.password

# Change the store's passphrase
gecko hide rekey
```

**Where secrets live.** Each project has its own store at
`<project>/.gecko/secrets.gecko`, or at `$GECKO_SECRETS_FILE` if set. Stores
are independent: each has its own passphrase and its own salt, so opening one
project's secrets does not open another's. `gecko hatch` ignores the file in
version control by default.

**Scopes.** A secret is project-wide unless `--workspace` scopes it to one
workspace. A workspace value overrides the project-wide value of the same key.

**Passphrase.** Taken from `$GECKO_SECRETS_PASSPHRASE`, then the first line of
the file named by `$GECKO_SECRETS_PASSPHRASE_FILE`, then a prompt. Without a
terminal and without either variable, the command fails.

**Format.** AES-256-GCM, with the key derived from the passphrase by
PBKDF2-HMAC-SHA256 (600,000 iterations) and a random salt that changes on
every save. The file carries a format version; stores in the original format
are read and rewritten in the current one on the next change.

**Environment fallback.** A key missing from the store is read from
`GECKO_SECRET_<KEY>` (uppercase; dots and dashes become underscores).

## gecko clutch

Manage the stacks, workspaces and state files of a project. See
[State Backends](State-Backends) for the model.

| Subcommand | What it does |
|---|---|
| `list` | List every state in the project with its resource count |
| `show` | Show where the current state lives, its lineage, serial and resources |
| `new <workspace>` | Create a workspace directory |
| `select <workspace>` | Make a workspace the project default |
| `remove <workspace>` | Delete a workspace's state (must be empty, or `--force`) |
| `forget <type::name>` | Remove one resource from state without destroying it |
| `pull` | Print the current state as JSON |
| `push <file>` | Replace the current state from a file (`-` for stdin) |
| `adopt` | Copy state from the old shared location into the project |
| `unlock` | Release a lock left by a run that did not exit cleanly |

Use `--stack` and `--workspace` to choose which state a subcommand acts on.

## gecko snack

Manage snack modules. Remote snacks are pinned by content hash in `gecko.lock`
(see the Scute Language Reference).

```bash
gecko snack add https://example.com/postgres.snack   # fetch, show exports, pin
gecko snack list                                     # local snacks and pins
gecko snack info ./modules/web.snack                 # params, spawns, emits (does not pin)
gecko snack update https://example.com/postgres.snack   # accept new content for one source
gecko snack update --all                             # re-fetch every pinned source
gecko snack verify                                   # parse local snacks, check cached copies against the lock
gecko snack verify --fetch                           # also download each pinned source again and compare
gecko snack new web                                  # scaffold web.snack
```

`gecko snack update` is the only command that changes an existing pin.
`gecko snack verify` exits non-zero when anything fails, so it can gate CI.

| Environment variable | Effect |
|---|---|
| `GECKO_FROZEN_LOCK=1` | A remote snack that is not in `gecko.lock` is an error |
| `GECKO_SNACK_CACHE` | Directory for downloaded snacks |

## gecko cross

Import existing Terraform or Pulumi state into Scute.

```bash
# From Terraform state
gecko cross --from terraform.tfstate --out dev/main.scute

# From Pulumi stack state
gecko cross --from .pulumi/stacks/dev.json --out dev/main.scute

# Preview to stdout
gecko cross --from terraform.tfstate
```

## gecko check

Validate `.scute` files (parse + type check) without touching infrastructure.

```bash
gecko check [flags]

Flags:
  --workspace, -w   Target workspace (default: dev)
  --dir, -d         Project directory (default: .)
```

## gecko fmt

Format `.scute` files in canonical style.

```bash
gecko fmt [file...]         # format specific files
gecko fmt --dir .           # format all .scute files in project
gecko fmt --check           # check formatting without writing
```

## gecko version

```bash
gecko version
```

Shows release codename, version, commit, build date, and license.
