package tmux

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Reading back what a session's agent wrote (muster #258).
//
// # The boundary, and where it is enforced
//
// docs/adr/258-assistant-turns-read.md narrows the #82 refusal to exactly one
// data class: the text the session's own agent produced. Everything else the
// runtime records in the same file — tool calls and results, the messages sent
// in by a human or another session, system and hook output, reasoning, a
// sub-agent's entries — stays out of every response.
//
// The line is drawn HERE, in assistantTurnText, and nowhere downstream: the
// service, the relay and the wire type all carry whatever this returns without
// looking at it, so a category that reaches them has already been let through.
// The function is therefore an allow-list that fails closed. An entry is kept
// only when it decodes cleanly AND says, in the runtime's own fields, that it is
// a top-level assistant message with a real model and text blocks. Anything
// else — an unfamiliar type, a field of an unexpected shape, a flag this code
// has never seen set — is dropped, never guessed at.
//
// # One turn per entry, not per model message
//
// The runtime writes each content block of one model message as its own line
// (reasoning, then text, then the tool call). A turn here is a line that holds
// the agent's text. A message that said something, called a tool, then said
// something more yields two turns, in order, which is also how the agent's
// words were interleaved with its actions.
//
// # The cursor
//
// An opaque token carrying the conversation it was issued against and a byte
// offset into that conversation's record. The record is append-only, so an
// offset taken at a line boundary stays valid for as long as the file does.
// Both halves are checked on the way back in (readTurnsCursor): a `/clear` or a
// replaced process points the session at another file, and the same offset in
// that file is a different place — the caller is told its belief is stale, as
// for a recycled id, instead of being handed a page from a conversation it
// never saw.

const (
	// turnsCursorVersion lets a later cursor shape be told from this one rather
	// than misread by it.
	turnsCursorVersion = "1"

	// turnsTailMax bounds how far back a "most recent N" read goes. A session
	// that has written fewer than N turns inside this window returns what it
	// has, which is the honest answer to "the most recent turns".
	turnsTailMax int64 = 32 << 20

	// turnsScanMax bounds the bytes ONE call reads going forward from a cursor.
	// A cursor far behind a very large record could otherwise make a single
	// request read the whole file; the page it returns still carries a `next`
	// that moves forward, so the caller continues from there.
	turnsScanMax int64 = 32 << 20
)

// turnsTailStart is the first window tried when reading the most recent turns.
// It is widened until it holds enough turns or hits turnsTailMax. A variable only
// so a test can make the window small enough to begin inside a record.
var turnsTailStart int64 = 256 << 10

// Turns implements driver.TurnReader.
func (d *Driver) Turns(ctx context.Context, req fleet.Request, ref fleet.SessionRef, q fleet.TurnsQuery) (fleet.TurnsPage, error) {
	limit := q.Limit
	if limit == 0 {
		limit = fleet.DefaultTurnsLimit
	}
	if limit < 0 || limit > fleet.MaxTurnsLimit {
		return fleet.TurnsPage{}, fmt.Errorf("limit must be between 1 and %d", fleet.MaxTurnsLimit)
	}

	ctx, cancel := d.bounded(ctx)
	defer cancel()

	src, target, err := d.sessionRecordSource(ctx, req, ref)
	if err != nil {
		return fleet.TurnsPage{}, err
	}
	if q.Rest != "" {
		if q.Since != "" || q.Limit != 0 {
			return fleet.TurnsPage{}, errors.New("rest reads the rest of one cut turn and cannot be combined with since or limit")
		}
		return readTurnsRest(src.path, q.Rest, strings.TrimSuffix(filepath.Base(src.path), ".jsonl"))
	}
	page, err := readTurnsIdx(src.path, q.Since, limit, ref.ID, d.recIndex)
	if err != nil {
		return page, err
	}
	// The record is read BEFORE the screen, on purpose (muster #266): a prompt
	// answered between the two reads then costs this call a pending entry it
	// would have had, where the other order would show the same text twice, once
	// as pending and once as the turn the answer just made the runtime write.
	if scr, ok := d.captureForClassify(ctx, target.paneID); ok {
		if text, truncated, nonce, ok := pendingAgentText(scr); ok {
			page.Pending = &fleet.PendingTurn{
				ObservedAt: d.now().UTC(),
				Text:       text,
				Truncated:  truncated,
				Source:     fleet.PendingSourceScreen,
				Nonce:      nonce,
			}
		}
	}
	return page, nil
}

