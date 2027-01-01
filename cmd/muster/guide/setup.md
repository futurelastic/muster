# muster: set up

muster is a service on one machine that owns the session agents there. Clients
call it over HTTP, and two machines that list each other as peers look like one.

`muster <command> --help` describes any command. `muster doctor` checks an
installation, and `muster guide repair` explains each row it can fail.

## The short way (macOS and Linux)

One command, for the current user:

```sh
muster service install
muster service status
```

It creates the state directory `~/.local/state/muster` (owner-only) and a
principal table `~/.config/muster/config.json`, writes a launchd job (macOS,
Background domain) or a `systemd --user` service (Linux), runs `muster doctor`
under the unit's own environment, copies the binary to `~/.local/bin/muster`,
loads the unit and checks `/v1/health`.

- A new table gets one principal, `supervisor`, with every grant a supervising
  client uses, and its token in `supervisor.token` beside the table.
- It listens on `127.0.0.1:9470`. Another address: `muster service install --addr 127.0.0.1:8775`.
- Run it again after an upgrade: it replaces the installed binary and restarts
  the service. A second run with nothing to do changes nothing.
- A `FLEET_*`, `LANG` or `LC_*` variable you add to the unit by hand stays.
- A machine that serves federation peers says so with `muster service install --serves-peers`
  and `--addr`; without that, only loopback is accepted. Never `0.0.0.0`.
- Taking over a unit that already runs muster here: `muster service install --adopt <unit>`.

## What the service needs

Set these in the unit's environment (the short way writes them):

| Variable | Meaning |
|---|---|
| `FLEET_MACHINE` | this machine's id, the name peers use for it. Choose it once |
| `FLEET_ADDR` | listen address and fixed port; loopback is added automatically |
| `FLEET_STATE_DIR` | owner-only directory for keys, credentials and session records |
| `FLEET_CONFIG` | the principal table: who may call, and with which grants |
| `FLEET_TMUX_BIN` | absolute path of tmux, for the terminal runtime |

A service manager starts the service with a bare `PATH`, so give programs by
absolute path. Put no secret in the unit's environment.

## By hand

1. Write `{}` to the file `FLEET_CONFIG` names.
2. Add the first client (next section), before the first start: a table with
   nobody in it does not load.
3. Run `muster doctor` with exactly the unit's environment, not a login shell's.
4. Start `muster serve` from the service manager, and have it restart the
   process when it exits.

## Clients: principals and grants

Each client is a principal with its own token:

```sh
muster principal add viewer --grants=read
muster principal list
muster principal grant viewer send
muster principal revoke viewer send
```

The token is written owner-only beside the config and is never printed. Grants:
`read`, `create`, `send`, `interrupt`, `close`, `rename`, `discard`, `keys`,
`record`, `relay` and more; `muster principal add --help` lists all of them. Give
each client only what it needs. A running service applies the change within
seconds, without a restart.

## Runtimes

The terminal runtime (tmux) is on by default. It starts the agent program
`claude` through the login shell, so that shell's `PATH` must find it. It needs
a tmux that reports bracketed paste (3.7 or later); `muster compat --claude <path>`
checks a candidate build of the agent program before you rely on it.

### opencode

Set `FLEET_RUNTIME_OPENCODE=1` and `FLEET_OPENCODE_BIN` to the program's
absolute path. `FLEET_OPENCODE_PROVIDERS` limits which providers and models a
session may use. To run sessions on a ChatGPT subscription, sign this machine in
once with `muster grant login`, then check `muster grant status`.

### Codex

Linux and macOS. Unpack the Codex app-server package of the version
`muster doctor` names (row `runtime.codex`), whole, into a folder of its own,
check it against the checksum file of the same release, and name the folder in
the config file, then restart:

```json
{ "codex": { "package": "/opt/codex-app-server" } }
```

A session starts only with a guard: your own program that judges every tool
call, named in the `codex` object. It also needs an OS sandbox the machine can
enforce. Sign accounts in through `POST /v1/runtimes/codex/accounts/login`; one
open session needs one sign-in.

### Agent Client Protocol runtimes

Each entry of the `acp` object in the config file is one runtime, under an id you
choose. Restart after changing it.

