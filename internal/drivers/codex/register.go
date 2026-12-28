package codex

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/state"
)

// The register says, per seat, whose sign-in it holds, who has the seat and in
// what state it is (ADR 901 § 1). It is one file outside every seat. It is written
// before an answer is given, so a seat handed out is still handed out after a
// restart.

const (
	// folderName is the driver's own folder in the state directory.
	folderName = "codex"
	seatsName  = "seats"
	// registerName is the state document (register.json).
	registerName    = "register"
	registerVersion = 1
	// logMax bounds an error in a log line.
	logMax = 200
)

type seatState string

const (
	// seatFree: signed in, empty, and nobody's.
	seatFree seatState = "free"
	// seatHeld: a holder has it, from create to close.
	seatHeld seatState = "held"
	// seatSignInRequired: its sign-in is gone. It is never handed out again.
	seatSignInRequired seatState = "sign-in-required"
	// seatNotSettled: its holder is done with it and it has not been confirmed
	// empty. It is never handed out until it is.
	seatNotSettled seatState = "not-settled"
)

type seatRecord struct {
	ID      string    `json:"id"`
	Account string    `json:"account"`
	State   seatState `json:"state"`
	Holder  string    `json:"holder,omitempty"`
	// Tree is what is known of the processes the holder started, and Boot the boot it
	// is about. A later pass believes this and not the session's folder, which goes
	// before the seat does.
	Tree seatTree `json:"tree,omitempty"`
	Boot string   `json:"boot,omitempty"`
	// Left names the session that was moved off this seat to another one (moveseat.go).
	// The seat has no holder then and is nobody's until it is settled. A build that does
	// not know the field reads the state, and hands the seat to nobody either.
	Left string `json:"left,omitempty"`
	// Label is on every process of the holder, where the system has that (macOS). It is
	// written before anything is started and stays until the seat is emptied: a keeper of
	// the holder that comes late carries it, whatever Tree said before.
	Label string `json:"label,omitempty"`
	// ProviderID is the provider's id of the account the seat is signed in to, "" until
	// Codex has named it. It is kept so that a journal can leave it out (ADR 901 § 7).
	ProviderID string    `json:"providerId,omitempty"`
	AddedAt    time.Time `json:"addedAt"`
}

type seatTree string

const (
	// treeNone: the seat was taken and nothing was started on it.
	treeNone seatTree = "none"
	// treeStarted: a keeper may have been started. Its folder says what became of it.
	treeStarted seatTree = "started"
	// treeClear: nothing that was started still runs.
	treeClear seatTree = "clear"
	// treeKept: that could not be shown, and the folder that could have is gone or
	// going. In this boot the question is not asked again, unless the seat has a label:
	// what it is asked of is then the system, and not the folder.
	treeKept seatTree = "kept"
	// A held or not-settled seat with none of them is one an older build left.
)

// clear reports whether nothing the seat's holder started can still run, by the
// register alone. No process outlives its boot. shownClear is for a seat whose session
// can still have a keeper on its way.
func (s seatRecord) clear() (bool, error) {
	if s.Tree == treeNone || s.Tree == treeClear {
		return true, nil
	}
	if s.Boot == "" {
		return false, nil
	}
	boot, err := keeper.BootID()
	return err == nil && boot != s.Boot, err
}

type accountRecord struct {
	// ID is the account's opaque digest.
	ID      string `json:"id"`
	Address string `json:"address"`
	Plan    string `json:"plan,omitempty"`
	// UserID is the provider's id of the person, where Codex named one. It is kept
	// so that a session's journal can leave it out (ADR 901 § 7).
	UserID string `json:"userId,omitempty"`
}

type registerDoc struct {
	Version int `json:"version"`
	// Salt keeps a digest, which the audit log shows, from being checked against
	// a guessed address.
	Salt    string `json:"salt"`
	Default string `json:"default,omitempty"`
	// NoDefault says a person removed the default account and chose to have none
	// (muster #796).
	NoDefault bool            `json:"noDefault,omitempty"`
	Accounts  []accountRecord `json:"accounts"`
	Seats     []seatRecord    `json:"seats"`
}

func (r registerDoc) clone() registerDoc {
	r.Accounts, r.Seats = slices.Clone(r.Accounts), slices.Clone(r.Seats)
	return r
}

func (r *registerDoc) seat(id string) *seatRecord {
	i := slices.IndexFunc(r.Seats, func(s seatRecord) bool { return s.ID == id })
	if i < 0 {
		return nil
	}
	return &r.Seats[i]
}