// sessionRecordSource resolves a session id to the record file that holds its
// conversation, applying the checks every content read owes before anything is
// opened (muster #258, #441): the session must exist (ErrNoSuchSession), a
// startedAt the caller supplied must match it (§5.4 — a recycled id must not
// hand one session's words to a caller who meant another's; ErrAmbiguousTarget),
// and the record must be identifiable (ErrNoTurnRecord). Turns and Record share
// it so the two routes cannot drift on what "this session's record" means.
func (d *Driver) sessionRecordSource(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (transcriptSource, *paneRow, error) {
	// muster #688: ask for the one session first. Only a listing of everything
	// can say there is no such session, or which session holds that
	// conversation, so a read that did not find it lists.
	var target *paneRow
	if row, ok, defaultUnread := d.sessionRow(ctx, driver.PassRecord, ref.ID); ok {
		target = &row
	} else {
		if defaultUnread {
			ctx = withoutDefaultRead(ctx)
		}
		rows, err := d.enumerateRowsOf(ctx, driver.PassRecord, ref.ID)
		if err != nil {
			return transcriptSource{}, nil, err
		}
		for i := range rows {
			if rows[i].session == ref.ID {
				target = &rows[i]
				break
			}
		}
		if target == nil {
			return transcriptSource{}, nil, d.noSuchSession(ctx, rows, ref.ID)
		}
	}
	// §5.4, before anything is read: a recycled id must not hand one session's
	// words to a caller who meant another's.
	if want := req.Expect.StartedAt; want != nil && !target.created.Equal(*want) {
		return transcriptSource{}, nil, fmt.Errorf(
			"%w: id %q now holds a session started at %s; the caller meant the one started at %s",
			fleet.ErrAmbiguousTarget, ref.ID, target.created.Format(time.RFC3339), want.Format(time.RFC3339))
	}

	// The row was listed just now, so its pid is the pane's: nothing below
	// lists again, and a conversation already verified for that process costs
	// no `ps`.
	src, ok := d.rememberedSource(ctx, ref, target)
	if !ok {
		live, liveOK := d.liveProcessSessionOfRow(ctx, target)
		src, ok = d.transcriptSourceFrom(ref, target, live, liveOK)
	}
	if !ok {
		return transcriptSource{}, nil, fmt.Errorf("%w: %q", fleet.ErrNoTurnRecord, ref.ID)
	}
	return src, target, nil
}

// readTurns answers one query against one record file. Split from Turns so the
// reading — the part that holds the boundary — is testable without a
// multiplexer.
func readTurns(path, since string, limit int) (fleet.TurnsPage, error) {
	return readTurnsIdx(path, since, limit, "", nil)
}

// readTurnsIdx is readTurns with the conversation's record index (muster #851):
// session names it and ix, when non-nil, answers which uuids occurred before the
// read's window without scanning the file back.
func readTurnsIdx(path, since string, limit int, session string, ix *recIndexStore) (fleet.TurnsPage, error) {
	conv := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	keep := func(line []byte, off int64) (fleet.Turn, string, bool) { return assistantTurn(line, conv, off) }
	turns, next, err := readOffsetEntries(path, since, turnsCursorVersion, limit, keep, assistantIDsBefore, session, ix)
	if err != nil {
		return fleet.TurnsPage{}, err
	}
	if turns == nil {
		turns = []fleet.Turn{}
	}
	return fleet.TurnsPage{Turns: turns, Next: next}, nil
}

// assistantIDsBefore reports which of ids are the uuid of an assistant turn
// recorded before `before` (muster #851): a repeated row whose first copy was
// already served is not served again.
func assistantIDsBefore(f *os.File, before int64, ids []string) (map[string]bool, error) {
	return lineIDsBefore(f, before, ids, func(line []byte) string {
		_, _, _, _, id, ok := assistantEntry(line)
		if !ok {
			return ""
		}
		return id
	})
}

// assistantTurn is assistantEntry reduced to the wire type of turns: no role,
// no kind, no model — Turn's boundary (docs/adr/258-assistant-turns-read.md) is
// the whole of its shape. The second result is the line's uuid, which one turn
// is keyed by (muster #851).
func assistantTurn(line []byte, conv string, lineOffset int64) (fleet.Turn, string, bool) {
	at, whole, _, id, ok := assistantEntryFull(line)
	if !ok {
		return fleet.Turn{}, "", false
	}
	text, truncated := capText(whole, fleet.MaxTurnTextBytes)
	t := fleet.Turn{At: at, Text: text, Truncated: truncated}
	if truncated {
		t.Rest = turnRestCursor(conv, lineOffset, len(text), whole)
	}
	return t, id, true
}

// readOffsetEntries answers one query against one append-only record file for any
// reader that can classify a line (keep). It is the part of turns and record
// that is subtle — partial last lines, the consumed offset, the tail window, the
// forward cap, the cursor — held once so the two routes cannot drift on it. What
// keep admits is the only thing that differs between them, and is where each
// route's boundary lives.
//
// cursorVersion names the cursor shape: a cursor issued for another route has
// another version and is refused as not a cursor this route issued.
func readOffsetEntries[T any](path, since, cursorVersion string, limit int, keep func([]byte, int64) (T, string, bool), before func(*os.File, int64, []string) (map[string]bool, error), session string, ix *recIndexStore) (entries []T, next string, err error) {
	conv := strings.TrimSuffix(filepath.Base(path), ".jsonl")

	f, err := os.Open(path)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", fleet.ErrNoTurnRecord, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", fleet.ErrNoTurnRecord, err)
	}
	size := info.Size()
	refresh := func() {}
	if ix != nil && session != "" {
		lookup := before
		refreshed := false
		refresh = func() {
			if !refreshed {
				refreshed = true
				ix.refresh(session, path, f, size)
			}
		}
		before = func(f *os.File, off int64, ids []string) (map[string]bool, error) {
			if prior, ok := ix.idsBefore(session, "", path, off, ids); ok {
				return prior, nil
			}
			return lookup(f, off, ids)
		}
	}

	if since != "" {
		off, err := readOffsetCursor(since, cursorVersion, conv)
		if err != nil {
			return nil, "", err
		}
		if off > size {
			return nil, "", fmt.Errorf(
				"%w: the cursor points past the end of this session's record (it was truncated or replaced since); read without `since` to start again",
				fleet.ErrAmbiguousTarget)
		}
		to := size
		if size-off > turnsScanMax {
			to = off + turnsScanMax
		}
		found, keys, consumed, err := scanEntries(f, off, to, limit, keep)
		if err != nil {
			return nil, "", err
		}
		if len(found) > 0 {
			refresh()
		}
		found, err = dropSeenBefore(f, off, found, keys, before)
		if err != nil {
			return nil, "", err
		}
		return found, offsetCursor(cursorVersion, conv, consumed), nil
	}

	// The most recent `limit` entries: widen a window back from the end until it
	// holds enough, the start of the file, or the ceiling.
	window := turnsTailStart
	for {
		start := size - window
		if start < 0 {
			start = 0
		}
		start, err = alignToLine(f, start)
		if err != nil {
			return nil, "", err
		}
		found, keys, consumed, err := scanEntries(f, start, size, 0, keep)
		if err != nil {
			return nil, "", err
		}
		if len(found) > 0 {
			refresh()
		}
		found, err = dropSeenBefore(f, start, found, keys, before)
		if err != nil {
			return nil, "", err
		}
		if len(found) >= limit || start == 0 || window >= turnsTailMax {
			if len(found) > limit {
				found = found[len(found)-limit:]
			}
			return found, offsetCursor(cursorVersion, conv, consumed), nil
		}
		window *= 4
		if window > turnsTailMax {
			window = turnsTailMax
		}
	}
}

