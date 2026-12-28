// Package nextturn is the handover of a message that waits for a session's next
// turn (muster #749): a directory per session that the service puts labelled
// messages into and whatever delivers them takes them out of.
//
// # Why a directory
//
// The taker is not always the service. On the terminal runtime it is a hook the
// engine runs inside its own turn, a separate process that must work while the
// service is restarting. So the handover is files, and every step is a rename,
// which exactly one of two contenders wins:
//
//	box/wait/   staged, not written anywhere. Withdrawing one here is final.
//	box/taken/  claimed for a write. Not yet proven to have reached the session.
//	box/done/   the result, kept until the service has read it.
//
// A listing of a folder can miss a file that is being renamed, so "it is in none
// of them" does not say there never was such a message. box/staged-<id> does: it
// is written once the message is queued, and no step moves it.
//
// A message expired in wait/ is never taken. A message in taken/ is past the
// point of being withdrawn, and is never offered more than MaxOffers times.
//
// # What the session may write
//
// Only box/. The spool's own directory, above it, is the service's: whose it is
// and what the session is started with are kept there, out of a sandboxed
// session's reach. Nothing in box/ is believed beyond what it says about the
// session's own messages (fs.go).
package nextturn

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	fleet "github.com/futurelastic/muster"
)

// MaxOffers bounds how often one message is handed to a session that does not
// show it: after this many the result is unknown, never a further copy.
const MaxOffers = 2

// retiredName marks a spool whose run is over. It is beside the box, so the
// session cannot set or clear it, and its time is when the run ended.
const retiredName = "retired"

// unsettledFor is how long a spool that still holds messages or results is kept
// after its run ended, for the service to read how they ended.
const unsettledFor = 48 * time.Hour

const (
	boxName   = "box"
	waitDir   = boxName + "/wait"
	takenDir  = boxName + "/taken"
	doneDir   = boxName + "/done"
	readyName = boxName + "/ready"
)

// Message is one waiting message. Text is the whole block the session is given,
// its sender's line included.
type Message struct {
	ID        string    `json:"id"`
	Seq       int64     `json:"seq"`
	Text      string    `json:"text"`
	ExpiresAt time.Time `json:"expiresAt"`
	// Delivery is the input-audit id of the send that staged the message, so a
	// driver can name it in the record it keeps of what was written.
	Delivery string `json:"delivery,omitempty"`
	// Offers counts the takes that have been made of this message.
	Offers int `json:"offers,omitempty"`
}

// Taken is a message claimed for a write, with what proves whether it arrived.
type Taken struct {
	Message
	// Marker is a string the write carries, to look for in the transcript after
	// Offset.
	Marker     string `json:"marker,omitempty"`
	Transcript string `json:"transcript,omitempty"`
	Offset     int64  `json:"offset,omitempty"`
}

// Result is how one message ended.
type Result struct {
	ID      string        `json:"id"`
	Outcome fleet.Outcome `json:"outcome"`
	Reason  string        `json:"reason,omitempty"`
}

// Spool is one session's directory.
type Spool struct{ Dir string }

// Box is the part of the spool a sandboxed session is granted to write.
func (s Spool) Box() string { return filepath.Join(s.Dir, boxName) }

// open returns the spool confined: nothing reached through it leaves Dir.
func (s Spool) open() (*os.Root, error) { return os.OpenRoot(s.Dir) }

// Prepare makes the directory.
func (s Spool) Prepare() error {
	err := os.MkdirAll(s.Dir, 0o700)
	if err == nil {
		var r *os.Root
		if r, err = s.open(); err == nil {
			defer r.Close()
			for _, d := range []string{boxName, waitDir, takenDir, doneDir} {
				if err = mkdir(r, d); err != nil {
					break
				}
			}
		}
	}
	if err != nil {
		return fmt.Errorf("nextturn: preparing the spool: %w", err)
	}
	return nil
}