// heldBy is the seat holder has, "" for none.
func (r *registerDoc) heldBy(holder string) string {
	i := slices.IndexFunc(r.Seats, func(s seatRecord) bool { return holder != "" && s.Holder == holder })
	if i < 0 {
		return ""
	}
	return r.Seats[i].ID
}

func (r *registerDoc) account(id string) *accountRecord {
	i := slices.IndexFunc(r.Accounts, func(a accountRecord) bool { return a.ID == id })
	if i < 0 {
		return nil
	}
	return &r.Accounts[i]
}

// defaultAccount is the account a create takes a seat of, "" for none. The first
// account signed in is recorded as the default. One that is gone is replaced only
// where a single account is left: choosing between several is a person's call,
// since it decides which one pays.
func (r *registerDoc) defaultAccount() string {
	if r.NoDefault {
		return ""
	}
	if r.account(r.Default) != nil {
		return r.Default
	}
	if len(r.Accounts) == 1 {
		return r.Accounts[0].ID
	}
	return ""
}

// digest names an account. The same address is the same account, in any case.
func (r *registerDoc) digest(address string) string {
	mac := hmac.New(sha256.New, []byte(r.Salt))
	mac.Write([]byte(strings.ToLower(strings.TrimSpace(address))))
	return hex.EncodeToString(mac.Sum(nil)[:12])
}

// register is the open register and the seats beside it.
type register struct {
	store *state.Store
	dir   string // the seats folder
	logf  func(string, ...any)

	mu  sync.Mutex
	doc registerDoc
	// emptying holds the seats being emptied right now, so that one is not freed,
	// taken and then emptied under its new holder.
	emptying map[string]bool
	// freed is called after a seat has become free, nil for nobody. It must not wait.
	freed func()
	// endLabelled stops what carries a label and says whether nothing does.
	endLabelled func(label string) (bool, error)
	// ctx ends the emptying of a seat that is given back, a moment after the service, and remove removes one thing that
	// is not a full folder. A test makes it slow.
	ctx    context.Context
	remove func(path string) error
}

// shownClear reports whether nothing the seat's holder, or the session that left it,
// started there still runs. Where the seat has a label the system is asked, whatever the
// register says: what carries the label is stopped first.
func (r *register) shownClear(s seatRecord) (bool, error) {
	if s.Label == "" {
		return s.clear()
	}
	if boot, err := keeper.BootID(); err != nil || boot != s.Boot {
		return err == nil, err
	}
	return r.endLabelled(s.Label)
}

// openRegister reads the register, or starts one, and removes the seat folders it
// does not know: what a sign-in that never finished left. A register that cannot be
// read removes nothing.
func openRegister(ctx context.Context, stateDir string, logf func(string, ...any), endLabelled func(string) (bool, error)) (*register, error) {
	store, err := state.Open(filepath.Join(stateDir, folderName))
	if err != nil {
		return nil, err
	}
	r := &register{store: store, dir: filepath.Join(stateDir, folderName, seatsName), logf: logf, emptying: map[string]bool{},
		ctx: ctx, endLabelled: endLabelled, remove: privfs.RemoveAll}
	if err := privfs.MkdirAll(r.dir); err != nil {
		return nil, err
	}
	found, err := store.Load(registerName, &r.doc)
	if err != nil {
		return nil, err
	}
	folders, err := seatFoldersIn(r.dir)
	if err != nil {
		return nil, err
	}
	if !found {
		// The register is written before the first seat is made, so folders with
		// no register mean it was lost. They may be signed in: a person decides.
		if len(folders) > 0 {
			return nil, errRegisterLost
		}
		var salt [16]byte
		_, _ = rand.Read(salt[:])
		r.doc = registerDoc{Version: registerVersion, Salt: hex.EncodeToString(salt[:])}
		return r, store.Save(registerName, r.doc)
	}
	if err := r.doc.check(); err != nil {
		return nil, err
	}
	for _, id := range folders {
		if r.doc.seat(id) == nil {
			r.removeSeat(ctx, id)
		}
	}
	return r, r.forgetRemoved(folders)
}

var errRegisterLost = errors.New("codex: there are seat folders and no register (codex/register.json in the state directory): " +
	"put the file back, or sign out and remove the folders in codex/seats, and start again")

