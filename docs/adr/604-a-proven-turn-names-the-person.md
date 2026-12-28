# ADR: a proven turn names the person

**Issue:** #604
**Status:** decided (muster #604). Builds on ADR 565.
**Amends:** [565](565-a-signed-human-proof-makes-an-input-the-users-own-turn.md)

## Context

ADR 565 made a signed `Fleet-Human-Proof` the one thing that makes an input the
user's own turn: an unlabelled delivery, slash commands allowed, `person` and
`via: "proof"` in the input audit. A proof names a person by an opaque id, and the
delivered text carries nothing of it. On a machine two people share, every proven
turn then reaches the agent looking exactly like every other — "the user" is a
single voice. The agent cannot tell whose "yes" it just acted on, and neither can
anyone reading the session afterwards.

The gap is the display name. A proof should not have to carry one: the proof
format and its shared vectors belong to the issuer, an older issuer would name
nobody until every issuer was upgraded, and the name a person is known by is the
operator's fact, not the issuer's. The host already names the key lists it trusts;
it can name the people the same way.

## Decision

1. **The display name comes from a host-supplied people file, not the proof.** A
   new optional config key, `humanProof.people`, is the absolute path of
   `{ "v": 1, "count": N, "people": [ { "id": "<proof person id>", "name":
   "<display name>" } ] }`. A name claim can still be added to the proof later as
   another source for the same lookup; the file works today and changes no wire
   format.

2. **The count is per machine and says whether to name anyone.** `count` is how
   many people hold sessions on this machine; an absent `count` is 1. The line is
   added **only when `count` is greater than one** — with one person, or no file,
   or a `count` of one, the delivered text is byte-for-byte as before. Per-session
   counts would need a create field, storage and a relay form, and can follow.

3. **A proven turn gets `[person: <name>]` as its first line**, in the same
   normalised one-line form as `[from: …]`. It is built after the runtime-syntax
   guard, on the one `labelled` string both the live lane and the terminal path
   use, so both are covered in one place. The proof's person id is never shown to
   the agent; it stays in the audit (`person`).

4. **`[from: …]` wins.** If a label prints there is no person line, even on a
   proven input. A session's own credential always stamps `from`, so it never gets
   one. A labelled send is never also given a person line.

5. **A slash command is delivered exactly as typed.** A valid proof is what lets a
   person send `/clear` or `/compact` (#565). The guard judges the bare text and
   must pass it; a line put above it afterwards would demote the command to
   ordinary text. So when the text begins with a slash command, it gets no person
   line. This is a deliberate exception to the literal "Done when" of the issue,
   and without it the feature would break proven slash commands on every machine
   with several people.

6. **An unknown name reads `[person: unidentified]`.** When the count is above one
   and the id is not listed, or its name normalises to nothing, the agent learns
   that a proven person typed and that the service cannot name them. The safe
   direction, and distinct from today's silence.

7. **The name is untrusted text and is normalised as one.** New
   `driver.PersonName(raw)`: drop every rune in Unicode `Ps`/`Pe` except the round
   brackets, then apply `SenderName`. The result is one printable line of at most
   64 code points, with no square bracket and no lookalike that Unicode classes as
   an opening or closing bracket. Lookalikes it classes as symbols stay (`⎡x⎤ ⌜y⌝`
   comes through unchanged). The ASCII `]` is always removed, so a name cannot close
   the `[person: …]` label early, hold a `[from: …]`, or open a second line.

8. **Two people who send the same text are two turns.** The store's duplicate
   match and the delivery key are widened by the person: the text-hash match also
   requires both sends to have no person line or both to name the same person id,
   and the person joins the delivery key **only when it is not empty**, so every
   key already stored stays valid. The `Idempotency-Key` match is unchanged.

9. **A held send fixes the name when it arrives.** `holdRecord` gains the person,
   replayed on release, so editing the file between the hold and the release does
   not relabel a turn already promised; a record written by an older build has no
   person and gets no line.

10. **The doctor reports the file.** One row, `humanProof.people`, cites #604:
    `warn` when the file cannot be read, says more than one person yet names none,
    names people while `count` is one, or holds names that would not tell two turns
    apart. Ids and names are not printed.

## Consequences

- Default behaviour is unchanged: no `people` key, or a `count` of one, and every
  byte delivered is as before. The feature is opt-in per machine.
- The file is re-read on a modification-time or size change, so changing the count
  or a name needs no restart; changing the path does (`restartOnly` already
  compares the whole `humanProof` block). A file that becomes missing or invalid
  keeps the last good content in force, so turns are still named from it; before
  the first good read `count` is one and no line is added.
- **A first line is only as strong as the unlabelled paths left open.** A proven
  `input` on the terminal runtime is named. Every other path that reaches the agent
  with no service-written label is not, and this issue does not close them. They
  are: a create's `prompt` (`deliverInitialPrompt` sends a create's text itself, in
  every mode, so a principal with `create` can start a session whose first line is a
  `[person: …]` it wrote); free text through `respond` (it answers a question rather
  than opening a turn, but it is unlabelled); the second runtime's driver (HTTP
  prompt, no composer — it writes no `[from: …]` label either); and text typed
  straight into the terminal, which never passed through the service at all.
  `humanRelay: "proof-only"` closes the row for `input` on the terminal runtime
  only — the older client-vouched paths to a labelled input. Labelling the paths
  above is separate work, and the docs and this ADR say so rather than claiming the
  feature makes an unlabelled turn trustworthy on its own.
