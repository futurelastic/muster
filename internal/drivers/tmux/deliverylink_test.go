package tmux

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// memLinks is the link store a driver test uses. facts says who made each
// delivery, which the real store reads from the input audit.
type memLinks struct {
	mu    sync.Mutex
	n     int
	links map[string]driver.DeliveryLink
	facts map[string]string
}

func newMemLinks() *memLinks {
	return &memLinks{links: map[string]driver.DeliveryLink{}, facts: map[string]string{}}
}

func (m *memLinks) PutLink(l driver.DeliveryLink) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l.ID == "" {
		m.n++
		l.ID = "link-" + intToStr(1000+m.n)
	}
	m.links[l.ID] = l
	return l.ID
}

func (m *memLinks) RemoveLink(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.links, id)
}

func (m *memLinks) Links(conversation, run string) []driver.DeliveryLink {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []driver.DeliveryLink
	for _, l := range m.links {
		if (conversation != "" && l.Conversation == conversation) || (run != "" && l.Run == run) {
			out = append(out, l)
		}
	}
	slices.SortFunc(out, func(a, b driver.DeliveryLink) int { return strings.Compare(a.ID, b.ID) })
	return out
}

func (m *memLinks) SameSender(a, b string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return a == b || (m.facts[a] != "" && m.facts[a] == m.facts[b])
}

func (m *memLinks) all() []driver.DeliveryLink {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []driver.DeliveryLink
	for _, l := range m.links {
		out = append(out, l)
	}
	slices.SortFunc(out, func(a, b driver.DeliveryLink) int { return strings.Compare(a.ID, b.ID) })
	return out
}

const linkConv = "11111111-1111-4111-8111-111111111111"

// linkRig is a session whose "runtime" writes its transcript when the submit key
// arrives: what it writes is the test's to say.
type linkRig struct {
	*conversationRig
	d     *Driver
	store *memLinks
	ref   fleet.SessionRef

	mu     sync.Mutex
	pasted string
	// onSubmit is what the runtime does with the pasted text. The default is an
	// idle submit: one `user` line with its own id.
	onSubmit func(text string)
	seq      int
}

func newLinkRig(t *testing.T) *linkRig {
	t.Helper()
	r := &linkRig{conversationRig: newConversationRig(t), store: newMemLinks(),
		ref: fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}}
	r.processRecord(100, linkConv, "/work/alpha", processStart)
	r.onSubmit = func(text string) { r.userLine(text) }
	r.restart()
	return r
}

// restart is a new driver over the same session, transcript and links.
func (r *linkRig) restart() {
	r.d = New("testbox",
		withExec(r.exec),
		withPSExec(r.ps.exec),
		withNonce(func() string { return testNonce }),
		withClock(time.Now),
		WithRecordRoot(r.records),
		WithProcessSessionsRoot(r.sessions),
	)
	r.d.SetDeliveryLinks(r.store)
}

func (r *linkRig) exec(ctx context.Context, name string, args ...string) ([]byte, error) {
	for i, a := range args {
		if a == "load-buffer" && i+3 < len(args) {
			if raw, err := os.ReadFile(args[i+3]); err == nil {
				r.mu.Lock()
				r.pasted = string(raw)
				r.mu.Unlock()
			}
		}
	}
	out, err := r.mux.exec(ctx, name, args...)
	if isSubmitKeystroke(args) {
		r.mux.mu.Lock()
		swallowed := r.mux.swallowSubmit
		r.mux.mu.Unlock()
		r.mu.Lock()
		text := r.pasted
		r.mu.Unlock()
		if !swallowed && r.onSubmit != nil {
			r.onSubmit(text)
		}
	}
	return out, err
}

func (r *linkRig) path() string {
	return filepath.Join(r.records, recordDirFor("/work/alpha"), linkConv+".jsonl")
}

// write appends transcript lines, creating the file as the runtime does at its
// first turn.
func (r *linkRig) write(lines ...map[string]any) {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Dir(r.path()), 0o755); err != nil {
		r.t.Fatal(err)
	}
	f, err := os.OpenFile(r.path(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		r.t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		if _, err := f.WriteString(mustJSONLine(r.t, l) + "\n"); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *linkRig) uuid() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	return "u-" + intToStr(1000+r.seq)
}

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z07:00") }

func userLineAt(uuid, text string, at time.Time) map[string]any {
	return map[string]any{"type": "user", "uuid": uuid, "sessionId": linkConv, "timestamp": stamp(at),
		"message": map[string]any{"role": "user", "content": text}}
}