// check refuses a register this build cannot act on.
func (r *registerDoc) check() error {
	if r.Version != registerVersion {
		return fmt.Errorf("codex: the register is of version %d and this build reads version %d", r.Version, registerVersion)
	}
	if r.Salt == "" {
		return errors.New("codex: the register is damaged: it has no salt")
	}
	seen := map[string]bool{}
	for _, s := range r.Seats {
		if !isSeatID(s.ID) || seen[s.ID] || r.account(s.Account) == nil {
			return errors.New("codex: the register is damaged: a seat has no usable id, is listed twice or belongs to no account")
		}
		seen[s.ID] = true
	}
	return nil
}

// forgetRemoved drops the seats whose folder a person removed while the service was
// stopped (docs/install.md), and an account left with none. A held seat stays: it is
// its holder's to end.
func (r *register) forgetRemoved(folders []string) error {
	return r.update(func(doc *registerDoc) error {
		before := len(doc.Seats)
		doc.Seats = slices.DeleteFunc(doc.Seats, func(s seatRecord) bool {
			return s.State != seatHeld && !slices.Contains(folders, s.ID)
		})
		if len(doc.Seats) == before {
			return nil
		}
		r.logf("codex: %d signed-in home(s) are no longer there and were taken out of the register", before-len(doc.Seats))
		doc.Accounts = slices.DeleteFunc(doc.Accounts, func(a accountRecord) bool {
			return !slices.ContainsFunc(doc.Seats, func(s seatRecord) bool { return s.Account == a.ID })
		})
		return nil
	})
}

