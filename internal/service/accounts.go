package service

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The accounts of a runtime (muster #792, #794):
//
//	GET  /v1/runtimes/{runtime}/accounts             (read)
//	PUT  /v1/runtimes/{runtime}/accounts/default     (credentials)
//	DELETE /v1/runtimes/{runtime}/accounts/{id}      (credentials)
//	POST /v1/runtimes/{runtime}/accounts/login       (credentials)
//	GET  /v1/runtimes/{runtime}/accounts/login/{id}  (credentials)
//	PUT  /v1/runtimes/{runtime}/accounts/login/{id}  (credentials)
//
// The login routes add an account through the runtime's own sign-in. They are
// routes of their own, not an option on the credentials sign-in: a service
// without them answers no such route, and never signs in over the machine's own
// account. Reading an attempt needs the grant, as there: it carries the address
// that approves it.
//
// The list is the one place an account is named: it carries the address the
// runtime reports, so it is an authenticated read, and no log line or event of
// this service repeats the address. Naming the default changes which account new
// sessions bill, so it needs the grant the credentials routes need.
//
// Local only, like the credentials routes: the path names no machine, a request
// that names another one is refused, and nothing is relayed to a peer.

// isAccountsPath reports whether path is under the accounts routes.
func isAccountsPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/v1/runtimes/")
	if !ok {
		return false
	}
	_, after, ok := strings.Cut(rest, "/")
	return ok && (after == "accounts" || strings.HasPrefix(after, "accounts/"))
}

// accountLoginAction names what a request on the add-account routes does, for
// the audit line, or "" for any other path.
func accountLoginAction(r *http.Request) string {
	if !isAccountLoginPath(r.URL.Path) {
		return ""
	}
	switch r.Method {
	case http.MethodPost:
		return "account-login-start"
	case http.MethodPut:
		return "account-login-code"
	}
	return "account-login-status"
}

// isAccountLoginPath reports whether path is under the add-account routes.
func isAccountLoginPath(path string) bool {
	if !isAccountsPath(path) {
		return false
	}
	_, after, _ := strings.Cut(strings.TrimPrefix(path, "/v1/runtimes/"), "/")
	return after == "accounts/login" || strings.HasPrefix(after, "accounts/login/")
}

// accountAdder resolves the runtime named in the path to a driver that can add
// an account, or writes the refusal.
func accountAdder(svc *Service, w http.ResponseWriter, r *http.Request) (driver.AccountAdder, bool) {
	if refusedOtherMachine(svc, w, r) {
		return nil, false
	}
	d, derr := svc.localDriverFor(fleet.RuntimeId(r.PathValue("runtime")))
	if derr != nil {
		writeError(w, derr)
		return nil, false
	}
	a, ok := d.(driver.AccountAdder)
	if !ok {
		writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: svc.Self(),
			Message: "the \"" + clipID(r.PathValue("runtime")) + "\" runtime adds no account through this service"})
		return nil, false
	}
	return a, true
}

