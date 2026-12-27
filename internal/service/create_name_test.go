package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/remote"
)

// muster #926: a create does not take a name another live session answers to.

// claimingDriver is a runtime that names what it creates the way a real one does:
// it asks the service before it uses a name, and numbers on when refused. With
// fixed, its ids are its own and its names are separate; without, a session's id
// is its name, as the terminal runtime's is.
type claimingDriver struct {
	*labelDriver
	fixed bool

	nmu  sync.Mutex
	made map[string]string // idempotency key -> session id
	// held are the names of this runtime's own creates in progress, under mu.
	held map[string]bool

	// afterClaim runs once a name is claimed and before the session exists; its
	// error fails the create.
	afterClaim func(name string) error
	// beforeRename runs before a rename moves the id.
	beforeRename func()
}

func newClaimingDriver(fixed bool) *claimingDriver {
	return &claimingDriver{labelDriver: newLabelDriver(), fixed: fixed, made: map[string]string{}, held: map[string]bool{}}
}

func (d *claimingDriver) FixedIDs() bool { return d.fixed }

func (d *claimingDriver) Create(ctx context.Context, _ fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	d.nmu.Lock()
	id, done := d.made[key]
	d.nmu.Unlock()
	if done {
		d.mu.Lock()
		defer d.mu.Unlock()
		s := d.sessions[id]
		s.Replayed = true
		return s, nil
	}

	var name string
	for n := 1; name == ""; n++ {
		if n > driver.MaxNameAttempts {
			return fleet.Session{}, errors.New("create: no free name")
		}
		candidate := driver.NumberedName(spec.Name, n)
		// A runtime whose id is its name refuses its own sessions' names itself,
		// and holds the name until its session exists, as the terminal driver does.
		d.mu.Lock()
		_, live := d.sessions[candidate]
		if (d.fixed || !live && !d.held[candidate]) && driver.ClaimName(ctx, candidate) {
			name, d.held[candidate] = candidate, true
		}
		d.mu.Unlock()
	}
	defer func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.held, name)
	}()
	if d.afterClaim != nil {
		if err := d.afterClaim(name); err != nil {
			return fleet.Session{}, err
		}
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	d.n++
	id = name
	if d.fixed {
		id = fmt.Sprintf("new_%d", d.n)
	}
	ts := d.epoch.Add(time.Duration(d.n) * time.Second)
	s := fleet.Session{
		SessionRef: fleet.SessionRef{Machine: spec.Machine, ID: id, Name: name},
		Cwd:        spec.Cwd, StartedAt: &ts,
		State: fleet.ObservedState(fleet.StatusIdle, "claimingDriver fixture", nil),
	}
	d.sessions[id] = s
	d.nmu.Lock()
	d.made[key] = id
	d.nmu.Unlock()
	return s, nil
}

