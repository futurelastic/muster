# Mechanical checks against these specs

This file exists because muster issue #57 found that a document
declaring itself normative was trusted over the code, and was wrong: §2.3's
`SessionState` block named four fields; the Go type carried ten. The
specific fields are fixed (see the type blocks themselves and their inline
notes), but the failure mode — a spec section nobody re-diffs against the
type it describes — is not, and is worth defending against mechanically
rather than by re-reading on a schedule.

## `TestSpecTypeBlocksMatchGoFields` (root package, `spec_fields_test.go`)

Parses every ` ``` `-fenced `Identifier { ... }` pseudocode block in
[`session-abstraction.md`](session-abstraction.md) and
[`api-http.md`](api-http.md), and compares the field names it finds against
the JSON-tagged fields of the corresponding Go struct via reflection. Runs
as part of `go test ./...`, so it is in CI on every push and PR — a type
that grows a field with no matching doc update fails the build, not a review
that happened to notice.

Two directions, both real bugs:

- **Go has a field the doc doesn't name** — #57's failure, and the common
  one: a struct grows a field and the type block is never revisited.
- **The doc names a field Go doesn't have** — rarer, but the same class:
  the spec describing a shape the code no longer has, which api-http.md's
  own §0 already calls "the document's bug, not the abstraction's."

### What it checks, and what it deliberately doesn't

Registered types live in `specFieldTypes` (`spec_fields_test.go`):
`SessionSpec`, `SessionRef`, `SessionState`, `DeliveryReceipt`, `Ack`,
`Request`, `Caller`, `Expectation`, `SessionPrompt`, `Response`,
`AttachHint`, `ConversationRef`, `DriverCapabilities`, `SourceStatus`,
`PromptDelivery`, `PinOutcome`, `PinResult`, `RuntimeSurfaceRef`,
`IdentityAssertion`, `PeerStanding`, `DeliveryPath`, `DeliveryLane`,
`DeliveryModuleStatus`, `Warning`.

(This list is illustrative, not exhaustive as of every commit — read
`specFieldTypes` itself for the current membership, the same caveat this file
already states for `specFieldExceptions` two sections down.)

**Field names only — never types, tags-minus-name, or ordering.** A field
that changes shape (say, a field renamed to a different key with the same
apparent meaning, or a `string` silently becoming a closed enum) without
being added or removed will not fire this check. That is a real gap; closing
it would mean parsing the pseudocode's type annotations too
(`MachineId` vs `string`, `?` optional-ness, union members) and comparing
those against Go's actual type and `omitempty`-ness — meaningfully more
parser surface, and more ways for the check itself to be wrong about a
line of pseudocode it misread. Left as a known limitation rather than
built, on the theory that a check silently wrong about types is worse than
no check: it would report false confidence exactly where #57's incident
happened (a doc that LOOKS complete).

**No recursion into inline nested objects.** A field whose value is written
as `{ model: boolean, effort: boolean, agent: boolean }` on one line (like
`DriverCapabilities.supportsPin`) is treated as one field — `supportsPin` —
and its own three sub-fields (`PinSupport`'s Go fields) are not separately
checked. `QuotaBlock` and `TurnEnd` avoid this by being written as their own
named blocks in the fence (following the `Request`/`Caller`/`Expectation`
pattern already established in §2.6), so they ARE checked as first-class
entries once added to `specFieldTypes` — but nothing enforces that a newly
introduced nested type gets the same treatment rather than the inline-object
shorthand. Reviewer judgement, not the check, catches that.

**Types with no formal block are not checked.** `Session` — the return type
of `state()` and the item type of `list()`, arguably the single most
important type in the model — has no `Session { ... }` block anywhere in
either document; api-http.md documents its shape only as an inline `GET`
response example, and session-abstraction.md only references it in prose
("Optional on `Session`", §2.8-§2.12 — `attach`, `conversation`,
`resumeOutcome`, `promptDelivery`, `pins` all documented this way). There is
nothing named for this test
to parse a field list out of, so `Session` is not registered. Giving it a
proper block is a documentation improvement worth doing on its own; this
test cannot demand it, only benefit from it once it exists.

**`Collection<T>` is parsed (it has a named block, §9) but not registered.**
Its wire shape is `collectionWire[T]` (`collection.go`), a generic type
reflection cannot instantiate meaningfully without a concrete `T`; and its
`feed` field is documented correctly, just outside the formal block, in the
prose immediately following it (§3.2 of api-http.md). Not registering it is
a scoping choice, not a gap this test found and ignored.

### The escape hatch, and its rule

`specFieldExceptions` lets a Go field be genuinely absent from every
normative block without failing the build — for a field that is
deliberately, not accidentally, left out of the runtime-neutral model. What it
holds at any given moment is a fact about the source, not this document — read
`specFieldExceptions` in `spec_fields_test.go` for the current membership. Its
one occupant to date, `SessionState.screenDigest`, was removed when
muster issue #59 ruled on the open question it cited — whether
`screenDigest` (and the `keys` operation it corroborates) belongs in the model
at all. #59 chose capability-gated promotion over permanent wire-only status,
so the field now has a normative block of its own (§2.3, gated by
`DriverCapabilities`'s new `deliversRawKeys`, §4.3) rather than an exception
explaining its absence.

An exception entry is a citation, not a excuse: the rule this file's own
test comment states is that a field simply forgotten must not be silenced by
adding it here — it must be documented, or genuinely justified with
something a reviewer can check. The map is left in place — populated or not —
rather than deleted, for the next field that earns an entry on the same
terms.

## The compat report against `compat.md` (`internal/compat` and `internal/drivers/tmux`)

`muster compat` prints a versioned report, and [`../compat.md`](../compat.md)
is its published contract. Six tests hold the two together, so the contract cannot
drift from the code the way §2.3 once drifted from `SessionState`:

| Test | Direction it guards |
|---|---|
| `TestCatalogueMatchesDoc` | The check catalogue table in the doc against the catalogue in the code — order, gate, description and relied-on list. A check with no row, or a row with no check, fails. |
| `TestReportFieldsMatchDoc` | The doc's field table against the `Report` type, found by reflection: same paths, same JSON types, and the *required core* exactly as declared in the test. A field added to the type and not documented fails. |
| `TestDocExampleParses` | The doc's JSON example, decoded strictly into `Report`: an example that names a field the type lacks fails. |
| `TestShippedIDsStable` | `internal/compat/testdata/shipped-ids.txt` against the catalogue. Removing or renaming a check ID is a schema bump; this makes it a deliberate edit to two files instead of an accident. |
| `TestReliedOnEntriesResolveToSource` | Every `<file>#<identifier>` a check says it protects, resolved against the source with `go/parser`. A rename in the driver that leaves a check pointing at nothing fails. |
| `TestCompatSuiteCoversTheCatalogue` | The checks implemented by the driver against the catalogue: a catalogued check with no evaluator would be silently absent from every report. |