// handleAccountLoginStart answers POST …/accounts/login with the attempt to
// show a person: a new one, or the one already waiting.
func handleAccountLoginStart(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a, ok := accountAdder(svc, w, r)
		if !ok {
			return
		}
		// The account is listed after this request has been answered, so who
		// asked is taken now. The gate has already required a principal.
		p, _ := principalOf(r)
		who, route := auditActor(actorOf(p, r)), routeOf(r)
		target := string(svc.Self()) + "/" + clipID(r.PathValue("runtime"))
		out, err := a.StartAccountLogin(func(digest string) {
			logAccountAdded(who, route, target, digest)
		})
		if err != nil {
			writeCredentialError(svc, w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	}
}

// logAccountAdded writes the one line of an account added or renewed: who asked,
// and which account by its digest. The line's time is the log's own.
func logAccountAdded(who, route, target, digest string) {
	log.Print("audit: actor=" + strconv.Quote(who) + " verb=" + string(GrantCredentials) +
		" route=" + route + " target=" + target + " account=" + digest + " action=add-account outcome=performed")
}

// maxAccountIDBytes bounds a create's `account`: no account id is longer than an
// account folder's name may be (muster #795).
const maxAccountIDBytes = 64

// auditAccountBind writes the one line of a session bound to an account: who
// asked for it, which session and which account by its digest (muster #795). It
// writes nothing for a session bound to none, for a repeat of a create that
// already wrote its line, or for one another machine served, whose answer
// carries no digest.
func (s *Service) auditAccountBind(r *http.Request, sess fleet.Session, made createOrigin) {
	if sess.Account == "" || sess.AccountDigest == "" || (sess.Replayed && sess.Adopted == nil) {
		return
	}
	p, _ := principalOf(r)
	who := actorOf(p, r)
	if who == "" {
		who = "local"
	}
	route := made.route
	if route == "" {
		route = routeOf(r)
	}
	log.Print("audit: actor=" + strconv.Quote(auditActor(who)) + " verb=" + string(GrantCreate) +
		" route=" + route + " target=" + auditTarget(s.self, sess.ID) + " account=" + sess.AccountDigest +
		" action=bind-account outcome=performed")
}

// handleAccountLoginStatus answers GET …/accounts/login/{id}.
func handleAccountLoginStatus(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a, ok := accountAdder(svc, w, r)
		if !ok {
			return
		}
		out, err := a.AccountLoginStatus(r.PathValue("id"))
		if err != nil {
			writeCredentialError(svc, w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	}
}

// handleAccountLoginCode answers PUT …/accounts/login/{id}.
func handleAccountLoginCode(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a, ok := accountAdder(svc, w, r)
		if !ok {
			return
		}
		code, ok := readCodeBody(svc, w, r)
		if !ok {
			return
		}
		defer zero(code)
		out, err := a.SubmitAccountLoginCode(r.PathValue("id"), code)
		if err != nil {
			writeCredentialError(svc, w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	}
}

// refusedOtherMachine writes the refusal for a request that names another
// machine. Answering it with this machine's accounts would be worse than
// refusing: the caller would read them, or change them, as the other's.
func refusedOtherMachine(svc *Service, w http.ResponseWriter, r *http.Request) bool {
	for _, m := range r.URL.Query()["machine"] {
		if m != "" && fleet.MachineId(m) != svc.Self() {
			writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: svc.Self(),
				Message: "a machine's accounts are listed and changed only on that machine; " +
					"this service relays no request about them"})
			return true
		}
	}
	return false
}

// handleAccounts answers GET …/accounts.
func handleAccounts(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if refusedOtherMachine(svc, w, r) {
			return
		}
		rt := fleet.RuntimeId(r.PathValue("runtime"))
		d, derr := svc.localDriverFor(rt)
		if derr != nil {
			writeError(w, derr)
			return
		}
		accounts, err := accountsOf(r.Context(), svc.Self(), d)
		if err != nil {
			writeCredentialError(svc, w, err)
			return
		}
		writeJSON(w, http.StatusOK, fleet.RuntimeAccounts{Machine: svc.Self(), Runtime: rt, Accounts: accounts})
	}
}

// accountsOf is what a driver holds: its own list where it keeps accounts, and
// otherwise its sign-in as the credentials view reports it.
func accountsOf(ctx context.Context, self fleet.MachineId, d driver.Driver) ([]fleet.RuntimeAccount, error) {
	if m, ok := d.(driver.AccountManager); ok {
		list, err := m.Accounts(ctx)
		if list == nil && err == nil {
			list = []fleet.RuntimeAccount{}
		}
		return list, err
	}
	rows := credentialsOf(d)
	if rows == nil {
		// No rows is "nobody said", never "none held" (§3.1).
		return nil, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: self,
			Message: "this runtime says nothing of which sign-in it holds"}
	}
	return signInAccounts(rows, grantsOf(d)), nil
}

// signInAccounts turns the subscription rows of a driver with one sign-in per
// provider into accounts. It counts no sessions: such a driver does not say
// which of them run on it.
func signInAccounts(rows []fleet.RuntimeCredential, grants []fleet.RuntimeGrant) []fleet.RuntimeAccount {
	out := []fleet.RuntimeAccount{}
	seen := map[string]bool{}
	for _, row := range rows {
		if row.Kind != fleet.CredentialSubscription || seen[row.Provider] {
			continue
		}
		seen[row.Provider] = true
		a := fleet.RuntimeAccount{ID: row.Provider, Provider: row.Provider, Account: row.Account, PlanLimits: row.PlanLimits}
		switch row.State {
		case fleet.CredentialUsable:
			a.State = fleet.AccountOK
		case fleet.CredentialSignedOut, fleet.CredentialRevoked:
			a.State, a.Reason = fleet.AccountSignInRequired, row.Reason
		default:
			a.State, a.Reason = fleet.AccountUnknown, row.Reason
		}
		for _, g := range grants {
			if a.State == fleet.AccountOK && g.Provider == row.Provider &&
				g.Quota != nil && g.Quota.State == fleet.QuotaLimited {
				a.State, a.Reason = fleet.AccountLimited, "the account is at a usage limit"
			}
		}
		out = append(out, a)
	}
	// With one sign-in, that one is the default. With several providers there is
	// no one account to name.
	if len(out) == 1 {
		out[0].Default = true
	}
	return out
}

