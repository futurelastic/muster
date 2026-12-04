package opencode

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// Synthetic fixtures, as in record_test.go.

func getBefore(t *testing.T, d *Driver, ref fleet.SessionRef, before string, limit int) fleet.RecordPage {
	t.Helper()
	page, err := d.Record(context.Background(), fleet.RequestFrom(fleet.Caller{}), ref, fleet.RecordQuery{Before: before, Limit: limit})
	if err != nil {
		t.Fatalf("Record(before=%q, limit=%d): %v", before, limit, err)
	}
	return page
}

// A long record, read from its newest page back to its first entry at any page
// size, shows every entry once and in order, and says at the first page that
// nothing lies before it. The record is longer than the first window the driver
// asks the runtime for, and holds messages of several entries so that a page ends
// inside one.
func TestRecordBefore_WalksBackToTheFirstEntry(t *testing.T) {
	f, d, ref := newRecordSession(t)
	var want []string
	for i := 0; i < 40; i++ {
		f.addMessage(ref.ID, tUser(fmt.Sprintf("msg_u%03d", i), int64(1000+i*10), fmt.Sprintf("q%d", i)))
		want = append(want, fmt.Sprintf("text/user:q%d", i))
		f.addMessage(ref.ID, tAsst(fmt.Sprintf("msg_a%03d", i), int64(1001+i*10), int64(1008+i*10),
			rSettled(fmt.Sprintf("a%d-1", i), 1, 2), rSettled(fmt.Sprintf("a%d-2", i), 3, 4), rSettled(fmt.Sprintf("a%d-3", i), 5, 6)))
		want = append(want, fmt.Sprintf("text/assistant:a%d-1", i), fmt.Sprintf("text/assistant:a%d-2", i), fmt.Sprintf("text/assistant:a%d-3", i))
	}

	for _, limit := range []int{1, 2, 3, 4, 7, 50, 100} {
		pg := getRecord(t, d, ref, "", limit)
		if pg.HasOlder == nil {
			t.Fatalf("limit %d: the newest page says nothing of older entries", limit)
		}
		pages := []fleet.RecordPage{pg}
		for n := 0; *pg.HasOlder; n++ {
			if n > 600 {
				t.Fatalf("limit %d: paging back does not end", limit)
			}
			if pg.Prev == "" {
				t.Fatalf("limit %d: hasOlder without a prev cursor", limit)
			}
			pg = getBefore(t, d, ref, pg.Prev, limit)
			if pg.HasOlder == nil || pg.Next != "" || len(pg.Messages) > limit {
				t.Fatalf("limit %d: backward page %+v", limit, pg)
			}
			pages = append(pages, pg)
		}
		if pg.Prev != "" {
			t.Fatalf("limit %d: the first page offers a prev cursor", limit)
		}
		var got []string
		for i := len(pages) - 1; i >= 0; i-- {
			got = append(got, shapes(pages[i])...)
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("limit %d: %d entries read back, want %d\nfirst: %v\nwant:  %v", limit, len(got), len(want), got[:min(5, len(got))], want[:5])
		}
	}
}

func TestRecordBefore_RefusesWhatIsNotItsCursor(t *testing.T) {
	f, d, ref := newRecordSession(t)
	for i := 0; i < 6; i++ {
		f.addMessage(ref.ID, tUser(fmt.Sprintf("msg_u%d", i), int64(1000+i), fmt.Sprintf("q%d", i)))
	}
	newest := getRecord(t, d, ref, "", 2)
	if newest.HasOlder == nil || !*newest.HasOlder || newest.Prev == "" {
		t.Fatalf("newest page %+v", newest)
	}
	req := fleet.RequestFrom(fleet.Caller{})
	// a forward cursor is not a before cursor, and the other way round
	if _, err := d.Record(context.Background(), req, ref, fleet.RecordQuery{Before: newest.Next}); err == nil || errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Fatalf("next given as before: %v", err)
	}
	if _, err := d.Record(context.Background(), req, ref, fleet.RecordQuery{Since: newest.Prev}); err == nil || errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Fatalf("prev given as since: %v", err)
	}
	if _, err := d.Record(context.Background(), req, ref, fleet.RecordQuery{Since: newest.Next, Before: newest.Prev}); err == nil {
		t.Fatal("since and before together were accepted")
	}
	// a cursor of another session is a conflict
	other := createOne(t, d, "/work/y", "k2")
	if _, err := d.Record(context.Background(), req, other, fleet.RecordQuery{Before: newest.Prev}); !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Fatalf("a prev of another session: %v", err)
	}
	// a message the record no longer holds is a conflict
	f.addMessage(ref.ID, tUser("msg_u9", 2000, "q9"))
	forged := beforeCursor{M: "msg_gone"}.encode(recordScope{session: ref.ID, created: f.sessions[ref.ID].Time.Created})
	if _, err := d.Record(context.Background(), req, ref, fleet.RecordQuery{Before: forged}); !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Fatalf("a prev naming a message that is not there: %v", err)
	}
	// a forward read says nothing of older entries
	if fwd := getRecord(t, d, ref, newest.Next, 2); fwd.HasOlder != nil || fwd.Prev != "" {
		t.Fatalf("a forward page speaks of older entries: %+v", fwd)
	}
}