// NewID is a random name for a take or a spool.
func NewID(prefix string) string {
	var b [8]byte
	// crypto/rand.Read does not fail: it ends the process rather than hand back
	// anything that can be guessed, which a marker must never be.
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

func fileName(seq int64, id string) string { return fmt.Sprintf("%020d-%s.json", seq, id) }

// find returns the name of id's file in one of the box's folders, "" when there
// is none. An error means the folder could not be searched.
func find(r *os.Root, dir, id string) (string, error) {
	names, err := list(r, dir)
	for _, name := range names {
		if strings.HasSuffix(name, "-"+id+".json") {
			return dir + "/" + name, nil
		}
	}
	return "", err
}

func readJSON(r *os.Root, name string, max int64, into any) error {
	raw, err := readFile(r, name, max)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}

func writeJSON(r *os.Root, name string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeFile(r, name, raw)
}

// stagedName marks that a message was queued here. It is never renamed, so it
// is found by its own name whatever the message is doing.
func stagedName(id string) string { return boxName + "/staged-" + id }

// wasStaged reports whether id's message was queued and is not yet dropped. The
// error is a box that could not be looked at.
func wasStaged(r *os.Root, id string) (bool, error) {
	_, err := r.Lstat(stagedName(id))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// markStaged records that id's message is queued.
func markStaged(r *os.Root, id string) error {
	if err := createFile(r, stagedName(id), nil); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("nextturn: staging: %w", err)
	}
	return nil
}

// Stage puts a message in the queue. Staging one that was queued here does
// nothing, so it may be repeated, after a restart too.
func (s Spool) Stage(m Message) error {
	if err := s.Prepare(); err != nil {
		return err
	}
	r, err := s.open()
	if err != nil {
		return fmt.Errorf("nextturn: staging: %w", err)
	}
	defer r.Close()
	switch staged, err := wasStaged(r, m.ID); {
	case err != nil:
		return fmt.Errorf("nextturn: staging: %w", err)
	case staged:
		return nil
	}
	// One queued and not marked, by a service that stopped between the two.
	for _, dir := range []string{waitDir, takenDir, doneDir} {
		name, err := find(r, dir, m.ID)
		if err != nil {
			return fmt.Errorf("nextturn: staging: %w", err)
		}
		if name != "" {
			return markStaged(r, m.ID)
		}
	}
	if err := writeJSON(r, waitDir+"/"+fileName(m.Seq, m.ID), m); err != nil {
		return fmt.Errorf("nextturn: staging: %w", err)
	}
	return markStaged(r, m.ID)
}

// lookedInWait runs between Withdraw's looks. Only a test sets it, to move a
// message while it is looked for.
var lookedInWait = func() {}

// withdrawing runs between the steps of a removal from wait/. Only a test sets
// it, to stop a withdrawal there.
var withdrawing = func() {}

// Withdraw removes a message that has not been taken. True means it was never
// written and now never will be; a spool that cannot be searched is false.
//
// The message may be moving while it is looked for: taken, or put back by
// Return from another process, and a message that keeps moving can be missed any
// number of times. One that was staged, or seen waiting here, is therefore never
// believed gone: only this call's own rename says it was not written. For one
// with neither, a look that finds it nowhere is repeated once before it is
// believed.
//
// The file is renamed out of wait/ before it is removed, so that the same step
// decides here and in Take. Removing it in place does not: on macOS an unlink
// and a rename of one file can both succeed.
//
// The mark goes before the rename, and comes back when the rename fails, so a
// service that stops in between leaves a message that is withdrawn or one that
// Stage queues again: never one marked as queued and held nowhere. It relies on
// no Stage of this message running meanwhile.
func (s Spool) Withdraw(id string) bool {
	r, err := s.open()
	if err != nil {
		return false
	}
	defer r.Close()
	known, err := wasStaged(r, id)
	if err != nil {
		return false
	}
	nowhere := 0
	for look := 0; look < 8; look++ {
		waiting, err := find(r, waitDir, id)
		if err != nil {
			return false
		}
		lookedInWait()
		if waiting != "" {
			gone := boxName + "/" + NewID("withdrawn-")
			_ = r.Remove(stagedName(id))
			withdrawing()
			if r.Rename(waiting, gone) == nil {
				withdrawing()
				_ = r.Remove(gone) // one left behind is read by nothing
				return true
			}
			// Still queued, somewhere else. A mark that cannot be put back is
			// made again by the next Stage.
			_ = markStaged(r, id)
			known = true
			continue
		}
		for _, dir := range []string{takenDir, doneDir} {
			if name, err := find(r, dir, id); err != nil || name != "" {
				return false
			}
		}
		if nowhere++; nowhere == 2 && !known {
			return true
		}
	}
	return false // unsure is not "never written"
}

// Take claims waiting messages, oldest first, for one write. fits is asked
// before each claim with the messages claimed so far and the next one; the
// first that does not fit ends the take, so a later, shorter one never
// overtakes it. An expired message is left where it is.
//
// claim describes the write; each claimed message carries a copy of it.
func (s Spool) Take(now time.Time, claim Taken, fits func([]Message, Message) bool) []Message {
	r, err := s.open()
	if err != nil {
		return nil
	}
	defer r.Close()
	names, _ := list(r, waitDir) // what a crowded folder does show is still taken
	var got []Message
	for _, name := range names {
		from := waitDir + "/" + name
		var m Message
		if err := readJSON(r, from, maxMessageBytes, &m); err != nil || m.ID == "" {
			continue
		}
		if !m.ExpiresAt.IsZero() && !now.Before(m.ExpiresAt) {
			continue
		}
		if fits != nil && !fits(got, m) {
			break
		}
		to := takenDir + "/" + name
		if err := r.Rename(from, to); err != nil {
			continue // another taker, or a withdrawal, won
		}
		m.Offers++
		t := claim
		t.Message = m
		// A failed write leaves the message claimed with no proof to look for,
		// which reads as unknown rather than as not written.
		_ = writeJSON(r, to, t)
		got = append(got, m)
	}
	return got
}

// Claimed lists the messages that are taken and not yet settled.
func (s Spool) Claimed() []Taken {
	r, err := s.open()
	if err != nil {
		return nil
	}
	defer r.Close()
	names, _ := list(r, takenDir)
	var out []Taken
	for _, name := range names {
		var t Taken
		if err := readJSON(r, takenDir+"/"+name, maxMessageBytes, &t); err != nil || t.ID == "" {
			continue
		}
		if !markerShaped(t.Marker) {
			t.Marker = ""
		}
		out = append(out, t)
	}
	return out
}

// Finish settles a taken message.
func (s Spool) Finish(id string, outcome fleet.Outcome, reason string) error {
	r, err := s.open()
	if err != nil {
		return fmt.Errorf("nextturn: recording the result: %w", err)
	}
	defer r.Close()
	from, err := find(r, takenDir, id)
	if from == "" {
		return err
	}
	to := doneDir + "/" + from[len(takenDir)+1:]
	if err := writeJSON(r, to, Result{ID: id, Outcome: outcome, Reason: reason}); err != nil {
		return fmt.Errorf("nextturn: recording the result: %w", err)
	}
	if err := r.Remove(from); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Return puts a taken message back to wait: what it was written into did not
// keep it. The offer it has used stays counted.
func (s Spool) Return(t Taken) error {
	r, err := s.open()
	if err != nil {
		return err
	}
	defer r.Close()
	from, err := find(r, takenDir, t.ID)
	if from == "" {
		return err
	}
	if err := writeJSON(r, from, t.Message); err != nil {
		return err
	}
	return r.Rename(from, waitDir+"/"+from[len(takenDir)+1:])
}

// Results lists the settled messages, oldest first. A result's words are cut and
// cleaned: the box is the session's to write.
func (s Spool) Results() []Result {
	r, err := s.open()
	if err != nil {
		return nil
	}
	defer r.Close()
	names, _ := list(r, doneDir)
	var out []Result
	for _, name := range names {
		var res Result
		if err := readJSON(r, doneDir+"/"+name, maxResultBytes, &res); err != nil || res.ID == "" {
			continue
		}
		switch res.Outcome {
		case fleet.OutcomeDelivered, fleet.OutcomeQueued, fleet.OutcomeUnknown, fleet.OutcomeRefused:
		default:
			continue
		}
		res.Reason = cleanReason(res.Reason)
		out = append(out, res)
	}
	return out
}

const maxReasonRunes = 300

func cleanReason(s string) string {
	s = strings.Map(func(c rune) rune {
		if unicode.IsPrint(c) {
			return c
		}
		return ' '
	}, s)
	if runes := []rune(s); len(runes) > maxReasonRunes {
		return string(runes[:maxReasonRunes])
	}
	return s
}

// Forget drops everything kept of a message.
func (s Spool) Forget(id string) {
	r, err := s.open()
	if err != nil {
		return
	}
	defer r.Close()
	for _, dir := range []string{waitDir, takenDir, doneDir} {
		if name, _ := find(r, dir, id); name != "" {
			_ = r.Remove(name)
		}
	}
	_ = r.Remove(stagedName(id))
}

// Waiting is the number of messages staged and not taken.
func (s Spool) Waiting() int {
	r, err := s.open()
	if err != nil {
		return 0
	}
	defer r.Close()
	names, _ := list(r, waitDir)
	return len(names)
}

// Holds reports whether the spool may still have a message or a result in it.
// One that cannot be searched may: only "not there" is nothing.
func (s Spool) Holds() bool {
	r, err := s.open()
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	defer r.Close()
	for _, dir := range []string{waitDir, takenDir, doneDir} {
		names, err := list(r, dir)
		if len(names) > 0 || err != nil && !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}

// Retire ends the spool's run at now. One already retired keeps its first time.
func (s Spool) Retire(now time.Time) error {
	if s.Retired() {
		return nil
	}
	path := filepath.Join(s.Dir, retiredName)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		return err
	}
	return os.Chtimes(path, now, now)
}

// Retired reports whether the spool's run is over.
func (s Spool) Retired() bool {
	_, err := os.Lstat(filepath.Join(s.Dir, retiredName))
	return err == nil
}

// Unsettled reports whether a spool still holds something the service has to
// read. A retired one is kept for that only for unsettledFor, counted from when
// its run ended: how old the folder is says nothing about what is in it.
func (s Spool) Unsettled(now time.Time) bool {
	if info, err := os.Lstat(filepath.Join(s.Dir, retiredName)); err == nil && now.Sub(info.ModTime()) >= unsettledFor {
		return false
	}
	return s.Holds()
}