// dropSeenBefore drops the entries whose key already occurred before the window
// began (muster #851): one key is one message, placed at its first copy, so a
// later copy beyond the window is either already sent (a cursor read) or left to
// the page that holds the first copy (a tail read, which widens when short).
func dropSeenBefore[T any](f *os.File, from int64, found []T, keys []string, before func(*os.File, int64, []string) (map[string]bool, error)) ([]T, error) {
	if from <= 0 || len(found) == 0 {
		return found, nil
	}
	var ids []string
	seen := map[string]bool{}
	for _, key := range keys {
		if key != "" && !seen[key] {
			seen[key] = true
			ids = append(ids, key)
		}
	}
	if len(ids) == 0 {
		return found, nil
	}
	prior, err := before(f, from, ids)
	if err != nil {
		return nil, err
	}
	if len(prior) == 0 {
		return found, nil
	}
	out := make([]T, 0, len(found))
	for i, entry := range found {
		if keys[i] != "" && prior[keys[i]] {
			continue
		}
		out = append(out, entry)
	}
	return out, nil
}

// scanEntries reads whole lines from [from, to) and returns the entries keep
// admits and the key each is deduplicated by (empty for none). One key met twice
// is one entry, in the place of its first copy, with the content of the last
// (muster #851). consumed is the offset just past the last line it finished
// with: a final line with no newline yet is the runtime mid-append and is left
// for the next read, never half-parsed. When max > 0 it stops after that many
// entries and consumed is the end of the last one, so the next page resumes
// exactly after it.
func scanEntries[T any](f *os.File, from, to int64, max int, keep func([]byte, int64) (T, string, bool)) (found []T, keys []string, consumed int64, err error) {
	consumed = from
	if to <= from {
		return nil, nil, consumed, nil
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, from, to-from), 64<<10)
	pos := from
	seen := map[string]int{}
	for {
		line, n, complete, rerr := readBoundedLine(r, recordLineLimit)
		if !complete {
			// EOF with no terminating newline (or a read error): not consumed.
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				return found, keys, consumed, rerr
			}
			return found, keys, consumed, nil
		}
		lineAt := pos
		pos += int64(n)
		consumed = pos
		if line != nil {
			if entry, key, ok := keep(line, lineAt); ok {
				if key != "" {
					if j, dup := seen[key]; dup {
						found[j] = entry
						continue
					}
					seen[key] = len(found)
				}
				found = append(found, entry)
				keys = append(keys, key)
				if max > 0 && len(found) >= max {
					return found, keys, consumed, nil
				}
			}
		}
	}
}

