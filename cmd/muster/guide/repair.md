# muster: repair

## Start here

```sh
muster service status
muster doctor
```

`muster doctor` exits 1 when a row fails and names the entry below for it. Run it
with the service unit's environment, not your shell's: a shell answers for a
service that does not exist. It prints no token, path or peer address, so its
output can be shared as it is. `muster doctor --json` is for scripts,
`muster doctor --offline` skips the peer probes, and `--skip=<row>` marks a row
as deliberate.

## The service does not answer

`muster service status` says which part is wrong: the unit, loaded, running,
listening or healthy. After a restart the service first takes back the sessions
it had, which can take minutes; it then reports that it is still starting. If it
is not running, read the service's log (macOS: `~/Library/Logs/muster.log`;
Linux: `journalctl --user -u muster`), fix what it says, then:

```sh
muster service restore
```

A second service on the same state directory stops at once, naming the one that
holds it. Give each service its own `FLEET_STATE_DIR`.

## A client gets 401 or 403

The token does not match a principal, or the principal lacks the grant. The
error message names the missing grant.

```sh
muster principal list
muster principal grant <name> <grant>
```

## A create runs out of time in a project with plugins

An opencode session loads the plugins of the project it is started in, and the
runtime installs the packages they need before it answers. On a slow or
unreachable package registry that can use up the time a create is given.

- Check that this machine reaches the package registry the project uses.
- On opencode 1.x the service turns the npm audit request off, because it could
  hang that install. A `sessionEnv` entry or a create's `env` that sets
  `npm_config_audit` to `true` turns it on again: remove it.
- A `Fleet-Deadline-Ms` header on the create can only shorten the time it gets.
  Leave it out.
- To start without the plugin, start the session in a project that does not have
  it. The error names the plugins it found.

## Doctor rows

### config.load

The file `FLEET_CONFIG` names is missing, is not valid JSON, names an unknown
grant or a principal table that is empty, or a setting in it would stop the
start. The row's detail says which. Fix the file and run `muster doctor` again.

### config.reload

The running service refused the file on disk and kept the last good one, or a
key that is read only at start changed. Fix the file, or restart the service.

### env.overrides

A `FLEET_*` variable is an escape hatch, a retired key or unknown. Remove it from
the unit, or correct its name.

### trust.roots

The configured trust roots are refused. Give each as an absolute directory that
is not `/` or the whole home directory, in the config file's `trustRoots`.

### sessionenv.files

A `sessionEnv` entry reads a file that is missing, unreadable or readable by
others. Fix the path or its access.

### config.markers

A rule's `appliesTo` names a marker, which is deprecated. Scope it by `agents`
or `runtimes` instead. Where the row is `unknown`, correct the `opencode.mcp`
setting and run the doctor again.

### machine.id

`FLEET_MACHINE` is unset while peers are configured. Set it to the name the peers
use for this machine, and restart.

### token.source

There is no `FLEET_TOKEN` and no principal table, and the service does not start
without one. Set `FLEET_CONFIG` to a principal table (`muster guide setup`).

### bind.addr

`FLEET_ADDR` is not `host:port`, or names an address that is not usable. Use a
loopback address or a specific interface with a fixed port.

### state.dir

The state directory cannot be created, is not owned by the service user, or
others can read it. Make it owner-only (`chmod 700` on macOS and Linux) and owned
by the user the service runs as.

### machine-list

The signed machine list does not verify against what this machine pins. Check
with `muster machine-list verify <file>`; get the current list from the owner or
a peer (`muster machine-list fetch <machine>`).

### principals.supervisor

No principal, or not the one named, holds every grant a supervising client uses.
`muster principal grant <name> <grant>` adds the missing ones; the row lists
them.

### principals.relay

Peers are configured and nobody may forward a write to them. Grant `relay` to the
client that needs it: `muster principal grant <name> relay`.

### principals.human-relay-for

`humanRelayFor` is set on a principal that cannot use it, or that does not need
it. Edit the principal in the config file.

### local.mutations

Single-token mode: `FLEET_ALLOW_MUTATIONS` is not `1`, so nothing here can be
driven. Set it, or move to a principal table.

### humanRelay

Check the `humanRelay` setting of the config file; `proof-only` needs a trusted
key list (`muster human-proof list`).

### `humanProof.<n>`

A trusted key list cannot be read or holds no usable key. Fix the file, or stop
trusting it: `muster human-proof untrust <absolute path>`, then restart.

### humanProof.people

The people file cannot be read or is not valid. Fix the file the config names.

### peers.config

The peer list does not parse, or names this machine as its own peer. Fix `peers`
in the config file (or `FLEET_PEERS`), then run `muster doctor` again.

### peer.self-credential

This machine has nothing to present to its peers. Add a principal for it, or use
a signing key: `muster key init`, and set `"auth": "key"` on each peer.

### `peer.<machine>.url`

A peer's address is not an `http` or `https` URL with a host. Correct it in the
config file.

### `peer.<machine>.credential`

This machine has nothing to present to that peer. Give the peer entry a token, or
`"auth": "key"` with `muster key init` here and `muster principal add --public-key`
there.

### `peer.<machine>.reachable`