func (r *linkRig) userLine(text string) {
	r.write(userLineAt(r.uuid(), text, time.Now()))
}

func enqueueLine(text string, at time.Time) map[string]any {
	return map[string]any{"type": "queue-operation", "operation": "enqueue", "content": text,
		"sessionId": linkConv, "timestamp": stamp(at)}
}

// queuedLine is the entry of a queued message: it repeats its enqueue's time.
func queuedLine(uuid, text string, sent time.Time) map[string]any {
	l := userLineAt(uuid, text, sent.Add(40*time.Millisecond))
	l["promptSource"] = "queued"
	l["sentAtMs"] = sent.UnixMilli()
	return l
}

// absorbedLine is the entry of a message the running turn took in.
func absorbedLine(text string, sent time.Time) map[string]any {
	return map[string]any{"type": "attachment", "uuid": "att", "timestamp": stamp(sent), "sessionId": linkConv,
		"attachment": map[string]any{"type": "queued_command", "prompt": text, "commandMode": "prompt",
			"timestamp": stamp(sent), "origin": map[string]any{"kind": "human"}}}
}

func (r *linkRig) send(delivery, text string, opts ...func(*driver.SendOptions)) fleet.DeliveryReceipt {
	r.t.Helper()
	o := driver.SendOptions{Submit: true, Route: fleet.RouteTerminal, DeliveryID: delivery}
	for _, f := range opts {
		f(&o)
	}
	got, err := r.d.Send(context.Background(), testCaller, r.ref, text, o)
	if err != nil {
		r.t.Fatal(err)
	}
	return got
}

func resume(o *driver.SendOptions) { o.ResumeIfStranded = true }

// entries is the user text entries of the session's record.
func (r *linkRig) entries() []fleet.RecordMessage {
	r.t.Helper()
	page, err := r.d.Record(context.Background(), testCaller, r.ref, fleet.RecordQuery{})
	if err != nil {
		r.t.Fatal(err)
	}
	var out []fleet.RecordMessage
	for _, m := range page.Messages {
		if m.Kind == fleet.RecordKindText && m.Role == fleet.RecordRoleUser {
			out = append(out, m)
		}
	}
	return out
}

// who says what each entry reads: the delivery it names, "unknown", or "-".
func who(entries []fleet.RecordMessage) string {
	var out []string
	for _, m := range entries {
		switch {
		case m.Delivery != "":
			out = append(out, m.Delivery)
		case m.Sender != nil:
			out = append(out, string(m.Sender.Kind))
		default:
			out = append(out, "-")
		}
	}
	return strings.Join(out, " ")
}

func (r *linkRig) wantWho(want string) {
	r.t.Helper()
	if got := who(r.entries()); got != want {
		r.t.Errorf("entries read %q, want %q\nlinks: %+v", got, want, r.store.all())
	}
}

// The first message of a session: the runtime has written no file yet, and
// writes it after the screen already confirmed the submit.
func TestDeliveryLink_FirstMessageWithNoTranscript(t *testing.T) {
	r := newLinkRig(t)
	var wg sync.WaitGroup
	wg.Add(1)
	r.onSubmit = func(text string) {
		go func() {
			defer wg.Done()
			time.Sleep(400 * time.Millisecond)
			r.userLine(text)
		}()
	}
	r.send("d1", "the first message")
	wg.Wait()
	r.wantWho("d1")
}

// Two senders, the same words: one queued mid-turn and absorbed, one submitted
// idle, one queued and dequeued as a user line.
func TestDeliveryLink_SameTextEachItsOwn(t *testing.T) {
	r := newLinkRig(t)
	r.write(userLineAt("typed-before", "ok", time.Now().Add(-time.Minute)))

	var sent time.Time
	r.onSubmit = func(text string) {
		sent = time.Now()
		r.write(enqueueLine(text, sent))
	}
	r.send("a", "ok")
	r.write(absorbedLine("ok", sent))
	// Two send times closer than the read's window would fit both links, which
	// reads unknown; a real send takes longer than that.
	time.Sleep(2 * linkSendTimeSlack)

	r.onSubmit = func(text string) { r.userLine(text) }
	r.send("b", "ok")
	time.Sleep(2 * linkSendTimeSlack)

	r.onSubmit = func(text string) {
		sent = time.Now()
		r.write(enqueueLine(text, sent), queuedLine("q-1", text, sent))
	}
	r.send("c", "ok")

	// A person types the same words afterwards.
	time.Sleep(60 * time.Millisecond)
	r.write(userLineAt("typed-after", "ok", time.Now()))

	r.wantWho("- a b c -")
}

