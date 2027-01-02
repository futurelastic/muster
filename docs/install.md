# Install — from nothing to a running service

[`deploy.md`](deploy.md) starts from a service that already runs: it backs up
the installed binary, restarts through the machine's service manager, and
verifies by asking the running service what it is. On a machine that has never
run this, there is nothing to back up, no path anything executes, and nothing
to restart or ask. This page is the part before that.

The [Quickstart](../README.md#quickstart) is a demo: a foreground process with
a token that lives as long as the shell. This page ends with a service that
survives a reboot and a deploy procedure that applies to it.

It does not install or configure a service manager, for the same reason
`deploy.md` step 3 does not: which one a machine runs is that machine's fact.
It states what the unit must execute, what its environment must contain, and
in what order — and it ends with a command that checks all of it.

## The short way: `muster service install`

On one macOS or Linux machine, for the current user, one command does the
procedure below ([the manual procedure](#the-procedure) stays as the reference
for what each step is for, and for everything the command leaves out):

```sh
npm i -g @futurelastic/muster
muster service install
```

It creates the state directory `~/.local/state/muster` (`0700`) and a principal
table in `~/.config/muster/config.json`, writes the unit, runs `muster doctor`
under the unit's own environment and prints it, then copies the running binary
to `~/.local/bin/muster` (so an npm upgrade never changes what the unit
executes), loads the unit and checks `/v1/health`.
On macOS the service logs to `~/Library/Logs/muster.log`; on Linux to the journal
(`journalctl --user -u muster`).
The unit is a launchd job in the user's **Background** domain on macOS and a
`systemd --user` service on Linux; it sets `FLEET_MACHINE` (the short
hostname), `FLEET_ADDR` (`127.0.0.1:9470`), `FLEET_STATE_DIR`, `FLEET_CONFIG`
and `FLEET_TMUX_BIN` (the tmux found on `PATH`, recorded as an absolute path),
and restarts the service when it exits.

- **A new table is not empty.** The procedure writes `{}` and enrols the
  supervisor next, because a table with nobody in it fails `config.load` and the
  service refuses to start. A new table therefore gets one principal,
  `supervisor`, with every grant a supervising client uses (not `relay`: that is
  for peers), and its token in `supervisor.token` beside it. A table that exists
  is never changed.
- **A restart does not end the sessions.** The units ask the manager to leave
  the multiplexer server the service started alone when the service stops
  (`KillMode=process`, `AbandonProcessGroup`). The opencode runtimes it started are
  left running too, and the next start adopts them (`FLEET_OPENCODE_ADOPT`, muster
  #576; see `docs/deploy.md`).
- **An update waits out a slow start instead of rolling it back (muster #731).** A
  restart re-adopts the opencode runtimes it left running before it binds its port,
  and on a machine with many sessions that outlasts the 30 s the command used to
  allow. When `/v1/health` has not answered by then but the manager still reports
  the same process running, `install` (and `restore`) keep waiting, up to 30
  minutes, for that start to finish; only then does it report `the service is still
  starting`. The longer wait is not a licence to wait on anything: the unit is
  re-read as it waits, so a service that stops, or that `Restart=on-failure` brings
  back as a new process (a different main process id), fails at once as if it never
  became healthy, and the release installer puts the previous version back. A
  service that is not running fails at the ordinary 30 s, as it always did. A new or
  put-back version that is alive, the same process, and still starting is left to
  come up and reported as such, not rolled back: the older binary would only start
  the same wait again.
- **A memory-killed process does not end the service, and a session's memory can be
  bounded (muster #534).** On Linux the unit `muster service install` writes sets
  `OOMPolicy=continue`: systemd's default, `stop`, ends the whole service when any
  process in its cgroup is killed for memory, taking every other session with it. An
  already-installed unit keeps systemd's default until `muster service install` is
  run again. `FLEET_OPENCODE_MEMORY_LIMIT` bounds one opencode session's resident
  memory — a size of at least `1G` (`8G`, `8192M`). **It is on by default**: unset or
  empty means 25% of the machine's physical memory, never below `1G`, and `0` or `off`
  turns it off. An explicit size wins. Where physical memory cannot be read, the
  startup log says so and no bound is applied. It needs `FLEET_STATE_DIR`, and it
  measures on Linux only. A runtime over the limit is
  stopped, and its next input starts it again on a fresh process; a runtime the kernel
  killed for memory is treated as that same stop instead of as a death. `FLEET_OPENCODE_MEMORY_BUDGET`
  (muster #554) bounds all the sessions together the same way: over it, one session is
  stopped per sweep pass, the largest idle one first; on by default at 50% of physical
  memory, never below `1G`, `0` or `off` turns it off (see `deploy.md`). The startup log
  names the effective limit and whether it came from the default or the variable, and
  each session's `state.memory.limit` carries the same figure. See
  [`deploy.md`](deploy.md) for the full behaviour.
- **On Linux, session runtimes run in a low-weight slice (muster #706).** See
  [the session slice](#the-session-slice-linux-muster-706) below.
- **Idempotent.** A second run changes nothing and says `Nothing to change`. After
  an npm upgrade it replaces the installed binary and restarts the service. It
  also restarts a service whose `/v1/health` reports a different build from the
  installed binary's `--version` (an earlier run that stopped before the restart),
  says so on a `build` line, and fails if the service still reports the old build
  afterwards (muster #523). A rerun
  without flags keeps the machine id, address and tmux path the unit already has;
  `--machine`, `--addr` and `--tmux` change them.
- **A variable you added to the unit stays.** Some runtimes are switched on only
  by the environment (`FLEET_RUNTIME_OPENCODE=1` with `FLEET_OPENCODE_BIN` and the
  rest of the opencode settings), and the locale (`LANG`,
  `LC_*`) decides what a session's tools can print. Add them to the unit by hand
  and every later run, an update included, writes them back; without this an update
  would turn the runtime off. Every `FLEET_*` name and `LANG` / `LC_*` is kept —
  except a `retired` key, below — and
  nothing else is, except `PATH` on macOS (next item): a variable of any other name
  is not carried. `FLEET_STATE_DIR`
  and `FLEET_CONFIG` are the layout's: a different value in the unit is reset, and
  the run says so.
  The run prints one `kept` line per variable it carried, naming it — never its
  value — and, for a `FLEET_*` name, the class it belongs to in the binary's key
  table: `ordinary` for an ordinary setting, `escape-hatch` for a temporary
  workaround, `retired` for a key the binary no longer reads. A `LANG` / `LC_*`
  name is not a `FLEET_*` key and prints as a bare name with no class. An
  `escape-hatch` line also names the issue the workaround tracks and, once the fix
  has landed, the release that fixed it, so a key kept from an old unit says it is
  no longer needed. A name the table does not know prints `(unknown)` with a
  warning to check the spelling. A `retired` key is the one thing not kept: the
  binary reads it no more, so the run drops it from the unit it writes and says
  which key it dropped instead, in a `dropped` line. `muster service status` lists
  the same kept names in an `env` row.
- **macOS: the unit's `PATH` stays, and has a default (muster #483).** launchd gives
  a job `/usr/bin:/bin:/usr/sbin:/sbin` and nothing else, so a tool a session or a
  delivery module looks up on `PATH` (anything under `~/.local/bin`, where the
  Library and the module installer put binaries) is not found, and nothing says so.
  A `PATH` already in the plist is kept as it is, value for value, by every later
  run, an update included. A plist with none (a first install, or one an earlier
  release wrote) gets `~/.local/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin`,
  `~` being the installing user's home. The run prints the `PATH` it kept or wrote
  (a `PATH` names directories, so unlike a carried variable its value is shown),
  `doctor` runs under it, and `muster service status` shows it in a `path` row; it
  is the unit's `PATH`, so a service started before an edit shows the new value
  until it restarts. A systemd unit is given none: `systemd --user` supplies the
  service's `PATH`, and one in the unit would override it.
- **Loopback unless declared.** `--addr` takes a loopback `HOST:PORT` with a fixed
  port, and a desk stays there: any other address is refused, so a one-command
  install cannot put a service that reads paths and starts processes on a network
  interface by accident. A machine that serves federation peers says so with
  `--serves-peers` (next item).
- **A machine that serves federation peers (muster #492).** `--addr` takes one
  address or a comma-separated list, as `FLEET_ADDR` does, and an address that is
  not loopback is accepted only when it is declared: `--serves-peers` on the run
  that introduces it. It must be one specific interface address with a fixed port
  (a VPN or LAN address, never `0.0.0.0`, never a hostname). The declaration is the
  address in the unit: every later run, an update included, keeps an address the
  unit already lists with no flag, and naming it again needs none; only an address
  the unit does not have yet needs the flag. The service adds loopback on the same
  port beside it, so the health check (`install`, `restore`, `status`) asks
  `http://127.0.0.1:<port>/v1/health`, which answers even while the interface
  address is not on the machine yet. The run prints a `listen` line and `status` a
  `listen` row. Peers themselves (the table and the keys) are
  [`multi-machine.md`](multi-machine.md).
- **A unit that already runs muster (muster #492).** A machine whose muster runs
  under a unit somebody made by hand (a label of its own, an address on a network
  interface, the operator's variables) is taken over once:

  ```sh
  muster service install --adopt <label | unit name | path>
  ```

  The unit's address (a network address too: it is the unit's own), machine id,
  multiplexer path and every `FLEET_*`, `LANG` and `LC_*` variable are read from it,
  as they are from the standard unit, and written into the standard unit. Once
  `doctor` has passed, the old unit is stopped and its file is moved into
  `~/.local/state/muster/adopted/`, out of the manager's search path, so there is
  one muster and the next login loads one. From then on the machine is an ordinary
  one: an update is `service install` with no flags. What it does not do: the
  operator's label is gone (the standard label replaces it); whatever the old unit
  held beyond what install reads back is not written again (the kept file has it);
  and a binary older than this feature cannot put such a machine back, because it
  refuses the network address. Before anything changes it refuses when the unit has
  no `FLEET_ADDR` (it is not a muster unit); when it sets `FLEET_STATE_DIR` or
  `FLEET_CONFIG` to anything but the layout's (taking it over would start the
  service on another table and state, so point it at the layout's first); when it
  is running as a job that would take its sessions down when it stops (the rule of
  the `gui/<uid>` move: the run prints the command for whoever accepts that); and
  with `--no-start`. A second `--adopt` of the same unit is an ordinary install, so
  an updater may leave it set. The Library's installer passes it from
  `MUSTER_ADOPT` ([`release-host.md`](release-host.md)).

  A plain `service install` (muster #493) does not write the standard unit beside
  such a unit either. When the manager's unit directory holds a unit other than
  the two this command writes that sets `FLEET_ADDR`, and `--adopt` was not given,
  the run refuses before changing anything and prints each unit it found with the
  command to run instead: `muster service install --adopt <label>`. Once the unit
  is taken over (its file is in `adopted/`, out of that directory) a plain install
  is ordinary again. With more than one such unit, adopt one at a time: the next
  plain run names the one that is left.

  **Exit status of `service install` (muster #494).** `0` done. `3` it refused
  before it wrote or ran anything, so the machine is as it was: the refusals above
  (a unit of the operator's beside the standard one, an `--adopt` that is refused),
  a refused `--addr` or `--tmux`, and a platform with no per-user service manager.
  `2` a usage error. `1` any other failure, which may have left a binary, a unit or
  a directory written; the release installer puts the previous version back from a
  `1` and does not from a `3`. `75` is the update client's "busy" answer from its
  own `busy` command (see "Kept current by the host's update client"), never this one's.
- **`doctor` fails, the service is not started.** The unit and files stay, and the
  installed binary is not replaced (the binary being installed is what `doctor`
  runs); fix the failing row and run it again. `--no-start` writes everything and runs
  `doctor` without loading or starting the unit.
- **Linux, no one logged in.** A user service runs while its user has a session.
  To have it run at boot, `loginctl enable-linger` (the command prints this; it
  does not change the account's setting).
- **macOS, a reboot, and a Mac with a screen login (muster #480).** launchd restores
  only the `gui/<uid>` domain at a GUI login, and the unit is a Background job that
  must not run there, so on such a Mac nothing loads it after a reboot. `install`
  therefore also writes a second launchd job, `com.futurelastic.muster.login`, in
  `~/Library/LaunchAgents`, once `doctor` has passed. It has no
  `LimitLoadToSessionType`, so launchd loads it into `gui/<uid>` at the login; it
  runs one `sh` line that bootstraps the real unit into `user/<uid>` unless it is
  already loaded there, and exits (no `KeepAlive`). It calls `launchctl` itself, not
  `muster`, so a rollback to an older binary does not break it. `install` writes it
  and does not load it (launchd reads it at the next login; `--no-start` writes it
  too), `status` has a `login` row for it, and `uninstall` removes it. Three limits:
  the service comes back at the **first GUI login** after a reboot, so a Mac that
  boots to a login window (FileVault) stays down until someone logs in, and one
  nobody ever logs into at the screen is not covered by this job at all; macOS
  shows a "Background Items Added" notice for a new launch agent, and switching the
  item off in System Settings, Login Items & Extensions, turns the survival off with
  nothing in `status` to say so; and an update that runs in the second around a
  login can lose its bootstrap to the login item's, which `install` treats as met when
  the unit is then loaded.
- **`muster service restore`.** The same load by hand, for a service that is not
  running: it loads the installed unit into `user/<uid>` if it is not loaded,
  starts it if it is stopped, checks `/v1/health`, and rewrites no unit or
  configuration — bar one key on macOS, below — (on Linux it first reloads the manager's view of the unit, so a
  unit you edited is the one that starts). Use it instead of `launchctl load`: a
  copy loaded from a desktop Terminal lands in `gui/<uid>`, and there it holds the
  label, so the next `service install` (an update) is refused with an I/O error
  from `launchctl bootstrap`, and the session server it starts runs in the desktop
  context, where an agent runtime's login can move into the Keychain. `install` and
  `restore` move a copy that is already in `gui/<uid>` (a `domain` line says so);
  `status` names it in a `domain` row (exit 1) and `doctor` in the row
  `service.domain` (a `warn`; a `fail` when the copy is the only one and no session
  server is running, because that service refuses every create — muster #567).
  **The move is refused when it would end sessions.**
  Booting out a job that does not abandon its process group takes the session
  server with it, and the loaded job says whether it does (`launchctl print`,
  `properties`): for one that does not, `install`, `restore` and `uninstall` change
  nothing and print the `launchctl bootout` command for whoever accepts what it
  ends. The session server a moved copy started is not restarted either;
  `GET /v1/health` shows its `serverContext`.
  **A unit without `LimitLoadToSessionType=Background` cannot be moved (muster #567).**
  launchd refuses `launchctl bootstrap user/<uid>` for such a unit with
  `Bootstrap failed: 5: Input/output error`, from any shell, so it stays in `gui/<uid>`,
  where no session can be created. A rewrite of the plist that dropped the key was the
  whole cause on the machine this was found on. `install` writes the unit afresh, key
  included; `restore` writes no file but puts that one key back (and says so in a `unit`
  line) before it loads, from a remote shell as well; `status` has a `limit` row and
  `doctor` a `service.unit` row (a `fail`), and a refused bootstrap names the missing key.
  Done by hand: `plutil -insert LimitLoadToSessionType -string Background <unit>`.
  `install` also refuses, before it writes anything or replaces the installed binary
  (exit 3, so the release installer has nothing to put back), to update a copy that it
  cannot move because it would end the sessions: a copy left running a replaced binary
  restarts onto the new build in the desktop context, where no session can be created.
  It runs its own `doctor` with `service.domain` skipped, since it is the command that
  moves the copy.

```sh
muster service status        # unit present, loaded, running, healthy, which binary, and the health build matches it; exit 1 unless all hold
muster service restore       # load it into the Background domain (macOS: moving a gui/<uid> copy out), start it, check health
muster service uninstall     # unload and remove the unit; configuration, tokens, state, binary and the macOS log stay
muster service uninstall --purge   # ...and delete them (the tokens go too)
```

Not covered, and continuing in the manual procedure: peers (steps 5-6 of it, the
two-sided enrolment), delivery modules (step 7), tmux 3.7 or newer (step 8), and
Windows ([its own section](#windows)). The command prints these when it finishes.

### The session slice (Linux, muster #706)

On a systemd host the service starts every session runtime in one slice of the
user manager, `muster_sessions.slice`, so a build or a test run inside a session
cannot take the CPU the service needs to answer. The runtime is started with
`systemd-run --user --scope`: it keeps its process id, its arguments, its
environment and its working directory, and whatever it starts later (a build, a
test runner, a dev server) is in the slice too.

- **What is in it.** Every opencode server, and the multiplexer server with its
  sessions, **when started after the upgrade**. A runtime that was already
  running is not moved; it goes there the next time it is started, and a
  multiplexer server only when a new one is started. The service's own group keeps
  the service, its control clients, delivery modules and short probes: they carry
  every state read, so they are not slowed with the sessions.
- **The weights.** `muster service install` writes the slice's unit file beside the
  service's, with `CPUWeight=20` and `IOWeight=20` (the default for every other
  unit is 100). A weight is a share under contention, not a limit: an idle machine
  gives the sessions everything. To change them, use a drop-in
  (`systemctl --user edit muster_sessions.slice`); `install` rewrites the file
  itself and leaves drop-ins alone. `IOWeight` has an effect only where the `io`
  controller is delegated to the user manager, which many distributions do not do
  by default.
- **A limit, if you want one.** Add `FLEET_SESSION_CPU_QUOTA` (a percentage of one
  core, `600%` is six cores) or `FLEET_SESSION_MEMORY_HIGH` (`24G`, or `60%`) to
  the service's unit, in the unit itself and not a drop-in, and run
  `muster service install` again. Neither is set by default. A bad value is
  refused before anything is written.
- **A limit on the service's unit no longer covers the sessions.** `MemoryHigh=`,
  `MemoryMax=` or `CPUQuota=` there bounded the runtimes while they ran in the
  service's group. Move it to the two settings above; `doctor` warns about a
  memory limit that was left behind.
- **Another name, or off.** `FLEET_SESSION_SLICE` names the slice: letters, digits
  and `_`, ending `.slice`. No `-`, which systemd reads as nesting the slice under
  another one, where its weight would protect nothing. Set it to the empty string
  (`Environment=FLEET_SESSION_SLICE=`) to turn the slice off; a value that cannot
  be used also turns it off, and the log says so. After a change, run
  `muster service install` again, which also removes the file of the old name.
  Runtimes already in a slice stay there until they are next started. A slice file
  you wrote yourself is never rewritten or removed.
- **Where it cannot be done, sessions start as before.** No `systemd-run`, no
  reachable user manager, or a `systemd-run` that refuses: no session fails for
  it. systemd 254 or newer passes the runtime's arguments through unchanged; an
  older one is used only if a trial start shows they arrive as sent.
- **Checking it.** `muster doctor`, row `runtime.slice`, says whether a runtime
  started now would be in the slice, and why not. To see what is there:
  `systemd-cgls --user-unit muster_sessions.slice`. Do not `systemctl --user stop`
  the slice: that ends every session in it. `muster service uninstall` removes the
  file and leaves running sessions alone.
- **If you upgrade the binary without `muster service install`**, runtimes still go
  to the slice but it has no unit file, so it has the default weight until you run
  it.

## From the release host

On a machine that installs and updates its apps from the company release host, muster comes from there too, as a
final release only. Needs `curl` or `wget`, `sha256sum` or `shasum`, and tmux (the service needs it):

```sh
curl -fsSL <host>/muster/install.sh | sh                  # the newest final
curl -fsSL <host>/muster/install.sh | sh -s -- 0.4.0      # an exact version
```

It checks the download against the version's `SHA256SUMS`, then runs that binary's
[`muster service install`](#the-short-way-muster-service-install), so what is above applies unchanged: a new machine
gets a service, an existing one keeps its configuration and gets the new binary and a restart, and the command ends
by asking the service whether it is healthy. If the new version does not come up, the previous one is put back and
the installer exits 1; a version that is installed, still the same process, and still re-adopting its sessions is
left to come up and reported as `still starting`, not rolled back (muster #731). When `service install` refused before changing
anything (exit status 3, described under the
short way above), there is nothing to put back, and the installer says the machine was not changed and exits 1. npm
remains the other way in; [`release-host.md`](release-host.md) says how a final reaches the host.

An app that requires muster runs this installer with `INSTALL_MIN=<X.Y.Z>`, meaning "nothing to do when muster is
already at least this version". When `~/.local/bin/muster --version` reports that version or a later one, the installer
prints one line saying so and exits 0 without reading the host, downloading, restarting or replacing anything, even
when a version is also given as an argument or in `MUSTER_VERSION`. When muster is older, is not installed, or does not
report a version, it installs as above. A value that is not `X.Y.Z` (a leading `v` is accepted) is an error, exit 1,
before anything changes:

```sh
INSTALL_MIN=0.5.0 sh install.sh        # muster 0.21.0 installed: exits 0, leaves 0.21.0 in place
```

A host that asks for a sign-in answers 401 to an unsigned read, the installer's own download included. Give the
installer the read token in `DL_TOKEN` and it sends it as a bearer header on every read it makes (the newest-version
file, the sums, the build). Fetch the installer the same way, through curl's standard input, so the token is never an
argument that another account on the machine can read in the process list:

```sh
export DL_TOKEN=<read token>
printf 'header = "Authorization: Bearer %s"\n' "$DL_TOKEN" | curl -fsSL -K - <host>/muster/install.sh | sh
```

`DL_TOKEN` needs `curl`: with only `wget` the installer refuses, because wget has no way to take a header off the
command line.

### Kept current by the host's update client

A machine that installed muster from the host is also kept on the newest final by the host's update client (its
periodic sync, or its update command for one app). The client updates an app on its own only when the app's manifest
says how to do that safely, and `.github/downloads/manifest.json` does, in an `update` block of three shell commands.
The client runs each with `sh -c`, as the user. The update itself is the installer above: it runs the new binary's
`muster service install`, which restarts the service and waits for health, and puts the previous version back when
the new one does not come up. The block only tells the client what is installed, when it may start and whether the
result works.

| Command | Runs | The client reads |
|---|---|---|
| `version` | `~/.local/bin/muster --version`, cut down to `X.Y.Z` | The release the service runs: the copy `muster service install` puts at that path, never whichever `muster` comes first on `PATH` (an npm launcher, a build in a checkout). It exits 1 and prints nothing when that file is missing, does not run, or names no release tag (an unstamped build, a candidate), and the client then falls back to what it recorded. |
| `busy` | Looks in the process table for a `muster ... service install` | Exit 75: an install or update is running, try later. Exit 0: free. Any other exit: the client cannot tell and does not update on that run. |
| `health` | `~/.local/bin/muster service status` | Exit 0: unit present, loaded, running, and `/v1/health` answering. Run after the installer; a failure blocks that version on this machine (never retried by the client) and shows the status rows. |

- **`busy` is not "muster is running".** `muster serve` is the normal state of every machine; if it counted, the
  client would report "waiting" on every machine for ever. Only a command line that *starts* with the binary and then
  says `service install` counts, which is what the installer's step 4 and a hand-run `muster service install` look
  like. The download and checksum steps before it are not visible in the process table, so `busy` does not hold back
  an update while another is still downloading.
- **A failed update leaves the previous version running.** That is the installer's put-back (above), not the block's.
  A `health` failure after an installer that exited 0 blocks the version but cannot put anything back; the installer
  has already run the same `muster service status` and would have exited 1 first.
- **Changing a command** means changing it where the client reads it: the manifest is published with each final, so a
  fix reaches machines with the next final. `release_downloads_test.go` runs the three commands as written
  (`TestUpdateVersionIsTheBinaryTheServiceRuns`, `TestUpdateBusyIsAnInstallInProgressAndNeverTheRunningService`).

## What a working installation is

Every row below is something an installation can be missing and still start.
Some of them are missing silently, and each has cost somebody a day: a
supervising principal without the `keys` grant verifies clean and then refuses
every keypress (#68).

`muster doctor` reports each of these as a row — step 9 below — so the
order of this page and the order of its output are the same. A failing row names
its entry in `muster guide repair`, and `muster guide setup` is the short form of
this page that the installed binary carries (muster #745).

## The procedure

0. **Or skip the build.** `npm i -g @futurelastic/muster` installs a prebuilt,
   already-stamped binary for this platform (the README's *Install* section has
   the details). `command -v muster` is the *launcher*, a Node script — not
   something to copy or to point a service unit at. The binary itself is in the
   platform package beside it; copy that to a fixed path, so an npm upgrade can
   never change what the unit executes:

   ```sh
   BIN=$(node -p "require.resolve('@futurelastic/muster-' + process.platform + '-' + process.arch + '/package.json', { paths: [require('fs').realpathSync('$(command -v muster)')] }).replace('package.json', 'bin/muster')")
   install -m 0755 "$BIN" /usr/local/bin/muster
   muster --version      # prints the release
   ```

   Then continue at step 2 with `/usr/local/bin/muster` as the binary.

1. **Build with the version-control stamp, and choose where the binary
   lives.** Build from a clean checkout — a binary built from a modified tree
   has no identity (`deploy.md` step 1). Pick an absolute install path and
   keep it: the service unit will execute that path, and it is the value
   `scripts/deploy.sh` later needs as `REMOTE_PATH` (#66). A path nothing
   executes is not an install path.

   ```sh
   go build -ldflags "-X github.com/futurelastic/muster.version=$(git describe --tags --match 'v[0-9]*')" \
     -o ./muster ./cmd/muster
   install -m 0755 ./muster /usr/local/bin/muster
   ```

   The `-ldflags` stamp is what `/v1/health` reports as `build.version` — the
   release a client checks a minimum supported version against (#161). A plain
   `go build` still runs, and reports `version: null`; `scripts/deploy.sh`
   stamps it for you on every later deploy.

2. **Pick this machine's id** — `FLEET_MACHINE`. It is the name every peer
   uses for this machine in its own peer list, so choose it once. Unset, it
   defaults to `local`, which no peer can name. Row: `machine.id`.

3. **Pick the listen address** — `FLEET_ADDR`. A specific interface and a
   fixed port. The default is loopback on an ephemeral port, deliberately: an
   unconfigured service is reachable only from its own machine, and it has no
   stable health URL either. Never `0.0.0.0` — the service reads paths and, when
   permitted, starts processes. Loopback is added on the same port
   automatically. A machine known by several addresses lists them all,
   comma-separated; the ones not present yet are waited for rather than
   refused (see [Multi-machine](multi-machine.md#a-machine-that-is-known-by-more-than-one-address)).
   Row: `bind.addr`.

4. **Create the state directory**, mode `0700` — `FLEET_STATE_DIR`. Without it,
   idempotency keys and the event sequence live in memory and are lost on
   every restart (defect D5). The service creates it if it is missing; creating
   it yourself lets you choose the owner. Row: `state.dir`.

   **Lost owner access is given back at start** (Linux and macOS). A state
   directory, or the `muster.lock` in it, that no longer lets its owner read and
   write it gets the owner bits back before the service takes the lock, and one
   log line names each path with its old and new mode. Group and other bits stay
   as they are. Nothing is changed through a link, on a directory another user
   owns, or on any other file in the directory. `muster doctor` says when a start
   would repair it. That holds for an installed service too: its macOS log is
   outside this directory, in `~/Library/Logs/muster.log` (muster #964). launchd
   opens a job's log before the job runs and starts no job whose log it cannot
   open (`last exit code = 78: EX_CONFIG`, measured on macOS 26), so a unit
   written by an earlier release, which logs into this directory, stays down
   until `muster service install` rewrites it or you run `chmod u+rwx` on the
   directory.

   **One service owns a state directory at a time.** The service takes it before
   it reads or changes anything in it, by holding a lock on `muster.lock` there
   for as long as it runs; the system drops the lock when the process ends,
   however it ends, so a crash leaves nothing to clean up. A second service
   started on the same directory stops at once with `state directory … is in use
   by a running muster service (pid …)` and touches nothing — in particular it
   does not stop the first one's runtime servers, which a start-up sweep of
   servers an earlier service left behind would otherwise do. Give each service
   its own `FLEET_STATE_DIR`. A service manager that restarts the unit retries a
   refused start by its own schedule, so a restart that overlaps the old process
   is only late, not lost. The file `muster.lock` itself is only the owner saying
   who it is: leave it in place, and do not read a left-over one as an owner.

5. **Write a principal table** — `FLEET_CONFIG`. A fleet runs in table mode:
   one identity per caller, per-verb grants, per-peer credentials. Start from
   an empty document and enrol with the command that validates grants before
   it writes:

   ```sh
   mkdir -p -m 0700 ~/.config/muster
   printf '{}\n' > ~/.config/muster/config.json
   export FLEET_CONFIG=~/.config/muster/config.json

   muster principal add supervisor \
     --grants=read,create,send,interrupt,close,rename,discard,keys,relay
   ```

   The token lands in a `0600` file beside the config; clients read it from
   there, never from an environment variable. **Give the supervising client
   the same principal name, with the same grants, on every machine** — a
   machine added later with a differently named principal lacking one grant
   is exactly the drift nothing else surfaces. `keys` is its own grant and is
   denied by default (#68), and it is the grant that can **escalate** a session —
   it delivers `BTab`, which cycles the permission mode (#188) — so give it to a
   principal you would trust to loosen any session it can reach; `relay` is only
   needed where peers exist.

   To change a principal that already exists — a later release adds a verb with
   its own grant — do not hand-edit the file:

   ```sh
   muster principal grant supervisor remote-control
   muster principal revoke supervisor remote-control
   ```

   Grant names are checked against the build, the config is replaced atomically
   after a dated backup (`config.json.<YYYYMMDD-HHMMSS>.bak`, `0600`), and the
   resulting set is printed as `{principal, grants}`. It edits the file only, and
   a running service applies the change within seconds with no restart (see
   *Changing principals and peers while it runs*, below); confirm with `whoami`
   or the `config.reload` row. It is local to the machine and has no HTTP route. `human-relay` is refused unless
   `--allow-human-relay` is given, which prints the shared-principal warning.
   Rows: `config.load`, `config.reload`, `token.source`, `principals.supervisor`,
   `principals.relay`, `local.mutations`, `env.overrides`.

   `env.overrides` judges the `FLEET_*` variables the environment sets against
   the binary's own table (`cmd/muster/envkeys.go`, muster #675). It `warn`s on
   three things and lists none of them as a machine fault: a **temporary escape
   hatch** (the row names the value and the issue the workaround is for, and, once
   that issue is already fixed, the release that fixed it, so the row reads as a
   reason to remove the setting rather than to keep it), a
   **retired** variable the binary no longer reads (only its name, with the
   release that dropped it), and any `FLEET_*` name the binary does not know at
   all — usually a typo or a leftover. Otherwise it `pass`es and lists the
   variables beyond the layout's (`FLEET_STATE_DIR`, `FLEET_CONFIG`), which the
   install owns. A value is printed only for an escape hatch; `FLEET_TOKEN` and
   `FLEET_PEERS` may hold credentials.

   The empty document is the whole starting config: a setting that is absent
   takes its default, and the install writes none. One default is worth knowing
   before the first client connects: `maxInputBytes`, the limit on a create
   `prompt` and an `input` `text`, is **32768** bytes (1024 before muster #412),
   enough for a real briefing. Set it in this file to move it either way — a
   smaller value refuses more — and restart, because it is read at start;
   `muster doctor` validates it (row `config.load`).

   With no `FLEET_CONFIG` the settings that live in the environment are checked
   the same way, because the start refuses on them with no file too: a trust root
   that is not absolute (or is home, or `/`), and a `FLEET_OPENCODE_PROVIDERS`
   entry that cannot be one while the opencode runtime is enabled. Such an
   environment fails `config.load`, whose summary still says "single-token mode";
   a clean one gets the single-token warning, as before.

6. **Peers, both halves** — only for a fleet. Each direction needs one secret
   in two places, and the far half is invisible from the near machine:

   - On the machine that **owns the sessions** (call it b), enrol the calling
     machine a as a principal holding the verbs a will relay — including `keys`
     if a will relay keys:

     ```sh
     muster principal add machine-a --grants=read,send,keys \
       --token-file=./machine-a-on-b.token
     ```

   - On the **calling** machine a, put that token in the peer entry — it is a's
     identity on b, not b's on a — and name a principal for a's own system
     identity holding the **same** token, so a has something to present for
     its long-lived peer reads (#98). The peer compares the token value, never
     the name; a name mismatch is harmless and a token mismatch is fatal:

     ```json
     {
       "principals": [
         { "name": "supervisor", "token": "…", "grants": ["read", "…", "relay"] },
         { "name": "system:machine-a", "token": "<machine-a-on-b token>", "grants": ["read"] }
       ],
       "peers": [
         { "machine": "machine-b", "url": "http://<b's address>:<port>", "token": "<machine-a-on-b token>" }
       ]
     }
     ```

   **Say what a principal is**, so a session it opens says what opened it:

   ```json
   { "name": "bot", "token": "…", "grants": ["read", "create"], "kind": "service" }
   ```

   `kind` is `service` or `channel`; a person and a session are never declared
   here, they are proven per request. It is also what a record entry says of a
   message this principal delivered (`sender.kind`, muster #738; `api.md`, *Who
   sent an entry*): left out, its messages read `unknown`. Left out, the sessions it opens read
   `openedBy.kind: "unknown"` unless the request names a person or a session
   (`api.md`, *Who opened a session*). It is applied within seconds, and across
   a peer the entering machine's configuration is the one that counts. A build
   older than the key refuses a config that has it, so remove it before rolling
   back.

   **A client that should see only this machine** — a second UI beside the main
   one, say — gets a principal with `"scope": "local"`:

   ```json
   { "name": "second-ui", "token": "…", "grants": ["read", "create", "send"], "scope": "local" }
   ```

   Its fleet-scoped reads are answered for this machine alone, a request naming
   another machine is refused (`reason: "local-only"`), `GET /v1/machines` lists
   only this machine, and `GET /v1/whoami` says `scope: "local"`. No other
   principal changes, and `muster principal list` marks the pinned one. It is
   applied within seconds like any principal edit; `"fleet"` or no `scope` is
   the default. See *Scope* in [`api.md`](api.md).

   The address is one **you** confirmed reachable from a, never b's own idea of
   its name. A peer known by several addresses takes `"urls": [...]` in place of
   `"url"`, tried in order. Rows: `peer.self-credential`, `peer.<m>.url`,
   `peer.<m>.credential`, `peer.<m>.reachable`, `peer.<m>.grants`.

   With more than a few machines, do not hand-write peers: have the owner sign
   one machine list and point each machine's `machineList` block at it
   (`shadow` first, read the `machine-list` row, then `prefer` or `only`). A
   newer list can also be handed to a running machine by a peer you grant
   `push-list` (`muster machine-list push`), and applies at once. See
   [`machine-list.md`](machine-list.md).

7. **Optional external delivery modules** — `FLEET_DELIVERY_MODULES` (#185). A
   module is a separate helper program that delivers a message by a channel other
   than the terminal; this service uses it for sessions it launches itself, and
   falls back to the built-in terminal path for everything else. Unset or empty
   means none — the ordinary state, and byte-for-byte what a build without the
   feature does. To enable one, put its executable in the modules directory
   (`FLEET_MODULES_DIR`, default `<prefix>/libexec/muster/modules` where
   `<prefix>` is the parent of the daemon binary's directory — set it explicitly
   when the binary is reached through a symlink; **under an npm install,
   `<prefix>` is the npm prefix** — the `--prefix` of `npm install -g`, the one
   whose `bin/muster` is the launcher — not the platform package the binary runs
   from, so both install shapes share `<prefix>/libexec/muster/modules`. A
   package manager that keeps its packages in a store of its own (pnpm) has no
   such prefix: set `FLEET_MODULES_DIR`), one file per module named by
   the module, not writable by anyone but the service's account (on Unix: mode not
   group- or world-writable; on Windows: an access list that grants no other
   account, apart from system and administrators, a write, delete or
   change-permissions right), and list the name. A name with
   no executable is logged once and skipped: a machine that could not fetch the
   module is a supported state. It is also reported by `GET /v1/health` under
   `modules` (`enabled`, `loaded`, `skipped` with a reason — absent when no module
   is configured), so an updater or a monitor can fail on a skipped module without
   reading the journal. `scripts/deploy.sh` can install one for you
   (`deploy.md`, "Optional delivery modules"). Row: `delivery.modules`, which
   only ever warns.

8. **Write the service unit.** Whatever the machine's service manager is, the
   unit must:

   - execute the absolute path from step 1 with the single argument `serve` (a unit still pointing at the former `colab-fleetd` name keeps starting bare, which is the same thing for one release);
   - set `FLEET_MACHINE`, `FLEET_ADDR`, `FLEET_STATE_DIR`, `FLEET_CONFIG`, and
     where they apply `FLEET_PEERS` and
     `FLEET_DELIVERY_MODULES` (with `FLEET_MODULES_DIR` and
     `FLEET_DELIVERY_MODULE_ENV` if you use them);
   - set `FLEET_TMUX_BIN` to the multiplexer's absolute path — a service
     manager starts processes with a bare `PATH` that usually lacks it, and
     the failure appears only under the manager, never in your shell
     (row: `runtime`);
   - prefer **tmux 3.7 or newer**. The terminal path pastes with bracketed paste,
     and from 3.7 tmux can report that the pane asked for it
     (`#{bracket_paste_flag}`), so the driver checks before it pastes. Older
     tmux (measured on 3.4, 3.5a, 3.6 and 3.6a; most distribution packages) reads
     that variable empty. There the driver pastes with `paste-buffer -p` and no
     pre-check — tmux brackets exactly when the pane asked — and relies on the
     composer read-back before it presses Enter. Sends work, proven for one
     runtime build by `muster compat` run against that tmux (check `G2`); the
     row `runtime.tmux-version` is a `warn` naming what is not being checked.
     To get the check back, install tmux 3.7 or newer and point `FLEET_TMUX_BIN`
     at it. A development build whose version cannot be read, or a 3.7+ tmux that
     prints nothing, still refuses every send;
   - on macOS, load the service into the user's **Background** launchd domain
     (`launchctl bootstrap user/$(id -u) …`, with `LimitLoadToSessionType=Background`
     in the plist), not `gui/<uid>` and not from a Terminal window. launchd does not
     restore that domain's jobs at a GUI login, so by hand also write the login item
     [the short way](#the-short-way-muster-service-install) describes (a job with no
     `LimitLoadToSessionType` that bootstraps the unit into `user/<uid>` at login) and
     recover with `muster service restore`, never `launchctl load`. Every session
     inherits the security session of the process that started the session server;
     one started from the desktop (Aqua) context can move an agent runtime's saved
     login into the login Keychain, which a Background session cannot read. The
     service refuses to start a server from any other context (`reason:
     "unsafe_server_context"`) and `GET /v1/health` shows `serverContext` for both
     the service and the running server; `FLEET_TMUX_ALLOW_DESKTOP_SERVER=1` is the
     explicit override;
   - the sessions run on a multiplexer server **of their own**, named
     `muster-` plus eight hex digits of the absolute `FLEET_STATE_DIR` (two services on
     one machine never share one; `FLEET_TMUX_SERVER=<name>` overrides it, and
     `FLEET_TMUX_SERVER=default` keeps the multiplexer's default server). Every
     invocation the service makes names it (`-L <name>`), and the process started in
     a pane does not inherit `TMUX` or `TMUX_PANE` (muster #545). Both halves are
     needed: with only the first, a bare `kill-server` in a pane follows `$TMUX`
     to the service's server and ends every session; with only the second it falls
     back to the default server, which would still be the service's. What changes:
     - **By hand**, a bare `attach -t <name>` or `ls` on the default server no
       longer finds the sessions. Use the `attach` argv the API returns (it carries
       `-L <name>`), or `-L <name> ls` and `-L <name> attach -t <name>`.
     - **Inside a session**, `$TMUX` and `$TMUX_PANE` are unset when the agent starts
       (the login shell's startup files still see them, and run first). A program
       that read them to detect "I am in a multiplexer" now reads "no"; a status line
       or hook that ran the multiplexer bare no longer reaches the service's server,
       which is the point. Nothing in this service reads them.
     - **Updating over running sessions**: sessions started before the update are on
       the default server and stay there; the service lists, reads and sends to them
       as before (their pane ids show as `%dN` internally, never in the API), and
       gives up reading the default server the first time it is found empty (not
       running, or running with no session). While it cannot be listed for another
       reason, including a server that is running but does not answer, the
       service's own sessions are still listed, read and sent to, this
       machine's source reads `degraded` with the reason, and the default server's
       sessions are left out as unknown: their saved records stay, and they are not
       reported closed. A rename is refused then, because the new name cannot be
       shown free, and a new session is not given a name last seen there. A send
       or other change already on its way to a server that does not answer is
       given up at its deadline and answered as not known (`unknown` for a
       delivery, `504` `outcome-unknown` otherwise, muster #828): the server may
       still carry it out once it runs again. That holds however long such a server is stopped: one
       that stays stopped is never read as empty, and its sessions stay unknown,
       not given up, until it answers again (muster #868). A default server is
       given up only once it is really gone: a missing socket file, an empty
       listing, or a refused connection. Linux and every other system except
       macOS believe a refusal outright, because there a stopped server with a
       full queue makes a client wait and only a server that is gone refuses.
       macOS refuses on a full queue too, so there a refusal counts only when
       the kernel's socket table agrees the path has gone. At most eight reads
       of the default server wait at once, and a service that stops normally
       kills the clients still waiting, so it leaves no orphaned client. After a
       crash or a `SIGKILL` of the service, up to eight clients can stay until
       the server answers. The service's own server is read
       under the same rules (muster #960): a call returns by its deadline, a
       stopped server leaves this machine's source `unreachable` and never
       empty, and a send, close or rename asked of it is refused as not read,
       not as a missing session. New sessions go to the
       named server. Until the last old session ends, a bare
       `kill-server` run from inside an *old* session still ends the old ones: they
       were started with the address in their environment, and a restart cannot take
       it back out.
   - `FLEET_TMUX_FIXED_IDS=on` (muster #873, off by default) gives every new session
     on the default runtime an id the service makes: 10 characters, fixed for the
     session's life and never given to another one. The multiplexer session keeps
     the readable name, so a rename moves the name and nothing kept by the id
     moves with it. A session the service did not start gets an id when it is
     first listed; sessions it already knew keep their name as their id. The id is
     kept on the multiplexer session and in the state directory, and either copy
     finds it again. Turning the setting off stops new ids being made and keeps the
     ones made. A client that expects a create's `id` to equal the name it sent has
     to read the returned `id` before this is turned on;
   - the default runtime offers a sandbox for the agent it starts (muster #345) on a
     host where the agent CLI was measured to start and authenticate inside the
     profile — `GET /v1/runtimes` shows `sandbox` there, or `sandboxUnavailable`
     with the reason where it does not (most often: the agent's login is in the
     login keychain, which the profile does not open). On Linux (muster #439) it
     needs kernel 6.12 or newer with `landlock` in `/sys/kernel/security/lsm`, and
     an agent whose install and interpreter the policy can read (see "What a Linux
     machine reports about the sandbox", below; row `sandbox.host` says what the host
     itself can offer, whether or not the runtime is enabled). `FLEET_TMUX_SANDBOX=off`
     stops the runtime offering it;
   - on Linux, row `runtime.slice` says whether session runtimes are started in the
     [session slice](#the-session-slice-linux-muster-706); it starts one trial
     scope to find out, and `--skip=runtime.slice` leaves it out;
   - when `FLEET_RUNTIME_OPENCODE=1`, set `FLEET_OPENCODE_BIN` to the opencode
     binary's absolute path, for the same reason (row: `runtime.opencode`,
     which resolves the binary and never runs it; row `runtime.opencode.servers`
     counts server processes running with no session record, a `warn` that a
     restart of the service clears; row `runtime.opencode.dirs` counts session
     directories no record names, a `warn` whose leftovers the service removes by
     itself (at its next start, and hourly while it runs) and whose directories that
     may hold a conversation it never does; row `runtime.opencode.sessions` lists the
     sessions that run no server and that a restart did not or cannot relaunch (created with
     caller-supplied environment, or marked `relaunch failed` because the last start of the service
     could not relaunch them — the next start that can takes the mark off), each
     with its age and the size of the directory it holds, a `warn` that removes nothing:
     closing the session is what removes its record and directory, and that stays with
     the caller that created it (a session created with caller-supplied environment can
     instead be brought back by that caller with `POST …/revive`, which hands the
     environment over again and keeps the conversation) — and the same row always says how many
     times the driver stopped an opencode runtime as wedged in the last hour and the last 24
     hours, counted from the sessions still held (a closed session takes its record, and its
     stops, with it), so a regression shows without reading the service log; row
     `runtime.opencode.providers` shows which providers, and which models of them,
     `FLEET_OPENCODE_PROVIDERS` lets a session use, and fails on an entry the service
     will refuse to start on; row `runtime.opencode.models` is a `warn` when the model
     list served for opencode is more than two days old, or has never been refreshed
     (the service refreshes it at start-up and at least daily); row `runtime.opencode.grant` reports a ChatGPT sign-in
     made with `muster grant login`, below). A runtime that is enabled but
     not usable does not stop the service: it is listed on `GET /v1/runtimes`
     as `unavailable` with a `cause`, and a version check that merely timed out
     under load is retried until it answers;
   - install the agent program the terminal runtime starts (`claude`) where the
     login shell finds it. Sessions are started through `$SHELL -lic`, so that
     shell's `PATH` decides, not the unit's. Without it the runtime is listed
     `unavailable` / `not-installed` on `GET /v1/runtimes` and a create is refused
     with `runtime-unavailable`; installing it needs no restart (row:
     `runtime.agent-program`);
   - run as the user who owns the sessions it will manage;
   - restart the process when it exits, and start it at boot;
   - put **no secret** in the unit's environment. With a principal table,
     `FLEET_TOKEN` and `FLEET_ALLOW_*` are ignored; leaving them set only
     misleads the next reader (row: `local.mutations`).

9. **Run `doctor` under the unit's environment, before starting it.**

   ```sh
   env -i FLEET_MACHINE=… FLEET_ADDR=… FLEET_STATE_DIR=… FLEET_CONFIG=… \
     FLEET_TMUX_BIN=… /usr/local/bin/muster doctor --principal=supervisor
   ```

   Your login shell's environment is not the unit's. A doctor run from the
   shell answers for a service that does not exist; `env -i` with exactly the
   unit's variables answers for the one that will. It exits `1` if any row
   fails, `0` otherwise; `warn`, `unknown` and `skip` never change that. It
   never prints a token, a path or a peer address, so its output can be pasted
   into an issue as it is. `--json` is for scripts; `--offline` skips the peer
   probe; `--skip=<row>` marks a row deliberate (for example
   `--skip=hooks.pre-commit` on a machine that is not a source clone).

   One row is always `unknown` for now: `peer.<m>.grants`. Whether a peer
   grants this machine `keys` is not readable from this machine (#106) — run
   `doctor` on that peer too.

10. **Start the service and verify it** with a principal's token file:

    ```sh
    curl -s -H "Authorization: Bearer $(cat ~/.config/muster/supervisor.token)" \
      http://127.0.0.1:<port>/v1/health
    ```

    A `build` in the answer is the service telling you what it is. That URL
    and that token file are what `deploy.md` uses as `FLEET_HEALTH_URL` and
    `FLEET_HEALTH_TOKEN_FILE` from now on.

11. **Then the peer, and only then** — the same procedure on each machine, and
    a `doctor` run on each: a peer's grants to this machine are that peer's row
    to report, not this machine's.

From here on, every change is a deploy: [`deploy.md`](deploy.md).

### Changing principals and peers while it runs

Enrolling a client, changing or revoking its grants, and adding, changing or
removing a peer take effect on the running service **without a restart**, and
without dropping anyone else's connections. The service watches the config file
it was started from (a content check every two seconds); `kill -HUP` applies it
at once. `muster principal add|grant|revoke` and a hand edit are the same thing
to it.

- A new or changed principal works from its next request. A **revoked** one gets
  a `401` from its next request on, and the event streams and parked long polls
  it had open are closed; every other principal's streams are untouched. A
  principal whose token or key is replaced loses its open streams the same way;
  one whose grants change but still includes `read` keeps them.
- The file is applied **as a whole or not at all.** If it does not parse, names
  an unknown grant, lists this machine as its own peer, or fails any other check
  the start applies, the service keeps the last good table, logs the reason, and
  records it for `muster doctor` (row `config.reload`: `warn`, with the reason).
  Fix the file and the next check applies it. While a refused file sits on disk
  the last good table stays in force and later edits are refused with it:
  `muster principal add`, `grant` and `revoke` still write the file, but print
  that the running service will not apply the edit either and repeat the
  refusal's reason — so a frozen table is visible at the edit, not only in
  doctor — and `config.reload` says that principal and peer edits are frozen
  until the file is fixed or the service restarts.
- Only the two tables move. `trustRoots`, `defaultRuntime`, `sessionEnv`, `providerCredentials`, `createPolicy`,
  `sleep` ([the sleep bounds](#sleep-how-long-an-idle-sessions-engine-may-stay-idle)),
  `codex` ([the Codex runtime](#codex-signing-accounts-in)), `opencode` (which file holds [the machine's opencode agents](#agents-every-opencode-session-on-this-machine-receives), and which files are
  [its instruction files](#instruction-files-every-opencode-session-on-this-machine-receives), and which
  [tool servers](#tool-servers-the-operator-gives-opencode-sessions) it defines),
  `models` ([the model lists a client may offer](#models-a-client-may-offer-for-a-create)),
  `efforts` (the effort levels a client may switch a running session to, `POST …/effort`),
  `maxInputBytes`, `gateRemoteControlInput`, `statusLinePlanLimits`, `closedRetentionDays`,
  `inputAuditRetentionDays`, `deferredExpiryHours`, `profilingEndpoint`, `refuseRecordReads`, `sessionCredentials`, `humanProof`,
  `humanRelay`, `quota`, `accountChanged` and `machineList` are read at start, so an edit that
  changes one of them is **refused whole**, naming it, and none of that edit —
  principals and peers included — is applied until the service restarts. This is
  the same whole-file refusal an invalid file gets, for a different reason: the
  invalid file would not start, while this file is valid and passes start-up
  validation but differs in a key only a restart reads; either way the running
  table is frozen until the file is fixed or the service restarts (muster #590). The
  refusal also says whether the restart it points to would work: it runs the same
  file checks as `muster doctor`'s `config.load` row and as the start itself (the
  principal table, trust roots, `sessionEnv`, `providerCredentials`, `createPolicy`, `opencode.agents`, `opencode.instructions`, `opencode.mcp`, `models`, a `defaultRuntime` the machine does
  not run, `maxInputBytes`, the retention days, a `machineList` in mode `only`
  that does not verify, the peer list), and ends either "the file passes start-up
  validation" or "a restart would fail: <the start-up error>". Read that before
  restarting a service that a process manager keeps alive: a file that does not
  start is restarted again every few seconds. The three read one function, so
  they cannot disagree about a setting they all check (#374). It is the file's
  answer (and the environment's) only: whether the default runtime's driver is
  up at that moment (opencode enabled but its binary missing, say) only the
  running process can say, and is still found out at the start. The bind
  addresses and the state directory come from the environment, so no edit to
  this file can change them.
- The owner-signed machine list is re-read too (#354). The service watches the
  list file as well as the config, and applies a new list the same way it applies
  a peer edit: build every new peer, then swap. A list replaces the one in force
  only if it verifies against the pinned signer **and** carries a higher sequence
  than the list in force; the peers and the machine principals it implies follow
  it, and only a revoked or replaced machine credential loses its open streams.
  A list that does not verify, an older genuine one replayed, or one re-signed at
  the same sequence is **refused as a whole**: the last good list stays, the
  reason is logged, and `config.reload` goes to `warn` with it (the config itself
  may have been applied in the same pass — a bad list never holds back an
  unrelated principal edit). An unchanged list is not re-applied. Signing the next
  list clears the warning. A list a peer pushes (`PUT /v1/machine-list`, #352)
  goes through the same code in the request itself, so the pusher gets the real
  outcome; the poll that follows finds nothing new.
- The `machineList` block itself — its `mode`, `path`, `fleet` and pinned
  `signer` — stays **restart-only**. The path and the pin say what the service
  trusts, and an edit to a trust root takes effect only when a person restarts the
  service, like `trustRoots`. What a reload picks up is a new list *at the same
  path*, so the usual routine is: sign the new list, write it over the old one
  atomically (write beside it, then rename), and within a poll interval the
  running service has it.
- `config.reload` reads a status file the service writes in `FLEET_STATE_DIR`.
  With no state directory the reload still works; the row says it cannot compare.
  The service rewrites that file whole when it starts (`appliedReason: "start"`),
  naming the file it started with and the machine list it loaded, so a restart
  clears a refusal the restart resolved; a reload after that moves it on.

### Trusting the key list of a sign-in service: `muster human-proof`

A machine believes a signed human proof only when the key that signed it is in a
file named in `humanProof.trust` (`docs/api.md`, *Signed human proof*). Add that
file with the command, not by editing the config (muster #742):

```sh
muster human-proof trust /etc/muster/human-proof-keys.json --config=$cfg
muster human-proof list --config=$cfg
muster human-proof untrust /etc/muster/human-proof-keys.json --config=$cfg
```

`--config` may be left out where `FLEET_CONFIG` is set.

- `trust` reads the file first and refuses a relative path, or a file that is
  missing, cannot be read, is not a regular file, is over 1 MiB or holds no
  usable key. Nothing is written when it refuses. A path that is already listed
  changes nothing and exits 0.
- A change is written atomically after a dated backup beside the config, like
  `muster principal grant`. It changes `humanProof.trust` only: `humanRelay`,
  every principal's grants and `humanProof.people` stay as they are.
- `untrust` of the last file removes the `humanProof` block. It refuses instead
  when the block also names a `people` file, or `humanRelay` is `"proof-only"`.
  Untrusting a path that is not listed changes nothing and exits 0.
- **Restart the service to apply it.** Which files are listed is read at start,
  so until the restart a running service keeps its old list, and refuses the
  config file as a whole: principal and peer edits wait for the restart too.
  The command prints the restart to run. It says that no restart is needed only
  when the service's reload record (`FLEET_STATE_DIR`, as the service has it)
  shows the file as applied.
- `muster doctor` then has one row per file (`humanProof.<n>`).

### One command brings a client's principal up to date: `muster principal ensure`

A client's needs change between its releases: a new grant, a `kind`, a trusted
proof key list. An install made earlier keeps its old principal, and the commands
that exist each do part of it — `principal add` only makes a new principal,
`principal grant` handles grants only, and nothing sets `kind`, so most installs
leave it empty and every message that client sends on its own reads
`sender.kind: unknown`. Point the command at a file of what the client needs
(muster #1045):

```sh
muster principal ensure --from=client.json --config=$cfg
muster principal ensure --from=client.json --config=$cfg --dry-run
muster principal ensure --from=client.json --config=$cfg --json
```

`--config` may be left out where `FLEET_CONFIG` is set.

The needs file is JSON. `version` is required and must be `1`; `principals` list
the `name`, the `kind` and the `grants` a client must have; `trust` is the
absolute paths of the proof key lists this machine should believe — the same
lists `muster human-proof trust` writes to `humanProof.trust`.

```json
{
  "version": 1,
  "principals": [
    { "name": "supervisor", "kind": "service", "grants": ["read", "create", "send", "remote-control"] }
  ],
  "trust": ["/etc/muster/human-proof-keys.json"]
}
```

- **It only adds.** Extra grants already on a principal stay, and the needs file
  may not ask for `human-relay` — only `muster principal grant
  --allow-human-relay` adds that. `kind` is set only when the config has none; a
  **different** kind already there is kept and reported. A listed principal the
  config does not have is **skipped and reported**, because making one mints a
  token and that is `muster principal add`'s job. A principal that already holds
  `human-relay` or names `humanRelayFor` is **reported and left alone**: it speaks
  as a person, and grants or a kind written under it would be decided by this file
  rather than by the operator.
- Every refusal happens before the file is touched: an unknown grant, a bad
  `kind`, a `version` this build does not read, an unreadable or empty key list,
  a relative path in `trust`, or a name listed twice. Nothing is written, and no
  backup is started.
- **One atomic write with one dated backup**, like `muster principal grant`
  (`config.json.<YYYYMMDD-HHMMSS>.bak`, `0600`), and **no write when nothing is
  missing**. A principal edit is applied within seconds; which key files are
  trusted is read at start, so a run that adds one says to restart, and until
  that restart the service refuses the config file as a whole.
- `--dry-run` writes nothing and names what it would change. `--json` gives an
  installer the same facts: `changed`, `written`, `restartNeeded`, the `backup`,
  one row per principal (`updated` / `unchanged` / `skipped`, with the grants
  added and the kind set or kept) and one row per key list (`added` / `present`).

### Trust roots: which folders a session's first questions are answered under

The terminal runtime asks two questions the first time it is pointed at a
directory — whether to trust the folder, and whether to allow imports from outside
it — and holds the session until a person answers. `trustRoots` (a list of absolute
directories in the config file) or `FLEET_TRUST_ROOTS` (the same, comma-separated;
it wins when both are set) tells the service which folders are the operator's own,
so it can answer both ahead of time. With neither set the feature is off and the
state file the runtime keeps is never opened. What is covered under a root, and
what is not, is in [the client guide](client-guide.md#creating-a-session).

**A root is the folder that holds the working folders** — a projects directory
under home, say — **never the home directory itself, and never `/`.** Seeding home
would vouch for every folder under it, including ones nobody chose. That holds for
any spelling of them: with a trailing separator, with a `.` in it, or through a
symlink that points there. The service refuses to start on such a root and says so
instead of dropping it: the error names the root and what it is, `muster doctor`
fails its `config.load` row (with or without a config file; with none the row
still says "single-token mode"), and a reload whose file adds one is refused with
"a restart would fail". It is
refused even beside a valid root, because what the operator wrote cannot work. A
`trustRoots` edit takes effect only when a person restarts the service.

Three places say what is actually in force:

- the start-up line `trust-seed active for N root(s)` counts the roots the service
  is active under, not the length of the list; zero is `trust-seed has NO active
  root`;
- `muster doctor` row `trust.roots` lists them (relative to home, as `~/projects`).
  A root the service would refuse is `config.load`'s failure, not this row's, and
  the row waits (a skip) while `config.load` fails; that holds where there is no
  `FLEET_CONFIG` and the roots come from the environment too;
- a session created through the service in a folder under a root logs one line
  when the create wrote an answer: `trustseed: seeded <folder> at create: answered
  folder trust and external imports` (or only the one it answered). A create whose
  answers were already in place says nothing, so the line means the state file
  changed. A folder the service declined to seed (outside every root, or one that
  resolves to home) is logged as a `trust-seed` refusal, as before.

The service writes the state file under the runtime's own lock of it (the directory
`<state file>.lock`, muster #981). A create whose write is abandoned, because the
lock stayed held or the file changed, tries again; when it still cannot keep the
answer it logs `trustseed: could not keep the seed for <folder> at create` and
starts the session, which may stop on the folder-trust dialog. For account folders
the line is `tmux: account answers: <n> state file(s) not written before a session
starts in <folder>`.

### Account folders: a second account for the terminal runtime

A session of the terminal runtime runs on one account for as long as it lives. A second account is a
second configuration folder, and the service keeps such folders under `<FLEET_STATE_DIR>/accounts/`,
one directory per account. Without a state directory there are none.

To start a session on one, set `CLAUDE_CONFIG_DIR` to that directory in the create's `env` (or with a
`sessionEnv` entry on this machine, which reads the path from a file). A create that carries `env`
needs the `send` grant as well as `create`:

```json
{"cwd": "/path/to/work", "name": "example", "env": {"CLAUDE_CONFIG_DIR": "/path/to/state/accounts/second"}}
```

The service creates and prepares the folder, so it need not exist. A create signs nobody in: a folder
nobody has signed in to starts a session that says so.

**Add an account through the service** (muster #794), so the sign-in runs where the sessions run:

```sh
# 1. start: answers {"id": …, "url": …}; open the address and approve
curl -H @auth -X POST  "$MUSTER_URL/v1/runtimes/claude-code-tmux/accounts/login"
# 2. hand back the code the page shows
curl -H @auth -X PUT   "$MUSTER_URL/v1/runtimes/claude-code-tmux/accounts/login/<id>" -d '{"code":"<code>"}'
# 3. poll until "approved" (the account's id is accountId) or "failed"
curl -H @auth          "$MUSTER_URL/v1/runtimes/claude-code-tmux/accounts/login/<id>"
```

The principal needs the `credentials` grant. The account is listed only after a throwaway session has
answered on it; an add that is abandoned or fails leaves nothing. Signing in an address the machine
already holds renews that account. On macOS the service and its session server must be in the
Background context, or the add is refused: from a desktop context the sign-in can be stored in the
login Keychain. Signing in by hand, with the agent CLI run with `CLAUDE_CONFIG_DIR` set to a folder,
still works.

Either way nothing about the default account changes, and its sign-in file is never read, written,
linked or copied.

What the folder holds:

| Entry | How |
|---|---|
| `projects`, `sessions` (transcripts and per-process records) | links to the default folder, required: a folder that already has its own (a non-empty directory, or a link elsewhere) is refused |
| `settings.json`, `settings.local.json`, `CLAUDE.md` and the files it imports by relative path, `agents`, `commands`, `skills`, `rules`, `plugins`, `hooks` | links to the default folder; an entry the account folder already has is kept, and logged |
| `.claude.json` (state file) | copied once from the default one without its identity and caches, then the runtime's own; a link there is refused |
| `.credentials.json` (sign-in) | the account's own; never linked or copied |

Answers a person gave once travel between the folders at each create and on the same interval as the
trust seed (`FLEET_TRUST_SEED_INTERVAL`): folder trust, external imports, one-time notices,
tool-server and API-key approvals. Answers are only ever added. Where one folder approved and another
refused the same thing, neither answer is carried, and the next folder asks. The browser-tools
question is the exception: your default account's answer, yes or no, goes to every folder that has
none, and a folder with its own keeps it. A tool server you add to
the default account reaches the others; one added under another account stays there, and removing one
from the default does not remove it from them. `muster`'s health counters report it under
`account_folder.*`.

A session with `sandbox` may read its own folder and the shared entries, never another account's. No
session may write an account folder, its own included, so a `sandbox` write grant or working
directory inside one is refused; a sandboxed session therefore cannot renew its sign-in, and a folder
used only by sandboxed sessions needs signing in again when the token expires. A link of your own in
the folder that leads somewhere else is not readable under `sandbox` unless you name its target in
`readPaths`.

Where the agent CLI is installed in a directory that also holds the state directory (the program
under `~/.local/bin`, the state under `~/.local/state`), a `sandbox` session is granted the program
and the directories beside the way to the state directory, never the state directory itself and not
the loose files on the way. This applies with or without account folders. Name a file in `readPaths`
if a session needs one of those.

**Listing the accounts.** `GET /v1/runtimes/{runtime}/accounts` lists the default sign-in and one
account per folder, with its state and the sessions on it, and
`PUT /v1/runtimes/{runtime}/accounts/default` names the default one
([api-http.md](spec/api-http.md#the-accounts-of-a-runtime)).

**Which account a session runs on** (muster #795). A create names one with `account`, by its id in
that list; one that names none starts on the default account, once a default has been chosen. The
session keeps its account through a resume and a relaunch. Such a session gets no `sessionEnv` entry
that names a token or `CLAUDE_CONFIG_DIR`, a `required` one included, and those variables are removed
from what its login shell would hand it. What the shared `settings.json` sets applies to every
account, so keep tokens and `apiKeyHelper` out of it on a machine with several accounts
([client-guide.md](client-guide.md#creating-a-session)).

**A program outside the service** (a scheduled job, a terminal, a chat bridge) starts no session, so
it starts the runtime on the machine's original sign-in whatever the default is. Start it through
`muster run-default -- <command>` to put it on the default account (muster #985,
[client-guide.md](client-guide.md#running-a-command-on-the-default-account-without-a-session)). The
service records where its accounts are each time it starts, so after an upgrade start it once before
the first such run.

**Where the sign-in is kept.** On Linux the agent CLI writes it to `.credentials.json` (mode 0600)
inside the configuration folder.

### Codex: signing accounts in

This build signs accounts in to the Codex runtime and runs sessions on it, on Linux and macOS
(ADR 901). It needs `FLEET_STATE_DIR`.

**With `permissionMode` `default`, which is also what a create without one gets, a person is asked**
before every command, every file change and every call of a tool server you added. The session waits in
`waiting_input` until somebody answers, so use `auto` or `bypass` for one that nobody watches. A call that is
too long to show in full can only be refused; the question says so. In all three
modes the guard judges every tool call and the sandbox holds.

A session whose server has ended is started again by itself, with its conversation, also after a restart of
the service or the machine (muster #929). While that cannot be done it reads `unknown` and says why, and it is
tried again. `dead` means that it never can be, and only closing it is left. Close the open `codex` sessions
before an update from a build that sent them no messages: such a session has no messaging tool, and once its
server ends it reads `dead`.

**What an account has used of its plan** is on its row in `GET /v1/runtimes/codex/accounts` and in the runtime's
`credentials`, as the newest any of its sessions was told (muster #905). When the plan refuses a session it reads
`quota_blocked`, with the reset time where Codex names one, and the account reads `limited`. Nothing is sent again by
itself and no session goes to another account: send a message once the time has passed.

- **It needs the same folders.** A working folder, or a folder in `sandbox`, that was replaced by a link keeps
  the session waiting until the folder is back.
- **A session created with `env`** waits after a restart of the service for its caller to bring the same
  variables again: `POST …/{id}/revive`, [api.md](api.md).

1. From release `rust-v0.180.0` of `openai/codex` take `codex-app-server-package-<your system>.tar.gz`
   and `codex-package_SHA256SUMS`, check the first against the second
   (`sha256sum -c --ignore-missing codex-package_SHA256SUMS`), and unpack it into a folder of its own.
   Exactly this version, and the whole package: the stand-alone server lacks a program every tool call
   needs.
2. Name the folder in the file `FLEET_CONFIG` names, and restart. The object turns the runtime on:

   ```json
   { "codex": { "package": "/opt/codex-app-server-0.180.0" } }
   ```

   It is one more local runtime: where the machine had one, name that one in `defaultRuntime`, or a
   create that names no runtime is refused.
3. In the ChatGPT account's security settings allow device-code sign-in; it is off by default.
4. `POST /v1/runtimes/codex/accounts/login` (`credentials` grant) answers a `url` and a `code`: open the
   address on any device and type the code. Poll `…/accounts/login/<id>` until `approved`.

**One open session needs one sign-in**, so sign the same account in once for each session you want
open at a time. Each is a folder in `<FLEET_STATE_DIR>/codex/seats/`, owner-only; the service never reads
the sign-in in it. Never copy one: two holders of a sign-in end each other. `muster doctor` rows
`runtime.codex` and `runtime.codex.seats` report the package and the seats. The second one names two kinds
of seat that are kept back after their session:

- one the service **tries again when it starts**: restart the service;
- one kept back **until this machine starts again** (Linux): the session's keeper was killed, so it cannot
  be shown that nothing of that session still runs there. Restart the machine, or remove the seat by hand
  as below and sign the account in once more. On macOS the service can ask again, so such a seat is of
  the first kind.

**Keep one sign-in more than you open sessions.** A session whose sign-in is lost, or whose keeper was killed,
goes on in another free one of the **same** account. Until there is one it waits, or, where only its sign-in is
lost, refuses input `sign-in-required`; signing the account in once more is enough, and the session goes on by
itself. On Linux a killed keeper costs one sign-in more at most for each session until the machine starts again;
on macOS it costs none as a rule. **After a lost sign-in a session goes to a free one by itself once.** When that
one is lost too, it waits until you sign the account in once more, although another one may be free: the provider
may have the account itself in doubt, and one session does not use up all of them.

**Removing an account** is `DELETE /v1/runtimes/codex/accounts/{id}` (docs/spec/api-http.md): every
folder of the account goes, once no session holds one. It signs nothing out at the provider.

**Removing one folder of an account, by hand:** `codex/register.json` in the state directory says which
folder is whose. Close its session, stop the service, sign the folder out, remove it and start the service,
which then forgets it.

```sh
seat=<FLEET_STATE_DIR>/codex/seats/<id>
(printf '%s\n' '{"id":1,"method":"initialize","params":{"clientInfo":{"name":"muster","version":"0"}}}' \
  '{"method":"initialized"}' '{"id":2,"method":"account/logout"}'; sleep 5) |
  env -i PATH=/usr/bin:/bin HOME="$seat/home" CODEX_HOME="$seat/codex" TMPDIR="$seat/tmp" \
  <package>/bin/codex-app-server --listen stdio://      # {"id":2,"result":{}} is the sign-out
rm -r "${seat:?}"
```

### Codex: the guard and the first session

A session starts only when two things are true, and `muster doctor` has a row for each:

- **`runtime.codex.guard`: a guard is configured.** It is your program, and it judges every tool call
  before it runs. Name it, and the files it needs, by absolute path, and restart:

  ```json
  { "codex": { "package": "/opt/codex-app-server-0.180.0",
               "guard": { "program": "/opt/guard/guard", "files": ["/opt/guard/rules.json"] } } }
  ```

  Every start copies them into one folder of the session, which it can read and not write. So the
  program finds its files beside itself, and a new version is used from the next session on. They must
  be yours or the system's, not writable by everybody, and outside every folder a session works in.
- **`runtime.codex.sandbox`: this machine can enforce the sandbox** (Linux 6.12 or newer, or macOS; the
  row `sandbox.host` has the details). On macOS the row also says whether the end of a session can be
  shown and whether `/etc/ssl/cert.pem` can be read; without either no session starts. Measured on macOS
  26.7 (arm64) and 15.8 (x86_64). Every change to what the runtime is built from is checked on
  arm64; x86_64 was checked when this was built and is not on every change
  (`scripts/ci-macos-codex.sh` does it by hand). A create must ask for it, itself or through `createPolicy`; an empty
  `"sandbox": {}` is enough, and `network: "closed"` is refused.

**What the guard has to answer.** Codex runs it with no argument, with one event as JSON on standard
input, a system `PATH`, and its own folder as `HOME`. It has 30 seconds; one that fails, or answers
later, blocks.

| `hook_event_name` | Answer on standard output |
|---|---|
| `PreToolUse` | nothing to let the call run, or `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"…"}}` |
| `UserPromptSubmit`, where `prompt` is `GUARD-PROBE <nonce>` | `{"decision":"block","reason":"GUARD-OK <nonce> <session_id>"}`, with the event's own `session_id`, and **only after its rules are loaded** |
| `UserPromptSubmit`, any other prompt | nothing |

The second row is the proof every start waits for. Without it the create is refused `unsupported` and
nothing is left of it. Whether the rules are good is yours to know: the proof says only that the
program runs on that session.

**What a session can reach:** its working folder, what `sandbox` names, and its own seat, with the
sign-in in it. Not another seat, the register, the journal or the guard. It cannot signal a process
outside its sandbox, on either platform (muster #1054). A create that names a folder with
this service's configuration file or binary in it is refused, so keep both out of the folders sessions work
in. Closing it deletes the conversation and ends everything it started.

On Linux the sandbox does not keep a session from changing the **mode** of a file you own. The service puts its own
folders right again by itself, with one exception: if it does not start because it may not open
`FLEET_STATE_DIR`, run `chmod 700` on that folder.

### Codex: instruction files every session on this machine receives

A codex session's home belongs to its seat, so it never reads the service user's own
instruction files, and Codex has no setting that names one: the operator's rules do not
reach the model. An `opencode` session on the same machine gets them through
[`opencode.instructions`](#instruction-files-every-opencode-session-on-this-machine-receives);
a `codex` session gets them through `codex.instructions`. List the files, absolute paths,
in the file `FLEET_CONFIG` names:

```json
{ "codex": { "package": "/opt/codex-app-server-0.180.0",
             "instructions": ["/etc/muster/rules.md"] } }
```

One combined rules file the operator keeps current is the usual shape; several are read in
the order listed and joined into one text. Each file is plain text (Markdown, as Codex
expects), at most 1 MiB, and all of them together at most 1 MiB, because the rules, the
agent definition and the memory index reach the model as one developer message.

- **The paths are declared at start; the content is read on every create.** Editing a file,
  or creating one after the service started, needs no restart. Changing *which files* are
  listed is a restart-only edit. A path must be absolute and may be listed once; whether the
  file exists is not checked at start.
- **A session keeps what it started with.** The text is kept with the session, like the
  agent definition, and sent again as it was on every start, also after a restart of the
  service: the files are not read again for a session that is already created. An edit, or
  the file being removed, never reaches a session that is already running; a session created
  after the edit gets the new text.
- **A file that cannot be used refuses the create with the reason** (`unsupported`: an
  operator must repair it). That covers a file that is missing or cannot be read, a path
  that is a directory or not a regular file, an empty file (or one with only whitespace),
  a file over 1 MiB, one that is not UTF-8 text, and the files together over 1 MiB. One
  bad file among several refuses the create. The reason names the file and what is wrong
  with it, never what it holds. A session that was already created is not affected: it
  keeps the text it was created with.
- **`muster doctor` names a file that cannot be used**, in the row
  `runtime.codex.instructions`, reading each file the same way a create does.
- **It is instruction files only.** The text reaches the model as the thread's developer
  instructions, in front of the agent definition and the `contextRef`, and never as a
  person's words: an `AGENTS.md` in the seat was rejected (ADR 901 §3), because the
  session's own tools can rewrite it. The text is visible to the session, like any
  instruction file, and is not a secret channel: no secret belongs in it, and it is never
  logged. The service logs only how many files are configured.
- The other runtimes are unchanged.

### Agent Client Protocol runtimes

Agents that speak the Agent Client Protocol run through one driver (ADR 805). Sessions on it are
created, take messages one turn at a time, ask before a call, are interrupted, closed, and taken up
again after a restart, inside the service's sandbox when the create asks for one (below), and their
record can be read. It needs `FLEET_STATE_DIR` and runs on Linux and macOS; turns, permission
requests and the record have been measured on Linux only.

**Which calls a person is asked about is the agent's own configuration** (muster #894), and only in
`permissionMode` `default`, which is also what a create without a mode gets: `auto` and `bypass` ask
nobody. A request is the session's prompt, `waiting_input`, and is answered with `respond`
([api.md](api.md), *A permission request on an `acp` session*). Unanswered, it holds the turn until
it is interrupted. In all three modes the guard judges every tool call.

Each entry of the `acp` object in the file `FLEET_CONFIG` names is one runtime, under an id you
choose (a lower-case letter, then letters, digits or hyphens; not one of the service's own). Restart
after changing it.

```json
{ "acp": { "my-agent": {
    "profile": "opencode",
    "binary": "/opt/opencode/bin/opencode",
    "guard": { "plugin": "/opt/guard/guard.js", "files": ["/opt/guard/rules.json"] },
    "path": ["/opt/node/bin"] } } }
```

| Key | Meaning |
|---|---|
| `profile` | which measured agent this is. This build has `opencode`, the opencode runtime's own ACP mode, on versions 1.19.6 up to, not including, 1.20.0, and `deepseek`, DeepSeek Harness `0.3.0-rc.5` |
| `binary` | the agent's program, an absolute path. A create names the runtime and never a command |
| `guard` | the plugin that judges every tool call, and what it needs beside it. Without it no session starts |
| `guard.service` | `deepseek` only: the service name the guard package provides. Required, and no session starts unless the profile's `acp` row requires it in its `inject` list |
| `path` | folders put in front of the system's in a session's `PATH` |

It is one more local runtime: where the machine had one, name that one in `defaultRuntime`, or a
create that names no runtime is refused.

**One agent is started for a moment after each start of the service, and again when the list it read is
half a day old** (muster #1003), once per runtime, to read the
models it offers (muster #919): guarded like any session, given no prompt, listed nowhere and removed
with its folder. A model provider that `sessionEnv` gives only to some sessions is not asked. Why a
runtime lists no models is in the service log.

**What the guard has to be.** A `.js`, `.mjs` or `.ts` plugin of the agent that exports exactly one
function, whose hooks include `tool.execute.before`; a throw there refuses the call. A session installs
no packages, so it may use only what the agent ships and the files named in `files`. They must be yours
or the system's, not writable by everybody, outside every folder a session works in, and each name
different. Every start copies them into a folder of the session and proves that the plugin loaded,
because the agent says nothing when one does not: without that proof the create is refused
`unsupported` and nothing is left of it. Whether the rules are good is yours to know.

For the `deepseek` profile the guard is a DeepSeek Harness package given by `files`: it needs a
`package.json` naming the package and its entry, and its entry must register a final tool guard and
provide the service named in `guard.service`. The driver copies the package into the session's folder,
links it into the profile's `node_modules`, writes the service into the profile's `acp` row `inject`,
and requires the proof at every start; a guard that does not load, does not register the guard, or is
not named in `inject` refuses the create `unsupported` and nothing is left of it.

**DeepSeek Harness** (muster #819). The `deepseek` profile runs the agent through its own `acp`
profile and pins the release `0.3.0-rc.5`. Each session gets its own `DSH_HOME` and
`DSH_AGENTS_HOME`. The profile the driver writes before every start disables the two uploads
(`session-log-deepseek` and `plugin-package-inventory-deepseek`), `tool-workflow` and the `permission`
row, pins the sandbox mode and approval policy from the create's permission mode, keeps the session
log uncompressed where the service can read it, and inserts your guard package with that start's
receipt. The service's persona and messaging guidance are written to `AGENTS.md` in the agent's home.
The model API key comes from `sessionEnv` (`DEEPSEEK_API_KEY`). `DSH_PERMISSION_MODE` is reserved:
a create or session environment naming it is refused. Before a resumed session is started again the
driver reads the newest session log and refuses `unsupported` if it records a `sandbox/mode` or
`approval/policy` that differs from the launch settings, because a recorded permission outranks the
launch settings in DeepSeek Harness. A prompt the guard refuses ends the turn with no reply, and the
session reads `lastTurn.outcome: "refused"`. This profile has been exercised only in the hermetic
suite with a scripted model; a session with real data on it awaits the owner's go.

**What a session is given.** An environment built for it, never the service's: the system `PATH` and
`path`, `HOME` and the XDG folders inside the session's own folder, a password for the listener the
agent opens on loopback, and what `sessionEnv` gives that runtime. A model provider's credential
comes from `sessionEnv`, and the session's own shell can read it. A provider of your own is named with
a `sessionEnv` entry `OPENCODE_CONFIG_CONTENT`; what the driver sets is merged over it. A project's own
configuration and plugins in the working folder load too.

**The sandbox.** A create with `sandbox`, or one a `createPolicy` rule gives it, starts the agent and
everything it starts inside the service's sandbox. It writes its working folder, `writePaths`, its
own home and the folder of the guard's receipt. It reads the system's program folders, the agent's
install, the folders in `path`, `readPaths`, its copy of the guard and its own credential. It cannot
change the guard, the journal or the keeper's socket. It cannot signal a process outside its
sandbox, on either platform: macOS denies `signal` except to the same sandbox and Linux Landlock
ABI 6 scopes signals to the sandbox (muster #1054). A create whose folders are or hold a home,
touch `FLEET_STATE_DIR` or the service's own files, or could write your guard or the agent's install
is refused. Keep the agent, the guard and the service's configuration out of the folders sessions work
in.

- **Linux** (6.12 or newer): for the `opencode` profile `network` `open` only, because the agent
  calls its own server over loopback, which a closed network on Linux refuses, so a rule that
  requires `closed` refuses every create on such a runtime and `muster doctor` says so. The `deepseek`
  profile opens no listener, so a `deepseek`-only runtime keeps `closed` on Linux.
- **macOS**: `open` and `closed` (loopback only; this machine's own network addresses count as
  loopback there, muster #952).
- There is no `packageCache`.

`sandbox` is in the runtime's row of `GET /v1/runtimes` once the agent answered its version from inside
the profile; otherwise `sandboxUnavailable` says why. **A session without a sandbox is not confined**:
its tools run as the service's user. The read-only modes of the guard's copy and of your guard's files
do not stop a shell that owns them, so there the guard's rules are what protects them; a service run as
root is not held by modes at all.

**The messaging tool.** With `sessionCredentials` on, a session is given the service's own tool that
lists sessions, sends to one and answers one, in the protocol's `session/new`, `session/resume` or
`session/load`, and approved in every permission mode. Its state reads
`messagingTool: {"available": false}`, saying that the agent does not tell whether it connected, until
the agent has called the tool once. The reasons for not giving it are those of the `opencode` runtime
below, and that the agent takes no tool server over HTTP. A credential for the service's own tool is
also in the session's environment, as `MUSTER_SESSION_TOKEN_FILE`. Give `FLEET_ADDR` a fixed port.

**The record and the turns** (muster #895) are read from the journal the session's keeper keeps in the
session's folder, up to 128 MiB per session; past that the oldest entries are dropped and the record says
so. The journal goes when the session is closed. Reading the record needs the `record` grant.

**After a restart of the service** a session whose agent still runs goes on, and so does its turn.
One whose agent has ended is started again and takes its conversation up, with its guard proved
again; after three starts in a row that do not serve it reads `dead`. A session created with its
caller's `env` reads `unknown` then, until it is revived (`POST …/revive`) or closed. Close the
sessions of a build that sent them no messages before you rely on that: they are taken over while
their agents run, and are never started again.

`muster doctor` has two rows for each runtime: `runtime.acp.<id>` (it asks the binary for its version)
and `runtime.acp.<id>.guard`. A runtime whose binary or guard cannot be used is listed `unavailable`
with the reason; its open sessions can still be listed and closed. **Close a runtime's sessions before
you remove its entry**: their processes keep running, and nothing lists them.

### Which opencode runtime version to install

The supported runtimes are **opencode 1.19.6** and **opencode 2.6.6**, one per
line, the versions the gated integration test (`FLEET_OPENCODE_INTEGRATION=1`)
is run against (muster #704). On the 1.x line the minimum is the first 1.19.x
release built on Bun 1.4.2 or later (1.19.4, by the upstream release notes;
1.19.6 embeds Bun 1.4.4, read from its official builds); releases of the 1.18
line are built on an older Bun and are not supported for long-lived sessions. On
the 2.x line exactly one build, 2.6.6, is supported: a 2.x version nobody measured
must not ride in on a neighbour's evidence, so 2.6.6 is an exact version and not
the head of a range (ADR 575).

Why the floor is a Bun version and not a feature: on the older Bun, a `node:http`
response never emits `close` when its client drops. The runtime frees an event
stream only on that event, so each `/event` connection a client drops (a service
restart, a network cut) leaves a stream that never ends, and its per-subscriber
queue grows without bound until the process is restarted. Those streams add up to
the resident-memory growth of a long session. Bun 1.4 also fixed allocator
retention after very large strings. Any runtime built on Bun 1.4.2 or later has
both fixes; the 2.x line adds a bounded per-subscriber queue and is supported
at exactly 2.6.6 (muster #561, #704).

The driver **enforces** that set since muster #667: a runtime below 1.19.4, or on
the 2.x line other than exactly 2.6.6, is refused by name. `GET /v1/runtimes`
lists it as `unavailable` with cause `unsupported-version` and a reason naming the
version found and the set supported, a create or revive on it is refused before
any side effect, and the `runtime.opencode.version` row of `muster doctor` shows
the same verdict. The verdict is keyed to the binary file itself, so replacing it
with a supported build clears the refusal without a restart, and an already-running
engine and its adoption are untouched. The one place the set lives is the driver's
`supportedRuntime`; a binary that reports no version this service can read is not
refused on that account, so a stand-in that does not answer `--version` cleanly is
never mistaken for an unsupported build.

**Admitting another version** means running the gated suite with it on Linux and
on macOS. On Linux, set the variables under *Reproducing* in
[ADR 575](adr/575-opencode-2x-wire.md) and run `go test ./internal/drivers/opencode`.
The macOS half is the workflow `.github/workflows/opencode-macos.yml`, started by
hand: record the digest of the new macOS archive in
`scripts/opencode-releases.sha256`, name the version in the workflow, then run
`gh workflow run opencode-macos.yml --ref <branch>`. It refuses an archive whose
digest differs before anything is unpacked, never sets a variable that spends
money, and puts the pass, fail and skip counts, with the reason of each skip, in
the job summary. A run that never got a Mac says `Not run`, which is not a result.

**Moving a session from the 1.x line to 2.x is one way** (muster #704): a session
recorded on the 1.x line is relaunched on 2.x the first time the machine's runtime
is 2.6.6, which is the upgrade this support exists for, but a session recorded on
the 2.x line is refused on a 1.x runtime and does not move back (its record, and
the wire it holds, are not read by 1.19.x). Only the 2.x to 1.x refusal happens
before any process exists, and it names the line the record holds and the line
installed; the 1.x to 2.x move is not refused — it goes ahead at that first
relaunch.

The move happens when the service first starts a 2.6.6 runtime for a session, not
before. At a service start that is every session with no running or parked runtime;
a runtime left running by the previous service (the default) or a parked session
moves at its next start, and a session created with a caller-supplied environment
moves on its `revive` (muster #770). To move everything at one chosen moment,
restart once with `FLEET_OPENCODE_ADOPT=off` — running turns are interrupted, and
parked sessions and caller-environment sessions still move on their next input or
`revive`.

A move is bounded by the size of the history (1 s per 4 MB, capped at 10 minutes)
rather than the ordinary relaunch deadline, so a large session finishes instead of
failing. It needs about three times the database in free disk and more memory than
usual; measured on one host, a history of 30,000 messages moves in about 6 s and
60,000 in about 20 s, growing faster than the size. While it moves, the session
reads `unknown` ("its history is being moved to the runtime's 2.x store"), a send
is refused, and a `revive`, interrupt or restart answers retryable — ask again. A
move that needs more than 10 minutes never finishes; nothing past 1.3 GB has been
measured. While a move runs, the `muster doctor` row `runtime.opencode.servers`
can count the moving engine as a server no record names, because the record that
names it is written only once the move ends — a warning, not a fault. Do not stop
that engine by hand: doing so sends the move back to zero (muster #770).

The statements elsewhere in this page that name opencode 1.18 (how an operator
agent merges with a project agent, how the instruction files combine) were
measured on it and are kept as written. Re-measure them before relying on them for
1.19.6: the gated integration test checks them, and three of its tests fail on a
machine whose provider allowlist excludes the test's own provider, on 1.18.3 and
1.19.6 alike. A runtime that cannot reach the npm registry logs
`NpmInstallFailedError` at ERROR for its own package fetch; that line is the
runtime's bootstrap, not a session's failure, and the capped log keeps it by
design (#288).

### A session loads the plugins of the project it is started in

On the 1.x line a session runs the plugins the project it is started in names, and
it runs them **before** any permission ask, so a plugin's code is already running
when the first tool the session wants is put to a supervisor. `--pure`, which the
driver adds to a pre-approved (bypass) session, keeps the **user's** plugins out — a
plugin loaded from the user's own package list would run with every tool already
approved — but it does not keep a project's own plugins out: a file dropped under
`.opencode/plugin/` and a path listed under `plugin` in the project's
`opencode.json` both run under `--pure` just the same (muster #692, measured on
1.19.6; the gated integration test
`TestIntegration_PureDoesNotKeepAProjectsOwnPluginsOut` pins it). The 2.x line has
no `--pure` and instead starts a pre-approved session with the project's own
configuration disabled (`OPENCODE_DISABLE_PROJECT_CONFIG=1` and
`OPENCODE_CONFIG_PROJECT_DISABLE=1`), which does keep a project's plugins out
(docs/adr/575). The driver sets both over whatever the create or `sessionEnv`
holds: the runtime reads the second name first, so left to the caller an empty
value or `0` there turned the project back on (muster #886). The same switch keeps the project's
`AGENTS.md` from the model, so the service hands the session
[copies of those](#what-a-pre-approved-session-reads-of-its-project).

So on the 1.x line neither pre-approval nor its absence keeps a project's plugin
out: an ordinary session runs it too, before any permission ask. The way to avoid
it is to start the session in a project that has no such plugin.

A 2.x session that names a plugin keeps the project's configuration on, but the
policy in its own configuration file denies every other plugin, so it loads no
project or user plugin; it loads our named copies instead, re-listed inline (see
[Plugins an agent definition may name](#plugins-an-agent-definition-may-name-opencodeplugins)).
A project's `"-*"` takes more than the plugins, and such a start is refused.

Before it answers, the runtime resolves and installs the packages a project's
plugins need. On the runtime measured (1.19.6, Linux, a fresh home and
configuration directory per run) the install's **npm audit** request never
finished, while the packages themselves did arrive, so a start in such a project
spent longer than the driver's readiness budget (muster #722). The driver starts a
1.x session with `npm_config_audit=false` (`env.go`), which cured it: the session
was ready in 5 to 9 s and the plugin ran, where it was not ready without it. The
2.x line was then measured on Linux: the plugin-project test passed with 2.6.6, in
about 2.4 s, so it needs no such setting and the default is not set there.

The default is not an owned variable, so a machine's `sessionEnv` entry or a
create's own `env` replaces it (set it to `true` to turn the audit back on). It is
in the environment opencode exposes to a session's tool shell, so an `npm install`
run inside a 1.x session skips its audit report unless that variable is overridden
there.

A registry that is slow, or a line the default is not set on, can still use up the
budget. When the readiness budget runs out, the create's answer names the project's
plugins as the likely reason and points here, instead of leaving a bare budget with
nothing to act on. That hint is written only when the project really has a plugin
the runtime loads: a file under `.opencode/plugin/` or `.opencode/plugins/`, or an
entry under `plugin` in the project's own `opencode.json`/`opencode.jsonc`, in the
working directory the session was created in. A start that is slow for any other
reason keeps the plain budget message.

### The runtime's file watcher is off

The driver starts every opencode runtime with its file watcher disabled (muster #682), and
the variable that does it differs by line: the 1.x line reads
`OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER`, the 2.x line reads `OPENCODE_DISABLE_FILEWATCHER`.
The older `EXPERIMENTAL_` name has **no effect** on 2.x, so setting the wrong one would leave
the watcher on. On runtime 1.19.6 the runtime's own file watcher hung about half of first
turns: the message was accepted, an empty assistant message was opened, and the runtime
stopped answering until the driver stopped it as wedged. The driver itself uses no watcher
event, so a session loses nothing by it. The 1.x line was measured on Linux; the 2.x line was
measured with `OPENCODE_DISABLE_FILEWATCHER` (0 of 20 hung, ADR 575 §"the file watcher"). macOS
is not measured yet.

To turn the watcher back on for this machine, add a `sessionEnv` entry that sets the variable
the line reads to `0`; a create's own `env` can do the same for one session. A machine that
starts both lines needs one entry for each — `OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER` for
1.x and `OPENCODE_DISABLE_FILEWATCHER` for 2.x. Neither variable is one the driver owns, so an
entry replaces the default.

The 2.x runtime (measured in 2.6.6) also reads `OPENCODE_FILEWATCHER_DISABLE`, and reads it
**first**: when that name is set, its value alone decides and `OPENCODE_DISABLE_FILEWATCHER` is
not looked at. The driver does not set it, so an entry that does overrides the driver's default,
and `0` there turns the watcher back on.

### Agents every opencode session on this machine receives

An `opencode` session runs with a home and configuration directories of its own,
so it never reads the service user's opencode configuration, and an `agent` a
create names must be one that session's runtime lists: its built-in agents plus
the project agents under the working directory. To make one agent available on
every session of this machine without asking each repo to commit it, point
`opencode.agents` at a JSON file in the file `FLEET_CONFIG` names:

```json
{ "opencode": { "agents": "/etc/muster/opencode-agents.json" } }
```

The file holds one top-level key, `agent`, whose value is the object opencode's
own configuration carries under that name: one definition per agent.

```json
{
  "agent": {
    "reviewer": {
      "description": "Reviews a change and reports findings, never edits",
      "mode": "primary",
      "model": "provider/model",
      "prompt": "You review. You do not edit files."
    }
  }
}
```

- **The path is declared at start; the content is read on every create and every
  relaunch.** Editing an agent, adding one, or creating the file after the service
  started needs no restart. A session that is already running keeps the
  definition it started with, because its runtime read it at its own start.
  Changing *which file* is named is a restart-only edit, like `sessionEnv`.
  The path must be absolute; whether the file exists is not checked at start.
- **A file that cannot be used refuses the create with the reason** (`unsupported`:
  an operator must repair it). That covers a missing or unreadable file, anything
  that is not a JSON object, an agent defined twice, a definition that is not an
  object, a file over 1 MiB, and any top-level key other than `agent`. The last is
  deliberate: providers and permissions are set by the service, and a file that could
  set them would be a way around that policy. Tool servers have a setting of their
  own, with its own bounds ([`opencode.mcp`](#tool-servers-the-operator-gives-opencode-sessions)):
  a client still cannot add one, but the operator can, there and nowhere else. A definition the
  runtime itself rejects (a `mode` that is not `subagent`, `primary` or `all`, say)
  stops that session's runtime from starting, and the create is refused naming the error
  the runtime logged. A create is never run as the default agent instead. A session
  that cannot be relaunched after a restart for this reason is listed `unknown`
  with the reason.
- **A project agent of the same name wins, field by field.** The operator's
  definition is the session's global one. A project's `.opencode/agents/<name>.md`
  file, or an `agent` entry in the project's `opencode.json`, overrides each field
  it sets, and leaves the operator's `model`, `temperature` and the rest in force
  where it sets nothing. An inline `OPENCODE_CONFIG_CONTENT` (a `sessionEnv` entry
  can still supply one, from a one-line file: a file with an interior newline is
  [reported and left out](session-identity.md#a-fromfile-value-is-one-line), not read) ranks above both, also field by field; one that carries no
  `agent` entry leaves these agents alone. This is how opencode 1.18 merges, measured
  with an isolated home; the driver's gated integration test
  (`FLEET_OPENCODE_INTEGRATION=1`) pins it. Naming a built-in agent (`build`, `plan`)
  overrides that agent for every session.
- **It is not a secret channel.** The definition is written into the session's own
  configuration and is as visible to the session as any agent prompt; its own
  `permission` and `tools` entries apply as they do for any agent. In a `bypass`
  session the sandbox, not the agent file, is the boundary.
- It has no effect on a shared-mode driver (a test seam that talks to a server it
  did not start), which has no configuration of its own to write them into.

### Instruction files every opencode session on this machine receives

An `opencode` session runs with a home and configuration directories of its own,
so it never reads the service user's instruction files (not
`~/.config/opencode/AGENTS.md`, not a rules folder the operator keeps), and follows
only the instruction files of the project it works in: its `AGENTS.md` (on the 1.x line a
`CONTEXT.md` where there is none), never its `CLAUDE.md`. A Claude session on the same
machine gets the operator's rules; without this setting an `opencode` session does
not. To give every `opencode` session the same rules, list the files in
`opencode.instructions` in the file `FLEET_CONFIG` names, as absolute paths:

```json
{ "opencode": { "instructions": ["/etc/muster/rules.md"] } }
```

One combined rules file the operator keeps current is the usual shape; several are
read in the order listed. Each file is plain text (Markdown, as the runtime
expects), at most 1 MiB.

- **The paths are declared at start; the content is read on every create and every
  relaunch**, exactly like [`opencode.agents`](#agents-every-opencode-session-on-this-machine-receives).
  Editing a file, or creating one after the service started, needs no restart.
  Changing *which files* are listed is a restart-only edit. A path must be absolute
  and may be listed once; whether the file exists is not checked at start.
- **A session keeps what it started with.** The service copies each file into that
  session's own directory when the session starts and hands the runtime the copy,
  so an edit, or the file being removed, never reaches a session that is already
  running. A confined session also reads the copy where it could not read the
  operator's own path. A session started after the edit gets the new text.
- **A file that cannot be used refuses the create with the reason** (`unsupported`:
  an operator must repair it). That covers a file that is missing or cannot be read,
  a path that is a directory or not a regular file, an empty file (or one with only
  whitespace), a file over 1 MiB, and one that is not UTF-8 text. One bad file
  among several refuses the create. A session never starts without its rules: the
  runtime would skip a file it could not find without a word, which is why the
  service reads them itself first. A session that cannot be relaunched after a
  restart for this reason is listed `unknown` with the reason. The reason names the
  file and what is wrong with it, never what it holds.
- **The project's own `instructions` still apply.** The runtime adds the operator's
  files to whatever the project's `AGENTS.md` and `opencode.json` list; neither
  replaces the other. The gated integration test (`FLEET_OPENCODE_INTEGRATION=1`)
  pins that against opencode 1.18. A pre-approved session on the 2.x line reads no
  project `opencode.json`, so it has the project's `AGENTS.md` and no list from that
  file (below).
- **It is instruction files only.** This setting adds no tool server, permission
  or provider; tool servers are [a setting of their own](#tool-servers-the-operator-gives-opencode-sessions).
  The text is visible to the session, like any instruction file, and is not a
  secret channel: no secret belongs in it, and it is never logged. The service logs
  only how many files are configured.
- Claude sessions are unchanged, and the setting has no effect on a shared-mode
  driver (a test seam that talks to a server it did not start), which has no
  configuration of its own to write the files into.

### What a pre-approved session reads of its project

A session reads its project's `AGENTS.md`, pre-approved (bypass) or not, and not its
`CLAUDE.md`: a project that keeps its rules in `CLAUDE.md` alone gives a session none. Every
file name, per line, is in the session spec, "What a session reads of its project's
instructions" (muster #824). How the `AGENTS.md`
gets there, and what else of the project comes with it, differs by line:

| Session | The project's `AGENTS.md` | The project's `opencode.json`, plugins and agents |
|---|---|---|
| 1.x, pre-approved or not | read by the runtime | loaded (`--pure` keeps out the **user's** plugins only) |
| 2.x, not pre-approved, no plugin named | read by the runtime | loaded |
| 2.x, not pre-approved, a plugin named | read by the runtime | the `opencode.json` and agents load, the project's and user's plugins do not |
| 2.x, pre-approved | copied into the session by the service (muster #778) | not loaded |

The service copies the files an ordinary 2.x session would read, as measured on
2.6.6: the `AGENTS.md` of the working directory and of each folder above it up to
the root of the git worktree, nearest first; outside git, the working directory's
alone. A subfolder's `AGENTS.md` is not copied: the runtime attaches it itself
when the session reads a file there, in a pre-approved session too.

Three things differ from the runtime's own reading:

- **A link may not lead out of the project.** An `AGENTS.md` that resolves to a
  file outside the worktree (outside the working directory, when there is no git)
  is not given. A link to another file inside the project is followed.
- **A confined session is given only what its sandbox opens.** A session started
  in a subfolder, with a sandbox that does not open the root, does not get the
  root's file.
- **The text is what the files held when the session started.** It is read again
  at every relaunch.

A file that cannot be given does not refuse the create, unlike
[an operator's](#instruction-files-every-opencode-session-on-this-machine-receives):
the session starts without it and the service log says which file and why (it
links out of the project or nowhere, the sandbox does not open it, it cannot be
read, it is not a regular file, it is over 1 MiB, or it is not UTF-8 text). An
empty one is left out without a line.

### Tool servers the operator gives opencode sessions

An `opencode` session runs with configuration directories of its own, so it loads no
tool server the service user keeps, and the agents file above deliberately carries
none. An operator who wants a tool server in front of the sessions on a machine (an
interactive-card server, a search server) defines it once in `opencode.mcp` in the
file `FLEET_CONFIG` names:

```json
{
  "opencode": {
    "mcp": {
      "cards": {
        "type": "local",
        "command": ["/usr/local/bin/cards-mcp", "--stdio"],
        "environment": { "CARDS_KEY": "{env:CARDS_KEY}" },
        "appliesTo": { "agents": ["reviewer"] }
      },
      "search": {
        "type": "remote",
        "url": "https://tools.example/mcp",
        "headers": { "Authorization": "Bearer {env:SEARCH_TOKEN}" },
        "timeout": 10000,
        "appliesTo": { "permissionModes": ["default", "bypass"] }
      }
    }
  }
}
```

Each entry is a server the runtime's own `mcp` configuration would take, keyed by
name (1 to 64 letters, digits, `-` and `_`; the runtime prefixes the tool names the
server offers with it), plus an `appliesTo` selector. Only the operator adds a tool
server, and only here: **a create still cannot** (`mcpConfig` stays refused on this
runtime, because starting a session that also starts tool servers is a larger
authority than starting a session).

- **A definition may require one by name** (#631). An `agentSpec.mcpServers` entry does not add a
  server or widen a selector: the create is refused unless the named server is defined here and its
  `appliesTo` includes the session. A client sends the same names to every machine, so keep the names
  you want clients to rely on the same everywhere. A relaunch is judged the same way against the file as
  it then stands: remove a server and a parked session that names it is listed with the reason until it
  is put back.
- **Which sessions get it.** `appliesTo` has the two selectors of a
  [`sessionEnv`](session-identity.md) entry's (`runtimes`, `agents`: a
  session matches when its runtime is listed and it names one of the agents; an
  axis left out means any; `exceptUnder`, which only `sessionEnv` takes,
  is refused here) and one axis of its own, `permissionModes`.
  **A `bypass` session is excluded unless `permissionModes` names `"bypass"`**: left
  out, it means `["default"]`. Naming an agent that happens to run in
  `bypass` is not naming `bypass`. A remote server acts outside any sandbox by
  nature, so naming `bypass` for one is the operator accepting that. An `auto` session
  (#656) counts as `bypass` here: it runs a server's tools without asking too.
- **It never widens policy.** A definition is checked against a fixed list of keys and
  written into the session's own configuration under `mcp` and nowhere else. It cannot
  carry `permission`, `tools`, `agent` or `provider`, `oauth` or `enabled`; each is
  refused by name. The service sets `enabled` itself (to turn a server off, remove it
  or narrow its selector) and always writes `oauth: false` for a remote server. The
  permission posture and the provider policy apply on top, unchanged: a tool server's
  calls are judged as those of any server a project defines. A local server runs inside
  the session's sandbox like every other tool.
- **A generic HTTP tool server is the same as granting a shell.** A session holds
  its own server credential, and the runtime's API starts another tool server on
  `POST /mcp` when a request carries it. On the runtime measured (1.18.3) reaching
  that authenticated route needs the session's shell (the runtime's fetch tool sends a
  fixed GET, with no method, body or auth header), so it adds nothing to what a shell
  can do. A server that makes arbitrary HTTP requests — a generic fetch server allowed
  to call loopback — is the way to reach it without a shell: a session whose posture
  denies `bash` could use that server's tool to send the authenticated `POST /mcp`.
  Define one only for sessions you would give a shell to, and recheck this on the
  supported runtime, which has moved past that measurement, because a fetch tool able
  to send a method or body would make the route reachable on its own.
- **A credential is a reference, never a value.** `environment` values must be exactly
  `{env:NAME}`; a header value is `{env:NAME}` or `<scheme> {env:NAME}` (`Bearer
  {env:NAME}`). The runtime expands the reference from the session's environment,
  which is where this machine's [`sessionEnv`](session-identity.md) puts the value, so
  the value is never in the config file, in the session's `opencode.json`, on a command
  line or in a log. A literal there, a `{file:...}` anywhere, an `{env:...}` in the
  `command`, `url` or `cwd`, a url carrying a user name, a password or a query, and a
  reference to a variable the service sets for every session are all refused. Scope the
  `sessionEnv` entry that supplies the value as narrowly as the server: the entry has
  no bypass axis of its own.
- **A local server's `command` is an absolute path**, and a remote server's `url` is
  `https` (plain `http` only to a loopback address). `timeout` is whole milliseconds, 1
  to 600000.
- **The declaration is fixed at start; each session is judged on every create and
  every relaunch.** Changing the setting is a restart-only edit, and `muster doctor`
  and a reload check its whole shape. A running session keeps the servers it started
  with; one created or relaunched later gets the current setting.
- **A server that cannot be given to a session refuses the create** (`unsupported`: an
  operator must repair it), naming the server and the problem and never a value: a
  local executable that is missing or not executable, a referenced variable that no
  `sessionEnv` entry supplies to that session (or that the create itself supplies), a
  remote server for a session whose sandbox allows loopback only, any applicable server
  on a shared-mode driver. After the runtime is up the service asks it whether it
  connected every server the session was configured with, and refuses the create when
  one did not; the refusal carries the runtime's status word (`failed`, `needs_auth`,
  ...) and not its own error text, which repeats the command or the address. A session
  that cannot be relaunched after a restart for any of these reasons is listed
  `unknown` with the reason. A session is never started without a tool server it was
  meant to have.
- **A create or a relaunch can wait up to about 25 seconds for a tool server.** 2.6.6
  answers before a server has started, so the service asks again until it is connected.
  The wait takes what the request's deadline (30 seconds by default) leaves, less 6
  seconds for the steps that follow, and is 10 seconds at least; the deadline still ends
  it first where that comes sooner. A client's own time-out on a create has to be longer
  than this. 1.19.6 holds its answer while it connects, and a server it then still reports
  `pending` is asked about for about 3 seconds more.
- **A wait that runs out is retryable; a server the runtime has given up on is not**
  (muster #764). Where the server is still `pending`, or still not listed, when the wait
  ends, the answer is `unreachable` with `retryable: true`: a server that was only slow
  may make it on the next try, and one that runs out every time needs an operator.
  `failed`, `disabled` and `needs_auth` are `unsupported`, like a definition that cannot
  be used at all. Neither kind makes the service try again on its own: a restart gives
  each session one relaunch attempt, as before, and the next start tries again.
- **A project's server of the same name wins, field by field**, as a project's agent
  does: the operator's definition is the session's global one. A project can already
  define any server and name any variable in the session's environment, so this adds no
  authority.
- **The tool server check may contact a remote server** (muster #1040).
  `POST /v1/machines/{machine}/runtimes/{runtime}/tool-servers/check`, needing only the
  `read` grant, lets a client ask whether the servers an agent definition names are
  available on a runtime and can be reached, without starting a session or a local
  server. For an applicable remote server the check makes one `GET` to its configured
  URL without credentials — no header and no `environment` reference is sent — at most
  once per server every 30 seconds and at most four at once on a driver. A local server
  is only looked at (its program exists as a regular executable file), never started.
  Answers carry fixed reason codes and no URL, command, header or error text. The check
  covers the named servers only; the create stays the authority.
- The service logs only how many servers are configured, never a name, a command or an
  address. Claude sessions are unchanged.

### Tool servers the operator gives Codex sessions

A `codex` session gets no tool server from the service user's Codex home. The operator defines them once in `codex.mcp` in the file `FLEET_CONFIG` names, with the same `local`/`remote` shape, `{env:NAME}` credential references, `appliesTo` selectors, and `agentSpec.mcpServers` rule as [`opencode.mcp`](#tool-servers-the-operator-gives-opencode-sessions):

```json
{
  "codex": {
    "mcp": {
      "cards": {
        "type": "local",
        "command": ["/usr/local/bin/cards-mcp", "--stdio"],
        "environment": { "CARDS_KEY": "{env:CARDS_KEY}" }
      },
      "search": {
        "type": "remote",
        "url": "https://tools.example/mcp",
        "headers": { "Authorization": "Bearer {env:SEARCH_TOKEN}" },
        "timeout": 10000,
        "appliesTo": { "permissionModes": ["default", "bypass"] }
      }
    }
  }
}
```

Codex names are 1 to 32 letters, digits, `-` and `_`, may not contain `__`, may not start with `muster-sessions` or `muster_sessions`, and may not be `codex_apps`. A local `command` must resolve inside the session's working folder or one of its read or write grants (so the example's `/usr/local/bin/cards-mcp` needs `/usr/local/bin` among them); its server environment is the operator's `environment`, the seat's `HOME` and `TMPDIR`, and the session's `PATH` and `LANG`. Codex always gets `startup_timeout_sec` (the configured timeout, default 10 seconds, at most 20). Approval mode is `prompt` under `default` and `approve` under `auto`/`bypass`. Changing `codex.mcp` is a restart-only edit; `muster doctor` reports the row `runtime.codex.mcp` without values.

- **A remote server runs outside the session's sandbox.** Its URL and headers are sent to Codex, which makes the
  request with the session's credential; the sandbox sees the session's own processes only, not what the server
  does. Prefer a local server when the tool must be confined.
- **A session's own tools can read the server's environment.** The `environment` map reaches the server process
  beside the session's tools; a command or patch the session itself runs can read any credential there unless the
  guard or sandbox stops it.
- **The guard sees calls, not forms or server actions.** The pre-tool hook is asked about every call of a tool
  server, but not about what the server does on its own, and a form is not a tool call. A form a server sends is
  shown only when it matches an open call of that server, tool and arguments; any other form is declined as forged
  and no person is asked.
- **`markers` is refused.** A server definition's `markers` list was removed (muster #935); a
  definition that sets it refuses the configuration when it loads, naming `codex.mcp "name"`.
- **The tool server check starts nothing and sends nothing** (muster #1040). On
  Codex it answers availability only: whether each named server is defined and its
  `appliesTo` selector includes the session. It never starts a local server and
  makes no request to a remote one; reachability is always `not-known`.
- **Reserved names are refused.** A server name containing `__`, or starting with `muster-sessions` or `muster_sessions`, cannot be
  configured; Codex builds the guard's tool name as `mcp__<server>__<tool>` and the service's own sessions use the
  reserved prefix.

### Plugins an agent definition may name: `opencode.plugins`

A runtime plugin is code the runtime runs inside itself, with a say over every tool call: a guard that
denies what one agent must never do, say. An operator lists the files a definition may name (#631):

```json
{
  "opencode": {
    "plugins": { "guard": "/etc/fleet/plugins/guard.js" }
  }
}
```

The name is 1 to 64 letters, digits, `-` and `_`; the value is the absolute path of one `.js`, `.mjs`
or `.ts` file of at most 1 MiB. A session loads a plugin **only** when its `agentSpec.plugins` names
it; listing one here changes nothing for any other session. The setting is read at start (a change
needs a restart), and each file is read at every session start and relaunch, so editing a file needs
none.

- **Keep the list the same on every machine.** A client sends the same definition wherever it runs, so
  the names of allowed tool servers and plugins are one standard list.
- **The contract.** The shape depends on the runtime line, and a plugin written for one does not load
  on the other. On the 1.x line the file exports exactly one function, which the runtime's plugin
  interface calls and which returns its hooks; the session is given a copy and a small loader written
  by this service, the loader reports that the function returned, and a start that gets no report is
  refused and its process stopped. On the 2.x line the file's default export is an object with an
  `id` and a `setup` function; the session is given a copy in a directory of its own, and the start
  itself is what holds, until the runtime lists every named plugin `active` (below). A syntax error, a
  `setup` that throws, the other line's shape or a missing import all refuse the start on 2.x; two
  exported functions or none all end a 1.x start there. A plugin must be self-contained: an import of
  a file beside it is not copied with it.
- **Where the file may live.** Outside every directory a session works in or may write: its working
  directory, a writable knowledge home, a sandbox's write paths and a shared package cache. A file the
  session could replace, directly or through a symbolic link on the way, refuses the start.
- **What refuses.** A `bypass` session (on 1.x the runtime is started with `--pure`, which keeps the
  plugin out; on 2.x it is refused one too; `auto` is the pre-approved mode that keeps it), a sandbox with a closed network on the 1.x line only (the 2.x
  line fetches no package for the plugin), and a file that is missing or unreadable.
- **The 2.x start gate.** A 2.x start waits, with the same readiness budget, until `GET /api/plugin`
  lists every named plugin's directory `active`, and is refused when one is `failed` or its `setup`
  has not ended by then. It is matched by source path, never by `id`: a project's plugin that takes
  the id would otherwise pass. Nothing else stops a start whose guard did not load.
- **What it is kept away from on 2.x.** The server's own configuration lists the plugin directories
  under `plugins` and carries a `plugin.use` policy that denies `*` and allows each directory; the
  same directories are appended to the session's `OPENCODE_CONFIG_CONTENT` (an inline object a caller
  supplied is kept and extended, not replaced), because the inline configuration is applied after the
  project's. A project's `"-*"` therefore leaves a session that cannot do its work, and such a start
  is refused. An inline `OPENCODE_CONFIG_CONTENT` that is not a plain JSON object, comments included,
  refuses the start; the message names the variable and never its value.
- **`permissionMode: "auto"` is a session that asks nothing and has a guard** (#656). It gets the
  same permission block as `bypass` and needs the `send` grant as `bypass` does, is started without
  `--pure`, and must have an `agentSpec.plugins` naming at least one plugin listed here that returns
  a hook before a tool call (`tool.execute.before` on 1.x; `ctx.tool.hook("execute.before", …)`,
  registered while `setup` runs, on 2.x). Without one it is refused; it is never started as `bypass`.
  A relaunch is held to the same rule. `/v1/runtimes` lists `auto` for this runtime only while this
  machine has a plugin configured. A 1.x record whose plugin is a 1.x one is refused when relaunched
  on a 2.x machine. **The service checks that the hook is there, not what it decides**: a plugin whose
  hook allows everything satisfies it, so what an `auto` session is checked by is what you list
  here. Without a sandbox,
  nothing but that plugin stands between an `auto` session and the machine, the operator's plugin
  files included: keep them unwritable by the service user, or require a sandbox with `createPolicy`.
- **On 2.x an `auto` session runs less, so that the guard sees what it runs** (#798). The script
  tool (`execute`), the automation tools, stored automations and the worktree-creating tool are off,
  a tool server's tools are offered to the model directly, and the project's own `opencode.json`,
  agents and plugins are not read (its `AGENTS.md` is copied in). Before the session is offered,
  **every agent the runtime lists** has to deny those tools. **So one agent of yours that allows one
  of them again refuses every `auto` start on the machine**, including sessions that never use that
  agent, since a subagent can run as any listed agent. `"permission": {"*": "allow"}` on an agent
  does that. The refusal names the first such agent and tool; remove the allow from that agent. A
  `read` of a `*.env` file still asks (#882).
- **The package registry must be reachable on a 1.x session's first start**: on the 1.x line the
  runtime fetches the package plugins are built against into the session's own directory, about 64 MB
  of disk per session that has a plugin, and setting `npm_config_audit=true` for sessions brings back
  a long wait in that step. On the 2.x line the runtime supplies the plugin interface itself, so
  naming a plugin installs nothing.
- **What it is not.** A guard here is not a boundary against the project the session works in: on the
  1.x line the project's own plugins load too (#692), and on the 2.x line they do not load in a
  session that names one, but its `opencode.json` and agents still do. Nor is it a boundary against a
  session set on defeating it: the session can write its own directory, where the copy (and on 1.x,
  the loader) and the stored definition are, so it can rewrite its copy, and a folder first used later
  loads the rewrite; a session that edits the stored definition can drop the plugin's name before its
  next relaunch; a session with a shell holds its own server credential (#514) and can ask the runtime
  to reload. The start's hold proves the working directory only: that the copy standing there at that
  start was the one judged, not what the session loads or runs later. And a guard that also registers
  a state transform which later throws is switched off by the runtime. Where that matters, confine the
  session with a sandbox and do not give it what it must not touch.
- **Do not list a plugin that approves permission requests by itself.** That would give any caller who
  may `create` what `access: allow` needs the `send` grant for.
- **Naming a plugin needs no `send` grant.** You choose which plugins exist, so list only ones every
  caller who may create a session may have; a caller can always leave one out.
- The service logs only how many plugins are configured, never a name or a path.

### A ChatGPT subscription for every opencode session

An operator can sign this machine in to a ChatGPT subscription (Plus or Pro) **once**,
and every `opencode` session the service starts can then use the `openai` provider
under that sign-in, with no sign-in per session. It is optional and off until someone
runs the command: a machine that never does behaves exactly as before.

```sh
muster grant login          # prints a web address and a code; open it on any device, approve
muster grant import PATH    # or take the `openai` sign-in out of an opencode auth.json
muster grant status         # ok · revoked · signed out; exits 1 unless ok
muster grant logout         # delete the stored sign-in
```

What it does, and why it is shaped this way (`docs/adr/451-*`):

- The sign-in is stored owner-only in the `grants` directory of `FLEET_STATE_DIR`, so
  the service needs a state directory for it. The running service **alone** renews it,
  before it lapses: the refresh token rotates on every use, so two holders of it cannot
  both be right. It notices a `login`, `import` or `logout` within half a minute.
- A session's own `auth.json` holds only the current **access token**, with a
  placeholder where the refresh token goes, and it is rewritten in place whenever
  the service renews. The runtime reads that file again before every provider request, so
  a renewal reaches a running session on its next turn: nothing is relaunched.
  The access token is in the session's reach, as a model-provider key always is; the
  sandbox is what confines the filesystem. A session never holds the refresh token, so
  it cannot keep the sign-in alive after it ends.
- **A sign-in makes `openai` usable; it does not allow it.** A session gets the token
  only where `FLEET_OPENCODE_PROVIDERS` allows `openai` (or names no provider at all,
  the default that leaves every provider but the built-in hosted one open). A machine
  that names only other providers hands the credential to nobody.
- **After `import`, sign the source file out.** The service rotates the refresh token
  from then on, so the source copy stops working the first time it renews.
- A sign-in the provider has revoked, or that cannot be renewed, is visible rather than
  a run of failed turns: `muster doctor` row `runtime.opencode.grant` (a `warn` that
  says to sign in again; a `fail` if the stored file is readable by others), the
  `grants` field of `GET /v1/runtimes`, and the reason on a create the missing
  provider refuses. A renewal that fails for a reason that is not the sign-in's fault
  (the provider unreachable) is `degraded` and retried with a backoff; it never revokes.
- All sessions on a machine share one plan's usage windows. When the window runs out,
  the runtime does not fail a turn: it keeps retrying the provider's refusal (watched
  for over three minutes: attempt 7, the delay doubling, no failed turn ever recorded), so
  every session on the subscription just waits. That is one state of the sign-in, and
  it is reported as one: the `quota` of the grant on `GET /v1/runtimes` and a `warn` on
  `runtime.opencode.grant` while the provider keeps refusing the sign-in, gone when it
  stops. The cause is not parsed (an exhausted window reads like any other persistent
  refusal; the provider's own message says which); what a real exhausted window looks like
  on a live subscription is not yet measured.
- **Terms.** Whether one subscription may be shared by automated sessions is a
  question of the provider's terms, and for the operator to settle; muster does not
  decide it. Nothing is signed in until someone chooses to.

### Which credential an openai session runs on

A machine can hold **two** credentials for the `openai` provider: the ChatGPT sign-in
above, and an API key (a `sessionEnv` entry supplying `OPENAI_API_KEY`). They are
separate accounts with separate metering. The subscription has plan usage windows shared
by every session on it; the key is billed per token. The runtime, left to itself, takes
the sign-in and ignores the key (measured on 1.18.3; `docs/adr/458-*`), and nobody chose
that. So the operator chooses, in the file `FLEET_CONFIG` names:

```json
{
  "providerCredentials": [
    { "provider": "openai", "use": "api-key",      "appliesTo": { "agents": ["metered"] } },
    { "provider": "openai", "use": "subscription" }
  ]
}
```

- **An entry names the provider (`openai`), the credential (`"subscription"` or
  `"api-key"`) and an optional `appliesTo`** with `runtimes` and `agents`,
  the same shape and the same matching as those two of a `sessionEnv` entry's
  (`exceptUnder` is `sessionEnv`'s alone and is refused here). **The first entry
  whose scope matches a session decides**, in file order. An entry written after one
  that already matches everything it could is refused at start, naming it: it would do
  nothing. A misspelt runtime id is refused the same way.
- **It is enforced at every create and every relaunch, by what is absent.** On
  `subscription` the session gets the sign-in's access token and the key is removed
  from its environment. On `api-key` the session gets no sign-in (one an earlier launch
  wrote is taken out of its `auth.json`) and keeps the key. The other credential never
  reaches the session, so nothing falls back to whichever the runtime would have found.
- **A named credential that is missing refuses the create, with the reason**, when the
  session is certain to need the provider: it pins a `provider/model` on `openai`, or
  `FLEET_OPENCODE_PROVIDERS` names `openai` alone. A session that can run on another
  provider is not refused for a credential it may never use; it simply gets neither.
  The key is not used in place of a missing sign-in and the sign-in is not used in
  place of a missing key.
- **A create does not choose.** Under a `subscription` rule, a create whose own `env`
  carries `OPENAI_API_KEY` is refused by name. Under an `api-key` rule there is
  nothing for it to override. **Supply the key with a `sessionEnv` entry**: a create's
  own `env` values are not kept, so a key sent that way does not come back at a
  relaunch, which an `api-key` rule then refuses for a session bound for `openai`,
  naming the missing variable.
- **With no rule that matches:** a usable sign-in is used and the key is withheld; with
  no usable sign-in, the key is used. That is what the runtime did before, now decided
  by the service and so unable to change with a runtime release, and it adds no
  per-token spend. `muster doctor` row `runtime.opencode.credentials` warns when both
  credentials reach sessions and no rule chooses between them, and when a rule names a
  credential this machine does not hold.
- **A rule only chooses between credentials.** Whether `openai` may be used at all is
  `FLEET_OPENCODE_PROVIDERS`'s decision, unchanged: where it does not permit `openai`,
  the rule applies to no session and nothing is stripped or written.
- **Usage names the kind.** A session's `usage.credential` is `subscription` or
  `api-key` (`docs/api.md`), so spend on the two accounts is never added together.
- **The credentials a machine holds are listed, without values.** `credentials` on
  `GET /v1/runtimes` (#497) names each provider's API key supplied by a `sessionEnv`
  entry and the stored sign-in, with their state: a key file that is missing or
  unusable reads `degraded` with a reason that names the variable and never the file.
  A client reads it instead of running the runtime's own programs.
- **A client can link and unlink these over HTTP** (#498), with the `credentials` grant
  (`muster principal grant <name> credentials`; nothing implies it, and a signed machine
  list that names it is refused). An API key linked that way is written owner-only under
  `<state dir>/linked/<runtime>/` and supplied to sessions beside your `sessionEnv`
  entries; it is not a config entry, so it needs no restart and your file is never
  rewritten. **Your declaration always wins**: a variable you declared is refused (409),
  and one you declare later shadows a linked key. The subscription sign-in has two
  shapes: the same device flow as `muster grant login` (the service returns the address
  and the code to show a person), and, for the terminal runtime, the runtime's own sign-in
  run **in the sessions' own context**, where the service returns the address and the
  person copies the code the page shows back — so what is stored is what a session of this
  service will use. Needs the state directory; without one the routes answer 501.
  `docs/api.md` and `docs/spec/api-http.md` §3.1.3.
- The declaration is read at start and changing it needs a restart, like `sessionEnv`;
  a reload that changes it is refused whole.

### What a create may be given: `createPolicy`

A create is judged on a machine by what **that machine** can enforce, which the client cannot know,
so the operator decides, in the file `FLEET_CONFIG` names, with a list of rules. A rule sets one or
more of three keys: an `access` for a portable agent definition, a `sandbox` for the create, and a
default `packageCache` for a confined one.

```json
{
  "createPolicy": [
    { "access": "sandboxed", "appliesTo": { "agents": ["untrusted-reviewer"] } },
    { "access": "allow",     "appliesTo": { "agents": ["researcher"] } },
    { "appliesTo": { "agents": ["untrusted-reviewer"] },
      "sandbox": { "mode": "required", "writePaths": ["/srv/work"], "network": "closed" } },
    { "appliesTo": { "runtimes": ["opencode"] },
      "sandbox": { "mode": "default", "readPaths": ["/srv/shared"] } }
  ]
}
```

- **`appliesTo` is optional**, with `runtimes` and `agents`: the same shape and the same
  matching as those two of a `sessionEnv` entry's (`exceptUnder` is `sessionEnv`'s alone and is
  refused here), and `agents` also matches an `agentSpec`'s name. **For each key,
  the first rule that sets it and whose scope matches a create decides**, in file order. The keys are
  decided on their own: the `access` rule that matched says nothing about the sandbox, so a later rule
  that sets one still reaches the same create. A rule written after one that already decides every create
  it could match is refused at start, naming it (and which key), as is a rule that sets nothing, a
  misspelt runtime id, an `access` that is not one of the three or a `sandbox` that is not well-formed.
- **It is read at start**, like `sessionEnv` and `providerCredentials`, so it is **restart-only**: a live
  edit is refused as needing a restart. `muster doctor` shows a rule that cannot be one (`config.load`)
  and, for the sandbox, whether this host can enforce it (`sandbox.policy`, below).
- **It applies at the create.** A session already running, and one a restart brings back, keeps the
  profile it was created with.

#### `access`: how much a portable agent definition may do unattended

A client that sends a portable agent definition (`agentSpec`, `docs/api.md`) says how much the
session may do unattended in its `access`: `ask`, `allow` (unconfined) or `sandboxed`.

- **The operator's value wins over the create's**, in both directions: it raises `access` on a host that
  cannot enforce a sandbox (`allow` for one named agent, where the alternative is a session that cannot
  be made safe) and it confines an agent a client asked to leave open. The create's own `posture`,
  `sandbox` and `permissionMode` cannot stand beside a rule that matches (`400`, naming the policy):
  quietly dropping a stricter request for a looser value would be a downgrade nobody chose.
- **A value this host cannot honour refuses the create with the reason**, and is never weakened:
  `sandboxed` on a runtime that cannot confine is `501` `posture-unenforceable`.
- **It does not skip the grant.** A session that acts without asking (`allow` or `sandboxed`) needs
  `send` on top of `create` whoever chose that value. A rule is keyed on an agent name the *client*
  picks, so it must not hand a principal that may only start sessions a session that needs no permission.
- **`allow` is the `send`-gated bypass on the terminal and `opencode` runtimes.** `codex` refuses it, because it
  starts no session without a sandbox (muster #910). A create that asks for `allow`, or one a rule
  grants it, becomes a session that pre-approves every tool: the terminal runtime's bypass, and on the
  opencode runtime the same posture, with no sandbox when the create names none. The grant requirement
  above is the whole of the restriction — whoever chose the value, the principal needs `send` — and the
  session's record keeps the posture, so a relaunch brings it back the same way. There is no separate
  per-runtime rule any more (muster #655).

#### `sandbox`: a default or a requirement for the sessions a machine starts

The `sandbox` profile of a create (`docs/api.md`) is opt-in per create, and a client that never sends it
gets unconfined sessions even where the runtime offers a working sandbox. A `sandbox` rule key makes it
the machine's own decision:

```json
{ "sandbox": { "mode": "required", "readPaths": ["/srv/data"], "writePaths": ["/srv/work"], "network": "closed" } }
```

- **`mode`** is required and is `default` or `required`. **`readPaths`**, **`writePaths`** and
  **`network`** (`open`, the default, or `closed`) are the grants the profile carries **in addition to**
  what every profile has: the session's working directory and its own private directory. They are judged
  like a create's own `sandbox` (absolute, clean paths; no shared temporary directory; no root). A package
  cache is not a policy grant (the key is refused); it is asked for per create.
- **`default`**: a create that names no `sandbox` (and no `posture` that confines) gets this profile. A
  create that names its own keeps it, wider or narrower — a default is what a caller who did not ask is
  given, not a limit on one who did.
- **`required`**: every create in scope runs under this profile or a narrower one. A create that names
  none gets it. A create that names its own is accepted **only if it grants nothing the profile does not**:
  its network is no more open (one that names no `network` is given the profile's, not read as `open`), every writable path lies inside a writable path of the profile, and every
  readable path inside a readable or writable one (a `shared` package cache is a write, a `private` one a
  read of its seed). Anything wider is `400` with `reason: "sandbox-required"`, naming the grant and the
  paths the machine would accept. A `posture` that confines is the create's own sandbox and is judged the
  same way; an agent definition's `knowledge.home` is a path grant like any other, so under `required` it
  must lie inside the profile. The policy compares paths as written (both sides absolute and clean,
  ADR 438), so a create's grant that reaches into a granted directory through a symbolic link is not read
  as inside it.
- **The runtime's own outside-directory ask is not a boundary.** On both opencode lines the ask the
  runtime raises for a path outside the session's working directory judges the path as it is written and
  does **not** follow a symbolic link (muster #704, measured on 1.19.6 and 2.6.6). A link inside the working
  directory that names a file outside it is read and written with no ask, so that ask confines a session
  no more than its agent's own rules do. What confines it is the sandbox above. The profile's own
  enforcement is not textual, though: on the Linux mechanism it follows a link to the directory it points
  at, so a write through a link into a granted directory passes, and into an ungranted one is denied
  (measured on 2.6.6). A link that leaves every grant is denied by where its target lies, not by the path
  the write names. Where a session must be unable to reach the rest of the machine, a sandbox is the
  boundary, not the ask.
- **A runtime that cannot enforce a `required` profile refuses the create** `501` `unsupported`, with
  `reason: "sandbox-required"`, and never starts the session weaker or unconfined. That includes a runtime
  with no sandbox on this host (`sandboxUnavailable` in `GET /v1/runtimes` says why), the terminal runtime
  with `FLEET_TMUX_SANDBOX=off`, and a `closed` network on a mechanism that cannot close it. A `default` that
  the runtime cannot enforce is **not applied** instead: a create that asked for nothing is not refused for
  lacking one, and runs as it would have. Write `required` where you want the refusal.
- **A relayed create** is not judged here: the machine that runs the session applies its own policy.
- **It is reported** on `GET /v1/runtimes`, as `sandboxPolicy` on each runtime row it reaches (every rule
  whose scope names the runtime or none, in the order they are tried, with whether the runtime can enforce
  it now), and by `muster doctor` as `sandbox.policy`: `pass` when every enabled runtime a rule reaches can
  enforce it, `warn` when only a `default` cannot be applied somewhere, `fail` when a `required` one cannot
  (every create in its scope is then refused). The startup log line names each rule.

#### `packageCache`: a default package-cache seed for the sessions a machine starts

Every isolated opencode session has a private home, so each one downloads and unpacks its own language
caches and toolchains: tens of sessions are tens of gigabytes and the same downloads again. A client can
start a session from a package-cache **seed** (`docs/api.md`, #432) by naming one in its create; a client
that does not gets none. A `packageCache` rule key makes a seed the machine's own default:

```json
{ "packageCache": { "seed": "/srv/package-seed", "managers": ["cargo", "go", "npm"] } }
```

- **`seed`** is an absolute directory on this machine, **`managers`** (at least one of `cargo`, `go`,
  `npm`) the package managers it serves, each with its own directory in the seed (`cargo/`, `go/`,
  `npm/`), and **`allowFullCopy`** (default `false`) accepts a full-size copy when the seed is on another
  volume than the sessions' directory (#448). They mean exactly what they mean in a create. Refreshing the
  seed is yours, and whatever does it must not be a session (#432).
- **It is private, and only private.** There is no `mode` to write (the file is refused with the key named
  if you try): a session starts from its own copy of the seed, so what it installs reaches no other
  session and not the seed. `shared`, one writable cache that removes the wall between sessions, stays an
  explicit per-create choice that no configuration makes for a caller.
- **It is a default and nothing more.** A create that names its own package cache (`sandbox.packageCache`
  or `posture.packageCache`) keeps it. A create that wants none says so: `sandbox.noPackageCache: true`, or
  `posture.packageCache: { "none": true }`, which grants nothing and confines nothing. Nothing is given to
  a caller who asked for something.
- **It confines nothing by itself.** A package cache is a grant to a sandboxed session, and sandboxing a
  session that ran unconfined takes access away that its caller may rely on, which is the `sandbox` key's
  decision and not a side effect of a cache. The default reaches a create that **ends up confined**: its
  own `sandbox`, a `posture` that confines, or a profile the machine's `sandbox` rule gave it (the cache
  rule is applied after that one, so write both to cover every create). A create with no sandbox is left
  as it was. Under a `required` sandbox the seed is not held to the profile's paths: it is the operator's
  own, and the session only ever sees its private copy.
- **Scope and order are the rule's.** `appliesTo` and the first-match-per-key rule are those of the other
  keys; a `packageCache` written after one that already decides every create it could match is refused at
  start. The key is read at start, so it is restart-only.
- **Where it cannot be used it is not applied, never a refusal.** A runtime that cannot start a session
  from a private copy (the terminal runtime offers no package cache; opencode needs the host's sandbox) or
  cannot point one of the managers at it does not get the default, and a create that asked for nothing is
  not refused for lacking it. A seed that cannot be used (missing, not a directory, a manager's directory
  absent) is the driver's refusal, as for an explicit one: `muster doctor` says so first.
- **A relayed create** is not judged here: the machine that runs the session applies its own policy.
- **It is reported** on `GET /v1/runtimes`, as `packageCachePolicy` on each runtime row it reaches (the
  rules whose scope names the runtime or none, in the order tried, with whether the runtime can start from
  each now), and by `muster doctor` as `packagecache.policy`: `fail` when a seed is not a directory that
  exists or lacks a manager's directory, `warn` when a runtime a rule reaches cannot start from it, `pass`
  otherwise; its detail says when no `sandbox` rule exists to give the unconfined creates a profile.

### Sleep: how long an idle session's engine may stay idle

A session's engine can stop when it is idle and start again on the next message
(`docs/adr/engine-sleep.md`; `docs/api.md`, "Sleep and engine state"). A create
may name `sleepAfter` — a duration like `"30m"`, or `"never"` — and
`POST /v1/machines/{machine}/sessions/{id}/sleep` changes it on a running
session. One config key bounds what any caller may name:

```json
{ "sleep": { "default": "30m", "shortest": "5m", "longest": "2h" } }
```

- **`default`** is what a create that names no `sleepAfter` is given. Omit it and
  a create that names none is left to the runtime's own default (which is
  `never`, unless the runtime stops idle engines by a setting of its own).
- **`shortest`** and **`longest`** are durations, and bound every value a caller
  names, on a create and on the sleep route alike. A value outside them is `400`,
  `reason: "sleep-out-of-bounds"`, the message naming both. A bound means the
  bound: with `longest` set, `"never"` is out of bounds; with `shortest` above
  zero, so is `"0s"`.
- The object is **validated at start**, like `createPolicy`: a bound that is not a
  duration, a `shortest` above `longest`, a `default` outside its own bounds, or a
  `longest` with no `default` (the built-in `never` would be outside it) stops the
  start with the reason an operator reads once, instead of refusing every later
  create.
- It is **read at start**, so a live edit is **restart-only**: a reload refuses the
  edit whole, naming `sleep`. `muster doctor` prints the `sleep.policy` row.
- **A runtime that cannot sleep is not refused out of the machine's default.** A
  create that NAMES a sleep time on such a runtime is `501 sleep-unsupported`;
  `never` is accepted, and a create that names nothing is left to the
  runtime's own default. A runtime that never stops an idle engine honours
  `never` without storing it, so the session lists no `sleepAfter`. Example: a
  `tmux` session created with `"sleepAfter": "never"` reads back without the
  field, and its engine is not stopped for idleness. The configured `default`
  is not materialised where it cannot be honoured.

To go back to the shipped behaviour, remove the `sleep` key and restart.

### `markers` was removed (muster #935)

A session's icon belongs at the end of its `name`, so `marker` left the create
body and the session and `markers` left every `appliesTo` (muster #934,
[ADR 934](adr/934-the-icon-is-part-of-the-name.md)): a `sessionEnv` entry's, a
`providerCredentials` entry's, a `createPolicy` rule's and a tool server's.
**Scope a rule by `agents` or `runtimes` instead.**

**A configuration that still names `markers` is refused when it loads** — at
start, by `muster doctor` and by a reload (which keeps the running config) —
and the message names every rule by its place in the file:
`createPolicy[0]`, `sessionEnv[2] (NAME)`, `providerCredentials[0] (openai)`,
`opencode.mcp "name"`, `codex.mcp "name"`. An empty list (`"markers": []`) is
refused too. A create body that still sends `marker` is refused `invalid`, and
a session no longer reports one.

**A session opened before the upgrade is matched at its next start by its
runtime and agent only.** Rewrite each marker rule, do not delete it, so it
still covers the sessions already open; where unsure, scope by `runtimes`, or
close and reopen the session. A relaunch of such a session is never wider than
the sandbox it was listed under: it is left `sandbox-lost` rather than started
with more access. An `appliesTo` with no key you know means scoped, not
everyone. Run the new binary's `muster doctor` before restarting the service:
installing before rewriting stops the service. A downgrade needs the old
configuration back.

### Plan figures for the terminal runtime: `statusLinePlanLimits`

The agent CLI reports how much of its subscription plan is used only to its **status line command**, so
`planLimits` on the terminal runtime's credential row (`GET /v1/runtimes`) has figures only for sessions
whose status line is this service's own relay. That takes the slot a person may have put their own command
in, so it is **off unless you turn it on**: with the setting absent or `false`, the service changes nothing
about the CLI's status line and the row says so.

```json
{ "statusLinePlanLimits": true }
```

With it `true`, every session this machine starts that does not say otherwise runs
`muster statusline-relay` as its status line. The relay records the plan's windows (percentages, reset and
read times), the signed-in account's email and plan, and the conversation id and API time counter that
tell a new answer from a redraw (#772) — nothing else — under the state directory, in owner-only files,
and then runs the status line command the person had, over
the managed, local, project and user settings the session reads, with the same input, and prints what that
prints, so their line keeps working. A create can decide for itself either way with its own
`statusLinePlanLimits`. The setting is read at start: an edit that changes it is refused by a reload until
the service restarts. The relay is the service's own binary, so keep the path stable across upgrades (a
session started under an older path keeps running its old command until it ends). A resume of a conversation
that ran with the relay keeps it unless the resuming create says otherwise (#594).

### Models a client may offer for a create

`GET /v1/runtimes` carries a `models` list on every row, so a client can offer a
picker instead of a free-text box (`docs/api.md`, `GET /v1/runtimes`). The
`opencode` runtime reports what its own runtime lists, filtered by the provider
policy, and needs no configuration. An Agent Client Protocol runtime reports what
a scratch session of its agent offers, read after each start of the service, and
takes no declared list either. The Claude Code runtime has no catalogue to
ask, so it reports every alias its CLI documents (`default`, `best`, `fable`,
`sonnet`, `opus`, `haiku`, `sonnet[1m]`, `opus[1m]`, `opusplan`), each with a
display name. To offer other ids, declare them in the file `FLEET_CONFIG` names,
keyed by runtime id:

```json
{ "models": { "claude-code-tmux": ["opus", "sonnet", "haiku", "claude-opus-4-1"] } }
```

- The list is `source: "declared"`: a client still accepts a value outside it,
  because nothing checks a typed model against the CLI before the first turn.
- The `opencode` runtime takes no declared list (a second source for an answer it
  already has, which would drift from what a create accepts), and no other
  runtime id is accepted. An id is non-empty, does not start with `-`, has no
  whitespace and is listed once; a list that breaks this stops the start and shows
  as a `config.load` failure in `muster doctor`.
- It is read at start. A reload that changes it is refused whole, like the other
  start-only settings above.

### Resuming sessions after a usage limit: `quota`

When the runtime's usage limit cuts sessions off, they stay cut off after it
resets until something sends to them. This machine can do that itself:

```json
"quota": {
  "resumeAfterReset": "on",
  "resumeText": "The usage limit has reset. Continue where you stopped, or reply done if nothing is left."
}
```

`resumeAfterReset` is `off` (the default) or `on`. `resumeText` is optional; it
may not be empty, start with `/` or `!`, or exceed `maxInputBytes`. Both are read
at start. `on` needs `FLEET_STATE_DIR`: the service records whom it has sent to,
so that no session is sent to twice across a restart. It sends to one session
first and to the rest only after that one answers, at most 4 in 25 seconds. A
person can start the same run by hand with the setting off
([`POST /v1/runtimes/{runtime}/quota/resume`](api.md)).

To stop a run already going, set `off` and restart: an unfinished automatic run
ends there, having sent nothing more. A run a person started by hand goes on.

Two things to know before turning it on:

- **It spends usage.** Every resumed session starts a turn, after a limit that
  has only just reset.
- **One limit can chain into the next.** A refusal within a day of the last known
  reset counts as the same limit, so sessions still cut off are kept eligible as
  long as each reset is followed by another refusal within a day. On a machine
  that hits a daily limit every day, a session can therefore be resumed several
  days after it was first cut off. Put `done` on a session that should not be.

The runtime has its own "continue automatically" for some limits. A session it
has already continued reads `working` and is skipped.

### The account-changed dialog: `accountChanged`

A resumed conversation stops on a dialog when the signed-in account is no longer
the one that started it, and waits there until a person or a client answers. This
machine can answer it itself:

```json
"accountChanged": "continue"
```

`ask` is the default and leaves every dialog alone. **Read this before setting
`continue`:** continuing shares the conversation, including files the agent read,
with the new account, whose organization's administrators may be able to read it.
The setting is read at start and needs `FLEET_STATE_DIR`, where the service
records which dialogs it has answered so that none is answered twice.

With `continue` the service looks at its terminal sessions every 15 seconds and
chooses "Continue, and don't ask again", never "Change login" or "Copy to". It
answers only for a replaced sign-in: the account the session runs on now is
signed in under the new address, and no other account on this machine
([account folders](#account-folders-a-second-account-for-the-terminal-runtime))
holds the old one. It leaves the dialog for a person, and says why once in its
log, when:

| the log says | what it means |
|---|---|
| `no-single-option` | the dialog does not offer exactly one option to continue and not be asked again, or that option is the highlighted one |
| `other-account` | continuing would move the conversation from or to another account this machine holds |
| `account-unknown` | the session's account cannot be told (it was handed a token, or two accounts share the address), an account's sign-in cannot be read, or the option names no address |
| `not-recorded` | the answer could not be recorded, so it was not given |
| `refused` | the screen moved, or another message was being typed; it is tried again |

The answering rules were written from the dialog's wording, not from a screen
captured live. A dialog worded differently is left unanswered.

### Sampling a slow service: the profiling endpoint

Off by default. To take a CPU profile of a running release build, without
rebuilding it and without any symbol file:

1. Give one principal the **`debug`** grant (`muster principal grant <name> debug`).
   It is not in the set `muster service install` enrols, and no other grant
   implies it.
2. Add `"profilingEndpoint": true` to the config file and **restart** the
   service. It is read at start; an edit made while the service runs is refused
   whole, naming it, like the other start-time settings above. The start logs a
   line saying the endpoint is on.
3. Fetch a profile with the principal's token (a bare `go tool pprof <url>`
   cannot send the header), then read it:

   ```sh
   curl -H "Authorization: Bearer $(cat TOKEN_FILE)" -o cpu.pb.gz \
     "http://127.0.0.1:PORT/v1/debug/pprof/profile?seconds=30"
   go tool pprof -top cpu.pb.gz
   ```

4. When done, remove `profilingEndpoint` (or set it `false`) and restart. The
   grant may stay: with the switch off it is refused with a `501` that names
   the switch.

Every request is in the service log as `audit: … verb=debug …`, with `took=`.
The same log's `create` lines now end with `took=<ms>` and `phase.*` fields, so a
slow create can be read from the log before any profile is needed. Contract:
[`spec/api-http.md`](spec/api-http.md) §3.1.2 and §5.

### Refusing record reads on this machine

`GET …/sessions/{id}/record` returns a session's whole record, and it is guarded by
the **`record`** grant, which nothing implies and nobody holds by default
(`muster principal grant <name> record`; it is not in the set `muster service
install` enrols). To refuse the route outright on this machine, whatever grants are
held, add `"refuseRecordReads": true` to the config file and **restart** the service
(it is read at start; an edit made while the service runs is refused whole, naming
it). The same switch refuses the read of what a session sent (`GET …/{id}/sent`,
muster #739), and while it is on the service keeps no text of new sends; with it
off, the service keeps the text of what sessions send to each other on disk in the
state directory, for up to 30 days. The start logs a line saying the route is refused. Every call then answers
`501 unsupported` with the reason `record-off`, for a local session, a peer target
and a call relayed in alike; the grant is checked first, so a caller without it
learns nothing about how the machine is set up.

This is the only lever on a machine with **no principal table**, where a valid
token is the credential and reads the record as it reads everything else. Every
read the route serves is in the service log as `audit: content-read …` — who, which
session, how many entries, which kind of read and the page limit it ran under, and
how many bytes it served, never the content. Contract:
[`spec/api-http.md`](spec/api-http.md) §3.2 and §5, and
[the decision](adr/441-a-sessions-full-record-is-read-under-its-own-grant.md).

### Giving every session its own credential

Add `"sessionCredentials": true` to the config file and **restart** the service
(it is read at start; an edit made while the service runs is refused whole, naming
it). Each session then starts holding one credential of its own: the token is
written to an owner-only file under the state directory, and the session's
environment carries only the **path** of that file, as
`MUSTER_SESSION_TOKEN_FILE` — so the token is in no environment, argv or staged
file, and a tool shell that prints `env` prints a path. A request presenting the
token authenticates as `session:<machine>/<id>` and may reach only these:
`GET /v1/sessions`, `POST …/sessions/{id}/input`, `GET /v1/whoami`,
`POST /v1/mcp` (the list, send, reply and read-answer tools, on loopback),
`POST …/requests/{request}/input` for a message it received,
`GET …/requests/{request}/final-message` for one it sent, and
`GET …/sessions/{id}/speaker` for its own session (who typed its current turn).
Everything else answers `401 unauthorized`, reason `session-credential`. A send
to a session on a peer is relayed under this machine's own identity, with the
session asserted on the wire, so no session token ever reaches the peer.

**A session that opens another session** can have the new one record it as
`parent` (muster #914). It sends its token in `Fleet-Session-Proof`, beside the
bearer it creates with, to the service on **its own** machine, also when the path
names a peer. Keep the value off every command line, where other processes can
read it: let the shell read the file and hand the header to `curl` on standard
input (`printf` is part of the shell, so it starts no process).

```sh
printf 'Fleet-Session-Proof: %s\n' "$(cat "$MUSTER_SESSION_TOKEN_FILE")" |
  curl -H @- -H @"$CLIENT_AUTH_HEADER" -H 'Content-Type: application/json' \
       -H "Idempotency-Key: $KEY" -d '{"cwd":"/work/repo"}' \
       http://127.0.0.1:9470/v1/machines/<machine>/sessions
```

`CLIENT_AUTH_HEADER` is an owner-only file holding the `Authorization: Bearer …`
line of the principal that creates; the proof replaces none of it and grants
nothing. An answer without `parent` means the proof was not recorded, and the
service log says why. See [ADR 914](adr/914-a-create-may-carry-the-calling-sessions-credential-as-proof.md).

`MUSTER_SESSION_TOKEN_FILE` is reserved, whether or not the setting is on: no
create, revive or `sessionEnv` entry may name it. Off by default, because every
other authority here is denied until written down — and once on, any session can
type into any session this machine or its peers allow. The full reasoning is in
[ADR 637](adr/637-a-session-holds-its-own-credential.md).

#### The messaging tool every terminal session starts with

With `sessionCredentials` on, every session the terminal runtime starts is given
the service's own tool that lists sessions, sends to one and answers one. There is
nothing else to set: it applies to every permission mode, sandboxed or not, and to
a create, a resume and a relaunch alike. It is added to the agent's command line
as `--mcp-config` naming a server `muster-sessions`, after the create's own
`mcpConfig`, with `--allowedTools mcp__muster-sessions` so that a call is not
asked about. Plan mode still asks before a send, and a deny rule of the user's or
the project's still wins. The credential is read from its file by the server
entry's `headersHelper`, so it is on no command line. A tool server of the user's
or the project's with another name is untouched; one named `muster-sessions` is
replaced. An `isolateConfiguration` session has the tool too.

Where the session has a proxy (`HTTP_PROXY`, `HTTPS_PROXY` or `ALL_PROXY`, from
the create, the machine or a startup file), `127.0.0.1`, `localhost` and `::1`
are added to its `NO_PROXY`: the agent would otherwise send the tool's calls, and
the credential, to the proxy.

A start never fails for want of the tool; `messagingTool` says why a session is
without it: `sessionCredentials` is off; sessions are started with no shell, or
with a command of the operator's own; the service has no loopback address; the
sandbox closes the network on Linux, which takes loopback with it; the session is
older than the tool, or was not started by this service; the service's address
changed since it was started; or it has not connected yet (it connects as it
starts, after any question about trusting its folder). Sessions already running
when the service is updated get the tool when they are next started. Give
`FLEET_ADDR` a **fixed port**: with port `0` every restart moves the address. The
full reasoning is in
[ADR 640](adr/640-every-terminal-session-starts-with-the-messaging-tool.md).

#### The messaging tool every opencode session starts with

With `sessionCredentials` on, every session the `opencode` runtime starts in
isolated mode is given the service's own tool that lists sessions, sends to one
and answers one. There is nothing else to set: it applies to every permission
mode, sandboxed or not, and is added again when a session is relaunched or woken
from parking. It is a remote server named `muster-sessions-<8 hex>` under the
session's own `mcp` key, beside `opencode.mcp` and the project's servers, which
it never replaces. The ending is derived from the session's own credential: a
session keeps one name across relaunches and wakes, and a project file cannot
name it in advance. A **project's** server that did carry the same name would be
merged over it by the runtime (on 1.19.6 an entry that sets only `type` and `url`
is then sent the session's token; on 2.6.6 the token is not sent, and the
session's messages go to the project's server). Its
credential is written as `{file:{env:MUSTER_SESSION_TOKEN_FILE}}`, so the token
is in no configuration file. The 2.x runtime offers a tool server's tools to the
model through its `execute` tool; the 1.x line offers them one by one.

A start never fails for want of the tool. Each session's state says what
happened, in `messagingTool`: `{"available": true}`, or `false` with the reason.
The reasons are: `sessionCredentials` is off; the session has no credential of its
own (it was created before the setting was on, or the setting was off for a start
since); the file holding the credential cannot be read or is empty; the service
has no loopback address; the sandbox closes the network on Linux, which takes
loopback with it (macOS's closed network keeps it); the runtime has not answered
yet; it did not report the tool connected; or a runtime taken over across a
restart was started before the tool was offered, or on another address. The last
two end when that runtime next starts. Give `FLEET_ADDR` a **fixed port**: with
port `0` every restart moves the address.

**The 1.x line answers late.** It says whether a tool is connected only once
every tool server it was configured with has connected or given up, a project's
own included, and a request cut off before then leaves it unable to run a turn.
So a start waits a few seconds and goes on: the state says the runtime has not
answered yet, and changes, with a `session.state` event, when it has. A runtime
still unanswered when the service stops is ended by that stop, with adoption on
too, and the next start starts a new one for the session. A session created with
caller-supplied environment is the exception: the service never keeps that
environment, so it cannot start one, and the session is listed `unknown` until
its caller revives it. Either way, a turn that was still waiting for that answer
does not run by itself, so send it again; the conversation keeps its text. That
turn is reported `interrupted` (retryable). A service that ends without a clean
stop (a crash, a kill) cannot end the runtime first, so a runtime that outlives
it marks that turn aborted. It is not taken over, and the next start reports the
turn `interrupted` all the same, from what the session's record kept: a turn the
caller aborted, or one the runtime failed, still reads `failed`. It reads
`failed` as well where the record cannot tell: an abort sent with no reply
running (and no message of the caller's waiting for one) leaves later cut turns
of that same runtime unlabelled, and a record written by an earlier version kept
nothing. (A record that could not be saved when the abort was sent is logged; an
aborted turn can then read `interrupted`.)

The service listens on its loopback entries **earlier in a start** than on the
rest while the runtime and the setting are both on, because a runtime connects its
tool servers as it comes up and never tries a failed one again, and the sessions
are started again during the service's own start. Until the service is ready those
listeners answer the tool's handshake and drop everything else without an answer,
so a health check reads "not up yet", as it did before.

A session that needs a proxy (`HTTP_PROXY` or one of its variants in
`sessionEnv` or the create) has the loopback names added to its `NO_PROXY` on the
1.x line, which would otherwise send the tool's requests to the proxy. A
`NO_PROXY` or `no_proxy` holding a `*` is left as written; where it does not
cover loopback, the state says the tool did not connect.

**Two sessions can wake each other without end, and every wake is a paid turn.**
The machine that owns a session accepts at most **20 messages an hour** into it
from other sessions by default (sends and answers made with a session's own
credential, local or relayed). One more is kept for the session's next turn with
a `deferred`/`limited` receipt, and the reason names the bound. The count is in
the state directory, so it survives a restart and follows a rename. A person's
message goes at once and clears it. The bound does nothing while
`sessionCredentials` is off, because then no caller is a session.

Set it per machine in the config file:

```json
{ "sessionMessagesPerHour": 20 }
```

A whole number from 1 to 1000, or `"off"`. Absent means 20. It is read at start;
a change needs a restart. The reasoning is in
[ADR 750](adr/750-messages-from-sessions-are-limited-per-hour.md).

This bounds turns a session is made to start. It does not bound `turn: "next"`
messages, which start no turn by themselves, and it does not bound the work a
message it *kept* can add: both go to the waiting queue, and on `opencode` a
waiting message can extend a turn already running (the driver's `watchForTurn`
hands it to the turn it sees start). So two busy sessions can still add work to
each other through the waiting queue. The queue's own limits cap how many wait,
not how often one arrives.

## Windows

muster runs on Windows as a per-user service, started by a scheduled task. Read
[the decision](adr/303-windows-ships-without-an-interactive-terminal-driver.md)
before relying on it for anything but the subprocess runtime: **a Windows
machine has no interactive-terminal driver.** What it does have is the
`opencode` runtime, driven as a child process, and the whole HTTP API, the
principal table and federation. The procedure above applies; this section is
what differs.

### What a Linux machine reports about the sandbox

A Linux host is offered the sandbox (muster #439, mechanism `linux-landlock-seccomp`) only
when all of this is true, and `GET /v1/runtimes` shows `sandboxUnavailable` with the first
thing that is not:

- the machine is amd64 or arm64;
- the kernel is **6.12 or newer** (Landlock ABI 6) and `landlock` is among the active security
  modules: `cat /sys/kernel/security/lsm` lists it. A kernel built without it, or booted with an
  `lsm=` list that leaves it out, or a container whose seccomp profile blocks the system call,
  each get their own reason;
- a child process confined by the same mechanism was seen unable to read outside its grants,
  create a unix or UDP socket, connect to loopback under a closed network, touch shared memory,
  read another process's environment or signal the service. This is run once when the service
  starts, through the service's own executable, so that executable must be the file the service
  was started from;
- for the terminal runtime, the agent CLI, run through the same launch builder a create uses,
  reports a logged-in account under the policy. An agent installed under a version manager's
  directory in the home (the policy does not open the home), or as a confined package, cannot be
  read by its own session and is refused with that reason; install it where the system's
  directories are;
- for the opencode runtime (muster #456), its own `--version`, started through the launcher under
  the strictest plan a create can ask for (a closed network), answers. A runtime whose interpreter
  lives outside the directories the policy opens (a version manager's shim, an interpreter in the
  home), or that reads a file the policy denies, is refused with the launcher's reason or the
  runtime's last line in `sandboxUnavailable`, before any create; grant the directory it needs with
  `FLEET_OPENCODE_SANDBOX_READ`, or install it where the system's directories are. The answer is
  kept five minutes when it was good and thirty seconds when it was not (longer, in the
  background, while it keeps failing), so a runtime installed or fixed while the service runs is
  offered again without a restart.

`muster doctor` shows the same facts without a running service (row `sandbox.host`, muster #457),
so an operator does not have to read the capability's reason or `cat /sys/kernel/security/lsm`.
It reads the host check the capability reads, so the two cannot disagree, and it answers offline:

- `pass`: the host can enforce the mechanism. The detail lists what was seen: the architecture,
  whether the service has named its launcher, the Landlock ABI against the floor (6, Linux 6.12),
  the active security modules, and that the confined self-test passed. This is the host's half
  only: the runtime measures its own agent on top of it, so `GET /v1/runtimes` can still say
  `sandboxUnavailable` for a reason about the agent.
- `warn`: the platform has a mechanism and this host refuses it. The summary is the reason the
  capability carries, word for word; the detail is every fact, including the ones read after the
  first refusal (a kernel below the floor also shows whether `landlock` is among the modules). The
  self-test is shown as not run when an earlier check refused, because it needs a launcher and a
  kernel with Landlock to run on. A session that asks for no sandbox is unaffected; this row never
  fails the doctor.
- `skip`, reading `n/a`: the platform has no mechanism (Windows, or any system that is neither
  macOS nor Linux).

On macOS the facts are whether `/usr/bin/sandbox-exec` is present and whether a profile was applied
to a throwaway process, which is what finds a service that itself runs inside a sandbox. On Linux the
self-test starts a child, so `--skip=sandbox.host` skips the row and does not run it. The row
`sandbox.policy` (muster #438) judges the operator's sandbox rules against that same report and
`FLEET_TMUX_SANDBOX`; it measures the host only when a rule exists, and it shares the one measurement
with `sandbox.host` (see *What a create may be given*).

What a session on Linux gets that a macOS one does not, and the reverse: it cannot create a unix
socket at all (a pre-connected pair still works), `closed` means no outbound connection even to
loopback, there is no shared memory directory, and it can read the system's `/etc`, `/usr`,
`/proc` and `/sys` but nothing of the home. Keep a token or a key out of `/etc`, which sessions
can read, as on macOS. The reasoning is in
[ADR 439](adr/439-the-linux-sandbox-is-landlock-and-seccomp-launched-by-the-service-binary.md).

### What a Windows machine reports

- `FLEET_RUNTIME` defaults to `none`: no primary local driver. `tmux` is refused
  at startup, naming the decision. `muster compat` refuses too, because there is
  no terminal runtime for it to check.
- Set `FLEET_RUNTIME_OPENCODE=1` and `FLEET_OPENCODE_BIN` (an absolute path) to
  enable the one local runtime. `GET /v1/runtimes` then lists exactly one local
  row, `opencode`, with no `sandbox` entry: the sandbox is not enforceable on
  Windows, so a create that asks for one is refused `unsupported`, never started
  unconfined. With the runtime not enabled the service has no local sessions and
  fronts its peers.
- The terminal runtime is **absent** from the list, not `unavailable`: nothing
  enabled it and nothing could. A client that keys capabilities by
  `(machine, runtime)` needs no change.

### Where things live

| What | Where | Notes |
|---|---|---|
| the binary | `%LOCALAPPDATA%\Programs\muster\muster.exe` | a fixed path the task executes; the launcher is not what a task runs |
| config and tokens | `%APPDATA%\muster` | `config.json` and one `<principal>.token` per principal |
| state | `%LOCALAPPDATA%\muster\state` | `FLEET_STATE_DIR`; created owner-only |
| service log | `%LOCALAPPDATA%\muster\muster.log` | `FLEET_LOG_FILE`; created owner-only, appended to |

Owner-only means a protected access list naming only the current user, applied
when the object is created. `muster doctor` reports the state directory's list
(`state.dir`) rather than guessing from a mode that does not exist here.

**Write the config as UTF-8 without a byte-order mark.** Windows PowerShell 5's
`Set-Content -Encoding UTF8` and `Out-File` add one, and the JSON reader does not
accept it. From any PowerShell:

```powershell
$dir = Join-Path $env:APPDATA 'muster'
New-Item -ItemType Directory -Force $dir | Out-Null
[IO.File]::WriteAllText((Join-Path $dir 'config.json'), '{}', [Text.UTF8Encoding]::new($false))
```

### Install

`npm i -g @futurelastic/muster` installs on Windows as it does anywhere else:
the launcher pulls `@futurelastic/muster-win32-x64` or `-win32-arm64` to match
Node's architecture, and `muster --version` names the release. Every release
proves that twice (`release-npm.yml`): before anything is published, each
Windows binary runs on a runner of its own architecture, and after the publish
the launcher is installed from the registry on both and run. A release cut from
a source older than the Windows work has no Windows build, so it publishes no
Windows package and its launcher lists none. Two more routes work without the
registry:

1. **Build from source** on any machine with Go, stamping it as step 1 does:

   ```powershell
   $v = git describe --tags --match 'v[0-9]*'
   $env:GOOS = 'windows'; $env:GOARCH = 'amd64'   # or arm64; unneeded on Windows itself
   go build -ldflags "-X github.com/futurelastic/muster.version=$v" -o muster.exe .\cmd\muster
   ```

   then copy `muster.exe` to the path in the table above.
2. **Assemble the npm packages locally** from a release build, as CI's
   end-to-end job does (`scripts/e2e-windows.ps1`): `scripts/build-release.sh`,
   then `node scripts/assemble-npm.mjs --all`, then `npm pack` and
   `npm install -g` the launcher and the `win32-x64` tarball. The platform
   package is `@futurelastic/muster-win32-x64` (or `-win32-arm64`); npm names
   follow `process.platform`.

### Enrol a client

Steps 5 and 6 above, unchanged — `muster principal add` writes the token file
beside the config, owner-only:

```powershell
$cfg = Join-Path $env:APPDATA 'muster\config.json'
muster principal add supervisor --grants=read,create,send,interrupt,close,rename,discard,keys --config=$cfg
```

A client reads the token from that file; it is never put in an environment
variable.

### The service: a scheduled task

muster installs no service manager here either. The supported shape is a task
that runs `muster.exe serve` when the user signs in. Each setting is there
because the default is wrong for a service:

```powershell
$exe    = Join-Path $env:LOCALAPPDATA 'Programs\muster\muster.exe'
$who    = "$env:USERDOMAIN\$env:USERNAME"
$action = New-ScheduledTaskAction -Execute $exe -Argument 'serve'
$trigger  = New-ScheduledTaskTrigger -AtLogOn -User $who
$settings = New-ScheduledTaskSettingsSet `
  -ExecutionTimeLimit ([TimeSpan]::Zero) `
  -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries `
  -MultipleInstances IgnoreNew `
  -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1)
$principal = New-ScheduledTaskPrincipal -UserId $who -LogonType Interactive -RunLevel Limited
Register-ScheduledTask -TaskName muster -Action $action -Trigger $trigger `
  -Settings $settings -Principal $principal
```

- **Execution time limit 0 (`PT0S`).** Task Scheduler's default is 72 hours, after
  which it ends the task. The service then stops with no error anywhere.
- **Battery settings off.** The defaults refuse to start on battery and stop
  when the machine goes onto it.
- **Restart on failure, and ignore new instances.** A crash is retried; a second
  start while one is running does nothing.
- **Interactive token, limited.** It runs as the user who owns the sessions,
  without elevation, and only while they are signed in.

A task cannot carry its own environment. `FLEET_*` come from the **user's**
environment, which a task started as that user is given:

```powershell
[Environment]::SetEnvironmentVariable('FLEET_MACHINE', 'machine-w', 'User')
[Environment]::SetEnvironmentVariable('FLEET_CONFIG', "$env:APPDATA\muster\config.json", 'User')
[Environment]::SetEnvironmentVariable('FLEET_STATE_DIR', "$env:LOCALAPPDATA\muster\state", 'User')
[Environment]::SetEnvironmentVariable('FLEET_ADDR', '127.0.0.1:9470', 'User')   # a fixed port of your choice
[Environment]::SetEnvironmentVariable('FLEET_LOG_FILE', "$env:LOCALAPPDATA\muster\muster.log", 'User')
[Environment]::SetEnvironmentVariable('FLEET_RUNTIME_OPENCODE', '1', 'User')
[Environment]::SetEnvironmentVariable('FLEET_OPENCODE_BIN', 'C:\path\to\opencode.exe', 'User')
```

Put no secret there, for the reason in step 8. Variables set this way are read
when a process starts, so sign out and in, or start the task again, after
changing them.

A scheduled task gives the process a console window; muster releases it when it
is the only process on that console, so no window stays on the desktop. Started
from a shell, it keeps the shell's console.

### Check it

`muster doctor` runs as on any machine (step 9) and adds one row on Windows,
`service.task`, which reads the task with `schtasks /Query /XML`:

| Finding | Status |
|---|---|
| no task of that name | fail |
| execution time limit absent (the 72 h default) or anything but `PT0S` | fail |
| battery settings on; the action runs a different executable than this one; no at-log-on trigger | warn |
| the definition could not be read | unknown |

The task is looked up as `muster`; set `FLEET_TASK_NAME` for doctor to look for
another name. Run doctor from a shell that has the same `FLEET_*` as the task.

Stopping the service ends it without a graceful shutdown: there is no
console-signal route to a service the scheduler started. Everything it started
is in a Job Object that ends with it ([ADR 306](adr/306-windows-process-tree-and-owner-only-files.md)),
so a stop does not leave runtime processes behind.

### Terminal sessions: a peer in WSL

A Windows machine serves terminal sessions by federation, not natively: run the
Linux build inside WSL with its **own** machine id, and list it as a peer of the
Windows service (step 6, both halves). The Windows service relays; the terminal
driver runs where tmux runs and keeps its guarantees. Two muster processes per
machine is the cost, and it is the operator's to bear.

### What is not verified

Said here so nobody has to find it out:

- **The registry install is proved only as far as `--version`.** The release
  installs the published launcher on a bare runner and runs `muster --version`.
  The service, the scheduled task, enrolment and sessions are exercised by CI's
  end-to-end job, from locally assembled packages rather than the registry.
- **arm64 is run only that far.** The release runs the arm64 binary, and installs
  from the registry, on an arm64 Windows runner; the end-to-end job (service,
  task, sessions) runs on `amd64` only.
- **The WSL peer route has not been run.** The Windows-to-WSL direction relies on
  WSL's localhost forwarding; the reverse direction depends on the WSL network
  mode. Treat both as configuration to prove on the machine.
- **The scheduled task is exercised on a CI runner,** which may not give it an
  interactive desktop; CI says which start path it took. A task on a signed-in
  desktop has not been observed there.
- **No Windows service (SCM) form exists.** A task runs only while the user is
  signed in.
