# muster: the API

Every call is HTTP with a bearer token. There is no unauthenticated mode, also on
loopback. `GET /v1/openapi.json` describes every route of the running build.

## Address and token

The address is the service's `FLEET_ADDR` (the installer's default is
`127.0.0.1:9470`). Each client uses a principal of its own; the operator makes
one with:

```sh
muster principal add viewer --grants=read,create,send
```

The token is in the file `viewer.token` beside the config. Read it from the file;
never put it in an argument list or a log.

## First call

```sh
TOKEN_FILE="$HOME/.config/muster/viewer.token"
BASE=http://127.0.0.1:9470
curl -s -H "Authorization: Bearer $(cat "$TOKEN_FILE")" "$BASE/v1/health"
```

Then:

- `GET /v1/whoami`: what this token may do.
- `GET /v1/machines`: this machine and its peers. `self` marks this one.
- `GET /v1/runtimes`: what each runtime can do.
- `POST /v1/machines/{machine}/runtimes/{runtime}/tool-servers/check`: before a
  create, whether the named tool servers an agent definition needs are available
  and reachable there. It needs only `read` and starts nothing.
- `GET /v1/sessions`: the live sessions. Read `complete` and `sources`: a list
  with `complete: false` is partial, never "no sessions".

## Create a session

`POST /v1/machines/{machine}/sessions` with an `Idempotency-Key` header and a
body naming an absolute `cwd` (and optionally `name`, `runtime`, `prompt`,
`sleepAfter` — see "Sleep and engine state").

Use the `id` of the answer from then on; it may differ from the name you asked
for. After a `504` with `reason: "create-outcome-unknown"`, repeat the same call
with the same key.

Creating from inside a session (`MUSTER_SESSION_TOKEN_FILE` is set)? Send that
file's content as `Fleet-Session-Proof`, beside your bearer, to your own
machine's service, and the new session records yours as `parent`. Pipe it in, so
it is on no command line:

```sh
printf 'Fleet-Session-Proof: %s\n' "$(cat "$MUSTER_SESSION_TOKEN_FILE")" |
  curl -H @- ...   # plus the headers and body of the create
```

## Send input

`POST /v1/machines/{machine}/sessions/{id}/input` with a body of `{"text": "..."}`.
The field is `text`, and no other field name works: a body without it is a `400`
and nothing is delivered. `submit` defaults to true.

## Read the outcome

The answer is a receipt. Read `outcome`, never assume success.

| `outcome` | Meaning | What to do |
|---|---|---|
| `submitted` | the agent received the input | nothing |
| `queued` | pasted and submitted, not confirmed | read the session if it matters |
| `delivered` | the receiving runtime confirmed it as a turn | nothing |
| `deferred` | held by the service, `holdId` names it | do not resend; `GET .../holds` |
| `held` | waiting for a person's approval | wait |
| `refused` | not written, `reason` says why | fix the cause; do not push through it |
| `stalled` | the session cannot take it and will not by itself | recover the session |
| `ended` | the session ended during the send | it is gone; do not retry |
| `unknown` | sent, cannot be verified | read the session before sending again |
| `denied`, `expired`, `dropped` | the receiving runtime did not take it | read `reason` |

A `refused` because somebody has typed into the session and not sent it protects
their line.

## Sleep and engine state

A session can stop its engine when it is idle. Name `sleepAfter` on a create, or
change a running session's value with
`POST /v1/machines/{machine}/sessions/{id}/sleep` and a body of
`{"sleepAfter": "never"}` or `{"sleepAfter": "30m"}`. The route answers `202`;
the confirmation is the engine state changing on the events stream. The value is
a Go duration of zero or more (`"0s"` stops it as soon as a turn ends), or
`"never"` to never stop it.

Read the value a session is held to as `sleepAfter`, and its engine as
`state.engine.status`:

| `state.engine.status` | Meaning |
|---|---|
| `awake` | the engine is running |
| `waking` | a message arrived and the engine is starting |
| `asleep` | the engine is stopped; the next message starts it |

An absent `sleepAfter` means the driver keeps none — nobody named one, an older
build, or a runtime that never stops an idle engine — and is **not** a promise the
engine stays: a runtime with its own idle stop reports none while it stops the
engine.

A read never wakes a sleeping session, and neither does a rename or an interrupt.
Naming a sleep time (a duration like `30m`, or `0s`) on a runtime that cannot
sleep is refused `501 sleep-unsupported` before the driver is asked. `"never"` is
not a sleep time: it is accepted on such a create, and a create that names no
value is left to the runtime's own default. A runtime that never stops an idle
engine honours `never` without storing it, so the session lists no `sleepAfter`.
Example: a `tmux` session created with `"sleepAfter": "never"` reads back without
the field, and its engine is not stopped for idleness. A value outside the
machine's bounds is refused `400 sleep-out-of-bounds`, the message naming both.
Undo a sleep time with `sleepAfter: "never"`.

## Errors

```json
{ "error": { "kind": "unauthorized", "message": "...", "retryable": false } }
```

`invalid` (400), `unauthorized` (401 and 403, the message names the grant),
`not_found` (404), `conflict` (409, see `reason`), `unsupported` (501) and
`unreachable` (504, the machine did not answer). A 504 with
`reason: "outcome-unknown"` means the change may still happen: read the session
before you repeat it.

## Events

`GET /v1/events` streams what changes; `GET /v1/sessions/watch` is the long-poll
form. Subscribe instead of polling the list. When the service cannot be reached,
keep what you last knew and mark it stale; never show an empty list for it.