// A message somebody queued before this write leaves the queue after it: its
// entry carries the same words and is not this write's.
func TestDeliveryLink_AnEarlierQueuedCopyIsNotTaken(t *testing.T) {
	r := newLinkRig(t)
	earlier := time.Now().Add(-time.Second)
	r.write(enqueueLine("ok", earlier))
	// It leaves the queue now, after this write: only its send time is older.
	r.onSubmit = func(text string) {
		l := queuedLine("q-old", text, earlier)
		l["timestamp"] = stamp(time.Now())
		r.write(l)
	}
	r.send("a", "ok")
	r.wantWho("unknown") // never "a": its own line has not been seen
}

// Two links whose send times both fit an entry, and whose senders differ, name
// nobody.
func TestDeliveryLink_TwoFittingLinksReadUnknown(t *testing.T) {
	r := newLinkRig(t)
	sent := time.Now()
	for _, d := range []string{"a", "b"} {
		r.store.PutLink(driver.DeliveryLink{Delivery: d, Runtime: r.d.runtime, Conversation: linkConv,
			TextSHA256: linkText("ok"), Written: sent.Add(-time.Second), SentAt: sent})
	}
	r.write(absorbedLine("ok", sent))
	r.wantWho("unknown")
}

// Screen-only confirmation, two candidates, and a queued line with no send time:
// each leaves the link unproven, which reads unknown and names nobody.
func TestDeliveryLink_UnprovenReadsUnknown(t *testing.T) {
	t.Run("two candidates", func(t *testing.T) {
		r := newLinkRig(t)
		r.onSubmit = func(text string) { r.userLine(text); r.userLine(text) }
		r.send("a", "ok")
		r.wantWho("unknown unknown")
	})
	t.Run("no send time", func(t *testing.T) {
		r := newLinkRig(t)
		r.write(userLineAt("x", "before", time.Now()))
		r.onSubmit = func(text string) {
			l := userLineAt("q", text, time.Now())
			l["promptSource"] = "queued"
			r.write(l)
		}
		r.send("a", "ok")
		r.wantWho("- unknown")
	})
	t.Run("nothing at the submit", func(t *testing.T) {
		r := newLinkRig(t)
		r.write(userLineAt("x", "before", time.Now()))
		r.onSubmit = nil
		r.send("a", "ok")
		r.userLine("ok")
		r.wantWho("- unknown")
	})
}

// A's write never showed, B's submit was lost: the line that arrives is A's, and
// it must never read as B.
func TestDeliveryLink_LateCopyOfAnUnprovenSend(t *testing.T) {
	r := newLinkRig(t)
	r.write(userLineAt("x", "before", time.Now()))
	r.onSubmit = nil
	r.send("a", "ok")
	r.onSubmit = func(string) { r.userLine("ok") } // A's line, arriving late
	r.send("b", "ok")
	r.wantWho("- unknown")
}

// The same, when A's write had no conversation to name yet: only the session run
// ties the two, and that is enough.
func TestDeliveryLink_UnnamedFirstMessageNeverReadsAsB(t *testing.T) {
	r := newLinkRig(t)
	if err := os.Remove(filepath.Join(r.sessions, "100.json")); err != nil {
		t.Fatal(err)
	}
	r.onSubmit = nil
	r.send("a", "ok")
	r.processRecord(100, linkConv, "/work/alpha", processStart)
	r.onSubmit = func(string) { r.userLine("ok") } // A's line, arriving late
	r.send("b", "ok")
	r.wantWho("unknown")
}

// The same facts twice: the late line is that sender's either way.
func TestDeliveryLink_LateCopyOfTheSameSenderIsNamed(t *testing.T) {
	r := newLinkRig(t)
	r.store.facts["a"], r.store.facts["a2"] = "A", "A"
	r.write(userLineAt("x", "before", time.Now()))
	r.onSubmit = nil
	r.send("a", "ok")
	r.onSubmit = func(text string) { r.userLine(text) }
	r.send("a2", "ok")
	r.wantWho("- a2")
}