// seatFoldersIn lists what has a seat's name in dir.
func seatFoldersIn(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if isSeatID(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

func (r *register) seatDir(id string) string { return filepath.Join(r.dir, id) }

// removeSeat removes a seat's folder. One that cannot be removed is not in the
// register, so it is never used, and the next start tries again.
func (r *register) removeSeat(ctx context.Context, id string) {
	var err error
	// A process just killed may still be writing.
	for try := 0; try < 5; try++ {
		if err = removeTree(ctx, r.seatDir(id), r.remove); err == nil || ctx.Err() != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	r.logf("codex: an unused signed-in home could not be removed; the next start tries again: %s",
		logtext.Text(bareCause(err), logMax))
}

// bareCause is the innermost cause of err, without the path a file error carries.
func bareCause(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

// update changes the register: on disk first, then in memory. An error from change,
// or from the write, changes neither.
func (r *register) update(change func(*registerDoc) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.updateLocked(change)
}

func (r *register) updateLocked(change func(*registerDoc) error) error {
	next := r.doc.clone()
	if err := change(&next); err != nil {
		return err
	}
	if reflect.DeepEqual(next, r.doc) {
		return nil
	}
	if err := r.store.Save(registerName, next); err != nil {
		r.logf("codex: the register could not be written: %s", logtext.Text(bareCause(err), logMax))
		return &fleet.Error{Kind: fleet.ErrorUnreachable, Retryable: true,
			Message: "the record of the codex runtime's signed-in homes could not be written"}
	}
	before := r.doc
	r.doc = next
	if r.freed != nil && slices.ContainsFunc(next.Seats, func(s seatRecord) bool {
		was := before.seat(s.ID)
		return s.State == seatFree && (was == nil || was.State != seatFree)
	}) {
		r.freed()
	}
	return nil
}

// view is a copy of the register as it stands.
func (r *register) view() registerDoc {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.doc.clone()
}

// add enters a signed-in, empty seat, under the account a names, and returns
// that account's id.
func (r *register) add(id string, a who, at time.Time) (string, error) {
	var account string
	err := r.update(func(doc *registerDoc) error {
		account = doc.digest(a.Email)
		if known := doc.account(account); known != nil {
			known.Address, known.Plan, known.UserID = a.Email, a.Plan, a.UserID
		} else {
			if len(doc.Accounts) == 0 {
				doc.Default, doc.NoDefault = account, false
			} else if d := doc.defaultAccount(); d != "" {
				// Written down before a second account appears, so the default does
				// not go away because of it.
				doc.Default = d
			}
			doc.Accounts = append(doc.Accounts, accountRecord{ID: account, Address: a.Email, Plan: a.Plan, UserID: a.UserID})
		}
		doc.Seats = append(doc.Seats, seatRecord{ID: id, Account: account, State: seatFree, AddedAt: at, ProviderID: a.ProviderID})
		return nil
	})
	return account, err
}

// knowProvider keeps the provider's id of the account the seat is signed in to.
func (r *register) knowProvider(id, provider string) error {
	return r.update(func(doc *registerDoc) error {
		if s := doc.seat(id); s != nil {
			s.ProviderID = provider
		}
		return nil
	})
}

// take hands holder a free seat of the account named, "" for the default one, until
// giveBack. It never takes one of another account. A seat whose sign-in has gone is
// marked on the way. An account that is not listed is refused, and nothing changes.
func (r *register) take(holder, named string) (seatRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var got *seatRecord
	var refusal error
	err := r.updateLocked(func(doc *registerDoc) error {
		if holder == "" {
			return &fleet.Error{Kind: fleet.ErrorInvalid, Message: "a signed-in home is taken by a named session"}
		}
		if slices.ContainsFunc(doc.Seats, func(s seatRecord) bool { return s.Holder == holder }) {
			return &fleet.Error{Kind: fleet.ErrorConflict, Message: "this session already holds a signed-in home of the codex runtime"}
		}
		account := named
		if account == "" {
			account = doc.defaultAccount()
		} else if doc.account(account) == nil {
			return &fleet.Error{Kind: fleet.ErrorInvalid, Reason: fleet.ReasonAccountUnknown,
				Message: "create: this machine holds no account with that id; see the account list"}
		}
		total, working, unread := 0, 0, 0
		for i := range doc.Seats {
			s := &doc.Seats[i]
			if account == "" || s.Account != account {
				continue
			}
			total++
			if s.State == seatFree {
				switch lookAtSignIn(r.seatDir(s.ID)) {
				case signInGone:
					s.State = seatSignInRequired
				case signInUnknown:
					unread++
				case signInThere:
					if got == nil {
						s.State, s.Holder, s.Tree, s.Boot, s.Label = seatHeld, holder, treeNone, "", ""
						got = s
					}
				}
			}
			if s.State != seatSignInRequired {
				working++
			}
		}
		switch {
		case got != nil:
		case working == 0 && named != "":
			refusal = &fleet.Error{Kind: fleet.ErrorConflict, Reason: fleet.ReasonSignInRequired,
				Message: "the named account of the codex runtime has to be signed in again; add it once more " +
					"through the accounts routes, or name another account"}
		case working == 0:
			refusal = signInRequired(len(doc.Accounts), account)
		case unread > 0:
			refusal = &fleet.Error{Kind: fleet.ErrorUnreachable, Retryable: true,
				Message: "a signed-in home of the codex runtime could not be read, so none was taken"}
		default:
			whose := "default"
			if named != "" {
				whose = "named"
			}
			refusal = &fleet.Error{Kind: fleet.ErrorConflict, Retryable: true, Reason: fleet.ReasonNoFreeSeat,
				Message: fmt.Sprintf("no signed-in home of the codex runtime's %s account is free (it has %d); "+
					"close a session on it, or sign the account in once more", whose, total)}
		}
		return nil
	})
	if err != nil {
		return seatRecord{}, err
	}
	if refusal != nil {
		return seatRecord{}, refusal
	}
	return *got, nil
}

// signInRequired is the refusal when no seat of the default account can work.
func signInRequired(accounts int, defaultAccount string) error {
	e := &fleet.Error{Kind: fleet.ErrorConflict, Reason: fleet.ReasonSignInRequired}
	switch {
	case accounts == 0:
		e.Message = "no account is signed in to the codex runtime; add one through its accounts routes"
	case defaultAccount == "":
		e.Message = "the codex runtime has no default account; name one through its accounts routes"
	default:
		e.Message = "the codex runtime's default account has to be signed in again; add it once more through the accounts routes, " +
			"or name another default account"
	}
	return e
}

// giveBack empties holder's seat and frees it. One that is not shown clear of its
// holder's processes is refused and stays as it is, whoever asks. A seat that cannot
// be emptied stays not-settled and its holder's, and giveBack may be called again; it
// is never handed on as it is.
func (r *register) giveBack(id, holder string) error { return r.giveBackAs(id, holder, false) }

// giveBackAs is giveBack; lost says that the seat's sign-in is not the registered
// one any more, so the seat is emptied and not handed out again.
func (r *register) giveBackAs(id, holder string, lost bool) error {
	r.mu.Lock()
	if r.emptying[id] {
		r.mu.Unlock()
		return &fleet.Error{Kind: fleet.ErrorConflict, Retryable: true, Message: "this signed-in home is being emptied"}
	}
	err := r.updateLocked(func(doc *registerDoc) error {
		s := doc.seat(id)
		if s == nil || holder == "" || s.Holder != holder {
			return &fleet.Error{Kind: fleet.ErrorConflict, Message: "this session does not hold that signed-in home"}
		}
		if clear, err := s.clear(); err != nil || !clear {
			return &fleet.Error{Kind: fleet.ErrorConflict, Message: "something this session started may still run in that signed-in home"}
		}
		s.State = seatNotSettled
		return nil
	})
	if err != nil {
		r.mu.Unlock()
		return err
	}
	r.emptying[id] = true
	was := *r.doc.seat(id)
	r.mu.Unlock()
	return r.emptyAndFree(r.ctx, was, lost)
}

// emptyAndFree empties a seat that nobody uses and frees it. The caller has put it into
// emptying, which this ends, and was is its row as it was then. One that is stopped by ctx
// leaves the seat as it was, and is done again. A seat that was left stays as it is, without
// an error, where its row says something else by now (stillLeftAs).
func (r *register) emptyAndFree(ctx context.Context, was seatRecord, lost bool) error {
	id := was.ID
	err := emptySeat(ctx, r.seatDir(id), r.remove)
	found := signInUnknown
	if err == nil {
		found = lookAtSignIn(r.seatDir(id))
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.emptying, id)
	if err != nil || found == signInUnknown {
		if err != nil && ctx.Err() == nil {
			r.logf("codex: signed-in home %s could not be emptied and is not used again: %s", id, logtext.Text(bareCause(err), logMax))
		}
		return &fleet.Error{Kind: fleet.ErrorUnreachable, Retryable: true, Message: "the session's signed-in home could not be emptied"}
	}
	return r.updateLocked(func(doc *registerDoc) error {
		if was.Left != "" {
			if same, err := doc.stillLeftAs(was); err != nil || !same {
				return err
			}
		}
		s := doc.seat(id)
		s.Holder, s.State, s.Tree, s.Boot, s.Label, s.Left = "", seatFree, "", "", "", ""
		if found == signInGone || lost {
			s.State = seatSignInRequired
		}
		return nil
	})
}

// unsettle records that holder is done with its seat and that something of it may
// still run there. It stays holder's until giveBack succeeds.
func (r *register) unsettle(id, holder string) error {
	return r.update(func(doc *registerDoc) error {
		if s := doc.seat(id); s != nil && s.Holder == holder && holder != "" {
			s.State = seatNotSettled
		}
		return nil
	})
}

// mark records what is known of the processes of holder's seat. treeKept ends the
// holder's use of it, and treeStarted does not replace it in the same boot. In another
// boot the holder goes on with it.
func (r *register) mark(id, holder string, tree seatTree) error {
	return r.markAs(id, holder, tree, "")
}

// markStarted is mark(treeStarted) for processes that carry the label, "" for none. A
// seat that still has another label is refused: what carries that one would be forgotten.
func (r *register) markStarted(id, holder, label string) error {
	return r.markAs(id, holder, treeStarted, label)
}

func (r *register) markAs(id, holder string, tree seatTree, label string) error {
	boot, err := keeper.BootID()
	if err != nil {
		return err
	}
	return r.update(func(doc *registerDoc) error {
		s := doc.seat(id)
		if s == nil || holder == "" || s.Holder != holder {
			return &fleet.Error{Kind: fleet.ErrorConflict, Message: "this session does not hold that signed-in home"}
		}
		if tree == treeStarted {
			if s.Label != "" && s.Label != label {
				return &fleet.Error{Kind: fleet.ErrorConflict, Message: "something this session started may still run in that signed-in home"}
			}
			if s.Tree == treeKept && s.Boot == boot {
				return nil
			}
			s.Label = label
		}
		s.Tree, s.Boot = tree, boot
		if tree == treeClear && s.Label == "" {
			s.Boot = "" // a label is asked about in its own boot only
		}
		switch tree {
		case treeKept:
			s.State = seatNotSettled
		case treeStarted:
			s.State = seatHeld
		}
		return nil
	})
}

// setDefault records the default account.
func (r *register) setDefault(id string) error {
	return r.update(func(doc *registerDoc) error {
		if doc.account(id) == nil {
			return &fleet.Error{Kind: fleet.ErrorNotFound, Message: "this machine holds no account with that id"}
		}
		doc.Default, doc.NoDefault = id, false
		return nil
	})
}
