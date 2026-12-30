# #1019 — a client can read the rest of a cut turn (rework)

## What changed

- **Contract (`turns.go`)**: additive `Turn.Rest` (`rest,omitempty`), `Turn.Offset` (`offset,omitempty`), `TurnsQuery.Rest`. Continuations carry `"next": ""` (present, empty) and no `pending`; whole-turn pages are byte-for-byte unchanged for old clients.
- **Shared helpers (`internal/driver/driver.go`)**: `TurnChunk` cuts at most 64 KiB on a UTF-8 rune boundary and validates the offset; `TurnDigest` is the first 16 bytes of SHA-256 hex.
- **Service (`internal/service/turns.go`, `openapi.go`)**: `rest` is refused when empty or combined with `since`/`limit`; authorization, `startedAt` corroboration and audit (`from=rest`) are unchanged. OpenAPI describes `rest`.
- **Relay (`internal/drivers/remote/turns.go`)**: no health flag. The relay validates the peer's continuation answer (exactly one turn with `offset > 0`) and refuses an older peer that ignores `rest` with `501 unsupported`; `since` still works.
- **tmux**: cursor binds the conversation from the record's file name (not session id), line offset and whole-text digest; continuation re-reads the bounded line, verifies the digest, returns one chunk without pending-screen work. Refusals say to read turns again from a fresh page.
- **opencode**: cursor binds session id/start, message id, offset and digest; continuation uses the anchored list reader (`readTurnRecords`), not the single-message route, and verifies session and whole-text digest.
- **codex / ACP**: rest cursor carries thread/session, start, seq/n/index/stamp and offset; no digest for journals. Continuation locates the exact mark and re-reads the frame; a missing/rewritten mark is `ErrAmbiguousTarget` (`409`). ACP's frame collector is bounded again (`MaxRecordFieldBytes`) and only a continuation gets an allowance derived from the cursor offset; it collects only one page past offset.
- **Docs**: `docs/api.md`, `docs/client-guide.md` (read loop, keeping `next`, `409`/`501`, cut turn without `rest`, parked/exited opencode `409`), `docs/spec/api-http.md`, `docs/spec/session-abstraction.md` §5.8, `docs/adr/258-assistant-turns-read.md` pointer, `docs/adr/1019-continuing-a-cut-turn.md`, `docs/release-notes.d/1019-continuing-a-cut-turn.md`, `internal/service/openapi.go`.
- **Tests added/updated**:
  - `internal/driver/turnchunk_test.go`: 200 KiB 4-byte-character fixture behind 0–3 ASCII bytes stitched through `TurnChunk`; invalid/non-rune offsets refused.
  - `internal/drivers/tmux/turns_test.go`, `rest_http_test.go`: direct and HTTP continuation, 0–3 prefix 200 KiB fixtures, 4-byte cut at rune boundaries; through a peer with the real tmux driver; `next` as `rest` and `rest` as `since` refused.
  - `internal/drivers/opencode/turns_test.go`, `rest_http_test.go`: same direct/HTTP 200 KiB fixture table, anchored-list continuation, misuse refused; through a peer with the real opencode driver.
  - `internal/drivers/codex/turns_test.go`, `internal/drivers/acp/turns_linux_test.go`, `integration_turns_linux_test.go`: cursor identity/session/startedAt, dropped frame at the floor, rewritten stamp, misuse tags; real-agent 200 KiB continuation across a driver/service restart (branch CI).
  - `internal/drivers/remote/turns_test.go`: older peer `501 unsupported` with no `turns` body, and `since` still works.
  - `internal/service/turns_test.go`, `openapi_test.go`: `next:""`/no `pending`, old-client literal JSON unchanged, `rest` schema parameter.

## What was verified

- `gofmt -l .`, `go build ./...`, `go vet ./...`, `git diff --check` — clean.
- `go test ./internal/driver -run 'TestTurnChunk|TestTurnDigest' -count=1` — pass.
- `go test ./internal/drivers/tmux -run 'TestReadTurns|TestDriverTurns|TestTurnsHTTP' -count=1` — pass.
- `go test ./internal/drivers/opencode -run 'TestTurns' -count=1` — pass.
- `go test ./internal/drivers/remote -run 'TestFederatedTurns' -count=1` — pass.
- `go test ./internal/service -run 'TestTurns|TestOpenAPI' -count=1` — pass.
- `go test ./internal/drivers/codex ./internal/drivers/acp -run 'TestRestCursor' -count=1` — pass (test binaries compile; cursor/journal unit tests run).

## What is left / not run

- Full `go test -race ./...` was not run locally, per the brief's tests-on-runners rule; branch CI is the verdict.
- The codex/ACP real-agent continuation tests (`TestTurns_RealAgentContinuesACutTurn`, `TestRealAgent_TurnsContinueACutAnswer`) compile but could not run here: this sandbox cannot start their binaries (`sandbox (unsupported, machine=testbox)`). Branch CI must be the verdict on them.

## CI fix — c011e2f40fea

- Branch CI rerun failed `TestTurns_RealAgentContinuesACutTurn` (codex) via the race-rest gate. The stand-in agent's stdin scanner still had the default 64 KiB token limit, so the new 200 KiB prompt line was dropped and the turn never completed. Raised that scan buffer to the server's `maxLine` (4 MiB) in `internal/drivers/codex/standin_test.go`.
- Re-verified: `gofmt`, `go build ./...`, `go vet ./...`, and `go test ./internal/drivers/codex -run TestRestCursor -count=1` pass. The real-agent test itself still cannot run in this sandbox (`sandbox (unsupported, machine=testbox)`); branch CI is the verdict.
