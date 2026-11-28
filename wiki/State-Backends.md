# State Backends

Gecko stores state per project, stack and workspace so it can detect drift and plan incremental changes. Configure the backend with a `store` block in your `.scute` files.

The state file is the only thing Gecko needs besides your `.scute` files, and
where it lives is your choice:

| Store | Use it when |
|---|---|
| [`local`](#local-default) | State lives on a disk or a mounted share, inside or outside the repository |
| [`s3`](#s3) | You run MinIO, Ceph or another S3-compatible object store |
| [`http`](#http) | A service you run can hold the state behind a URL |
| [`command`](#command) | Anything else: Gecko calls a program you supply to read, write and lock state |

Gecko does not depend on any hosting platform, account or online service. It
contacts only the provider endpoints in your `habitat` blocks, the state store
you configure, and the snack sources you name.

## local (default)

State stored as JSON files on disk. Each project keeps its own state, so any
number of projects can live on one machine without seeing each other's
resources.

By default the files live inside the project:

```
<project>/.gecko/state/<stack>.<workspace>.json
```

`gecko hatch` adds `.gecko/state/` to the ignore file. State can contain
sensitive values, so keep it out of version control.

To put state somewhere else, set `path` in the `store` block. A relative path
is resolved against the project root:

```
store "local"
  path: "/srv/gecko-state/customer-a"
end
```

Gecko stops with an error, rather than guessing, when:

- the state file exists but cannot be read or parsed;
- the state file was written by a different project (two projects pointing at
  the same `path`);
- the `store` block names a backend this version does not implement.

### Stacks and workspaces

One project can hold any number of independent states. Each stack/workspace
pair has its own file:

```
<project>/.gecko/state/<stack>.<workspace>.json
```

- A **workspace** is a directory of `.scute` files such as `dev/` or `prod/`.
- A **stack** is a subdirectory of the project with its own workspaces, for
  example one per customer or per site. The project root itself is the stack
  named `main`.

```
msp-project/
  .gecko/                  marks the project root
  customer-a/dev/main.scute
  customer-a/prod/main.scute
  customer-b/dev/main.scute
```

```bash
gecko crawl --stack customer-a --workspace prod
gecko grip  --stack customer-a --workspace prod
```

`--stack` can also come from `$GECKO_STACK`. The workspace comes from
`--workspace`, then `$GECKO_WORKSPACE`, then `gecko clutch select`, then
`dev`. `crawl` and `grip` print the state they are about to use.

Gecko does not guess between stacks: if several contain the requested
workspace and no stack was named, the command stops and asks for `--stack`.
The project root is the nearest directory containing `.gecko/`, so the same
state is found from anywhere inside the project.

Every state file carries a **lineage** (a random ID given on first write) and
a **serial** that increases with each save. They identify a state and its
history wherever the file is copied.

### Managing state

```bash
gecko clutch list                    # every state in the project
gecko clutch show                    # location, lineage, serial, resources
gecko clutch new staging             # create a workspace directory
gecko clutch select prod             # default workspace for this project
gecko clutch remove staging          # delete an empty state
gecko clutch forget proxmox:vm::db   # stop tracking a resource; it keeps running
gecko clutch pull > backup.json      # export the current state
gecko clutch push backup.json        # replace the current state
gecko clutch adopt                   # take over state from the old shared location
```

`push` refuses a file with a different lineage or an older serial unless
`--force` is given. `remove` refuses a state that still tracks resources.

### Locking

Commands that change state (`grip`, `molt`, `burrow`, `crawl --refresh`) take
a lock first, so two runs against the same workspace cannot interleave.
`gecko grip` holds it from the plan through the apply. The lock is a file next
to the state file (`<stack>.<workspace>.json.lock`) that records the process,
host and command holding it.

If the lock is taken, the command stops and says who holds it. A lock left by
a process that no longer exists on the same machine is cleared automatically.
Anything else, for example a lock from another machine on shared storage, has
to be released by hand once you are sure that run is gone:

```bash
gecko clutch unlock --workspace dev
```

### Upgrading from the shared location

Earlier versions wrote every project's state to
`~/.gecko/state/main.<workspace>.json`. If Gecko finds a file there and the
project has no state of its own, it stops and prints the command to adopt the
file. Copy it into the project if it belongs there, or set
`GECKO_IGNORE_LEGACY_STATE=1` to start the project with empty state.

## s3

Any S3-compatible object store: MinIO, Ceph RGW, Garage, SeaweedFS, AWS S3 and
others. Gecko speaks the S3 API directly; there is no SDK and no default
endpoint.

```
store "s3"
  endpoint:   "https://minio.example.internal:9000"
  bucket:     "gecko-state"
  prefix:     "customer-a"            # optional; one bucket can hold many projects
  access_key: secret("state.s3.access")
  secret_key: secret("state.s3.secret")
end
```

| Field | Default | |
|---|---|---|
| `endpoint` | required | The store's URL. Plain `http://` needs `allow_insecure_http: true` |
| `bucket` | required | Must already exist |
| `prefix` | none | Folder inside the bucket |
| `access_key`, `secret_key` | `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | Use `secret()` or `env()` rather than literals |
| `session_token` | `AWS_SESSION_TOKEN` | For temporary credentials |
| `region` | `us-east-1` | Most self-hosted stores accept the default |
| `path_style` | `true` | `false` addresses the bucket as `bucket.host` (AWS style) |
| `timeout_seconds` | `60` | |

State is stored at `<prefix>/<stack>.<workspace>.json`. The lock is the object
`<prefix>/<stack>.<workspace>.json.lock`, created with a conditional write
(`If-None-Match: *`) so that only one of two simultaneous runs can take it.
The store must support conditional writes: MinIO and AWS S3 do. A store that
does not is reported as an error rather than used without a lock.

A missing bucket or refused credentials are errors; Gecko never reads them as
"no state yet". Turn on bucket versioning to keep a history of state.

## command

Gecko runs a program you supply for every state operation, so state can live
anywhere a script can reach: a vault, a database, an object store behind a CLI,
a customer's own tooling.

```
store "command"
  program: "./scripts/gecko-state"     # relative to the project root; a bare name is found on PATH
  args:    ["--bucket", "infra-state"] # optional, passed before the operation
  timeout_seconds: 60                  # optional
end
```

The program is called once per operation:

| Call | Contract |
|---|---|
| `<program> [args] load <stack> <workspace>` | Print the state JSON to stdout. Print nothing when there is no state yet |
| `<program> [args] save <stack> <workspace>` | Read the state JSON from stdin and store it |
| `<program> [args] delete <stack> <workspace>` | Remove the state |
| `<program> [args] list` | Print one `<stack>.<workspace>` per line |
| `<program> [args] lock <stack> <workspace>` | Take the lock. Lock info JSON (id, pid, host, command, acquired) arrives on stdin. **Exit 3** when someone else holds it; the holder's lock info may be printed to stdout |
| `<program> [args] unlock <stack> <workspace> <lock-id>` | Release the lock taken with that id |
| `<program> [args] force-unlock <stack> <workspace>` | Release the lock whoever holds it (`gecko clutch unlock`) |

Exit status 0 means success. Any other status fails the operation and Gecko
shows what the program wrote to stderr; a failed `load` is never treated as
empty state. The same values are available as `GECKO_STATE_OP`, `GECKO_STACK`,
`GECKO_WORKSPACE`, `GECKO_LOCK_ID` and `GECKO_PROJECT_DIR`. The program runs
in the project root.

`lock` must be atomic: when two runs ask at once, exactly one may succeed.

A complete store on a shared directory, as a starting point:

```sh
#!/bin/sh
set -eu
dir=/srv/gecko-state
op=$1; f="$dir/${2:-}.${3:-}"
case "$op" in
  load)   [ -f "$f.json" ] && cat "$f.json" || true ;;
  save)   cat > "$f.json.tmp" && mv "$f.json.tmp" "$f.json" ;;
  delete) rm -f "$f.json" ;;
  list)   for s in "$dir"/*.json; do [ -e "$s" ] && basename "$s" .json; done ;;
  lock)   if ( set -C; cat > "$f.lock" ) 2>/dev/null; then exit 0; fi
          cat "$f.lock"; exit 3 ;;
  unlock|force-unlock) rm -f "$f.lock" ;;
esac
```

On Windows, point `program` at `powershell` (or `pwsh`) and pass the script in
`args`: `args: ["-NoProfile", "-File", "scripts/gecko-state.ps1"]`.

## http

State behind any HTTP service.

```
store "http"
  address:      "https://state.example.internal/gecko/{project}/{stack}/{workspace}"
  lock_address: "https://state.example.internal/gecko/{project}/{stack}/{workspace}/lock"
  headers:
    Authorization: secret("state.token")
  end
end
```

| Request | Meaning |
|---|---|
| `GET <address>` | 200 with the state; 404 or 204 when there is none yet |
| `PUT <address>` | Store the state sent in the body |
| `DELETE <address>` | Remove the state |
| `LOCK <lock_address>` | Take the lock; body is lock info JSON. Answer 409 or 423 when it is held, optionally with the holder's lock info |
| `UNLOCK <unlock_address>` | Release the lock; body is `{"id": "<lock-id>"}`. `gecko clutch unlock` sends `X-Gecko-Force: true` |

| Field | Default | |
|---|---|---|
| `address` | required | Must contain `{stack}` and `{workspace}`; `{project}` is also available |
| `lock_address` | required unless `locking: false` | |
| `unlock_address` | `lock_address` | |
| `list_address` | none | Returns a JSON array of `"<stack>.<workspace>"`; needed only for `gecko clutch list` |
| `update_method`, `lock_method`, `unlock_method` | `PUT`, `LOCK`, `UNLOCK` | For services that use other verbs, for example `POST` and `DELETE` |
| `username`, `password` | none | HTTP basic authentication |
| `headers` | none | Extra request headers |
| `locking` | `true` | Set `false` only if the service cannot lock and you accept that two runs can overwrite each other |
| `allow_insecure_http` | `false` | Plain `http://` is refused unless this is set |
| `timeout_seconds` | `60` | |

Any response outside the 2xx range (other than "no state yet") is an error;
Gecko never mistakes a refused or failed request for empty state.

## Choosing the store without editing the project

Environment variables override the `store` block, which lets the same project
run against a different store in CI or on a customer's network:

| Variable | Effect |
|---|---|
| `GECKO_STORE_TYPE` | Store type: `local`, `s3`, `http` or `command` |
| `GECKO_STORE_<FIELD>` | Sets one field, for example `GECKO_STORE_PATH`, `GECKO_STORE_ADDRESS`, `GECKO_STORE_LOCK_ADDRESS`, `GECKO_STORE_PROGRAM`, `GECKO_STORE_ARGS` (space-separated) |

When `GECKO_STORE_TYPE` names a different type than the block, the block's
fields are ignored.

> **Status:** `local`, `s3`, `http` and `command` are implemented. The
> backends below are planned; selecting one is an error until it ships. Until
> then, `command` reaches any of them through a small script.

## etcd

Distributed key-value store. Good for teams running etcd in their infrastructure.

```json
{
  "backend": {
    "type": "etcd",
    "config": {
      "endpoints": ["https://etcd.local:2379"],
      "prefix":    "/gecko/my-homelab/",
      "ca_cert":   "/etc/ssl/etcd/ca.crt",
      "cert":      "/etc/ssl/etcd/client.crt",
      "key":       "/etc/ssl/etcd/client.key"
    }
  }
}
```

## postgres

PostgreSQL table for state. Useful if you're already running Postgres.

```json
{
  "backend": {
    "type": "postgres",
    "config": {
      "connection_string": "postgres://gecko:password@postgres.local:5432/gecko_state?sslmode=disable",
      "table":             "gecko_state"
    }
  }
}
```

Gecko creates the table automatically if it doesn't exist.

## State format

State is plain JSON — no proprietary binary format. You can read, inspect, and migrate it manually. Each state file contains:

```json
{
  "version": 1,
  "project": "my-homelab",
  "workspace": "dev",
  "resources": {
    "proxmox:vm::web-01": {
      "id":          "proxmox:vm::web-01",
      "type":        "proxmox:vm",
      "provider":    "proxmox",
      "external_id": "100",
      "inputs":      { "name": "web-01", "memory": 2048, "cores": 2 },
      "outputs":     { "vmid": "100", "status": "running" },
      "created_at":  "2026-03-01T12:00:00Z",
      "updated_at":  "2026-03-01T12:00:00Z"
    }
  }
}
```

## State resilience

Gecko writes state after **each individual resource** succeeds. If `gecko grip` is interrupted halfway through, the next run picks up from where it left off — no partial state loss.
