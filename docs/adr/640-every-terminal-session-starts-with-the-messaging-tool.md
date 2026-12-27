# ADR 640 — every terminal session starts with the messaging tool

Status: accepted (muster #640). It brings [ADR 639](639-every-opencode-session-starts-with-the-messaging-tool.md)
to the terminal runtime.

## Context

The service has a tool endpoint a session can message others through (#638), authenticated by the
session's own credential (#637). An agent only uses it if it was started knowing about it, and
`mcpConfig` cannot carry it: a caller names that on each create, and a file shared by sessions cannot
hold a credential made for each one.

Measured on the agent CLI 2.1.358, interactive, against a stand-in tool server:

- A server named with `--mcp-config`, as a file or as inline JSON, raises **no trust dialog**. The
  folder's own trust question is unchanged.
- Its `headersHelper` runs as the CLI connects, and the header it prints is sent on every request.
- In the default mode a call of the tool **is asked about**. With `--allowedTools mcp__<server>` it
  is not, and `dontAsk` then permits it. Plan mode still asks about a tool that is not marked
  read-only.
- A server named with `--mcp-config` **replaces** one of the same name from the project: the
  project's server received nothing, and no header of one reached the other. Of two `--mcp-config`
  naming one server, the **later** wins.
- `--setting-sources project --strict-mcp-config` keeps a server named with `--mcp-config`.
- With `HTTP_PROXY` set, the CLI sends a **loopback** tool call to the proxy, header included.
  `NO_PROXY` naming the loopback addresses stops it.
- A server that cannot be reached when the CLI starts is not tried again. One that restarts while the
  session runs is used again by the next call.

## Decision

1. The driver adds the server to the command line of every start, after the create's own
   `mcpConfig`: a create, a resume and a relaunch alike. The configuration is inline and holds no
   credential. `headersHelper` reads the session's token file, named by its path, so the token is on
   no command line and in no configuration.
2. **The name is `muster-sessions`, the same for every session.** ADR 639 ends the name in a digest
   of the token so that a project cannot write it down in advance. Here a command-line configuration
   replaces a project's outright, so the digest buys nothing, and a resume (which mints a new
   credential) would leave the conversation calling tools that no longer exist. What a project's own
   trusted hooks can reach is not narrowed either way: they run as the session and can read its token.
3. **A call is not asked about** (`--allowedTools mcp__muster-sessions`), in every permission mode
   that takes an allow rule, as on the other runtimes. The tool can only list sessions and write to
   them, within the message bound of [ADR 750](750-messages-from-sessions-are-limited-per-hour.md).
   A deny rule of the user's or the project's still wins. Plan mode asks before a send: that is what
   plan mode is for.
4. **An `isolateConfiguration` session has the tool too.** It is the service's own, not configuration
   of the account the service runs as, so it is the one server such a session loads that its create
   did not list.
5. Where the session has a proxy, the loopback names are added to `NO_PROXY` inside the login shell,
   after the startup files, which may be what sets the proxy.
6. **The endpoint says that a session connected.** The service marks the session's credential record
   when it answers that credential's handshake, so `messagingTool` reads `available: true` on proof,
   without reading a screen, and after a restart of the service.
7. A start never fails for want of the tool. A session without it says why.

## Consequences

- On a machine with `sessionCredentials` off, which is the default, nothing changes except that
  terminal sessions now say why they are without the tool.
- A sandbox with a closed network has no tool on Linux, which closes loopback with it.
- A user's or project's own server named `muster-sessions` is replaced for the sessions this service
  starts. A server with any other name is untouched.
- An agent definition that limits its tools may leave the tool out. The service does not widen it.
- The two CLI behaviours decision 2 and 5 rest on are one version's measurement.