func (d *claimingDriver) Rename(_ context.Context, _ fleet.Request, ref fleet.SessionRef, to string) (fleet.RenameAck, error) {
	if d.beforeRename != nil {
		d.beforeRename()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.sessions[ref.ID]
	delete(d.sessions, ref.ID)
	s.ID, s.Name = to, to
	d.sessions[to] = s
	return fleet.RenameAck{Accepted: true}, nil
}

// add puts a session under id, listed with name.
func (d *claimingDriver) add(id, name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.n++
	ts := d.epoch.Add(time.Duration(d.n) * time.Second)
	d.sessions[id] = fleet.Session{
		SessionRef: fleet.SessionRef{Machine: "test-machine", ID: id, Name: name},
		StartedAt:  &ts,
		State:      fleet.ObservedState(fleet.StatusIdle, "fixture", nil),
	}
}

// createRig is a service with a runtime of each kind: "ids", whose ids are its
// own, and "term", whose ids are names.
type createRig struct {
	*fixedRig
	ids, term *claimingDriver
}

func newCreateRig(t *testing.T) *createRig {
	t.Helper()
	r := &createRig{fixedRig: newFixedRig(t), ids: newClaimingDriver(true), term: newClaimingDriver(false)}
	if err := r.svc.RegisterLocalDriver("ids", r.ids); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.RegisterLocalDriver("term", r.term); err != nil {
		t.Fatal(err)
	}
	return r
}

// post creates a session and returns the status and what was made.
func (r *createRig) post(runtime, name, key string) (int, fleet.Session) {
	return postNamedCreate(r.t, r.srv.URL, "test-machine", runtime, name, key)
}

func (r *createRig) create(runtime, name, key string) fleet.Session {
	r.t.Helper()
	code, s := r.post(runtime, name, key)
	if code != http.StatusCreated {
		r.t.Fatalf("create %q on %s = %d", name, runtime, code)
	}
	return s
}

func postNamedCreate(t *testing.T, base, machine, runtime, name, key string) (int, fleet.Session) {
	t.Helper()
	code, raw := labelCall(t, http.MethodPost, base+"/v1/machines/"+machine+"/sessions", testToken,
		map[string]any{"runtime": runtime, "name": name, "cwd": "/work"},
		map[string]string{"Idempotency-Key": key})
	if code != http.StatusCreated {
		return code, fleet.Session{}
	}
	return code, decodeSession(t, raw)
}

// holds says address answers to the session with id.
func (r *createRig) holds(address, id string) {
	r.t.Helper()
	if code, s := r.get(address); code != http.StatusOK || s.ID != id {
		r.t.Errorf("GET %q = %d id %q, want %q", address, code, s.ID, id)
	}
}

func TestCreate_AHeldNameIsNumberedOnAFixedIDRuntime(t *testing.T) {
	r := newCreateRig(t)
	r.ids.add("ses_1", "one")
	r.mustRename("ses_1", "web")

	s := r.create("ids", "web", "k1")
	if s.Name != "web-2" {
		t.Errorf("name = %q, want web-2", s.Name)
	}
	r.holds("web", "ses_1")
	r.holds("web-2", s.ID)

	// The runtime whose id is its name numbers past both.
	if s := r.create("term", "web", "k2"); s.ID != "web-3" {
		t.Errorf("terminal id = %q, want web-3", s.ID)
	}
	r.holds("web", "ses_1")
}

func TestCreate_AHeldNameIsNumberedWhereTheIDIsTheName(t *testing.T) {
	r := newCreateRig(t)
	r.ids.add("ses_1", "one")
	r.mustRename("ses_1", "web")

	if s := r.create("term", "web", "k1"); s.ID != "web-2" || s.Name != "web-2" {
		t.Errorf("created id %q name %q, want web-2", s.ID, s.Name)
	}
	// A call by the name still reaches the session that held it.
	r.holds("web", "ses_1")
}

// A name a session was merely listed with is as current as a held one.
func TestCreate_AListedNameIsNumberedAcrossRuntimes(t *testing.T) {
	r := newCreateRig(t)
	r.create("term", "web", "k1")

	if s := r.create("ids", "web", "k2"); s.Name != "web-2" {
		t.Errorf("name = %q, want web-2", s.Name)
	}
}

func TestCreate_ConcurrentCreatesGetDistinctNames(t *testing.T) {
	r := newCreateRig(t)
	names := make([]string, 12)
	var wg sync.WaitGroup
	for i := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime := []string{"ids", "term"}[i%2]
			if code, s := r.post(runtime, "same", fmt.Sprintf("k%d", i)); code == http.StatusCreated {
				names[i] = s.Name
			}
		}()
	}
	wg.Wait()
	slices.Sort(names)
	if n := len(slices.Compact(slices.Clone(names))); n != len(names) || names[0] == "" {
		t.Errorf("names = %q, want %d distinct ones", names, len(names))
	}
}

// blockedCreate starts a create on the "ids" runtime that stops once its name is
// claimed; finish lets it go on and returns what it made.
func (r *createRig) blockedCreate(name string) (finish func() fleet.Session) {
	r.t.Helper()
	claimed, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.ids.afterClaim = func(string) error {
		first := false
		once.Do(func() { first = true })
		if first {
			close(claimed)
			<-release
		}
		return nil
	}
	done := make(chan fleet.Session, 1)
	go func() {
		_, s := r.post("ids", name, "blocked")
		done <- s
	}()
	select {
	case <-claimed:
	case <-time.After(5 * time.Second):
		r.t.Fatal("the create never claimed a name")
	}
	return func() fleet.Session {
		close(release)
		return <-done
	}
}

func TestCreate_ARenameCannotTakeANameBeingCreated(t *testing.T) {
	r := newCreateRig(t)
	r.ids.add("ses_1", "one")
	r.term.add("mover", "mover")
	finish := r.blockedCreate("web")

	for _, id := range []string{"ses_1", "mover"} {
		if code, raw := r.rename(id, "web"); code != http.StatusConflict {
			t.Errorf("rename %s onto a name being created = %d %s, want 409", id, code, raw)
		}
	}
	if s := finish(); s.Name != "web" {
		t.Errorf("created name = %q, want web", s.Name)
	}
}

func TestCreate_ACreateNumbersAroundARenameInProgress(t *testing.T) {
	r := newCreateRig(t)
	r.term.add("mover", "mover")
	moving, release := make(chan struct{}), make(chan struct{})
	r.term.beforeRename = func() {
		close(moving)
		<-release
	}
	done := make(chan int, 1)
	go func() {
		code, _ := r.rename("mover", "web")
		done <- code
	}()
	<-moving

	if s := r.create("ids", "web", "k1"); s.Name != "web-2" {
		t.Errorf("name = %q, want web-2", s.Name)
	}
	close(release)
	if code := <-done; code != http.StatusAccepted {
		t.Errorf("rename = %d", code)
	}
	// Once recorded, the moved session holds the name and the claim is gone.
	if s := r.create("ids", "web", "k2"); s.Name != "web-3" {
		t.Errorf("name = %q, want web-3", s.Name)
	}
}

