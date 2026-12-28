# AGENTS.md — muster

A machine-local service that owns session agents across a fleet, and the peer
federation that makes two of them look like one. Go, standard library only.

Start with [`README.md`](README.md) for what it is and
[`docs/spec/`](docs/spec/) for what it promises. Those are normative; this file
is only how an agent working here finds the rules.

## This repo is PUBLIC

Everything committed here — code, docs, commit messages, Issues, PR bodies — is
world-readable, and commit messages cannot be corrected afterwards.

**Name no other system.** Not an application, a repository, a production domain,
an internal host, or a filesystem path. Describe by shape instead: "a service on
one machine", "the peer", "a repo whose CI is hand-written". The findings this
repo cites come from private infrastructure and are just as convincing
structurally — "51 of 52 read healthy throughout" carries the whole argument
without naming anything.

Stack and tooling names are not covered: Go, tmux, ssh, zsh, a process manager.
Those describe the technology, not our systems.

**Everything landing here is written in English**, whatever language the session
is being run in. An outside adopter cannot read the alternative.

Checkable before you commit:

```sh
git grep -nEi '<internal hostnames>|<internal path prefix>' HEAD -- .   # must print nothing
```

The concrete vocabulary that check needs is machine-local and deliberately not
in this file — see the working notes that never leave the machine.

## A release note is a new file

A change an adopter has to know about gets one file,
`docs/release-notes.d/<issue>-<slug>.md`, not a line in
[`docs/release-notes.md`](docs/release-notes.md): two branches that each added a
line there conflicted on every landing (#986). The format is in that folder's
`README.md`.

## Starting a scratch multiplexer server for a test

An agent running inside one of this service's sessions must never reach the
service's own server (#545). A test or an experiment that needs a throwaway
multiplexer server starts it the way the compat harness does
(`internal/drivers/tmux/compat_harness.go`): `env -i` **and** `-L <a name of its
own>` (or `-S <a socket of its own>`), for example

```sh
env -i HOME="$HOME" PATH="$PATH" TMUX_TMPDIR="$(mktemp -d)" tmux -L scratch new-session -d -s probe
```

Never with `TMUX_TMPDIR` alone, and never from a shell that still has `$TMUX`
set: a client given no `-L`/`-S` follows `$TMUX` before it looks at
`TMUX_TMPDIR`, so a command that "was going to use the scratch directory" lands
on the live server, and a bare `kill-server` there ended every session on a
machine once. In Go, `server_integration_test.go` has a rig (`newServerRig`)
that does this. The service's own server is named `muster-<8 hex>` (see
`docs/install.md`); the sessions' processes get no `TMUX` or `TMUX_PANE`.

## Issues are this repo's notebook

Findings get filed, not remembered. Twenty-odd issues here are measurements
somebody made once and would otherwise have to make again — a classifier that
misread a screen, a receipt that lied, a durability hole found by deploying.
When you learn something the code does not already say, that is an Issue.