// A queued message handed back and cleared, then the same words from another
// sender: the second is its own.
func TestDeliveryLink_HandedBackThenAnotherSender(t *testing.T) {
	r := newLinkRig(t)
	r.onSubmit = func(text string) { r.write(enqueueLine(text, time.Now())) }
	r.send("a", "ok")
	// The runtime hands it back to the composer, unsent; B replaces it.
	r.mux.setCapture("%1", "  earlier output\n"+rule+"\n❯ ok\n"+rule+"\n  ⏵⏵ auto mode on")
	time.Sleep(60 * time.Millisecond)
	r.onSubmit = func(text string) { r.userLine(text) }
	got := r.send("b", "ok", func(o *driver.SendOptions) { o.ReplaceIfStranded = true })
	if got.Outcome != fleet.OutcomeQueued {
		t.Fatalf("outcome = %s (%s)", got.Outcome, got.Reason)
	}
	r.wantWho("b")
	if n := len(r.store.all()); n != 1 {
		t.Errorf("%d links kept, want only B's: %+v", n, r.store.all())
	}
}

func TestDeliveryLink_RestartThenAnotherSender(t *testing.T) {
	r := newLinkRig(t)
	r.onSubmit = func(text string) { r.write(enqueueLine(text, time.Now())) }
	r.send("a", "ok")
	r.restart()
	time.Sleep(60 * time.Millisecond)
	r.onSubmit = func(text string) { r.userLine(text) }
	r.send("b", "ok")
	r.wantWho("b")
}

// Several messages handed back and submitted as one match no link.
func TestDeliveryLink_HandedBackJoinedHasNoSender(t *testing.T) {
	r := newLinkRig(t)
	r.onSubmit = func(text string) { r.write(enqueueLine(text, time.Now())) }
	r.send("a", "first words")
	r.send("b", "second words")
	r.userLine("first words\nsecond words")
	r.wantWho("-")
}

func TestDeliveryLink_WrappedPasteIsLinked(t *testing.T) {
	long := "a long message with a tab\there " + strings.Repeat("and more words ", 80)
	from := &fleet.MessageFrom{Agent: "helper", Session: "s-1"}
	wrap := func(s string) string {
		return "\n<pasted_content id=\"7\">\n" + strings.ReplaceAll(s, "\t", "    ") + " \n</pasted_content id=\"7\">"
	}
	for _, mode := range []string{"idle", "mid-turn"} {
		t.Run(mode, func(t *testing.T) {
			r := newLinkRig(t)
			var sent time.Time
			r.onSubmit = func(text string) {
				sent = time.Now()
				if mode == "idle" {
					r.userLine(wrap(text))
					return
				}
				r.write(enqueueLine(wrap(text), sent), queuedLine("q-1", wrap(text), sent))
			}
			r.send("a", long, func(o *driver.SendOptions) { o.From = from })
			entries := r.entries()
			if who(entries) != "a" {
				t.Fatalf("entries read %q, want a\nlinks: %+v", who(entries), r.store.all())
			}
			line := entries[0].LabelLine
			if line != driver.FromLine(from, 0) || line == "" {
				t.Errorf("labelLine = %q, want the service's own line %q", line, driver.FromLine(from, 0))
			}
			if !strings.Contains(entries[0].Text, line) {
				t.Errorf("labelLine %q is not in the entry's text", line)
			}
		})
	}
}

// A transcript that keeps only the collapsed marker names no text.
func TestDeliveryLink_BareMarkerIsNotLinked(t *testing.T) {
	r := newLinkRig(t)
	r.write(userLineAt("x", "before", time.Now()))
	r.onSubmit = func(string) { r.userLine("[Pasted text #1]") }
	r.send("a", "one line only")
	r.wantWho("- -")
}