// readBoundedLine reads one newline-terminated line. n is the number of bytes
// consumed including the newline. line is nil when the line exceeded limit
// (it is drained and skipped, so one enormous entry cannot stall the reader or
// the memory). complete is false at EOF before a newline.
func readBoundedLine(r *bufio.Reader, limit int) (line []byte, n int, complete bool, err error) {
	var buf []byte
	over := false
	for {
		chunk, rerr := r.ReadSlice('\n')
		n += len(chunk)
		if !over {
			if len(buf)+len(chunk) > limit {
				over = true
				buf = nil
			} else {
				buf = append(buf, chunk...)
			}
		}
		switch {
		case rerr == nil:
			if over {
				return nil, n, true, nil
			}
			return buf[:len(buf)-1], n, true, nil
		case errors.Is(rerr, bufio.ErrBufferFull):
			continue
		default:
			return nil, n, false, rerr
		}
	}
}

// alignToLine moves start forward to the first byte of a line. start is already
// a line start when the byte before it is a newline (or it is 0).
func alignToLine(f *os.File, start int64) (int64, error) {
	if start <= 0 {
		return 0, nil
	}
	var b [1]byte
	if _, err := f.ReadAt(b[:], start-1); err != nil {
		return 0, err
	}
	if b[0] == '\n' {
		return start, nil
	}
	r := bufio.NewReader(io.NewSectionReader(f, start, 1<<62-start))
	skipped := int64(0)
	for {
		chunk, err := r.ReadSlice('\n')
		skipped += int64(len(chunk))
		if err == nil {
			return start + skipped, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		// No newline before EOF: no complete line lies ahead.
		fi, serr := f.Stat()
		if serr != nil {
			return 0, serr
		}
		return fi.Size(), nil
	}
}

// assistantTurnText is the turns allow-list's text: assistantEntry without the
// model. Kept as the name the turns tests and the boundary comments use.
func assistantTurnText(line []byte) (at time.Time, text string, truncated, ok bool) {
	at, text, _, truncated, _, ok = assistantEntry(line)
	return at, text, truncated, ok
}

// assistantEntry is the allow-list for the agent's own prose. ok is true only for
// an entry the runtime wrote as a top-level assistant message that holds text
// blocks. It serves turns (docs/adr/258-assistant-turns-read.md) and the
// assistant half of record (docs/adr/441-…) from one predicate, so the two
// cannot disagree about what the agent said.
func assistantEntry(line []byte) (at time.Time, text, model string, truncated bool, id string, ok bool) {
	at, whole, model, id, ok := assistantEntryFull(line)
	if !ok {
		return time.Time{}, "", "", false, "", false
	}
	text, truncated = capText(whole, fleet.MaxTurnTextBytes)
	return at, text, model, truncated, id, true
}

// assistantEntryFull is assistantEntry without the MaxTurnTextBytes cut: the
// whole joined text, for continuing a cut turn (muster #1019).
func assistantEntryFull(line []byte) (at time.Time, text, model, id string, ok bool) {
	var e struct {
		Type              string          `json:"type"`
		Timestamp         string          `json:"timestamp"`
		IsSidechain       bool            `json:"isSidechain"`
		IsMeta            bool            `json:"isMeta"`
		IsAPIErrorMessage bool            `json:"isApiErrorMessage"`
		UUID              json.RawMessage `json:"uuid"`
		Message           struct {
			Role    string          `json:"role"`
			Model   string          `json:"model"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(line, &e); err != nil {
		return time.Time{}, "", "", "", false
	}
	if e.Type != "assistant" || e.Message.Role != "assistant" {
		return time.Time{}, "", "", "", false
	}
	// A sub-agent's entries share the file's shape and are not this session's
	// agent speaking; the runtime's synthetic notices (an API error, a
	// placeholder) carry the model name "<synthetic>" and are the runtime
	// speaking. Neither is in the ruling.
	if e.IsSidechain || e.IsMeta || e.IsAPIErrorMessage || e.Message.Model == "" || e.Message.Model == "<synthetic>" {
		return time.Time{}, "", "", "", false
	}
	ts, err := time.Parse(time.RFC3339Nano, e.Timestamp)
	if err != nil {
		return time.Time{}, "", "", "", false
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(e.Message.Content, &blocks); err != nil {
		// A plain-string content, or any shape not a list of blocks, is not
		// something this reader has verified as agent text.
		return time.Time{}, "", "", "", false
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, b.Text)
		}
	}
	if len(parts) == 0 {
		return time.Time{}, "", "", "", false
	}
	text = strings.Join(parts, "\n\n")
	return ts.UTC(), text, e.Message.Model, rawString(e.UUID), true
}

// capText cuts s to at most max bytes on a rune boundary and says whether it cut.
func capText(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

const turnRestVersion = "turns-rest-1"

// turnRestCursor names one cut turn's continuation (muster #1019): the
// conversation, the record line it came from, the UTF-8 byte offset where the
// client stopped and a digest of the whole joined text, so a rewritten or
// replaced line is refused rather than read as a different turn.
func turnRestCursor(conv string, lineOffset int64, textOffset int, whole string) string {
	raw := turnRestVersion + "|" + conv + "|" + strconv.FormatInt(lineOffset, 10) + "|" +
		strconv.Itoa(textOffset) + "|" + driver.TurnDigest(whole)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

type turnRest struct {
	conv       string
	lineOffset int64
	textOffset int
	digest     string
}

func readTurnRest(cursor, conv string) (turnRest, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return turnRest{}, errors.New("rest is not a continuation cursor this API issued")
	}
	parts := strings.Split(string(raw), "|")
	if len(parts) != 5 || parts[0] != turnRestVersion {
		return turnRest{}, errors.New("rest is not a continuation cursor this API issued")
	}
	lineOffset, err1 := strconv.ParseInt(parts[2], 10, 64)
	textOffset, err2 := strconv.Atoi(parts[3])
	if err1 != nil || err2 != nil || lineOffset < 0 || textOffset <= 0 || parts[4] == "" {
		return turnRest{}, errors.New("rest is not a continuation cursor this API issued")
	}
	if parts[1] != conv {
		return turnRest{}, fmt.Errorf(
			"%w: the continuation cursor was issued for another conversation; this session's record has been replaced since (a /clear or a relaunch). Read turns again to start from a fresh page",
			fleet.ErrAmbiguousTarget)
	}
	return turnRest{conv: parts[1], lineOffset: lineOffset, textOffset: textOffset, digest: parts[4]}, nil
}

// readTurnsRest reads the next chunk of the record line a continuation cursor
// names, refusing a line that no longer holds the text the cursor was cut from.
func readTurnsRest(path, rest, conv string) (fleet.TurnsPage, error) {
	cur, err := readTurnRest(rest, conv)
	if err != nil {
		return fleet.TurnsPage{}, err
	}
	f, err := os.Open(path)
	if err != nil {
		return fleet.TurnsPage{}, fmt.Errorf("%w: %v", fleet.ErrNoTurnRecord, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fleet.TurnsPage{}, fmt.Errorf("%w: %v", fleet.ErrNoTurnRecord, err)
	}
	if cur.lineOffset >= info.Size() {
		return fleet.TurnsPage{}, fmt.Errorf(
			"%w: the continuation cursor points past the end of this session's record (it was truncated or replaced since); read the turns again from a fresh page (without `since` or `rest`)",
			fleet.ErrAmbiguousTarget)
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, cur.lineOffset, info.Size()-cur.lineOffset), 64<<10)
	line, _, complete, rerr := readBoundedLine(r, recordLineLimit)
	if !complete || (rerr != nil && !errors.Is(rerr, io.EOF)) {
		return fleet.TurnsPage{}, fmt.Errorf(
			"%w: the line the continuation cursor names is no longer complete",
			fleet.ErrAmbiguousTarget)
	}
	at, whole, _, _, ok := assistantEntryFull(line)
	if !ok || driver.TurnDigest(whole) != cur.digest {
		return fleet.TurnsPage{}, fmt.Errorf(
			"%w: the turn the continuation cursor names has changed since the cursor was issued",
			fleet.ErrAmbiguousTarget)
	}
	chunk, end, ok := driver.TurnChunk(whole, cur.textOffset)
	if !ok {
		return fleet.TurnsPage{}, errors.New("rest is not a continuation cursor this API issued")
	}
	more := end < len(whole)
	t := fleet.Turn{At: at, Text: chunk, Truncated: more, Offset: cur.textOffset}
	if more {
		t.Rest = turnRestCursor(conv, cur.lineOffset, end, whole)
	}
	return fleet.TurnsPage{Turns: []fleet.Turn{t}}, nil
}

func turnsCursor(conv string, offset int64) string {
	return offsetCursor(turnsCursorVersion, conv, offset)
}

// offsetCursor is the token both routes issue: a version that names the route's
// cursor shape, the conversation it was issued against, and a byte offset.
func offsetCursor(version, conv string, offset int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(version + "|" + conv + "|" + strconv.FormatInt(offset, 10)))
}

// readTurnsCursor returns the offset a turns cursor names, provided it was
// issued against this same conversation.
func readTurnsCursor(cursor, conv string) (int64, error) {
	return readOffsetCursor(cursor, turnsCursorVersion, conv)
}

// readOffsetCursor returns the offset a cursor names, provided it carries
// version (a cursor issued for another route is not one this route issued) and
// was issued against this same conversation.
func readOffsetCursor(cursor, version, conv string) (int64, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, errors.New("since is not a cursor this API issued")
	}
	parts := strings.SplitN(string(raw), "|", 3)
	if len(parts) != 3 || parts[0] != version {
		return 0, errors.New("since is not a cursor this API issued")
	}
	off, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || off < 0 {
		return 0, errors.New("since is not a cursor this API issued")
	}
	if parts[1] != conv {
		return 0, fmt.Errorf(
			"%w: the cursor was issued for another conversation; this session's record has been replaced since (a /clear or a relaunch). Read the turns again from a fresh page (without `since` or `rest`) to start again",
			fleet.ErrAmbiguousTarget)
	}
	return off, nil
}
