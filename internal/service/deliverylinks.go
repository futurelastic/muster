package service

import (
	"cmp"
	"log"
	"slices"
	"strconv"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Delivery links (muster #738) are kept in the input-audit log, as `link` lines
// beside the records they belong to, with that log's retention and compaction.
// A link goes when its record goes. A link no record stands behind (a session's
// opening prompt) is kept for the retention from the time it was written.
//
// No route returns a link.

var _ driver.DeliveryLinks = (*inputAuditStore)(nil)

// linkLine is a link, or the end of one, as the log holds it. A version that
// predates it ignores the line, and drops it at its next rewrite.
type linkLine struct {
	driver.DeliveryLink
	Gone bool `json:"gone,omitempty"`
}

// PutLink stores or replaces a link and returns its id. A link whose record is
// gone, or that has ended, is not brought back.
func (a *inputAuditStore) PutLink(l driver.DeliveryLink) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	fresh := l.ID == ""
	if fresh {
		a.seq++
		l.ID = "link-" + a.epoch + "-" + strconv.FormatInt(a.seq, 10)
	} else if _, ok := a.links[l.ID]; !ok {
		return l.ID
	}
	if !a.adoptLinkLocked(l) {
		return l.ID
	}
	// Synced when it is new, and when it stops the link naming anyone: a link is
	// written before the text is, and either fact must survive a crash.
	a.appendLinkLocked(linkLine{DeliveryLink: l}, fresh || l.Mixed)
	return l.ID
}

// RemoveLink ends a link.
func (a *inputAuditStore) RemoveLink(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.removeLinkLocked(id) {
		return
	}
	a.appendLinkLocked(linkLine{DeliveryLink: driver.DeliveryLink{ID: id}, Gone: true}, false)
}

// Links returns the links of a conversation and of a session run, oldest first.
func (a *inputAuditStore) Links(conversation, run string) []driver.DeliveryLink {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []driver.DeliveryLink
	if conversation != "" {
		for _, l := range a.byConv[conversation] {
			out = append(out, *l)
		}
	}
	if run != "" {
		for _, l := range a.byRun[run] {
			if conversation == "" || l.Conversation != conversation {
				out = append(out, *l)
			}
		}
	}
	slices.SortFunc(out, func(x, y driver.DeliveryLink) int {
		return cmp.Or(x.Written.Compare(y.Written), cmp.Compare(x.ID, y.ID))
	})
	return out
}

// SameSender reports whether two deliveries were sent by the same facts.
func (a *inputAuditStore) SameSender(x, y string) bool {
	if x == y {
		return true
	}
	sx, sy := a.senderOf(x), a.senderOf(y)
	return sx != nil && sy != nil && *sx == *sy
}

// senderOf is a copy of the sender the record of a delivery keeps, nil when there
// is no such record or it says nothing of who sent it.
func (a *inputAuditStore) senderOf(delivery string) *fleet.RecordSender {
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.byID[delivery]
	if !ok || r.Sender == nil {
		return nil
	}
	s := *r.Sender
	return &s
}

// requestsOf names the request the text of a delivery opened and the one it
// replies to (muster #739), nil where there is none.
func (a *inputAuditStore) requestsOf(delivery string) (opens, answers *fleet.RequestRef) {
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.byID[delivery]
	if !ok {
		return nil, nil
	}
	if r.Opens != nil {
		ref := *r.Opens
		opens = &ref
	}
	if r.Answers != nil {
		ref := *r.Answers
		answers = &ref
	}
	return opens, answers
}

// adoptLinkLocked folds a link into memory and reports whether it was kept.
func (a *inputAuditStore) adoptLinkLocked(l driver.DeliveryLink) bool {
	if l.ID == "" {
		return false
	}
	if l.Delivery != "" {
		if _, ok := a.byID[l.Delivery]; !ok {
			return false
		}
	}
	if _, held := a.links[l.ID]; !held {
		if l.Delivery != "" {
			a.linksOf[l.Delivery] = append(a.linksOf[l.Delivery], l.ID)
		} else {
			a.unowned = append(a.unowned, l.ID)
		}
	}
	a.unindexLinkLocked(l.ID) // a resume can move a link to another conversation
	a.links[l.ID] = &l
	index(a.byConv, l.Conversation, &l)
	index(a.byRun, l.Run, &l)
	return true
}

// linkSet is the links that share a conversation or a session run, by id.
type linkSet = map[string]*driver.DeliveryLink

func index(by map[string]linkSet, key string, l *driver.DeliveryLink) {
	if key == "" {
		return
	}
	if by[key] == nil {
		by[key] = linkSet{}
	}
	by[key][l.ID] = l
}

func unindex(by map[string]linkSet, key, id string) {
	delete(by[key], id)
	if len(by[key]) == 0 {
		delete(by, key)
	}
}

func (a *inputAuditStore) unindexLinkLocked(id string) {
	if l, ok := a.links[id]; ok {
		unindex(a.byConv, l.Conversation, id)
		unindex(a.byRun, l.Run, id)
	}
}

// forgetLinkLocked takes one link out of the map and its indexes.
func (a *inputAuditStore) forgetLinkLocked(id string) {
	a.unindexLinkLocked(id)
	delete(a.links, id)
}

func (a *inputAuditStore) removeLinkLocked(id string) bool {
	l, ok := a.links[id]
	if !ok {
		return false
	}
	a.forgetLinkLocked(id)
	is := func(s string) bool { return s == id }
	if l.Delivery == "" {
		a.unowned = slices.DeleteFunc(a.unowned, is)
	} else if rest := slices.DeleteFunc(a.linksOf[l.Delivery], is); len(rest) > 0 {
		a.linksOf[l.Delivery] = rest
	} else {
		delete(a.linksOf, l.Delivery)
	}
	return true
}

// dropLinksLocked ends every link of a record that no longer counts.
func (a *inputAuditStore) dropLinksLocked(delivery string) {
	for _, id := range a.linksOf[delivery] {
		a.forgetLinkLocked(id)
	}
	delete(a.linksOf, delivery)
}

// pruneLinksLocked applies retention and the cap to the links no record stands
// behind; the others go with their records.
func (a *inputAuditStore) pruneLinksLocked(cut time.Time) {
	for len(a.unowned) > 0 {
		l := a.links[a.unowned[0]]
		if l != nil && !l.Written.Before(cut) && len(a.unowned) <= a.maxRecords {
			return
		}
		a.forgetLinkLocked(a.unowned[0])
		a.unowned = a.unowned[1:]
	}
}

// liveLocked is how many lines a rewrite keeps.
func (a *inputAuditStore) liveLocked() int { return len(a.recs) + len(a.links) }

func (a *inputAuditStore) appendLinkLocked(ln linkLine, sync bool) {
	if a.dir == "" {
		return
	}
	if err := a.writeLocked(inputAuditLine{Link: &ln}, sync); err != nil {
		log.Printf("input audit: could not record delivery link %s: %v (after a restart its record entry reads no sender)", ln.ID, err)
	}
}