// A slash command this service delivered keeps its sender, whichever line the
// runtime writes for it (muster #881).
func TestDeliveryLink_ASlashCommandKeepsItsSender(t *testing.T) {
	relay := func(o *driver.SendOptions) { o.HumanRelay = true }
	markup := func(text string) string {
		name, args, _ := strings.Cut(text, " ")
		return skillMarkup(name, args)
	}
	t.Run("submitted idle", func(t *testing.T) {
		r := newLinkRig(t)
		r.write(userLineAt("before", "before", time.Now().Add(-time.Minute)))
		r.onSubmit = func(text string) { r.userLine(markup(text)) }
		r.send("d1", "/some-skill one two", relay)
		r.wantWho("- d1")
	})
	t.Run("queued mid-turn", func(t *testing.T) {
		r := newLinkRig(t)
		r.write(userLineAt("before", "before", time.Now().Add(-time.Minute)))
		r.onSubmit = func(text string) {
			sent := time.Now()
			r.write(enqueueLine(text, sent), queuedLine("q-1", markup(text), sent))
		}
		r.send("d1", "/some-skill", relay)
		r.wantWho("- d1")
	})
	t.Run("run by the runtime itself", func(t *testing.T) {
		r := newLinkRig(t)
		r.write(userLineAt("before", "before", time.Now().Add(-time.Minute)))
		r.onSubmit = func(text string) {
			at := stamp(time.Now())
			r.write(
				map[string]any{"type": "system", "subtype": "local_command", "uuid": "echo", "sessionId": linkConv, "timestamp": at,
					"content": builtinMarkup("/rename", "new name")},
				map[string]any{"type": "system", "subtype": "local_command", "uuid": "result", "sessionId": linkConv, "timestamp": at,
					"content":    "<local-command-stdout>Session renamed</local-command-stdout>",
					"commandRun": map[string]any{"command": "rename", "args": "new name"}})
		}
		r.send("d1", "/rename new name", relay)
		r.wantWho("- d1")
	})
	t.Run("the first message, its line written after the screen confirmed", func(t *testing.T) {
		r := newLinkRig(t)
		var wg sync.WaitGroup
		wg.Add(1)
		r.onSubmit = func(text string) {
			go func() {
				defer wg.Done()
				time.Sleep(400 * time.Millisecond)
				r.userLine(markup(text))
			}()
		}
		r.send("d1", "/some-skill", relay)
		wg.Wait()
		r.wantWho("d1")
	})
}

// The poll for a first message's line waits for nothing that cannot be there.
func TestDeliveryLink_ThePollNeverDelaysWhatCannotUseIt(t *testing.T) {
	timed := func(r *linkRig, text string) time.Duration {
		start := time.Now()
		r.send("a", text)
		return time.Since(start)
	}
	t.Run("a slash command", func(t *testing.T) {
		r := newLinkRig(t)
		r.onSubmit = nil
		relay := func(o *driver.SendOptions) { o.HumanRelay = true }
		start := time.Now()
		r.send("a", "/help", relay)
		if took := time.Since(start); took > submitConfirmWindow/2 {
			t.Errorf("a slash command waited %v", took)
		}
	})
	t.Run("a caller waiting with priority", func(t *testing.T) {
		r := newLinkRig(t)
		r.onSubmit = func(string) { r.d.preemptCounter(r.ref.ID).Add(1) }
		if took := timed(r, "hello"); took > submitConfirmWindow/2 {
			t.Errorf("the poll held the lock for %v against a waiting respond", took)
		}
	})
	t.Run("the wait itself", func(t *testing.T) {
		r := newLinkRig(t)
		r.onSubmit = nil
		if took := timed(r, "hello"); took < submitConfirmWindow/2 {
			t.Errorf("a first message was not waited for (%v): the two cases above prove nothing", took)
		}
	})
}

// A strand this driver finishes keeps the first delivery; another sender
// finishing it makes it nobody's.
func TestDeliveryLink_Resume(t *testing.T) {
	for _, c := range []struct {
		name, resumedBy, want string
	}{
		{"finished by the service", "", "a"},
		{"the same sender", "a2", "a"},
		{"another sender", "b", "unknown"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newLinkRig(t)
			r.store.facts["a"], r.store.facts["a2"], r.store.facts["b"] = "A", "A", "B"
			r.mux.swallowSubmit = true
			if got := r.send("a", "stranded words"); got.Outcome != fleet.OutcomeUnknown {
				t.Fatalf("setup: outcome = %s", got.Outcome)
			}
			r.mux.mu.Lock()
			r.mux.swallowSubmit = false
			r.mux.mu.Unlock()
			got := r.send(c.resumedBy, "stranded words", resume)
			if got.Outcome != fleet.OutcomeQueued {
				t.Fatalf("outcome = %s (%s)", got.Outcome, got.Reason)
			}
			r.wantWho(c.want)
			if n := len(r.store.all()); n != 1 {
				t.Errorf("%d links, want the write's one: %+v", n, r.store.all())
			}
		})
	}
}

// A strand from before links has none, and finishing it makes none.
func TestDeliveryLink_ResumeOfUnlinkedTextCreatesNone(t *testing.T) {
	r := newLinkRig(t)
	r.d.links = nil
	r.mux.swallowSubmit = true
	r.send("a", "stranded words")
	r.mux.mu.Lock()
	r.mux.swallowSubmit = false
	r.mux.mu.Unlock()
	r.d.links = r.store
	r.send("b", "stranded words", resume)
	if n := len(r.store.all()); n != 0 {
		t.Errorf("a resume created %d links: %+v", n, r.store.all())
	}
	r.wantWho("-")
}