```json
{ "acp": { "my-agent": {
    "profile": "opencode",
    "binary": "/opt/opencode/bin/opencode",
    "guard": { "plugin": "/opt/guard/guard.js", "files": ["/opt/guard/rules.json"] } } } }
```

`profile` names which measured agent it is, `binary` is its program (an absolute
path) and `guard` is the plugin that judges every tool call: a `.js`, `.mjs` or
`.ts` plugin of the agent that exports one function with a `tool.execute.before`
hook. Without a guard no session starts. A create with `sandbox` starts the agent
inside the service's sandbox. On Linux the network can only be `open` there: the
agent calls its own server over loopback, so `closed` is refused. A session
without a sandbox is not confined.

## Sandbox and package cache for creates

A `createPolicy` list in the config file sets what creates get by default or must
have: `sandbox` and `packageCache` keys, scoped with `appliesTo`. The first rule
that matches a create decides each key, and it is read at start.
`muster doctor` rows `sandbox.host`, `sandbox.policy` and `packagecache.policy`
say whether this machine can do what you wrote. On Linux a sandbox needs kernel
6.12 or newer with Landlock.

## Sleep

A session can stop its engine when it is idle and start it again on the next
message. Set the machine-wide bounds with one `sleep` key in the config file:

```json
{ "sleep": { "default": "30m", "shortest": "5m", "longest": "2h" } }
```

`default` is what a create that names no `sleepAfter` is given. `shortest` and
`longest` bound every value a caller names, on a create and on the sleep route
alike; a value outside them is refused `400 sleep-out-of-bounds`, the message
naming both. With `longest` set, `default` must name a duration, because the
built-in `never` would be outside the bound. An invalid `sleep` object stops the
start once, with its reason, rather than refusing every later create.

Read it back with `muster doctor`: the `sleep.policy` row prints the default and
the bounds, and it has a `muster guide repair` entry. The key is read once at
start, so a change needs a restart — a live reload refuses an edit to it whole,
naming `sleep` as restart-only.

To go back to the shipped behaviour, remove the `sleep` key and restart: each
runtime applies its own default, and a create is never handed a value nobody
named. A runtime that cannot sleep stops nothing and answers a create that asks
for a sleep time with `501 sleep-unsupported`.

## Peers

Run the same steps on each machine first. Then, on each, make its signing key and
give the printed public key to the other side:

```sh
muster key init
muster principal add <other-machine> --grants=read --public-key=<their public key>
```

In the config file, list the peer:

```json
{ "peers": [ { "machine": "<other-machine>", "url": "http://<its address>:<port>", "auth": "key" } ] }
```

The machine that serves peers listens on an address they can reach
(`muster service install --serves-peers --addr <address>:<port>`). To forward
writes through this machine the client also needs `relay`, and the verb's own
grant on the peer. Run `muster doctor` on both sides. A fleet of many machines
can read one owner-signed list instead: `muster machine-list --help`.

## Windows

muster runs as a per-user scheduled task; there is no terminal runtime on
Windows, so use opencode there, or run the Linux build inside WSL as a peer.

| What | Where |
|---|---|
| binary | `%LOCALAPPDATA%\Programs\muster\muster.exe` |
| config and tokens | `%APPDATA%\muster` |
| state | `%LOCALAPPDATA%\muster\state` |

Set `FLEET_MACHINE`, `FLEET_CONFIG`, `FLEET_STATE_DIR`, `FLEET_ADDR` and
`FLEET_LOG_FILE` as **user** environment variables, write the config as UTF-8
without a byte-order mark, and register a task named `muster` that runs
`muster.exe serve` at log-on with: execution time limit zero (`PT0S`; the default
ends it after 72 hours), battery restrictions off, restart on failure, ignore
new instances, interactive token without elevation. `muster doctor` row
`service.task` reads it.

## Check, update and remove

```sh
muster service status
muster doctor
muster --version
```

Update: install the new release, then `muster service install` again. After a
reboot on macOS a login item loads the service; `muster service restore` puts it
back by hand. Remove: `muster service uninstall`, which keeps configuration,
tokens and state unless you add `--purge`.

Next: `muster guide api` for the first call.