No answer from the peer, or it refused the credential. A silence is the address
or the network: check the peer's `muster service status` and that it listens on
an address this machine can reach. A 401 is the credential.

### `peer.<machine>.grants`

The peer does not give this machine a grant it needs. Grant it on the peer with
`muster principal grant <name> <grant>`, then run `muster doctor` there too.

### runtime

`FLEET_RUNTIME` is unknown, or the terminal runtime has no tmux. Set
`FLEET_TMUX_BIN` to the absolute path of tmux, or install it.

### runtime.tmux-version

This tmux cannot report bracketed paste, so sends go out without that check.
Install tmux 3.7 or later and set `FLEET_TMUX_BIN` to it.

### runtime.agent-program

The agent program the terminal runtime starts is not found by the login shell.
Install it, or add its folder to that shell's `PATH`; no restart is needed.

### runtime.opencode

The opencode program is missing or cannot be run. Set `FLEET_OPENCODE_BIN` to its
absolute path.

### runtime.opencode.version

The opencode version is not supported or cannot be read. Install a version the
row names.

### runtime.opencode.providers

`FLEET_OPENCODE_PROVIDERS` does not parse. Fix the entry the row names.

### runtime.opencode.models

The opencode model list is more than two days old, so a new model is missing and
a removed one is still offered. Check that the service is running and that this
machine can reach the runtime's model catalog; the service log says why a refresh
failed. The next refresh runs within an hour of a failure, or at a restart.

### runtime.opencode.grant

The stored ChatGPT sign-in is unreadable, open to others or revoked. Run
`muster grant logout`, then `muster grant login`.

### runtime.opencode.credentials

`providerCredentials` cannot be used, or chooses a credential that is not there.
Sign in with `muster grant login`, or fix the rule in the config file.

### runtime.opencode.servers

opencode server processes run with no session. Restart the service; it takes
them back or stops them.

### runtime.opencode.dirs

Session directories with no session record are left. The service removes the
ones that hold no conversation; review the others yourself.

### runtime.opencode.sessions

Sessions that a restart could not relaunch. Close each, or revive it with
`POST /v1/machines/{machine}/sessions/{id}/revive`.

### runtime.codex

The Codex package is missing, incomplete or another version. Unpack the version
the row names, whole, and point `codex.package` at it, then restart.

### runtime.codex.guard

No guard, or one that cannot be run. Name your guard program in the `codex`
object of the config file.

### runtime.codex.instructions

An instruction file the operator named for every Codex session cannot be read,
is empty, or is too large. Repair the file the row names, or remove it from
`codex.instructions`, then restart.

### runtime.codex.mcp

The `codex.mcp` operator tool-server declaration is invalid. Read the problem
the row names, fix `codex.mcp` in the config file, then restart. No credential
value is shown.

### runtime.codex.sandbox

This machine cannot enforce the sandbox every Codex session runs in. Read the
reason on the row; on Linux it needs kernel 6.12 or newer with Landlock.

### runtime.codex.seats

The signed-in homes cannot be read, or one is held back. Restart the service; a
seat still held is freed by restarting the machine. To give one up sooner: close
its session, stop the service, sign that folder out with the Codex program,
remove the folder under `codex/seats` in the state directory and start the
service. If the register file is missing, put it back from a backup.

### runtime.acp

No Agent Client Protocol runtime is configured, or this system has none. Add an
`acp` entry to the config file (`muster guide setup`).

### `runtime.acp.<id>`

The agent program is missing, or is a version the profile was not measured on.
Point `binary` at a supported version, then restart.

### `runtime.acp.<id>.guard`

The guard is missing, writable by others or not a plugin file. Fix `guard` in the
config file, then restart.

### runtime.slice

Session runtimes cannot be started in a slice of their own. Check `systemd
--user`, or set `FLEET_SESSION_SLICE` empty to turn the slice off.

### sandbox.host

This machine is not offered the sandbox. Read the reason on the row; on Linux it
needs kernel 6.12 or newer with Landlock in `/sys/kernel/security/lsm`.

### sandbox.policy

A `createPolicy` rule asks for a sandbox this machine or a runtime cannot
enforce. Change the rule, or run those creates elsewhere.

### packagecache.policy

A default package cache cannot be used. Fix the seed path the row names, or
remove the `packageCache` key.

### sleep.policy

The `sleep` object in the config file is in force. A create that names a
`sleepAfter` outside its bounds is refused `400 sleep-out-of-bounds`. Widen the
bounds, or remove the `sleep` key to go back to each runtime's own default, and
restart: `sleep` is read once at startup.

### delivery.modules

A module named in `FLEET_DELIVERY_MODULES` cannot be found or run. Install it,
remove the name, or mark it deliberate with `--skip=delivery.modules`.

### hooks.pre-commit

Only about a source clone: its pre-commit hook does not run. Run the hook
installer the row names, or `--skip=hooks.pre-commit` if this clone never
commits.

### service.task

Windows: the scheduled task is missing or ends the service. Register it with no
execution time limit (`muster guide setup`), or name it with `FLEET_TASK_NAME`.

### service.domain

macOS: the job is loaded in the desktop context, where no session can be
created. Run `muster service restore`.

### service.unit

macOS: the unit does not limit itself to the Background session. Run
`muster service restore`, or `muster service install` to rewrite it.