// handleDefaultAccount answers PUT …/accounts/default.
func handleDefaultAccount(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if refusedOtherMachine(svc, w, r) {
			return
		}
		d, derr := svc.localDriverFor(fleet.RuntimeId(r.PathValue("runtime")))
		if derr != nil {
			writeError(w, derr)
			return
		}
		m, ok := d.(driver.AccountManager)
		if !ok {
			writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: svc.Self(),
				Message: "the \"" + clipID(r.PathValue("runtime")) + "\" runtime holds one sign-in, so there is no other to make the default"})
			return
		}
		id, ok := readAccountBody(svc, w, r)
		if !ok {
			return
		}
		digest, err := m.SetDefaultAccount(r.Context(), id)
		if err != nil {
			writeCredentialError(svc, w, err)
			return
		}
		if aw, ok := w.(*auditWriter); ok {
			aw.account = digest
		}
		writeJSON(w, http.StatusOK, fleet.AccountDefault{ID: id})
	}
}

// handleRemoveAccount answers DELETE …/accounts/{id} (muster #796).
func handleRemoveAccount(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if refusedOtherMachine(svc, w, r) {
			return
		}
		rt := fleet.RuntimeId(r.PathValue("runtime"))
		d, derr := svc.localDriverFor(rt)
		if derr != nil {
			writeError(w, derr)
			return
		}
		m, ok := d.(driver.AccountRemover)
		if !ok {
			writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: svc.Self(),
				Message: "the \"" + clipID(r.PathValue("runtime")) + "\" runtime removes no account through this service"})
			return
		}
		req, ok := removeRequest(svc, w, r)
		if !ok {
			return
		}
		id := r.PathValue("id")
		// A paced relaunch closes a session and then creates it again. Its pass
		// is held off until the remove has answered, so no session is between the
		// two without being seen here.
		svc.relaunch.stepMu.Lock()
		defer svc.relaunch.stepMu.Unlock()
		if between := svc.relaunch.between(svc.Self(), rt, id); len(between) > 0 {
			writeError(w, &fleet.Error{Kind: fleet.ErrorConflict, Reason: fleet.ReasonAccountInUse, Machine: svc.Self(),
				Retryable: true, Sessions: between,
				Message: "a relaunch is closing and starting again sessions on this account; nothing was removed"})
			return
		}
		out, digest, err := m.RemoveAccount(r.Context(), id, req)
		if aw, ok := w.(*auditWriter); ok {
			aw.account = digest
		}
		if err != nil {
			writeCredentialError(svc, w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	}
}

// removeRequest reads the query of a remove. A parameter it cannot read is a
// refusal: a remove is not guessed at.
func removeRequest(svc *Service, w http.ResponseWriter, r *http.Request) (driver.AccountRemoveRequest, bool) {
	var req driver.AccountRemoveRequest
	q := r.URL.Query()
	bad := func() (driver.AccountRemoveRequest, bool) {
		writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Machine: svc.Self(),
			Message: "a remove takes newDefault=<an id the account list gave> or noDefault=true, each at most once"})
		return driver.AccountRemoveRequest{}, false
	}
	if v, ok := q["newDefault"]; ok {
		if len(v) != 1 || v[0] == "" {
			return bad()
		}
		req.NewDefault = v[0]
	}
	if v, ok := q["noDefault"]; ok {
		if len(v) != 1 || v[0] != "true" {
			return bad()
		}
		req.NoDefault = true
	}
	return req, true
}

// defaultAccountBody is PUT …/accounts/default's body.
type defaultAccountBody struct {
	ID *string `json:"id"`
}

// readAccountBody reads {"id": "..."} from the body, bounded.
func readAccountBody(svc *Service, w http.ResponseWriter, r *http.Request) (string, bool) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxCredentialBody+1))
	var body defaultAccountBody
	if err == nil && len(raw) <= maxCredentialBody {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if dec.Decode(&body) == nil && body.ID != nil && *body.ID != "" {
			// Nothing but space may follow the object. More() says no to a
			// stray "]" or "}", so ask for the next token instead.
			if _, err := dec.Token(); err == io.EOF {
				return *body.ID, true
			}
		}
	}
	writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Machine: svc.Self(),
		Message: `the body must be a JSON object {"id": "<an id the account list gave>"} and nothing else, at most ` +
			strconv.Itoa(maxCredentialBody) + " bytes"})
	return "", false
}