Like `TestSpecTypeBlocksMatchGoFields`, the doc is read as the person reading it
would read it — a table between two markers is the claim — and the code is what
is checked, in both directions.

## The shared runtime contract (`internal/e2efake`)

One list of cases, run through the service's real HTTP routes over a scripted
stand-in for each engine: the real driver on one side, a program that plays a
script and writes that engine's own record format on the other. No model is
called. Each case states what `/record` and `/turns` must hold, then compares the
whole reading with a golden file.

| Case | What it asks |
|---|---|
| `echo_once` | The record holds the sent message once, before the reply. |
| `echo_none` | A message the engine never writes is not in the record: the reply stands alone. |
| `echo_late` | A message the engine writes after its reply reads after the reply. |
| `echo_twice` | The record holds a message the engine writes twice once, before the reply. |
| `send_idle` | A send to an idle session is taken and read back. |
| `second_send` | Two exchanges stay in order. |
| `send_after_error` | A send after a refused turn works. |
| `tool_call` | A call and its result read as one completed entry. |
| `question_respond` | A question is answered through `/respond`. |
| `permission_respond` | A permission ask shows as waiting, with options and a nonce, and is answered. |
| `interrupt` | A running turn is cut and the next send works. |
| `close` | A closed session is gone. |

`/record` shows what the engine recorded, in its order (muster #811). The service does not
add a message the engine never wrote and does not move one it wrote late, so `echo_none`
and `echo_late` expect exactly that.

Every case ends with a check that no engine process is left. A system entry (a runtime's notice of a refused turn) is not part of the exchange
a predicate reads; a golden still pins it.

### The resume after a usage limit

One case outside that list, on the terminal driver alone
(`TestQuotaResumeTerminal`), because it is the one place the runner's half of the
resume and the driver's half meet (`api-http.md` §3.6). Three sessions on one
credential, two of them cut off by a usage limit whose reset has passed:

- with the setting off, none is sent anything;
- with it on, the oldest refusal is asked first and nobody else is until its
  answer is recorded;
- that first recorded answer clears the block, the other cut-off session is then
  resumed, and the third is never sent to.

Its refusals are dated back in the record, since the runner leaves a young block
alone and no clock can be set from outside the service.

### Running it

A runtime that cannot run on a host skips and says why. Two variables:

| Variable | Effect |
|---|---|
| `FLEET_TMUX_INTEGRATION=1` | Runs the terminal runtime. It starts a multiplexer server of its own for each case (`FLEET_TMUX_BIN` names another build). |
| `MUSTER_E2EFAKE_REQUIRE=1` | Turns every skip into a failure. |

The `runtime-contract` CI job sets both for the terminal runtime and then reads
two lines out of the log: the pass of the terminal group, and
`contract: terminal ran 12 of 12 cases`. It then runs
`TestQuotaResumeTerminal` and reads its pass line. The other runtimes run with
the rest of the tests.

### The two records it keeps

- **The ledger of expected failures** (`*_ledger_test.go`): runtime, case, issue
  number and the exact message. A case that starts passing, or fails some other
  way, fails the run.
- **Goldens** (`testdata/golden/<runtime>/`): there is no flag that rewrites them.
  `CHANGES.md` holds each file's SHA-256 and the reason it reads that way, so a
  changed golden needs a new line. `PROVENANCE.md` says which engine shapes were
  measured and which are synthetic.

## Why field-name-only is the check, not a rewrite of these docs into a schema

The tempting stronger version of this check is a real schema — JSON Schema
or a `.proto`, generated from the Go types, that both docs are checked
against byte-for-byte. That would catch everything this test doesn't. It
would also stop these documents from being prose a person can read: the
whole point of the current shape (readable pseudocode with a paragraph of
argument next to every field) is that §2.3's three rules, or the reasoning
for `waitingOn` existing at all, live in the same place as the field list,
which a generated schema cannot carry. This check is scoped to catch the
specific failure #57 found — a field silently missing — without asking the
specification to stop being written for a reader.