func TestCreate_TheNameOfAnEndedOrRenamedSessionIsFree(t *testing.T) {
	r := newCreateRig(t)
	r.ids.add("ses_1", "one")
	r.ids.add("ses_2", "two")
	r.mustRename("ses_1", "web")
	r.mustRename("ses_2", "left")
	r.mustRename("ses_2", "gone")

	// A name a session only used to have.
	if s := r.create("ids", "left", "k1"); s.Name != "left" {
		t.Errorf("name = %q, want left", s.Name)
	}
	// The held name of a session that has ended.
	r.ids.vanish("ses_1")
	if s := r.create("ids", "web", "k2"); s.Name != "web" {
		t.Errorf("name = %q, want web", s.Name)
	}
	// The name of an ended session whose id was its name.
	r.create("term", "t1", "k3")
	r.term.vanish("t1")
	if s := r.create("ids", "t1", "k4"); s.Name != "t1" {
		t.Errorf("name = %q, want t1", s.Name)
	}
}

func TestCreate_AReplayKeepsItsName(t *testing.T) {
	r := newCreateRig(t)
	first := r.create("ids", "web", "k1")
	again := r.create("ids", "web", "k1")
	if again.ID != first.ID || again.Name != "web" {
		t.Errorf("replay = %q %q, want %q web", again.ID, again.Name, first.ID)
	}
	// The replay left no claim of its own behind.
	if s := r.create("ids", "web", "k2"); s.Name != "web-2" {
		t.Errorf("name = %q, want web-2", s.Name)
	}
}

func unknownOutcome(string) error {
	return &fleet.Error{Kind: fleet.ErrorUnreachable, Reason: fleet.ReasonCreateOutcomeUnknown,
		Message: "create: no answer", Retryable: true}
}

func TestCreate_AnUnknownOutcomeKeepsTheNameForItsRetry(t *testing.T) {
	r := newCreateRig(t)
	now := time.Now()
	var mu sync.Mutex
	r.svc.history.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(d)
	}

	r.term.afterClaim = unknownOutcome
	for _, name := range []string{"web", "api"} {
		if code, _ := r.post("term", name, "k-"+name); code == http.StatusCreated {
			t.Fatalf("create %s = %d, want a failure", name, code)
		}
	}
	r.term.afterClaim = nil

	// Its session may still appear, so another create numbers around it.
	if s := r.create("term", "web", "other"); s.Name != "web-2" {
		t.Errorf("name = %q, want web-2", s.Name)
	}
	// Its retry gets the name, and leaves no claim once recorded.
	if s := r.create("term", "web", "k-web"); s.Name != "web" {
		t.Errorf("retry name = %q, want web", s.Name)
	}
	r.term.vanish("web")
	if s := r.create("term", "web", "after"); s.Name != "web" {
		t.Errorf("name after the retried session ended = %q, want web", s.Name)
	}
	// A kept name is let go in the end.
	advance(unknownNameHold + time.Second)
	if s := r.create("term", "api", "later"); s.Name != "api" {
		t.Errorf("name after the hold = %q, want api", s.Name)
	}
}

func TestCreate_AFailedCreateFreesTheName(t *testing.T) {
	r := newCreateRig(t)
	r.ids.afterClaim = func(string) error { return errors.New("no room") }
	if code, _ := r.post("ids", "web", "k1"); code == http.StatusCreated {
		t.Fatalf("create = %d, want a failure", code)
	}
	r.ids.afterClaim = nil
	if s := r.create("ids", "web", "k2"); s.Name != "web" {
		t.Errorf("name = %q, want web", s.Name)
	}
}

func TestCreate_ARelayedCreateIsNumberedByTheOwner(t *testing.T) {
	two := New("two")
	owner := newClaimingDriver(true)
	owner.add("ses_1", "one")
	if err := two.RegisterLocalDriver("ids", owner); err != nil {
		t.Fatal(err)
	}
	twoSrv := httptest.NewServer(buildMux(two, Config{Principals: []Principal{
		{Name: "one", Token: "one-token", Grants: []Grant{GrantRead, GrantRename, GrantCreate}},
	}}))
	t.Cleanup(twoSrv.Close)

	one := New("one")
	if err := one.RegisterPeerDriver("two", remote.New("two", twoSrv.URL, remote.WithSelf("one"), remote.WithIdentity("one-token"))); err != nil {
		t.Fatal(err)
	}
	oneSrv := httptest.NewServer(buildMux(one, Config{Token: testToken, AllowLocalMutations: true, AllowPeerRelay: true}))
	t.Cleanup(oneSrv.Close)

	code, raw := labelCall(t, http.MethodPost, oneSrv.URL+"/v1/machines/two/sessions/ses_1/rename", testToken,
		map[string]any{"name": "web"}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("relayed rename = %d %s", code, raw)
	}
	code, s := postNamedCreate(t, oneSrv.URL, "two", "ids", "web", "k1")
	if code != http.StatusCreated || s.Name != "web-2" {
		t.Errorf("relayed create = %d %q, want web-2", code, s.Name)
	}
}