// An opening prompt has no delivery: its entry names nobody, and the same words
// finished by another sender do not claim it.
func TestDeliveryLink_OpeningPromptConsumesItsEntry(t *testing.T) {
	r := newLinkRig(t)
	r.send("", "open with this")
	r.wantWho("-")

	r2 := newLinkRig(t)
	r2.mux.swallowSubmit = true
	r2.send("", "open with this")
	r2.mux.mu.Lock()
	r2.mux.swallowSubmit = false
	r2.mux.mu.Unlock()
	r2.send("b", "open with this", resume)
	r2.wantWho("unknown")
}

// Discarding the text ends its link.
func TestDeliveryLink_DiscardEndsTheLink(t *testing.T) {
	r := newLinkRig(t)
	r.mux.swallowSubmit = true
	r.send("a", "stranded words")
	if len(r.store.all()) != 1 {
		t.Fatalf("setup: links %+v", r.store.all())
	}
	read, err := r.d.Composer(context.Background(), testCaller, r.ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.Discard(context.Background(), testCaller, r.ref, read.ComposerDigest, driver.DiscardOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := len(r.store.all()); n != 0 {
		t.Errorf("%d links left after the text was discarded: %+v", n, r.store.all())
	}
}

// Links follow the conversation, not the session's name, pane or start: a
// relaunch or a rename reads the same.
func TestDeliveryLink_KeyedByConversation(t *testing.T) {
	r := newLinkRig(t)
	r.send("a", "hello", func(o *driver.SendOptions) { o.From = &fleet.MessageFrom{Agent: "helper"} })
	before := r.entries()

	r.mux.mu.Lock()
	r.mux.sessions[0].name, r.mux.sessions[0].paneID, r.mux.sessions[0].created = "renamed", "%9", 1785699999
	r.mux.captures["%9"] = r.mux.captures["%1"]
	r.mux.mu.Unlock()
	r.ref.ID = "renamed"
	r.restart()

	after := r.entries()
	if who(before) != "a" || who(after) != "a" || before[0].LabelLine != after[0].LabelLine {
		t.Errorf("before %q %q, after %q %q", who(before), before[0].LabelLine, who(after), after[0].LabelLine)
	}
}

// A person presses Enter on a stuck text: it is not known that the strand's
// sender submitted it, so it reads unknown, never that sender.
func TestDeliveryLink_APersonSubmittingAStrandReadsUnknown(t *testing.T) {
	r := newLinkRig(t)
	r.mux.swallowSubmit = true
	r.send("a", "stranded words")
	r.userLine("stranded words")
	r.wantWho("unknown")
}

// Identical words typed while this write waits to be picked out leave two
// candidates, and neither entry names the sender.
func TestDeliveryLink_TypedWhileOursWaits(t *testing.T) {
	r := newLinkRig(t)
	r.onSubmit = func(text string) {
		r.userLine(text) // a person, the same words
		r.userLine(text) // ours
	}
	r.send("a", "ok")
	r.wantWho("unknown unknown")
}

// Identical words typed before and after ours name nobody.
func TestDeliveryLink_TypedTextIsNotLinked(t *testing.T) {
	r := newLinkRig(t)
	r.userLine("ok")
	r.send("a", "ok")
	time.Sleep(2 * linkSendTimeSlack)
	r.userLine("ok")
	r.wantWho("- a -")
}

// A send with no sender to write, and a proven person on a machine that prints
// no person line: the entry names its delivery and no label line.
func TestDeliveryLink_NoLabelLine(t *testing.T) {
	r := newLinkRig(t)
	r.send("a", "bare words", func(o *driver.SendOptions) { o.From, o.HumanRelay = nil, true })
	entries := r.entries()
	if who(entries) != "a" || entries[0].LabelLine != "" {
		t.Errorf("entries read %q, labelLine %q, want a and none\nlinks: %+v", who(entries), entries[0].LabelLine, r.store.all())
	}
}

// A queued message handed back and joined to more typing keeps its send time:
// the time alone names nobody, the words have to be the ones delivered.
func TestDeliveryLink_ASendTimeOverOtherWordsNamesNobody(t *testing.T) {
	r := newLinkRig(t)
	var sent time.Time
	r.onSubmit = func(text string) {
		sent = time.Now()
		r.write(enqueueLine(text, sent))
	}
	r.send("a", "first words")
	r.write(queuedLine("q-1", "first words\nand something typed", sent))
	r.wantWho("-")
}
