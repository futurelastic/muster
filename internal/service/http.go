package service

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/delivery"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/peerkey"
	"github.com/futurelastic/muster/internal/sessioncred"
)

// Config wires the pieces an HTTP server needs beyond the Service itself.
type Config struct {
	// Token is the single bearer token this instance accepts. There is no
	// unauthenticated mode (api-http.md §5) — every request must present
	// Authorization: Bearer <Token>, loopback or not, dev or not.
	Token string

	// Principals is the per-identity authorization table (§6, auth.go).
	// When non-empty it is authoritative and Token/AllowLocalMutations/
	// AllowPeerRelay are ignored.
	//
	// The older fields remain for a single-machine or single-token
	// deployment, where a principal table is ceremony without benefit. They
	// are not a fallback that silently engages: if a table is configured,
	// it decides everything.
	Principals []Principal

	// Table, when set, is the live principal table and is used in place of
	// Principals (muster #347): a running service replaces its contents without
	// a restart. Its non-emptiness decides the mode the way Principals does.
	Table *PrincipalTable

	// MachineList is what GET and PUT /v1/machine-list talk to (muster #352): the
	// running service's own holder of the owner-signed machine list. The service
	// package cannot verify or apply a list (that needs the pinned signer, the
	// reload and the state directory, all of which live in the binary), so it
	// asks. Nil means this machine does not use a list and both routes answer
	// that it is off.
	MachineList MachineListHolder

	// AllowLocalMutations permits create/input/interrupt/close against
	// sessions ON THIS MACHINE. Defaults FALSE — §6 requirement 3 taken
	// literally: reads may be granted broadly, mutations are opt-in.
	//
	// The gate exists because authentication alone cannot express it. A
	// single shared token cannot distinguish a peer from a local
	// supervisor, so without a verb gate anything holding the token can
	// start processes here. §6: "a service that can start processes and
	// read files is a remote-execution surface regardless of intent."
	AllowLocalMutations bool

	// AllowPeerRelay permits forwarding a mutation to a PEER. Also
	// defaults FALSE, but it is a different question, and conflating the
	// two was defect D6.
	//
	// "May something mutate sessions on my machine" is about what this host
	// exposes. "May I relay a mutation to a peer" is about what this
	// instance may do as a client, and exposes nothing here — the peer is
	// the one taking the risk, and the peer already has its own gate.
	//
	// With one flag governing both, a hardened host could not act as a
	// full-featured client: relaying required opening this machine's own
	// sessions to mutation. That is backwards, and it was found by
	// deploying rather than by reasoning.
	AllowPeerRelay bool

	// Profiling switches the profiling endpoint on (GET /v1/debug/pprof/…, muster
	// #450). Off by default, and independent of the debug grant: both must
	// hold. The operator sets it in the config file (`profilingEndpoint`), per
	// machine and at start, so a machine nobody is investigating offers nothing
	// to profile.
	Profiling bool

	// RefuseRecord refuses the record route (GET …/sessions/{id}/record, muster
	// #441) wholesale on this machine: every call answers unsupported with the
	// reason "record-off", whatever grants the caller holds, for a local session,
	// a peer target and a call relayed in alike. It is the operator's one lever
	// over the widest read this API has, set in the config file
	// (`refuseRecordReads`) per machine and at start, and it is the only lever on
	// a machine with no principal table, where a valid token is the credential.
	// Off by default: the grant that guards the route is already held by nobody
	// until written down.
	RefuseRecord bool
}

// NewMux builds the routing skeleton of api-http.md §3 over svc, using
// Go's method+wildcard ServeMux patterns (no router dependency needed).
// Every handler does real request parsing, deadline/idempotency/auth
// enforcement, and error-envelope construction; none of them implement a
// working driver behind it — that boundary is the task's, and it is drawn
// here, not faked by half-real handlers.
func NewMux(svc *Service, cfg Config) http.Handler {
	return buildMux(svc, cfg)
}

func buildMux(svc *Service, cfg Config) *timedMux {
	// Every route registered on this mux is timed (muster #555; metrics.go).
	mux := &timedMux{ServeMux: http.NewServeMux(), svc: svc}
	// The self item of GET /v1/machines reports what this machine's own
	// model grants the credential it presents to peers (#154); the model is
	// cfg, which only the mux holds.
	svc.setSelfGrantResolver(func(tok string) []string { return grantsForToken(cfg, tok) })
	svc.setPrincipalTable(cfg.Table)
	svc.refuseRecord.Store(cfg.RefuseRecord)

	mux.HandleFunc("GET /v1/health", withAuth(svc, cfg, reading(handleHealth(svc))))
	// GET /v1/whoami deliberately skips reading()'s GrantRead gate — see
	// handleWhoAmI's doc comment (whoami.go) for why a caller reading its
	// own grants is not the same authorization question as a caller
	// reading someone else's data.
	mux.HandleFunc("POST /v1/peer-key", withAuth(svc, cfg, handleRotatePeerKey(svc, cfg)))
	mux.HandleFunc("GET /v1/whoami", withAuth(svc, cfg, handleWhoAmI(svc, cfg)))
	mux.HandleFunc("GET /v1/machines", withAuth(svc, cfg, reading(handleMachines(svc))))
	mux.HandleFunc("GET /v1/runtimes", withAuth(svc, cfg, reading(handleRuntimes(svc))))
	// The credentials routes (muster #498). Their own grant, checked by the gate and
	// not by mutating(); local to this machine, never relayed.
	mux.HandleFunc("PUT /v1/runtimes/{runtime}/credentials/{provider}/api-key", withAuth(svc, cfg, credentialsGate(svc, handleLinkKey(svc))))
	mux.HandleFunc("DELETE /v1/runtimes/{runtime}/credentials/{provider}/api-key", withAuth(svc, cfg, credentialsGate(svc, handleUnlinkKey(svc))))
	mux.HandleFunc("POST /v1/runtimes/{runtime}/credentials/{provider}/subscription/login", withAuth(svc, cfg, credentialsGate(svc, handleLoginStart(svc))))
	mux.HandleFunc("GET /v1/runtimes/{runtime}/credentials/{provider}/subscription/login", withAuth(svc, cfg, credentialsGate(svc, handleLoginCurrent(svc))))
	mux.HandleFunc("GET /v1/runtimes/{runtime}/credentials/{provider}/subscription/login/{id}", withAuth(svc, cfg, credentialsGate(svc, handleLoginStatus(svc))))
	mux.HandleFunc("PUT /v1/runtimes/{runtime}/credentials/{provider}/subscription/login/{id}", withAuth(svc, cfg, credentialsGate(svc, handleLoginCode(svc))))
	mux.HandleFunc("DELETE /v1/runtimes/{runtime}/credentials/{provider}/subscription", withAuth(svc, cfg, credentialsGate(svc, handleSignOut(svc))))
	// Token files saved on this machine that belong to no account (muster #628).
	// Local, like the routes above.
	mux.HandleFunc("GET /v1/runtimes/{runtime}/saved-credentials", withAuth(svc, cfg, credentialsGate(svc, handleSavedCredentials(svc))))
	mux.HandleFunc("DELETE /v1/runtimes/{runtime}/saved-credentials/{digest}", withAuth(svc, cfg, credentialsGate(svc, handleRemoveSavedCredential(svc))))
	// The accounts of a runtime (muster #792, #794). The list is a read; naming
	// the default decides what new sessions bill, and adding an account signs
	// this machine in, so both are behind the credentials grant. Local to this
	// machine, never relayed.
	mux.HandleFunc("GET /v1/runtimes/{runtime}/accounts", withAuth(svc, cfg, reading(handleAccounts(svc))))
	mux.HandleFunc("PUT /v1/runtimes/{runtime}/accounts/default", withAuth(svc, cfg, credentialsGate(svc, handleDefaultAccount(svc))))
	mux.HandleFunc("DELETE /v1/runtimes/{runtime}/accounts/{id}", withAuth(svc, cfg, credentialsGate(svc, handleRemoveAccount(svc))))
	mux.HandleFunc("POST /v1/runtimes/{runtime}/accounts/login", withAuth(svc, cfg, credentialsGate(svc, handleAccountLoginStart(svc))))
	mux.HandleFunc("GET /v1/runtimes/{runtime}/accounts/login/{id}", withAuth(svc, cfg, credentialsGate(svc, handleAccountLoginStatus(svc))))
	mux.HandleFunc("PUT /v1/runtimes/{runtime}/accounts/login/{id}", withAuth(svc, cfg, credentialsGate(svc, handleAccountLoginCode(svc))))
	// A read in every sense but the verb: it carries a body and changes nothing,
	// so it needs only the read grant (grantForVerb, #344).
	mux.HandleFunc("POST /v1/posture/dry-run", withAuth(svc, cfg, reading(handlePostureDryRun(svc))))
	// muster #1040: whether the tool servers an agent definition names are
	// available on a runtime and can be reached. It changes nothing, so it needs
	// only the read grant (grantForVerb, #344), like the posture dry run.
	mux.HandleFunc("POST /v1/machines/{machine}/runtimes/{runtime}/tool-servers/check", withAuth(svc, cfg, reading(handleToolServerCheck(svc))))
	mux.HandleFunc("GET /v1/sessions", withAuth(svc, cfg, reading(handleListSessions(svc))))
	mux.HandleFunc("GET /v1/sessions/closed", withAuth(svc, cfg, reading(handleListClosedSessions(svc))))
	mux.HandleFunc("GET /v1/sessions/watch", withAuth(svc, cfg, reading(handleWatchSessions(svc))))
	mux.HandleFunc("POST /v1/machines/{machine}/sessions", withAuth(svc, cfg, mutating(svc, cfg, handleCreateSession(svc))))
	mux.HandleFunc("GET /v1/machines/{machine}/sessions/{id}", withAuth(svc, cfg, reading(handleGetSession(svc))))
	mux.HandleFunc("GET /v1/machines/{machine}/sessions/{id}/environment", withAuth(svc, cfg, reading(handleSessionEnvironment(svc))))
	mux.HandleFunc("GET /v1/machines/{machine}/sessions/{id}/turns", withAuth(svc, cfg, revealing(handleTurns(svc))))
	// The record route (muster #441): the wider sibling of turns, under its own
	// grant (recordGate) and refusable wholesale by the operator (cfg.RefuseRecord).
	mux.HandleFunc("GET /v1/machines/{machine}/sessions/{id}/record", withAuth(svc, cfg, recordGate(handleRecord(svc, cfg.RefuseRecord))))
	// One image of that record, by the reference an image entry carries (muster
	// #442): the same grant, the same switch, the same audit line.
	mux.HandleFunc("GET /v1/machines/{machine}/sessions/{id}/record/media/{ref}", withAuth(svc, cfg, recordGate(handleRecordMedia(svc, cfg.RefuseRecord))))
	mux.HandleFunc("GET /v1/machines/{machine}/sessions/{id}/composer", withAuth(svc, cfg, reading(handleComposer(svc))))
	mux.HandleFunc("POST /v1/machines/{machine}/sessions/{id}/input", withAuth(svc, cfg, mutating(svc, cfg, handleSendInput(svc, cfg))))
	// A reply to a request a session's send recorded (muster #638): no session in
	// the path, because the machine that owns the request resolves who sent it.
	mux.HandleFunc(replyPattern, withAuth(svc, cfg, mutating(svc, cfg, handleReply(svc, cfg))))
	// A stop without a reply, told by the machine it happened on, and the final
	// message kept for a request (muster #718). The read checks its own grant.
	mux.HandleFunc(stopPattern, withAuth(svc, cfg, mutating(svc, cfg, handleStop(svc))))
	mux.HandleFunc(finalMessagePattern, withAuth(svc, cfg, handleFinalMessage(svc)))
	// What one session sent, read under the record grant and switch, and a
	// peer's report of how a message it held ended (muster #739).
	mux.HandleFunc(sentPattern, withAuth(svc, cfg, recordGate(handleSent(svc, cfg.RefuseRecord))))
	mux.HandleFunc(sentOutcomePattern, withAuth(svc, cfg, mutating(svc, cfg, handleSentOutcome(svc))))
	mux.HandleFunc("GET /v1/machines/{machine}/sessions/{id}/holds", withAuth(svc, cfg, reading(handleListHolds(svc))))
	mux.HandleFunc("DELETE /v1/machines/{machine}/sessions/{id}/holds/{holdId}", withAuth(svc, cfg, mutating(svc, cfg, handleCancelHold(svc))))
	mux.HandleFunc("GET /v1/machines/{machine}/input-audit", withAuth(svc, cfg, reading(handleInputAudit(svc))))
	// muster #605: who typed the session's current turn. A session reads its own
	// (sessionGate); everyone else takes the read grant.
	mux.HandleFunc(speakerPattern, withAuth(svc, cfg, reading(handleSpeaker(svc))))
	mux.HandleFunc("POST /v1/machines/{machine}/sessions/{id}/respond", withAuth(svc, cfg, mutating(svc, cfg, handleRespond(svc))))
	mux.HandleFunc("POST /v1/machines/{machine}/sessions/{id}/interrupt", withAuth(svc, cfg, mutating(svc, cfg, handleInterrupt(svc))))
	mux.HandleFunc("POST /v1/machines/{machine}/sessions/{id}/discard", withAuth(svc, cfg, mutating(svc, cfg, handleDiscard(svc))))
	mux.HandleFunc("POST /v1/machines/{machine}/sessions/{id}/rename", withAuth(svc, cfg, mutating(svc, cfg, handleRename(svc))))
	mux.HandleFunc("POST /v1/machines/{machine}/sessions/{id}/keys", withAuth(svc, cfg, mutating(svc, cfg, handleKeys(svc))))
	mux.HandleFunc("POST /v1/machines/{machine}/sessions/{id}/labels", withAuth(svc, cfg, mutating(svc, cfg, handleLabels(svc))))
	mux.HandleFunc("POST /v1/machines/{machine}/sessions/{id}/remote-control", withAuth(svc, cfg, mutating(svc, cfg, handleRemoteControl(svc))))
	// muster #1026: change how long a running session's engine may stay idle
	// before it is stopped, or "never" to stop it for idleness never again.
	mux.HandleFunc("POST /v1/machines/{machine}/sessions/{id}/sleep", withAuth(svc, cfg, mutating(svc, cfg, handleSleep(svc))))
	// Narrow verbs that switch a running session's model or effort (muster #526),
	// each under its own grant, neither of which is human-relay.
	mux.HandleFunc("POST /v1/machines/{machine}/sessions/{id}/model", withAuth(svc, cfg, mutating(svc, cfg, handleSwitch(svc, switchModel))))
	mux.HandleFunc("POST /v1/machines/{machine}/sessions/{id}/effort", withAuth(svc, cfg, mutating(svc, cfg, handleSwitch(svc, switchEffort))))
	mux.HandleFunc("POST /v1/machines/{machine}/sessions/{id}/revive", withAuth(svc, cfg, mutating(svc, cfg, handleRevive(svc))))
	mux.HandleFunc("DELETE /v1/machines/{machine}/sessions/{id}", withAuth(svc, cfg, mutating(svc, cfg, handleClose(svc))))
	// The paced relaunch (muster #714): every session of one runtime of THIS
	// machine closed and resumed, a few at a time. It names no machine and is
	// never relayed.
	mux.HandleFunc("POST /v1/runtimes/{runtime}/relaunch", withAuth(svc, cfg, mutating(svc, cfg, handleRelaunchStart(svc))))
	mux.HandleFunc("GET /v1/runtimes/{runtime}/relaunch/{id}", withAuth(svc, cfg, reading(handleRelaunchGet(svc))))
	mux.HandleFunc("DELETE /v1/runtimes/{runtime}/relaunch/{id}", withAuth(svc, cfg, mutating(svc, cfg, handleRelaunchCancel(svc))))
	// Resuming the sessions a usage limit cut off (muster #623). This machine's
	// only; never relayed.
	mux.HandleFunc("POST /v1/runtimes/{runtime}/quota/resume", withAuth(svc, cfg, mutating(svc, cfg, handleQuotaResume(svc))))
	mux.HandleFunc("GET /v1/events", withAuth(svc, cfg, reading(handleEvents(svc))))
	// The owner-signed machine list, handed from one machine to another (#352).
	// Serving it is a read; accepting one is its own grant, checked before the
	// body is read, which is why this route authenticates by its headers.
	mux.HandleFunc("GET /v1/machine-list", withAuth(svc, cfg, reading(handleGetMachineList(cfg))))
	mux.HandleFunc("PUT /v1/machine-list", withAuthDeferringBody(svc, cfg, pushListGate(svc, handlePutMachineList(cfg))))
	// The process's own profiles, for an operator who must see where time goes
	// (#450). Always registered, so every refusal is an error envelope rather than
	// the mux's plain 404; debugGate decides who gets in and whether the machine
	// offers it at all.
	mux.HandleFunc("GET /v1/debug/pprof/{$}", withAuth(svc, cfg, debugGate(svc, cfg, handleDebugIndex())))
	mux.HandleFunc("GET /v1/debug/pprof/{name}", withAuth(svc, cfg, debugGate(svc, cfg, handleDebugProfile(svc))))
	// The MCP endpoint (muster #638): a session's tools for listing, sending and
	// replying, on loopback only and under its own credential. Every tool call is
	// served through this same mux as the request it stands for.
	mux.HandleFunc(mcpPattern, mcpEndpoint(svc, cfg, mux))
	// Latency of every route and loop, per caller (#555).
	mux.HandleFunc("GET /v1/metrics", withAuth(svc, cfg, reading(handleMetrics(svc))))
	// The description of the routes above (muster #744). It needs a token and no
	// grant: it is the same text on every machine running this build and says
	// nothing about this one. Never relayed.
	mux.HandleFunc("GET "+openAPIPath, withAuth(svc, cfg, handleOpenAPI()))

	return mux
}

// withAuth enforces api-http.md §5: no request is served without a bearer
// token, ever — not for loopback, not for development. cfg.Token is a
// single shared secret appropriate to a small, statically-configured fleet
// (§7.2); it is not a multi-tenant credential store, and this middleware
// does not pretend otherwise. Per-peer, per-verb authorization (§6.3) is
// what Config.Principals implements below, once a deployment configures
// more than one peer identity to distinguish — this function only
// authenticates and resolves; mutating and reading are what consult a
// resolved principal's grants (muster #80 found this comment had
// drifted from the code it sits above: the "future work" it once was had
// already landed for the mutating verbs by the time this was written, and
// only the read half was still true).
func withAuth(svc *Service, cfg Config, next http.HandlerFunc) http.HandlerFunc {
	return authenticated(svc, cfg, false, next)
}

// withAuthDeferringBody is withAuth for a route that must decide what a caller
// may do BEFORE it reads the body. A bearer caller is unaffected (its
// credential is in a header); a signed caller is verified from its headers, and
// the request carries a mark that its body has not yet been checked against the
// digest it signed, which checkedBody (machinelist.go) then does. One route uses
// it, the machine-list push (muster #352).
func withAuthDeferringBody(svc *Service, cfg Config, next http.HandlerFunc) http.HandlerFunc {
	return authenticated(svc, cfg, true, next)
}

func authenticated(svc *Service, cfg Config, deferBody bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A session credential authenticates as the session, never as an
		// operator or peer (muster #637). This is checked first and outside the
		// table/single-token split, because it must work in both modes: the
		// principal it builds is what carries the caller into the audit trail
		// and what keeps relayTrusted from honouring relay headers on a request
		// that carries none. A token with the session prefix that names no live
		// record falls through to today's path and is refused there.
		if store := svc.sessionCredentialStore(); store != nil {
			if sessioncred.IsToken(bearerOf(r)) {
				if id, ok := store.Lookup(bearerOf(r)); ok {
					p := svc.sessionPrincipal(cfg, id)
					if ferr := svc.sessionGate(p, r); ferr != nil {
						writeError(w, ferr)
						return
					}
					ctx := withPrincipal(r.Context(), p)
					if deferBody {
						ctx = context.WithValue(ctx, bodyUncheckedKey{}, true)
					}
					next(w, r.WithContext(ctx))
					return
				}
			}
		}
		if len(cfg.principals()) > 0 {
			if peerkey.IsSigned(r.Header.Get("Authorization")) {
				// A peer proving it holds a private key (muster #350). Token
				// peers never reach this: their header is "Bearer …".
				p, ferr := svc.authenticateSigned(cfg, r, deferBody)
				if ferr != nil {
					writeError(w, ferr)
					return
				}
				if ferr := svc.localOnlyGate(p, r); ferr != nil {
					writeError(w, ferr)
					return
				}
				ctx := withPrincipal(r.Context(), p)
				if deferBody {
					ctx = context.WithValue(ctx, bodyUncheckedKey{}, true)
				}
				next(w, r.WithContext(ctx))
				return
			}
			p, ok := cfg.principalFor(r)
			if !ok {
				writeError(w, &fleet.Error{
					Kind:    fleet.ErrorUnauthorized,
					Message: "unrecognised credential",
				})
				return
			}
			if ferr := svc.localOnlyGate(p, r); ferr != nil {
				writeError(w, ferr)
				return
			}
			next(w, r.WithContext(withPrincipal(r.Context(), p)))
			return
		}
		want := "Bearer " + cfg.Token
		if cfg.Token == "" || r.Header.Get("Authorization") != want {
			writeError(w, &fleet.Error{
				Kind:    fleet.ErrorUnauthorized,
				Message: "missing or invalid Authorization bearer token",
			})
			return
		}
		next(w, r)
	}
}

// bodyUncheckedKey marks a request whose signature was verified from its headers
// alone: its body must go through checkedBody before anything acts on it.
type bodyUncheckedKey struct{}

type principalKey struct{}

func withPrincipal(ctx context.Context, p Principal) context.Context {
	// The metrics registry is keyed by principal name (#555), so a session —
	// whose name is unique per session — would grow it once per session. All
	// sessions report under one constant instead (muster #637).
	name := p.Name
	if p.isSession() {
		name = "session"
	}
	notePrincipal(ctx, name) // tells the route timer above authentication who this is (#555)
	return context.WithValue(ctx, principalKey{}, p)
}

// principalOf returns the resolved principal, and whether a table was in use.
func principalOf(r *http.Request) (Principal, bool) {
	p, ok := r.Context().Value(principalKey{}).(Principal)
	return p, ok
}

// mutating gates the verbs that change something behind Config.AllowMutations
// (§6 requirement 3). A refusal here is unauthorized, not unsupported: the
// driver is perfectly capable, and this instance is configured not to permit
// it. Reporting "unsupported" would tell a req something false about the
// runtime and invite it to give up permanently on a capability that exists.
func mutating(svc *Service, cfg Config, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		target := fleet.MachineId(r.PathValue("machine"))

		// The clock starts when the verb is admitted, so the audit line can say
		// how long it ran and which phases a handler or driver noted (#450).
		r = withTiming(r)

		// The acting-person claim is decided once, here, before anything builds a
		// Caller or writes an audit line from the request (muster #349).
		acting := svc.resolveActing(r)
		r = r.WithContext(withActing(r.Context(), acting))

		// With a principal table, §6 requirement 3 is expressible as
		// written: per verb, per identity. D6's host/client split survives
		// as the difference between a verb grant and GrantRelay. Without
		// one there is the shared token and the two flags.
		p, table := principalOf(r)
		need := grantForVerb(r)
		if target != "" && target != svc.Self() {
			need = GrantRelay
		}
		var denied *fleet.Error
		if table {
			if !p.Allows(need) {
				denied = &fleet.Error{
					Kind: fleet.ErrorUnauthorized,
					Message: "principal " + p.Name + " does not hold the " +
						string(need) + " grant (§6). Every grant defaults to " +
						"denied, on a fresh deployment as much as an established " +
						"one — this is expected until an operator adds " +
						string(need) + " to this principal's grants, not a bug.",
					Machine: target,
				}
			}
		} else {
			// The audit lines name the token, never its value (muster #784).
			p = Principal{Name: sharedTokenActor}
			allowed, why := cfg.AllowLocalMutations,
				"this host does not permit mutation of its own sessions (§6; FLEET_ALLOW_MUTATIONS)"
			if need == GrantRelay {
				allowed, why = cfg.AllowPeerRelay,
					"this instance does not relay mutations to peers (§6; FLEET_ALLOW_RELAY). "+
						"Note this is a separate grant from mutating local sessions: a hardened "+
						"host may still be a full-featured client"
			}
			if !allowed {
				denied = &fleet.Error{Kind: fleet.ErrorUnauthorized, Message: why, Machine: target}
			}
		}
		if denied != nil {
			logDenied(p, need, target, r, denied)
			writeError(w, denied)
			return
		}
		// After the grant check, so a caller who may not do this still hears
		// that, and before anything runs (muster #508).
		if refuseWhileReconciling(w, svc, target) {
			return
		}
		// Run first, then log what actually happened. Logging the
		// authorization decision as though it were the outcome made a
		// destroy and a refusal indistinguishable in the trail.
		gw := &generationWriter{ResponseWriter: w, svc: svc}
		aw := &auditWriter{ResponseWriter: gw}
		logActingDrop(p, r)
		func() {
			defer gw.settle()
			svc.unlessRelaunching(aw, r, next)
		}()
		logMutation(p, need, target, r, aw)
	}
}

// unlessRelaunching runs next unless it would change a session a paced relaunch
// holds (muster #714), and counts the call while it runs, so a run does not take
// a session somebody is changing. It applies to a session of this machine; every
// route of one carries the machine and the id.
func (svc *Service) unlessRelaunching(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	machine, id := fleet.MachineId(r.PathValue("machine")), r.PathValue("id")
	if id == "" || machine != svc.Self() {
		next(w, r)
		return
	}
	done, ok := svc.relaunch.admit(id, fleet.RuntimeId(r.URL.Query().Get("runtime")))
	if !ok {
		writeError(w, relaunchingRefusal(machine, id))
		return
	}
	defer done()
	next(w, r)
}

// generationWriter moves the list snapshot's generation when a verb that was
// admitted finishes, and again before its first byte reaches the client.
//
// The event plane does not stamp every effect of a mutating request (a close, a
// create with no labels), and the driver's own event for the rest can arrive
// after the response. A client that closes a session and immediately lists must
// not be told it is still there by a snapshot built a moment before, so the
// generation moves before the response can be read — on the first write, and
// once more when the handler returns, which covers a handler that never wrote
// and a write that was flushed early. A refused request (the gates above) never
// gets here, so a caller without the grant cannot churn the snapshot.
type generationWriter struct {
	http.ResponseWriter
	svc    *Service
	bumped bool
}

func (g *generationWriter) bump() {
	if !g.bumped {
		g.bumped = true
		g.svc.lists.invalidate()
	}
}

func (g *generationWriter) settle() {
	g.svc.lists.invalidate()
}

func (g *generationWriter) WriteHeader(code int) {
	g.bump()
	g.ResponseWriter.WriteHeader(code)
}

func (g *generationWriter) Write(b []byte) (int, error) {
	g.bump()
	return g.ResponseWriter.Write(b)
}

func (g *generationWriter) Flush() {
	g.bump()
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the real writer.
func (g *generationWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }

// reading gates every read route behind Config.Principals' read grant (§6)
// — the read-side counterpart mutating already provides for every mutating
// verb (muster #80). Before this existed, grantForVerb's own GrantRead
// answer for a GET was computed by nothing and consulted by nothing:
// withAuth resolved a principal and asked no further question, so any
// authenticated principal — a janitor scoped to one narrow mutating grant,
// or one holding no grants at all — could still list every session on
// every configured peer, read every working directory, and subscribe to
// the full event stream. Not exploitable (every route still needs a valid
// bearer token; there is no unauthenticated mode), but the least-privilege
// model the principal table exists to provide was not enforced on its read
// half, and an operator reading the spec would reasonably believe it was.
//
// Deliberately NOT mutating()'s relay-target upgrade: a fleet-scoped read,
// or one explicitly naming a peer machine, needs only GrantRead here,
// regardless of target. Ruled, not defaulted into (muster #81): a
// relayed mutation changes state on a machine the caller is not talking to,
// while a relayed read does not, so requiring GrantRelay for both would
// treat reaching and changing as one act. The symmetric rule — folding
// relay into this check too — was considered and rejected on a measured
// cost, not a hypothetical one: at least one principal this fleet is
// observed through holds read without relay today, and that option would
// have refused its calls silently the moment it landed. Full reasoning,
// including both alternatives considered and rejected: docs/spec/api-http.md
// §5 (Authorization, the normative grants section) and
// docs/adr/81-relay-grant-not-required-for-reads.md.
//
// A no-op when no principal table is configured. The legacy single-token
// model's read side has no equivalent gate BY DESIGN — AllowLocalMutations'
// own doc comment states it plainly: "reads may be granted broadly,
// mutations are opt-in" — and this wrapper leaves that model exactly as it
// was; it only ever has something to check once principalOf resolves.
func reading(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := principalOf(r)
		if !ok {
			next(w, r)
			return
		}
		if !p.Allows(GrantRead) {
			target := fleet.MachineId(r.PathValue("machine"))
			denied := &fleet.Error{
				Kind: fleet.ErrorUnauthorized,
				Message: "principal " + p.Name + " does not hold the read grant (§6). " +
					"Every grant defaults to denied, on a fresh deployment as much as an " +
					"established one — this is expected until an operator adds read to " +
					"this principal's grants, not a bug.",
				Machine: target,
			}
			logDenied(p, GrantRead, target, r, denied)
			writeError(w, denied)
			return
		}
		next(w, r)
	}
}

// callerFrom derives the authority a request is made on behalf of (§6, §13).
//
// Credential is the bearer token the req actually presented — not this
// service's own. A remote driver forwards it only when this machine holds no
// credential of its own on the peer (one shared token). Otherwise it
// authenticates there as this machine, the peer judges the call by what it
// grants this machine, and Principal travels as an assertion (ADR 860).
//
// Principal is provenance, not identity, and the difference is worth being
// honest about. While the fleet authenticates with one shared token (§7.2),
// nothing distinguishes one bearer from another, so the most specific true
// statement available is where the request came from. It is recorded for the
// audit trail §6 requirement 4 asks for — "actor, verb, target, outcome" —
// and it should be read as an address, because that is all it is. Real
// per-peer identity is §6's outstanding work; when it arrives, it lands
// here and nothing above this function changes.
func callerFrom(r *http.Request) fleet.Caller {
	// A resolved principal is an identity; the address below is only what
	// is available when no table is configured.
	if p, ok := principalOf(r); ok {
		return callerFor(p, r)
	}
	origin := r.RemoteAddr
	if host, _, err := net.SplitHostPort(origin); err == nil {
		origin = host
	}
	return fleet.Caller{
		Principal:  "addr:" + origin,
		Credential: bearerOf(r),
	}
}

// requestFrom builds the caller-side context of an operation (§2.6): who is
// asking, and what they believe about the target.
//
// Expect.StartedAt is read from ?startedAt=, and its absence is meaningful
// rather than incidental: a caller that supplies it gets §5.4's real
// guarantee — "destroy the session I looked at" — while a caller that omits it
// gets the weaker one a driver can offer from its own sightings, and is told
// which it got when the operation refuses.
//
// RuntimeHint is read from ?runtime= for the same reason startedAt is: it is
// something the caller said, and the one resolution that cannot see the query
// is a peer's (#461). A local resolution reads the query itself where the
// route is handled; a session-addressed call to a peer reaches the remote
// driver with only this Request, so it travels here. Routes that do not
// address a session never read it.
func requestFrom(r *http.Request) fleet.Request {
	req := fleet.Request{
		Caller:      callerFrom(r),
		RuntimeHint: fleet.RuntimeId(r.URL.Query().Get("runtime")),
	}
	if raw := r.URL.Query().Get("startedAt"); raw != "" {
		if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			req.Expect.StartedAt = &ts
		} else if ts, err := time.Parse(time.RFC3339, raw); err == nil {
			req.Expect.StartedAt = &ts
		}
	}
	return req
}

// bearerOf extracts the presented token. It deliberately does not validate —
// withAuth has already done that, and a second opinion here could only
// disagree.
func bearerOf(r *http.Request) string {
	const p = "Bearer "
	v := r.Header.Get("Authorization")
	if len(v) > len(p) && strings.EqualFold(v[:len(p)], p) {
		return v[len(p):]
	}
	return ""
}

func writeError(w http.ResponseWriter, e *fleet.Error) {
	writeErrorStatus(w, e.Kind.DefaultHTTPStatus(), e)
}

// writeErrorStatus is writeError for the one refusal whose status departs from
// its kind's (loopbackOnly).
func writeErrorStatus(w http.ResponseWriter, status int, e *fleet.Error) {
	// The audit line of the request is written after the handler returns and
	// would otherwise know only the status (muster #416).
	noteError(w, e)
	w.Header().Set("Fleet-Clock", time.Now().Format(time.RFC3339Nano))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(fleet.ErrorEnvelope{Error: *e})
}

// writeJSON encodes v before it writes the status line: a value that will not
// encode is then an error answer and a log line, never a success with no body
// (muster #774).
//
// The error answer is "unreachable" — the caller knows nothing about what the
// call did — and not retryable: the call may have been carried out already, so
// repeating a delivery on this answer alone could repeat it.
func writeJSON(w http.ResponseWriter, status int, v any) {
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(v); err != nil {
		log.Printf("muster: an answer with status %d could not be encoded: %s (#774)",
			status, logtext.Text(err.Error(), auditErrorMax))
		writeError(w, &fleet.Error{Kind: fleet.ErrorUnreachable, Message: "the call was handled but its answer " +
			"could not be encoded, so its outcome is not reported here; read the session before repeating a " +
			"change (a create repeated under the same Idempotency-Key answers for the same session) (#774)"})
		return
	}
	w.Header().Set("Fleet-Clock", time.Now().Format(time.RFC3339Nano))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}

// setResolutionHeaders makes resolveSessionDriver's choice visible on the
// wire (muster issue #60 guardrail 2) — set once, right after a
// resolution succeeds, so it is present whether the operation that follows
// eventually succeeds or fails. §5.7 forbids a caller who named its runtime
// and a caller who got the machine's configured default rendering alike;
// a log line is not "the answer", so this is a header rather than an entry
// only an operator can read afterwards.
//
// Fleet-Runtime names the runtime that actually served the call — useful on
// its own for the bare-id single-driver and existence-matched cases, which
// otherwise have no way to tell a caller which runtime answered short of
// the runtime field already carried by a session read. Fleet-Runtime-
// Resolution is set to "default" ONLY when the configured default runtime
// was the tiebreak; its absence is itself informative — every other
// resolution is as trustworthy as a caller naming its own runtime, because
// each is either the caller's own word or a fact this machine just
// confirmed by asking.
//
// rt == "" (the peer and error paths) sets nothing: a peer resolution
// carries no local runtime id to report, and an unresolved call has no
// driver to attribute a header to at all.
func setResolutionHeaders(w http.ResponseWriter, rt fleet.RuntimeId, via runtimeResolution) {
	if rt != "" {
		w.Header().Set("Fleet-Runtime", string(rt))
	}
	if via == resolvedDefault {
		w.Header().Set("Fleet-Runtime-Resolution", "default")
	}
}

// writeDriverError maps a Go-level driver error to the wire error kind
// api-http.md §2 defines. Only reached for a driver-level failure — a
// refusal (DeliveryReceipt.Outcome == "refused") is not an error at all
// and is written as an ordinary 200 by its own handler.
func writeDriverError(w http.ResponseWriter, machine fleet.MachineId, deadline time.Duration, err error) {
	// A peer that already classified this failure has said something this
	// service cannot improve on: adopt its kind rather than re-deriving one.
	//
	// This is §13.2's rule — "adopt a peer's SourceStatus; never
	// re-synthesize it" — applied to errors, and it was found the same way,
	// by watching a correct answer get worse in transit. The peer returned
	// conflict (§5.4: the caller's belief is stale); re-classification here
	// turned it into invalid, telling the caller to fix its syntax when what
	// it should do is re-read and decide.
	var relayed *fleet.Error
	if errors.As(err, &relayed) && relayed.Kind != "" {
		if relayed.RetryAfter > 0 {
			// Rounded up: a caller that waits exactly this long must not be early.
			seconds := int((relayed.RetryAfter + time.Second - 1) / time.Second)
			w.Header().Set("Retry-After", strconv.Itoa(seconds))
		}
		writeError(w, relayed)
		return
	}

	switch {
	case isConversationIdError(err):
		// #268: the session exists; the caller addressed it by its
		// conversation id. Still not_found (no session HAS this id), but the
		// message says what the id is and the ids to use travel structured.
		var ce *fleet.ConversationIdError
		errors.As(err, &ce)
		writeError(w, &fleet.Error{Kind: fleet.ErrorNotFound, Message: ce.Error(), Machine: machine,
			Reason: fleet.ReasonConversationId, SessionIds: ce.SessionIds})
	case errors.Is(err, fleet.ErrNoSuchSession):
		// The machine answered, and there is no such session. Distinct from
		// unreachable, which is the machine not answering at all — see
		// fleet.ErrorUnreachable's comment for why conflating them is the
		// worst mistake a client of this API can make.
		writeError(w, &fleet.Error{Kind: fleet.ErrorNotFound, Message: err.Error(), Machine: machine})
	case errors.Is(err, fleet.ErrNoTurnRecord):
		// The session exists; the source of its turns does not (yet). Retryable,
		// because the usual cause is a record the runtime has not written.
		writeError(w, &fleet.Error{Kind: fleet.ErrorNotFound, Message: err.Error(), Machine: machine, Retryable: true})
	case errors.Is(err, fleet.ErrNoSuchMedia):
		// A media reference that is unknown or has expired (muster #442). One
		// answer for every way a reference can fail, and NOT retryable: asking
		// again does not bring the image back.
		writeError(w, &fleet.Error{Kind: fleet.ErrorNotFound, Message: err.Error(), Machine: machine})
	case errors.Is(err, fleet.ErrAmbiguousTarget):
		// §5.4: the caller's belief and the world disagree. Well-formed
		// request, conflicting state — 409, not 400.
		writeError(w, &fleet.Error{Kind: fleet.ErrorConflict, Message: err.Error(), Machine: machine})
	case errors.Is(err, driver.ErrSessionNotReady):
		// #537: the session exists and will take the message once its lane is up.
		// Well-formed request, state that is about to change — a retryable 409,
		// never the 400 a caller reads as final.
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds))
		writeError(w, &fleet.Error{Kind: fleet.ErrorConflict, Message: err.Error(), Machine: machine,
			Reason: fleet.ReasonSessionNotReady, Retryable: true})
	case isUnsupported(err):
		writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported, Message: err.Error(), Machine: machine})
	case isDeadlineExceeded(err) || isCancelled(err):
		// Time ran out, or the caller went away: nothing the caller asked for was
		// refused, so it is never invalid (a 400 an operator's client reads as
		// final) and it is retryable. The message says which budget ran out
		// (muster #476).
		writeError(w, &fleet.Error{
			Kind:      fleet.ErrorUnreachable,
			Message:   outOfTimeMessage(err, deadline),
			Machine:   machine,
			Retryable: true,
		})
	default:
		writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error(), Machine: machine})
	}
}

// parseDeadline reads Fleet-Deadline-Ms (api-http.md §3.3). Absent or
// malformed, it returns 0, meaning "no caller-supplied bound" — the
// driver's own declared deadline applies unmodified (effectiveDeadline).
func parseDeadline(r *http.Request) time.Duration {
	raw := r.Header.Get("Fleet-Deadline-Ms")
	if raw == "" {
		return 0
	}
	ms, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ms <= 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}

// healthAnswer is GET /v1/health's answer. A peer reads the PRESENCE of several of
// these keys as "this build has that feature" (internal/drivers/remote), so a
// key that is always written here stays without omitempty, and the four that are
// written only when there is something to say keep it.
type healthAnswer struct {
	Epoch                        string            `json:"epoch"`
	Cursor                       int64             `json:"cursor"`
	StartedAt                    string            `json:"startedAt"`
	Build                        fleet.Build       `json:"build"`
	MaxInputBytes                int               `json:"maxInputBytes"`
	Labels                       fleet.LabelLimits `json:"labels"`
	SupportsConversationId       bool              `json:"supportsConversationId"`
	SupportsIsolateEnvironment   bool              `json:"supportsIsolateEnvironment"`
	SupportsIsolateConfiguration bool              `json:"supportsIsolateConfiguration"`
	SupportsSandbox              bool              `json:"supportsSandbox"`
	SupportsLaunchSettings       bool              `json:"supportsLaunchSettings"`
	SupportsStatusLinePlanLimits bool              `json:"supportsStatusLinePlanLimits"`
	// SupportsNextTurn says this service honours a send's `turn: "next"` (muster
	// #749). A peer asks before it relays one, so an older build is never handed
	// a message it would deliver as an ordinary send.
	SupportsNextTurn bool `json:"supportsNextTurn"`
	// SupportsAccount says the create endpoint understands `account` (muster
	// #795). A peer asks before it relays one, so a create is never handed to a
	// build that would drop the field and start it on another account.
	SupportsAccount bool `json:"supportsAccount"`
	// SupportsSleepAfter says the create endpoint understands `sleepAfter` (muster
	// #1026) and the sleep route is served. A peer asks EACH time before relaying a
	// create that names one, `never` included: a build that predates the field would
	// drop it, answer 201, and may park the session anyway.
	SupportsSleepAfter          bool                                 `json:"supportsSleepAfter"`
	LaunchSettingsOutsideBypass []string                             `json:"launchSettingsOutsideBypass"`
	Drivers                     []driverSummary                      `json:"drivers"`
	QuotaResume                 fleet.QuotaResumeHealth              `json:"quotaResume"`
	Counters                    map[fleet.RuntimeId]map[string]int64 `json:"counters"`
	ListSnapshot                map[string]int64                     `json:"listSnapshot"`
	Modules                     *DeliveryModulesStatus               `json:"modules,omitempty"`
	NeedsRecreation             map[fleet.RuntimeId]recreationHealth `json:"needsRecreation,omitempty"`
	StateBehind                 map[string]behindHealth              `json:"stateBehind,omitempty"`
	Closer                      *CloserReport                        `json:"closer,omitempty"`
}

func handleHealth(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body := healthAnswer{
			Epoch: svc.epoch,
			// The event plane is real now, so this reports the actual
			// high-water mark. It used to be a hardcoded 0 with a comment
			// explaining that no event bus existed — true when written, and
			// left behind when one did. A health endpoint that reports a
			// constant is worse than one that omits the field: a subscriber
			// comparing its cursor against this would conclude it had run
			// ahead of the service.
			Cursor:    svc.events.currentCursor(),
			StartedAt: svc.startedAt.Format(time.RFC3339Nano),
			// Which code this is. See fleet.Build for the incident that
			// added it; the short version is that two services disagreeing
			// is a different problem from two services being different
			// vintages, and nothing could previously tell them apart.
			Build: svc.build,
			// This machine's effective limit on `prompt` (create) and
			// `text` (input) — muster #130, the ask-do-not-infer
			// move #121 already made for build above. It is what
			// GET /v1/machines' per-entry maxInputBytes for self reports,
			// and what internal/drivers/remote's peerHealth reads to learn
			// a PEER's own value the same way it already learns build.
			MaxInputBytes: svc.MaxInputBytes(),
			// The bounds this machine enforces on session labels
			// (muster #153). Its presence is also how a relaying peer
			// learns this service carries labels at all, so a labelled
			// create is refused there rather than silently stripped here.
			Labels: fleet.SelfLabelLimits(),
			// Whether this service's create endpoint understands
			// conversationId (muster #224) — the same reason `labels`
			// is reported one line up: this is a wire-protocol fact, learned
			// by internal/drivers/remote's peerHealth the same way it learns
			// build and labels, so a create carrying the field is refused
			// against an older peer rather than silently forwarded and
			// dropped there.
			SupportsConversationId: true,
			// Whether the create endpoint understands `isolateEnvironment`
			// (muster #280) — the same wire-protocol fact, for the same reason:
			// a relaying peer asks before forwarding, so a create that REQUIRES an
			// isolated environment is refused against an older build rather than
			// forwarded and silently started with the service's own environment.
			SupportsIsolateEnvironment: true,
			// Whether the create endpoint understands `isolateConfiguration`
			// (muster #392): the same wire-protocol fact. A build that predates it
			// would drop the field and start the session loading the account's own
			// settings and tool servers, so a relaying peer asks first.
			SupportsIsolateConfiguration: true,
			// Whether the create endpoint understands `sandbox` (muster #281):
			// a relaying peer asks before forwarding, because a build that predates
			// the field would drop it, answer 201 and start the session unconfined.
			// Whether THIS machine can enforce one is a different fact, and is the
			// driver's capability.
			SupportsSandbox: true,
			// Whether the create endpoint understands `settings` (muster
			// #247) — the same wire-protocol fact, for the same reason: a relaying
			// peer asks before forwarding, so a create carrying launch settings
			// is refused against an older build rather than forwarded and
			// silently dropped there.
			SupportsLaunchSettings: true,
			// Whether the create endpoint understands `statusLinePlanLimits` (muster
			// #577, #594): a relaying peer asks before forwarding an explicit true, because
			// a build that predates the field would drop it and start the session with no
			// relay, which reads as the opt-in being off. Whether THIS machine's driver can
			// relay is a different fact, and is the driver's own refusal.
			SupportsStatusLinePlanLimits: true,
			SupportsNextTurn:             true,
			SupportsAccount:              true,
			// Whether the create endpoint understands `sleepAfter` (muster #1026),
			// and the sleep route is served: a relaying peer asks before forwarding
			// a create that names one, so an older build is never handed a field it
			// would drop and a session it may park.
			SupportsSleepAfter: true,
			// The keys a session NOT in bypass mode may carry in `settings`
			// (muster #254). Absent on a peer that carries only #247, whose
			// `settings` is bypass-only, so a relaying peer reads absence as
			// "refuse a non-bypass create" rather than forwarding it into a
			// 400 — or, worse, into an older build that drops the field.
			LaunchSettingsOutsideBypass: fleet.LaunchSettingsOutsideBypass(),
			Drivers:                     svc.driverSummaries(r.Context()),
			// Whether this service resumes cut-off sessions itself, and its latest
			// runs (muster #623): another scheduler reads it to stand aside.
			QuotaResume: svc.quotaResumeHealth(),
			// counters is the read path #9 asked for onto the registry #44
			// built (internal/drivers/tmux/counters.go): an integer per
			// named fact, keyed by runtime. It is deliberately read here
			// rather than logged periodically — the F57 flap this issue
			// opens with was found by curling a read surface five times and
			// comparing counts, and a pull endpoint composes with the
			// poller that already exists on this response (the dashboard
			// already hits /v1/health); a log line only pays off with
			// someone tailing it at the moment it happens.
			//
			// startedAt above is the divisor this needs and already had:
			// every count here resets to zero on every restart, so read
			// alone it cannot distinguish a quiet machine from a young one.
			// A reader who divides by time-since-startedAt gets a rate;
			// one who does not is the reader #9's regression scenario
			// describes — looking at a healthy-looking number that is
			// actually just recent.
			Counters: svc.counterSnapshot(),
			// How the list snapshot is doing (muster #464): reads served from it,
			// builds it ran, and reads that could not use it (nobody watching, a
			// fleet read with peers, a runtime the watch does not cover). Like
			// every count here it resets on restart, so read it against startedAt.
			ListSnapshot: svc.lists.counters(),
		}
		// muster #414: which external delivery modules the operator enabled and
		// which of them were found. Present only when one was configured, so a
		// machine that never used the feature answers as it always did. A module
		// that is configured and skipped leaves everything else here ok; this is
		// the one place a poller can see it.
		if modules := svc.deliveryModulesStatus(); modules != nil {
			body.Modules = modules
		}
		// muster #510: the sessions the last start left needing re-creation for want of
		// their callers' environment, and how many of those still wait (POST …/revive
		// brings one back). Present only when a runtime's last start left some, and then
		// only a count per runtime: no id, name or variable name. A monitor that polls
		// health sees what an upgrade cost without the restart log or the doctor.
		if left := svc.recreationSnapshot(); left != nil {
			body.NeedsRecreation = left
		}
		// muster #776: the state documents whose last save failed, and since when.
		// Present only while one is behind; what it lacks is lost at a restart. No
		// error text: that names paths, and it is in the log.
		if behind := svc.stateBehind(); behind != nil {
			body.StateBehind = behind
		}
		// muster #694: the closer's mode and, in a dry run, what it would close.
		if rep := svc.closerReport(); rep != nil {
			body.Closer = rep
		}
		writeJSON(w, http.StatusOK, body)
	}
}

func handleMachines(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A principal pinned to this machine (#395) is told about this machine
		// and no other, and no peer is dialled on its behalf: not to list them,
		// and not for ?verify=1 either.
		if pinnedLocal(r) {
			col, err := svc.ListThisMachine()
			if err != nil {
				writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, col)
			return
		}
		// ?verify=1 re-probes every peer first, instead of answering from
		// the cached cycle (muster #154). Still only read.
		if r.URL.Query().Get("verify") == "1" {
			svc.RefreshPeers(r.Context(), parseDeadline(r))
		}
		col, err := svc.ListMachines(r.Context(), requestFrom(r), parseDeadline(r))
		if err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, col)
	}
}

func handleRuntimes(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		list := svc.ListRuntimes
		if pinnedLocal(r) {
			list = svc.ListLocalRuntimes // a peer's row names the peer (#395)
		}
		col, err := list(r.Context())
		if err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, col)
	}
}

func handleListSessions(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()

		scope := Scope(q.Get("scope"))
		if scope == "" {
			scope = ScopeFleet // client default (api-http.md §3.2)
		}
		if scope != ScopeLocal && scope != ScopeFleet {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "scope must be 'local' or 'fleet'"})
			return
		}
		scope = scopeFor(r, scope) // a principal pinned to this machine is answered locally (#395)

		labels, ferr := parseLabelFilter(q["label"])
		if ferr != nil {
			writeError(w, ferr)
			return
		}
		filter := driver.ListFilter{
			Status:    fleet.Status(q.Get("status")),
			Agent:     fleet.AgentId(q.Get("agent")),
			CwdPrefix: q.Get("cwdPrefix"),
			Machine:   fleet.MachineId(q.Get("machine")),
			Labels:    labels,
		}
		if !svc.KnownMachine(filter.Machine, scope) {
			writeError(w, unknownMachineFilter(filter.Machine))
			return
		}
		detail, derr := ParseListDetail(q.Get("detail"))
		if derr != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: derr.Error()})
			return
		}

		// An unchanged read is answered from the snapshot, and a conditional one
		// with no body at all (muster #464; listsnapshot.go for what unchanged may
		// mean and when this declines). Declining is not an error: the read below
		// is exactly what every read used to be.
		// muster #612: a session reads less of openedBy than other callers, so
		// its answers are built and cached apart.
		view := viewFull
		if p, ok := principalOf(r); ok && p.isSession() {
			view = viewSession
		}
		served, serr := svc.listFromSnapshot(r.Context(), requestFrom(r), scope, filter, detail, view, parseDeadline(r),
			strings.Join(r.Header.Values("If-None-Match"), ","))
		if serr != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: serr.Error()})
			return
		}
		if served != nil {
			writeListServed(w, served)
			return
		}

		// Read the sequence position BEFORE enumerating, so a client that
		// watches from it re-applies a few changes rather than missing any.
		// See fleet.FeedPosition for why the overlap is the safe direction and
		// why an unwatched service withholds the number entirely.
		cursor, epoch, resumable := svc.FeedPosition()

		col, err := svc.ListSessions(r.Context(), requestFrom(r), scope, filter, parseDeadline(r))
		if err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error()})
			return
		}
		if resumable {
			col = col.WithFeed(cursor, epoch)
		}
		if view == viewSession {
			col = sessionView(col)
		}
		if detail != DetailFull {
			body, err := encodeList(col, detail)
			if err != nil {
				writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error()})
				return
			}
			w.Header().Set("Fleet-Clock", time.Now().Format(time.RFC3339Nano))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
			return
		}
		writeJSON(w, http.StatusOK, col)
	}
}

// unknownMachineFilter is the answer to ?machine= naming a machine this read
// cannot reach — the same not_found a path naming an unknown machine gets.
func unknownMachineFilter(m fleet.MachineId) *fleet.Error {
	return &fleet.Error{Kind: fleet.ErrorNotFound, Message: "unknown machine", Machine: m}
}

// handleListClosedSessions answers GET /v1/sessions/closed (muster
// #179): the records this service keeps of sessions that ended, for a bounded
// retention period. `since` (RFC 3339) keeps records that closed at or after
// it; `scope` has the live list's meaning. `limit` and `before` (muster #482)
// bound a read to the newest records and page back through older ones; a call
// naming neither is answered exactly as before. `label=key:value` (muster
// #613) keeps only records carrying that pair, with the live list's semantics.
func handleListClosedSessions(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		scope := Scope(q.Get("scope"))
		if scope == "" {
			scope = ScopeFleet
		}
		if scope != ScopeLocal && scope != ScopeFleet {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "scope must be 'local' or 'fleet'"})
			return
		}
		scope = scopeFor(r, scope) // a principal pinned to this machine is answered locally (#395)
		var since time.Time
		if raw := q.Get("since"); raw != "" {
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "since must be an RFC 3339 timestamp"})
				return
			}
			since = t
		}
		query := driver.ClosedQuery{Since: since}
		if raw := q.Get("before"); raw != "" {
			t, err := time.Parse(time.RFC3339Nano, raw)
			if err != nil {
				writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "before must be an RFC 3339 timestamp"})
				return
			}
			query.Before = t
		}
		if raw := q.Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 {
				writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "limit must be a positive integer"})
				return
			}
			query.Limit = n
		}
		// muster #613: the same `label=key:value` filter the live list takes.
		labels, lerr := parseLabelFilter(q["label"])
		if lerr != nil {
			writeError(w, lerr)
			return
		}
		query.Labels = labels
		col, err := svc.ListClosedSessions(r.Context(), requestFrom(r), scope, query, parseDeadline(r))
		if err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, col)
	}
}

// parseLabelFilter reads repeated `label=key:value` parameters into the AND
// set GET /v1/sessions filters on (muster #153). The split is on the
// first separator, which keys may not contain. Naming one key twice is
// refused rather than answered with a list that can never match anything.
func parseLabelFilter(raw []string) (map[string]string, *fleet.Error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(raw))
	for _, pair := range raw {
		k, v, ok := strings.Cut(pair, fleet.LabelSeparator)
		if !ok {
			return nil, &fleet.Error{Kind: fleet.ErrorInvalid,
				Message: fmt.Sprintf("label filter %q must be key%svalue", pair, fleet.LabelSeparator)}
		}
		if err := fleet.ValidateLabelKey(k); err != nil {
			return nil, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "label filter: " + err.Error()}
		}
		if prev, dup := out[k]; dup && prev != v {
			return nil, &fleet.Error{Kind: fleet.ErrorInvalid,
				Message: fmt.Sprintf("label filter names key %q twice with different values; every pair must match, so nothing could", k)}
		}
		out[k] = v
	}
	return out, nil
}

// Long-poll bounds. The default is long enough that an idle fleet costs one
// request every half minute, short enough to sit inside the timeouts every
// proxy and HTTP client has whether or not their operator remembers them.
const (
	watchDefaultWait = 25 * time.Second
	watchMaxWait     = 60 * time.Second
)

// watchResponse is the long poll's body.
//
// Cursor is what to send as the next `since` — not "the service's current
// cursor", which would silently skip anything stamped between the last event
// in this batch and the read of that field.
type watchResponse struct {
	Cursor int64           `json:"cursor"`
	Epoch  string          `json:"epoch"`
	Events []eventEnvelope `json:"events"`
}

// handleWatchSessions is the change-feed as ordinary request/response
// (api-http.md §4.1).
//
// # Why a second transport rather than a second feed
//
// Everything here is the same hub, the same cursor sequence, the same event
// vocabulary and the same envelope as GET /v1/events. What differs is only how
// the bytes reach the caller: a consumer maintaining a materialized mirror
// wants a request it can retry, log and reason about, and one that survives
// its own restart without a stream-reconnect state machine. Nothing is
// expressible in one transport and not the other, deliberately — the moment
// they diverge, two answers to the same question exist.
//
// # A stale cursor is an answer, not a fault
//
// control.resync arrives IN BAND, as the first (and only) event of the batch,
// with an ordinary 200. Same rule as a refused input: the request was well
// formed, and what the service has to say about it is domain information a
// caller must act on, not an exception to retry. A 4xx here would train a
// client to retry the one thing it must instead re-list after.
func handleWatchSessions(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()

		scope := ScopeFleet
		switch q.Get("scope") {
		case "", string(ScopeFleet):
		case string(ScopeLocal):
			// §13.1 in the event plane: a peer asking us for scope=local must
			// not make us open streams back to our own peers.
			scope = ScopeLocal
		default:
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "scope must be 'local' or 'fleet'"})
			return
		}
		scope = scopeFor(r, scope) // a principal pinned to this machine is answered locally (#395)

		filter := driver.SubscribeFilter{Sessions: q["session"], CwdPrefix: q.Get("cwdPrefix"),
			Machine: fleet.MachineId(q.Get("machine"))}
		if !svc.KnownMachine(filter.Machine, scope) {
			writeError(w, unknownMachineFilter(filter.Machine))
			return
		}

		var since int64
		if raw := q.Get("since"); raw != "" {
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || n < 0 {
				writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid,
					Message: "since must be a non-negative cursor from a previous response"})
				return
			}
			since = n
		}
		// An omitted epoch means "the instance I was already talking to",
		// matching how the SSE handler reads a browser's Last-Event-ID. A
		// caller that has one should send it; one that has a cursor and no
		// epoch is asserting continuity, and if that assertion is wrong the
		// epoch check below turns it into a resync rather than a bad resume.
		fromEpoch := q.Get("epoch")
		if since > 0 && fromEpoch == "" {
			fromEpoch = svc.Epoch()
		}

		wait := watchWait(r)

		// Bound to the caller's credential: revoking it closes this wait (#347).
		ctx, release := svc.streamContext(r, scope)
		defer release()
		ch, backlog, needResync, cancel := svc.Events(ctx, scope, filter, since, fromEpoch)
		defer cancel()

		epoch := svc.Epoch()

		if needResync {
			reason := fleet.ResyncCursorExpired
			if fromEpoch != epoch {
				reason = fleet.ResyncEpochChanged
			}
			// Cursor stays at what the caller sent. The resync is not a
			// position to resume from — the caller re-lists, and the listing
			// carries the position it should watch from next.
			writeJSON(w, http.StatusOK, watchResponse{
				Cursor: since, Epoch: epoch,
				Events: []eventEnvelope{{
					Epoch: epoch, Machine: svc.Self(), Kind: fleet.EventControlResync,
					Payload: fleet.ControlResyncPayload{Reason: reason},
				}},
			})
			return
		}

		events := make([]eventEnvelope, 0, len(backlog))
		for _, ev := range backlog {
			events = append(events, envelopeOf(ev))
		}

		if len(events) == 0 {
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				if r.Context().Err() == nil {
					// Not the caller hanging up: its credential was revoked while
					// it waited (#347). Say so, so it does not read an empty 200.
					writeError(w, &fleet.Error{Kind: fleet.ErrorUnauthorized, Message: "credential no longer accepted"})
				}
				return
			case <-timer.C:
			case ev, open := <-ch:
				if open {
					events = append(events, envelopeOf(ev))
					// Take whatever else is already waiting, so a busy fleet
					// answers one poll with a batch instead of one poll per
					// event. Nothing BLOCKS here: this drains what has already
					// arrived and stops.
					events = drainReady(ch, events)
				}
			}
		}

		writeJSON(w, http.StatusOK, watchResponse{
			Cursor: resumeCursor(since, events),
			Epoch:  epoch,
			Events: events,
		})
	}
}

// watchWait resolves how long this poll may block: the caller's `wait`, capped,
// and shortened further by Fleet-Deadline-Ms if that is smaller — §3.3's rule
// that a caller may always shorten and never extend.
func watchWait(r *http.Request) time.Duration {
	wait := watchDefaultWait
	if raw := r.URL.Query().Get("wait"); raw != "" {
		if ms, err := strconv.ParseInt(raw, 10, 64); err == nil && ms >= 0 {
			wait = time.Duration(ms) * time.Millisecond
		}
	}
	if wait > watchMaxWait {
		wait = watchMaxWait
	}
	if d := parseDeadline(r); d > 0 && d < wait {
		wait = d
	}
	return wait
}

// drainReady appends everything already queued for this subscriber without
// waiting for more.
func drainReady(ch <-chan fleet.Event, into []eventEnvelope) []eventEnvelope {
	for {
		select {
		case ev, open := <-ch:
			if !open {
				return into
			}
			into = append(into, envelopeOf(ev))
		default:
			return into
		}
	}
}

// resumeCursor is what the caller sends as its next `since`.
//
// The last event in the batch, or — for an empty batch — exactly what the
// caller already had. Not the service's current cursor: an empty batch means
// nothing SELECTED by this filter arrived, while the sequence may well have
// advanced for somebody else, and advancing this caller's cursor past events
// it never saw is the silent gap the whole design refuses.
func resumeCursor(since int64, events []eventEnvelope) int64 {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Cursor > 0 {
			return events[i].Cursor
		}
	}
	return since
}

func envelopeOf(ev fleet.Event) eventEnvelope {
	return eventEnvelope{
		Cursor: ev.Cursor, Epoch: ev.Epoch, Machine: ev.Machine,
		Kind: ev.Kind, Payload: ev.Payload, Origin: ev.Origin,
	}
}

// renameBody is POST …/rename's body.
type renameBody struct {
	Name string `json:"name"`
}

// labelsBody is POST …/labels's body: a null value deletes its key.
type labelsBody struct {
	Labels map[string]*string `json:"labels"`
}

// remoteControlBody is POST …/remote-control's body.
type remoteControlBody struct {
	Enabled *bool `json:"enabled"`
}

// keysBody is POST …/keys's body.
type keysBody struct {
	Key fleet.KeyName `json:"key"`
}

// switchModelBody and switchEffortBody describe POST …/model and …/effort.
// handleSwitch decodes a raw map, so these two are for the API description
// (openapi.go) and nothing else.
type switchModelBody struct {
	Model string `json:"model"`
}

type switchEffortBody struct {
	Effort string `json:"effort"`
}

type createSessionBody struct {
	Runtime    fleet.RuntimeId    `json:"runtime"`
	Cwd        fleet.AbsolutePath `json:"cwd"`
	Agent      fleet.AgentId      `json:"agent"`
	Model      string             `json:"model"`
	AgentSpec  *fleet.AgentSpec   `json:"agentSpec"`
	Effort     string             `json:"effort"`
	Name       string             `json:"name"`
	Prompt     string             `json:"prompt"`
	ContextRef fleet.AbsolutePath `json:"contextRef"`

	// Account is the account the session is to run on (muster #795): an id from
	// the runtime's account list. It chooses among the accounts this machine
	// already holds, so it needs no grant beyond create. See
	// fleet.SessionSpec.Account.
	Account string `json:"account"`

	// RemoteControl closes the gap that made an API-created session a
	// different KIND of session from a launcher-created one. See
	// fleet.SessionSpec for it. RemoteControl is a pointer because "absent"
	// and "false" must not be the same request.
	RemoteControl *bool `json:"remoteControl"`

	// TrustCwd is the caller's consent to the runtime's folder-trust question
	// about Cwd. See fleet.SessionSpec.TrustCwd for what it means, and
	// handleCreateSession for why it needs a second grant.
	TrustCwd bool `json:"trustCwd"`

	// Env, Resume, PermissionMode and Consents close the gap that kept a
	// supervisor driving the substrate directly instead of this API: a session
	// created here could not carry its identity, continue a conversation, or be
	// started in a non-default permission posture. See fleet.SessionSpec for
	// each, and createNeedsSend for which of them need the send grant.
	Env            map[string]string  `json:"env"`
	Resume         string             `json:"resume"`
	PermissionMode string             `json:"permissionMode"`
	Consents       []fleet.PromptKind `json:"consents"`

	// SleepAfter asks how long this session's engine may stay idle before it is
	// stopped (muster #1026): "never", or a duration of zero or more. Absent
	// takes the machine's default, which is "never", or the driver's own default
	// where it has one. It needs no grant beyond create: it only says when the
	// session's own engine is put to sleep, and is held to the operator's bounds.
	// See fleet.SessionSpec.SleepAfter.
	SleepAfter fleet.SleepAfter `json:"sleepAfter"`

	// IsolateEnvironment requires the session's process to carry only a built
	// environment (muster #280). It only NARROWS what the session gets, so it
	// needs no grant beyond create. See fleet.SessionSpec.IsolateEnvironment.
	IsolateEnvironment bool `json:"isolateEnvironment"`

	// IsolateConfiguration requires that the session load only the configuration
	// this create names, nothing from the account the service runs as (muster
	// #392). It only NARROWS what the session reaches, so it needs no grant
	// beyond create. See fleet.SessionSpec.IsolateConfiguration.
	IsolateConfiguration bool `json:"isolateConfiguration"`

	// StatusLinePlanLimits opts this session in or out of relaying the agent
	// CLI's status line, where the plan's usage figures are (muster #577). It
	// changes what the session runs as its status line, but only on the
	// caller's own say, and passes the person's own through, so it needs no
	// grant beyond create. See fleet.SessionSpec.StatusLinePlanLimits.
	StatusLinePlanLimits *bool `json:"statusLinePlanLimits"`

	// Sandbox asks for an operating-system sandbox around the session (muster
	// #281). Like IsolateEnvironment it only NARROWS what the session reaches,
	// so it needs no grant beyond create. See fleet.SandboxSpec.
	Sandbox *fleet.SandboxSpec `json:"sandbox"`

	// Posture is the engine-neutral posture of the session (muster #344): what
	// the work needs, which the service lowers onto PermissionMode, Sandbox and
	// IsolateEnvironment for the runtime it resolves, or refuses. It excludes
	// those three fields in the same body. See fleet.Posture.
	Posture *fleet.Posture `json:"posture"`

	// noPackageCache is a posture's "no package cache" (posture.packageCache.none,
	// muster #499) once lowered. It is not on the wire: it carries the posture's
	// answer past the lowering to where the machine's default cache is decided,
	// because a posture that says none need not leave a sandbox to hold it.
	noPackageCache bool
	// keepUnboundAccount is set by the resume carry and the relaunch (muster
	// #795). See fleet.SessionSpec.KeepUnboundAccount.
	keepUnboundAccount bool
	// sleepCarried is set by the relaunch (muster #1026): SleepAfter came from the
	// session being replaced, not from a caller, so a value this machine can no
	// longer honour is dropped to the default rather than refusing the create.
	sleepCarried bool

	// ConversationId asks the runtime to start a NEW conversation under a
	// caller-chosen UUID (muster #224) — mutually exclusive with Resume,
	// which continues one. See fleet.SessionSpec.ConversationId.
	ConversationId string `json:"conversationId"`

	// McpConfig names tool-server configuration files by path. See
	// fleet.SessionSpec for why paths and not content, and createNeedsSend for
	// why it is one of the fields that asks for more than a create.
	McpConfig []fleet.AbsolutePath `json:"mcpConfig"`

	// Settings is launch-time runtime configuration for the agent CLI
	// (muster #247). Any key in bypass mode; only the allow-listed keys
	// outside it (muster #254). See fleet.SessionSpec.Settings.
	Settings json.RawMessage `json:"settings"`

	// Labels are stored by the service against the created session
	// (muster #153). Only create is needed to send them, as for name:
	// they describe the session, they grant it nothing.
	Labels map[string]string `json:"labels"`
}

// createNeedsSend names the part of a create body that requires the send grant,
// or "" when the body asks for nothing beyond starting a session.
//
// It returns the NAME rather than a boolean so the refusal can say which field
// caused it. A caller told only "you need send" re-reads the whole request
// guessing; one told "consents requires it" fixes it in a line.
func createNeedsSend(body createSessionBody) string {
	switch {
	case body.TrustCwd:
		return "trustCwd"
	case len(body.Consents) > 0:
		return "consents"
	case body.Posture != nil && body.Posture.Unattended():
		// An unattended posture lowers to permissionMode "bypass" — a session
		// that acts without asking — so it carries the same grant (#344).
		return "posture (unattended)"
	case agentSpecNeedsSend(body.AgentSpec):
		// A portable agent definition whose access lets the session act without
		// asking is the same widening, spelled in the definition (#509).
		return "agentSpec.access"
	case fleet.PermissionModeNeedsSend(body.PermissionMode):
		// The explicit ordinary mode (#256), plan (#329) and dontAsk (#528) ask
		// for nothing beyond a create; acceptEdits, auto and bypass let the agent act
		// without asking more than a plain create would, and so do any value
		// this fleet does not recognise (it fails closed, and is then refused
		// at the boundary).
		return "permissionMode"
	case len(body.McpConfig) > 0:
		// A tool-server configuration names processes the session will LAUNCH.
		// Same gap as permissionMode's, one step out: "may start a session" and
		// "may start a session that also starts these" are different
		// authorities, and only the second needs saying out loud.
		return "mcpConfig"
	case len(bytes.TrimSpace(body.Settings)) > 0 && !bytes.Equal(bytes.TrimSpace(body.Settings), []byte("null")):
		// Launch-time runtime settings (#247): a step up from plain create like
		// permissionMode. Still needs `send` outside bypass (#254) — the
		// allow-listed key widens nothing, but the field's grant is by field, not
		// by key, so a client's authority does not depend on what it put in it.
		return "settings"
	case len(body.Env) > 0:
		// Caller environment reaches the agent's process and can do as much as
		// any field above (#858). By field, not by variable name: a list of the
		// harmful names is never complete.
		return "env"
	}
	return ""
}

// sendRefusal is the answer to a caller that holds the verb's own grant and
// asked for something that also takes `send`. field is what asked.
func sendRefusal(p Principal, field string, machine fleet.MachineId) *fleet.Error {
	return &fleet.Error{
		Kind: fleet.ErrorUnauthorized,
		Message: "principal " + p.Name + " does not hold the " +
			string(GrantSend) + " grant, which " + field + " requires (§6)",
		Machine: machine,
	}
}

// defaultMaxInputBytes bounds `prompt` on create and `text` on input
// (muster #114) when no machine-local override is configured
// (Service.MaxInputBytes, cmd/muster/config.go's `maxInputBytes`,
// muster #130). A caller that pastes something long into either field
// reaches the composer and then never submits — the session sits at zero
// turns holding unsent text with no way forward but resumeIfStranded
// (identical text only) or destroying the session (#110, #112). Rejecting
// the request outright, before any driver is even resolved, turns that
// silent failure into an immediate, actionable error.
//
// The default was 1024 until the owner's decision of 2026-11-06 (muster #412)
// raised it to 32768. 1024 was a conservative guess, not the bisected failure
// boundary: #114 left the bisect as open work, and #130 recorded that the
// mechanism behind the boundary may be startup timing rather than size at all.
// The field then settled what the number should be. A client that opens
// sessions with a real briefing sends 8–15 KB, and on a fresh install every
// one of those was refused (about 140 creates in half an hour) while the
// machines that had set 32768 by hand have run that way without the
// stranded composer #114 guarded against. The cap itself, the refusal shape
// and the per-machine override are unchanged: the override still goes in
// both directions (a smaller value refuses more), and the ceiling and
// validation are untouched. docs/adr/114-length-cap-at-the-http-boundary.md
// carries the follow-up note.
const defaultMaxInputBytes = 32768

// rejectOverLength returns a fleet.Error naming field, limit and the
// caller's actual size when text exceeds limit, or nil when it does not.
// Shared by handleCreateSession's prompt and handleSendInput's text — see
// #114. limit is the caller's own effective value (Service.MaxInputBytes,
// #130) rather than a package constant, so the message always names the
// bound this machine is actually enforcing, configured or defaulted.
//
// Both call sites run this check unconditionally, before resolving whether
// `machine` is this instance or a peer — the same "before any driver is
// resolved" property #114 already required, kept unchanged by #130. A
// relayed create or input is therefore pre-checked against the RELAYING
// machine's own limit, not the target's; the peer's own handleCreateSession
// / handleSendInput enforces its own limit again once the call actually
// reaches it, which is the authoritative check. Divergence between the two
// is real only once an operator configures different limits on different
// machines — #130 keeps the shipped default identical everywhere, so this
// is a known, currently-inert edge rather than an oversight.
func rejectOverLength(field, text string, machine fleet.MachineId, limit int) *fleet.Error {
	if len(text) <= limit {
		return nil
	}
	return &fleet.Error{
		Kind: fleet.ErrorInvalid,
		Message: fmt.Sprintf(
			"%s is %d bytes, over the %d-byte limit (#114): send shorter "+
				"text, or put the detail somewhere the agent can read it "+
				"deliberately and send only a pointer",
			field, len(text), limit),
		Machine: machine,
	}
}

// checkCreatePermissionMode is the create's #329 check, shared with the tool
// server check (muster #1040) so both answer the same message for the same
// field in the same place.
func checkCreatePermissionMode(body createSessionBody, machine fleet.MachineId) *fleet.Error {
	if body.PermissionMode != "" && !fleet.ValidCreatePermissionMode(body.PermissionMode) {
		return &fleet.Error{Kind: fleet.ErrorInvalid, Message: fmt.Sprintf(
			"unknown permissionMode %q (accepted values: %s) (#329)",
			body.PermissionMode, strings.Join(fleet.CreatePermissionModes(), ", ")), Machine: machine}
	}
	return nil
}

// checkSandboxAndPosture is the create's #281 and #344 checks, in the create's
// order, shared with the tool server check (muster #1040) so both answer the
// same 400 with the same message.
func checkSandboxAndPosture(body createSessionBody, machine fleet.MachineId) *fleet.Error {
	if body.Sandbox != nil {
		if err := body.Sandbox.Validate(); err != nil {
			return &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error() + " (#281)", Machine: machine}
		}
	}
	if body.Posture != nil {
		if body.Sandbox != nil || body.PermissionMode != "" || body.IsolateEnvironment || body.IsolateConfiguration {
			return &fleet.Error{Kind: fleet.ErrorInvalid, Message: "posture cannot be combined with sandbox, " +
				"permissionMode, isolateEnvironment or isolateConfiguration: it is the engine-neutral spelling of those; send one of the two (#344, #392)", Machine: machine}
		}
		if err := body.Posture.Validate(); err != nil {
			return &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error() + " (#344)", Machine: machine}
		}
	}
	return nil
}

func handleCreateSession(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))

		// Idempotency-Key is required, not optional (§10, api-http.md
		// §3.3) — a create without one is rejected before any driver is
		// even consulted.
		key := r.Header.Get("Idempotency-Key")
		if key == "" {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "Idempotency-Key header is required (§10)", Machine: machine})
			return
		}

		// muster #935: `marker` was removed from the create body; the decode
		// here is lenient, so a body that still carries the key is refused by
		// name rather than silently dropping it.
		var createReq struct {
			createSessionBody
			Marker json.RawMessage `json:"marker"`
		}
		if err := json.NewDecoder(r.Body).Decode(&createReq); err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "malformed JSON body", Machine: machine})
			return
		}
		if len(createReq.Marker) > 0 {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid,
				Message: "`marker` was removed: put the icon at the end of `name`, for example `Name🎨` (#935)", Machine: machine})
			return
		}
		body := createReq.createSessionBody
		// muster #758: taken here, before the posture lowering and this
		// machine's policies rewrite the body, so an exact repeat reads the
		// same even when a policy changed between the two calls.
		bodyDigest, err := createBodyDigest(body)
		if err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "request body: " + err.Error(), Machine: machine})
			return
		}

		if ferr := rejectOverLength("prompt", body.Prompt, machine, svc.MaxInputBytes()); ferr != nil {
			writeError(w, ferr)
			return
		}
		if err := fleet.ValidateLabels(body.Labels); err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error() + " (#153)", Machine: machine})
			return
		}
		// muster #795: no account id is longer than this, and one that is goes
		// no further, to a driver or to a peer.
		if len(body.Account) > maxAccountIDBytes {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Reason: fleet.ReasonAccountUnknown,
				Message: "account is not an id from the account list (#795)", Machine: machine})
			return
		}
		// muster #247/#254: shape and the mode/key pairing, refused here with a
		// reason before a driver — or a peer — is involved. A driver checks
		// again (Create is a public method), so this is the cheap early answer.
		//
		// muster #597: judged against the RESOLVED mode. A posture is a second
		// spelling of permissionMode and leaves the literal field empty, so reading
		// only body.PermissionMode refused a posture that resolves to bypass.
		if _, err := fleet.ValidateLaunchSettings(createPermissionMode(body), body.Settings); err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error() + " (#247)", Machine: machine})
			return
		}
		// muster #329: a value outside the create set is refused here whatever
		// the runtime. Which of the members a runtime accepts is its own answer
		// (DriverCapabilities.CreatePermissionModes), given by the driver.
		if ferr := checkCreatePermissionMode(body, machine); ferr != nil {
			writeError(w, ferr)
			return
		}
		// muster #224: checked here, before any driver is resolved —
		// same placement as rejectOverLength and ValidateLabels above, and
		// for the same reason stated on rejectOverLength: a relayed create is
		// pre-checked against these two rules before the call ever crosses to
		// a peer, so a malformed or self-contradictory request never pays for
		// a round trip it was always going to lose.
		if body.ConversationId != "" {
			if body.Resume != "" {
				writeError(w, &fleet.Error{
					Kind: fleet.ErrorInvalid,
					Message: "conversationId and resume are mutually exclusive: one starts a new " +
						"conversation, the other continues one (#224)",
					Machine: machine,
				})
				return
			}
			if err := fleet.ValidateConversationId(body.ConversationId); err != nil {
				writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error() + " (#224)", Machine: machine})
				return
			}
		}

		// muster #509: a portable agent definition that contradicts the rest of the
		// request, or is malformed, is a 400 on any machine, before a driver or a
		// peer is involved.
		if ferr := checkAgentSpecShape(body, machine); ferr != nil {
			writeError(w, ferr)
			return
		}

		// Parts of this body ask for more than a create.
		//
		// A CONSENT (`trustCwd`, `consents`) asks the driver to produce a
		// KEYPRESS on the caller's behalf, which is what `respond` does and what
		// `send` grants (see grantForVerb: answering a prompt shares that grant
		// because it has the same blast radius).
		//
		// A non-default `permissionMode` asks for a session that ACTS WITHOUT
		// ASKING — and raises an acceptance screen that then has to be answered.
		// A principal permitted only to start sessions must not be able to start
		// that one; between "may start a session" and "may start a session that
		// needs no permission for anything", the second is plainly the larger
		// authority.
		//
		// The rest (createNeedsSend) reach as far: tool servers, launch settings,
		// and the environment the process is started with (#858).
		//
		// Folding any of them into `create` would be the sort of quiet privilege
		// widening that is invisible until it is someone's incident: nobody
		// reviewing a grants table would see it.
		//
		// Only checked when this machine is the one serving the create. A
		// relayed create is authorized by the PEER, by what it grants this
		// machine (with one shared token, by the caller's forwarded
		// credential). Here the caller needs `relay` and no other grant: asking
		// for `send` on the entry machine too was rejected (ADR 860).
		if elevated := createNeedsSend(body); elevated != "" && (machine == "" || machine == svc.Self()) {
			if p, ok := principalOf(r); ok && !p.Allows(GrantSend) {
				writeError(w, sendRefusal(p, elevated, machine))
				return
			}
		}

		// muster #281: a malformed sandbox is a 400 on any machine; whether a
		// driver can enforce a well-formed one is the driver's answer.
		// muster #344: a posture is a second spelling of three fields this body
		// can also carry. Both at once would have two sources of truth for one
		// session, so the request is refused rather than one silently winning.
		if ferr := checkSandboxAndPosture(body, machine); ferr != nil {
			writeError(w, ferr)
			return
		}

		// muster #1026: a malformed sleepAfter — over-long, negative or
		// unparsable — is refused here, on any machine, before a driver or a peer
		// is involved. Whether a runtime can HONOUR a well-formed one is the
		// driver's answer, given in applySleepPolicy once the runtime is known.
		if err := body.SleepAfter.Validate(); err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error() + " (#1026)", Machine: machine})
			return
		}

		// create has no id yet to resolve existence-first against — that is
		// exactly the "genuine miss" shape resolveSessionDriver falls to the
		// configured default for when body.Runtime names none (§60).
		resolveStart := time.Now()
		d, resolvedRuntime, via, resErr := svc.resolveSessionDriver(r.Context(), requestFrom(r), machine, "", body.Runtime, parseDeadline(r))
		driver.NotePhase(r.Context(), "resolve", resolveStart)
		if resErr != nil {
			writeError(w, resErr)
			return
		}
		setResolutionHeaders(w, resolvedRuntime, via)

		// muster #342, #667: a registered driver whose agent program is not on
		// this machine, or whose runtime binary is a version the service does
		// not support, would accept the create and lose the session at once.
		// Refused here, before any side effect, with the same answer the
		// runtime's row gives. A relayed create is the owning machine's to
		// judge.
		if via != resolvedPeer {
			if u, bad := svc.registeredRuntimeDown(r.Context(), resolvedRuntime, d); bad {
				writeError(w, unavailableError(machine, resolvedRuntime, u))
				return
			}
		}

		// muster #509: a portable agent definition this machine serves. Settled
		// before the posture is lowered because its `access` is lowered through it.
		// A relayed create carries the definition on untouched: the machine that
		// runs the session applies its own operator policy to it.
		if via != resolvedPeer {
			if ferr := svc.applyAgentSpec(r, machine, resolvedRuntime, d.Capabilities(), &body); ferr != nil {
				writeError(w, ferr)
				return
			}
		}

		// muster #344: lower the posture onto the per-runtime fields using what
		// THIS runtime declares, before anything reads them below (the resume
		// carry, the driver). It comes AFTER the #342 check above: a runtime that
		// is not up cannot be asked whether it could enforce anything, and the
		// dry run reports such a runtime as unavailable, not as unenforceable.
		// A runtime that cannot enforce the posture refuses here, the driver
		// never asked — and the same refusal the dry run shows.
		//
		// A create relayed to a peer that names a runtime is lowered against THAT
		// runtime's row of the peer's table (muster #460): the peer driver's own
		// Capabilities() is only the first row it learned, and the body already
		// carries `runtime` on to the peer, which is the runtime that will run the
		// session. A body that names none keeps that first row, as before.
		if body.Posture != nil {
			caps := d.Capabilities()
			if via == resolvedPeer && body.Runtime != "" {
				caps = peerRuntimeCapabilities(d, body.Runtime)
			}
			mapped, perr := body.Posture.Lower(caps)
			if perr != nil {
				var fe *fleet.Error
				if errors.As(perr, &fe) {
					fe.Machine = machine
					writeError(w, fe)
					return
				}
				writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: perr.Error(), Machine: machine})
				return
			}
			body.PermissionMode, body.Sandbox, body.IsolateEnvironment = mapped.PermissionMode, mapped.Sandbox, mapped.IsolateEnvironment
			body.IsolateConfiguration = mapped.IsolateConfiguration
			body.noPackageCache = mapped.NoPackageCache
		}

		// What this machine applies to a create it serves: its sandbox and
		// package-cache policies, the reserved environment names, and the resume
		// carry. A relayed create carries on untouched — the machine that runs the
		// session applies its own. The paced relaunch (#714) runs the same function.
		var launch resumeLaunch
		if via != resolvedPeer {
			var cerr *fleet.Error
			// The sandbox the create itself asked for, captured after the posture is
			// lowered and before any policy runs over it, for the launch recipe
			// (#713, #714).
			r = captureOwnSandbox(r, body.Sandbox)
			launch, cerr = svc.prepareLocalCreate(r, machine, resolvedRuntime, d, &body)
			if cerr != nil {
				writeError(w, cerr)
				return
			}
		}

		spec := localSpec(machine, &body)

		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
		ctx, cancel := context.WithTimeout(r.Context(), deadline)
		defer cancel()

		// muster #743: a create's initial prompt is audited exactly as an input
		// is. The proof is judged with verb "create", its target this request's
		// own Idempotency-Key (a session has no id yet), and decides only whether
		// the prompt is the user's own turn, for the record and, since #951, for
		// its delivery; it never fails the create.
		//
		// The claim is taken HERE, immediately before the driver is asked to do
		// anything and after every cheap 400 above: it judges (so spends) the
		// proof and writes a synced pending record, neither of which may happen
		// for a request this machine was always going to refuse. A session
		// another machine owns is not judged here — the header is forwarded
		// untouched and the OWNING machine checks it against its own id; this
		// machine records, on success, only that it relayed the call.
		//
		// The record follows the DRIVER'S DELIVERY, not the key (createaudit.go).
		auditAt := time.Now()
		ownClaim, haveClaim := createClaim{}, false
		var judged proofDecision
		humanRelay, humanRelayByPerson := false, false
		if body.Prompt != "" {
			var humanRelayVia string
			humanRelay, humanRelayByPerson, humanRelayVia = svc.humanRelay(r)
			base := InputRecord{
				Principal:  svc.auditPrincipal(r),
				Machine:    machine,
				SHA256:     textSHA256(body.Prompt),
				Bytes:      len(body.Prompt),
				HumanRelay: humanRelay,
				Via:        humanRelayVia,
				Direction:  svc.directionOf(r, machine),
				RelayedID:  svc.relayedDeliveryID(r),
			}.withActing(actingOf(r))
			// The proof header this call carries, hashed, is what tells an
			// exact retry of the key's first create apart (createaudit.go).
			headerHash := ""
			if h := r.Header.Get(humanProofHeader); h != "" {
				headerHash = textSHA256(h)
			}
			ownClaim = svc.inputAudit.claimCreate(machine, key, base.SHA256, headerHash, auditAt, base, func() proofDecision {
				judged = svc.humanProofForCreate(r, string(machine), key, body.Prompt)
				return judged
			})
			haveClaim = true
		}

		// A proof for a session another machine owns is forwarded unchanged,
		// whether or not this machine already has a record for the key: the
		// header is the owner's to judge, and dropping it on a replay would deny
		// a legitimate retry its person's own turn.
		req := requestFrom(r)
		req.BodyDigest = bodyDigest
		if haveClaim {
			// muster #751: the driver reports the prompt's outcome, and names this
			// call on a later replay, under the record's id.
			req.DeliveryID = ownClaim.id
		}
		if via == resolvedPeer {
			if judged.Forward {
				req.HumanProof = judged.Header
			}
			// muster #751: asserted to the owner under the same rules as a send.
			req.HumanRelay, req.HumanRelayPerson = humanRelay, humanRelay && humanRelayByPerson
		} else if haveClaim {
			// muster #951: the finding decides delivery of the prompt as well as
			// the record. A valid proof is nobody else's word, so it is not the
			// listed-person form, as on input.
			req.HumanRelay = ownClaim.humanRelay
			req.HumanRelayPerson = ownClaim.humanRelay && humanRelayByPerson && !judged.Valid
		}
		// muster #450: the phases a slow create can be explained by. `create` is
		// the driver's whole Create — starting the runtime, or the round trip to
		// the peer that does — and a driver notes the steps inside it under the
		// same context (tmux: `terminal`, which is NESTED inside `create`).
		createStart := time.Now()
		// muster #611: what tells this session's run from an earlier one under
		// the same name is read before the driver is asked.
		// muster #612: who is opening it, from the request. A session served here
		// is recorded with it; a create for a peer carries what was verified, for
		// the owner to judge.
		caller := svc.callerOf(r)
		if via == resolvedPeer {
			req.ActingSession = caller.parent
			req.Sender = &fleet.Opener{Kind: caller.sender.Kind, ID: caller.sender.Name, Machine: caller.sender.Machine}
		}
		made := createOrigin{at: svc.history.now(), openedBy: caller.openedBy, parent: caller.parent}
		// muster #926: the machine that serves the create numbers its name.
		createCtx, endName := ctx, func(error) {}
		if via != resolvedPeer {
			createCtx, endName = svc.beginCreateName(ctx, req, d, resolvedRuntime,
				"create/"+string(resolvedRuntime)+"/"+key, spec)
		}
		defer endName(nil)
		sess, err := d.Create(createCtx, req, key, spec)
		driver.NotePhase(r.Context(), "create", createStart)
		if err != nil {
			endName(err)
			// The prompt may have been handed over before the failure (a runtime
			// whose opening message "may still arrive"): record that, exactly as
			// an input would. The entry machine of a relay records it too; what
			// the owner knows better arrives with a replay.
			var fe *fleet.Error
			errors.As(err, &fe)
			if haveClaim {
				// An ended session's replay handed nothing over, and neither did
				// a repeat that could not yet settle an earlier call (#757): that
				// one leaves the key as it was, and the earlier call's record
				// stays. Any other failure may have delivered.
				switch {
				case fe != nil && fe.Reason == fleet.ReasonIdempotencyKeyReused:
					svc.inputAudit.refuseClaim(ownClaim)
				case fe != nil && fe.AskedNothing:
					svc.inputAudit.dropClaim(ownClaim)
				default:
					ended := fe != nil && fe.Reason == fleet.ReasonReplayOfEndedSession
					svc.inputAudit.settleCreate(ownClaim, "", inputOutcomeError, ended)
				}
			}
			if fe != nil && fe.AskedNothing && svc.relayedCall(r) {
				w.Header().Set(peerkey.CreateDeliveryHeader, peerkey.CreateDeliveryNothing)
			}
			writeDriverError(w, machine, deadline, err)
			return
		}

		svc.completeCreate(ctx, r, d, &sess, spec, resolvedRuntime, via != resolvedPeer, launch, made)
		// The record holds the name now.
		endName(nil)
		// muster #743: settle what the claim reserved with what the driver did. A
		// replay handed nothing over, so its pending record is dropped. Both
		// machines of a relayed create write their own log, as with an input.
		if haveClaim {
			if via == resolvedPeer && sess.ReplayUnsaid {
				svc.inputAudit.settleUnmarked(ownClaim, sess.ID, createPromptOutcome(sess))
			} else {
				svc.inputAudit.settleCreate(ownClaim, sess.ID, createPromptOutcome(sess), sess.Replayed)
			}
			// muster #605: a new session's first turn is its creator's prompt. A
			// replay handed nothing over.
			if via != resolvedPeer && !sess.Replayed {
				svc.speakCreatePrompt(resolvedRuntime, sess.ID, ownClaim.id, made.at)
			}
		}
		// muster #751: the driver names the call whose prompt this session was
		// handed; a record of it that never got a session id gets this one.
		if sess.Replayed {
			svc.inputAudit.linkDelivery(sess.DeliveredBy, ownClaim.id, machine, sess.ID, sess.PromptDelivery)
		}
		if via != resolvedPeer && svc.relayedCall(r) {
			svc.sayCreateDelivery(w, r, sess)
		}
		writeJSON(w, http.StatusCreated, sess)
	}
}

// sayCreateDelivery tells the peer that relayed a create whether this call was a
// replay, so that it records nothing for one, and, when a call of its own
// delivered the prompt, which (muster #751).
func (s *Service) sayCreateDelivery(w http.ResponseWriter, r *http.Request, sess fleet.Session) {
	if !sess.Replayed {
		w.Header().Set(peerkey.CreateDeliveryHeader, peerkey.CreateDeliveryOwn)
		return
	}
	w.Header().Set(peerkey.CreateDeliveryHeader, peerkey.CreateDeliveryReplayed)
	if p, ok := principalOf(r); ok {
		if id := s.inputAudit.relayedDelivery(sess.DeliveredBy, p.Name, sess.ID); id != "" {
			w.Header().Set(peerkey.CreateDeliveredByHeader, id)
		}
	}
}

// prepareLocalCreate applies to body what this machine applies to every create it
// serves, after the posture has been lowered: the operator's sandbox policy and
// default package cache, the environment names the delivery modules and this
// service reserve, and the resume carry. body is rewritten in place; the result is
// what completeCreate records about the launch.
//
// The create route and the paced relaunch (#714) both come through here, so a
// relaunched session is held to today's policy exactly as a new one is.
func (s *Service) prepareLocalCreate(r *http.Request, machine fleet.MachineId, rt fleet.RuntimeId, d driver.Driver, body *createSessionBody) (resumeLaunch, *fleet.Error) {
	// muster #438: the operator's sandbox policy. After the posture lowering, so a
	// sandbox a posture asked for is the create's own; before anything reads
	// body.Sandbox.
	if ferr := s.applySandboxPolicy(machine, rt, d.Capabilities(), body); ferr != nil {
		return resumeLaunch{}, ferr
	}
	// muster #499: the machine's default package cache, after the sandbox policy
	// above so a sandbox it gave counts as the create's own.
	s.applyPackageCachePolicy(rt, d.Capabilities(), body)

	// muster #1026: the operator's machine-wide sleep bounds, and whether this
	// runtime can sleep at all. A create naming a sleep time on a runtime that
	// cannot is refused here, the driver never asked; `never` and an absent value
	// reach the driver. After the sandbox and package-cache policies, so a
	// refusal is worded the same as the create itself would be.
	if ferr := s.applySleepPolicy(machine, rt, d, body); ferr != nil {
		return resumeLaunch{}, ferr
	}

	if ferr := reservedEnvRefusal(d, machine, body.Env); ferr != nil {
		return resumeLaunch{}, ferr
	}

	// muster #256: a resume that names no permissionMode (or no settings) launches
	// with what the conversation's previous session ran in. Only for a create this
	// machine serves — a relayed one is carried by the peer that holds the
	// conversation's record, and the answer comes back in its response.
	//
	// The explicit ordinary mode ("default") reaches the driver as itself (#329): a
	// runtime that is told nothing starts in whatever mode its own configuration
	// names, which need not be the ordinary one. The launch record stores it as the
	// absence of a mode, which is what it is.
	return s.carryResumeLaunch(r, machine, rt, d.Capabilities(), body)
}

// reservedEnvRefusal refuses caller environment naming a variable this machine
// keeps for itself: a delivery module's names (#180) and prefixes (#185), and the
// session-credential variable (#637), which is reserved whether or not the setting
// is on. A relaying driver reports no reserved names; the owning machine checks its
// own.
func reservedEnvRefusal(d driver.Driver, machine fleet.MachineId, env map[string]string) *fleet.Error {
	if rr, ok := d.(driver.ReservedEnvReporter); ok {
		if err := delivery.CheckReservedEnv(env, rr.ReservedEnv()); err != nil {
			return &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error() + " (#180)", Machine: machine}
		}
	}
	// #185: the same guard by prefix. A delivery module declares the prefixes it
	// reserves in its own handshake, so they cannot be listed ahead of time; the
	// driver answers from what it last recorded, which is why this holds whether or
	// not the module is running right now.
	if pr, ok := d.(driver.ReservedEnvPrefixReporter); ok {
		if err := delivery.CheckReservedEnvPrefixes(env, pr.ReservedEnvPrefixes()); err != nil {
			return &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error() + " (#185)", Machine: machine}
		}
	}
	if err := sessioncred.CheckCallerEnv(env); err != nil {
		return &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error() + " (#637)", Machine: machine}
	}
	return nil
}

// createOrigin is what a create knows about itself beside the driver's answer.
type createOrigin struct {
	// at is the time read just before the driver was asked (muster #611).
	at time.Time
	// openedBy and parent are the request's, or on a relaunch the closed
	// session's (muster #612).
	openedBy *fleet.Opener
	parent   *fleet.ParentSession
	// route names what asked for the create in an audit line, when the request
	// matched none: a relaunch run.
	route string
}

// completeCreate fills in what a driver's Create answer leaves out, and — for a
// session this machine serves — records what the service keeps about it: labels,
// then the seen record with the launch recipe, then any exit the driver
// captured while it was creating.
func (s *Service) completeCreate(ctx context.Context, r *http.Request, d driver.Driver, sess *fleet.Session, spec fleet.SessionSpec, rt fleet.RuntimeId, local bool, launch resumeLaunch, made createOrigin) {
	// muster #84/#85/#86: the driver builds the response — it is the only party
	// that knows what a create actually did — so nothing here synthesizes a
	// Session from the caller's own request. Two fields still need a fallback.
	//
	// Runtime names the driver that ACTUALLY served this on THIS machine — rt, not
	// spec.Runtime, which is empty on precisely the request the default resolution
	// exists for. rt is itself empty only for a relayed create — this machine never
	// learns which runtime the PEER used, so the caller's hint is the best answer
	// there. A driver that filled Runtime itself (a relayed create adopting the
	// peer's answer, §13.2) is left alone.
	if sess.Runtime == "" {
		sess.Runtime = rt
	}
	if sess.Runtime == "" {
		sess.Runtime = spec.Runtime
	}
	// State: most drivers do not read it back inside Create (a fresh session's
	// state is knowable the moment it is asked for), so this is the ordinary path,
	// not a fallback for a driver that forgot. A driver that DID resolve its own
	// State inside Create (a relayed create adopting the peer's) is left alone,
	// unless it is only half filled and so could not be encoded (muster #774).
	if halfFilled(sess.State) {
		stateStart := time.Now()
		sess.State = createState(ctx, r, d, sess.SessionRef)
		driver.NotePhase(r.Context(), "state", stateStart)
	}
	// Labels (muster #153). A local session's are this service's to store; a
	// relayed create's are the peer's, and arrive on its answer.
	if local {
		if sess.Carried == nil {
			sess.Carried = launch.carried
		}
		// muster #795: what the driver bound the session to is what a resume and
		// a relaunch read. Only the driver knows it: a default is chosen there.
		if launch.facts != nil {
			launch.facts.Account = sess.Account
		}
		s.auditAccountBind(r, *sess, made)
		// Labels before the history record (muster #613): created folds this
		// session into its seen record, and a close that arrives before any listing
		// must already have the labels to keep.
		since, labels := made.at, spec.Labels
		if sess.Replayed {
			since = time.Time{} // a repeat: what is stored is this session's own
		}
		if a := sess.Adopted; a != nil {
			// muster #757: nothing was stored when the session was started, so
			// what is under its id from before the first create asked is an
			// earlier session's. The labels are that create's, not this repeat's.
			since, labels = a.FirstAsked, a.Labels
		}
		// muster #605: who typed to an earlier session of the name is not this
		// one's. since is zero for a plain repeat, which drops nothing.
		s.speakers.end(rt, sess.ID, since)
		stored, added := s.labels.setIfAbsent(rt, sess.ID, sess.StartedAt, labels, since)
		sess.Labels = stored
		s.history.created(rt, *sess, createdFacts{launch: launch.facts, at: made.at, replayed: sess.Replayed, openedBy: made.openedBy, parent: made.parent})
		// muster #611: after the record, so that a session which exited during
		// its own create ends that record and not an earlier one.
		s.drainCreateExits(d, rt)
		s.history.describe(rt, sess)
		s.stampMessageLimit(rt, sess.ID, &sess.State)
		if added {
			s.publishLabels(s.Self(), *sess)
		}
	}
}

// halfFilled reports that a state lacks one of the two values it cannot be
// encoded without: its status or its confidence.
func halfFilled(st fleet.SessionState) bool {
	return st.Status == "" || st.Confidence == ""
}

// createState reads the state a create answers with when the driver's Create
// gave none, or a half-filled one (muster #774). The session exists whatever this read says, so a read
// that fails, runs out of time or is half filled is `unknown` with the cause as
// its evidence, never the zero value: the zero value does not encode, and the
// caller would lose the id of a session that may well be running.
func createState(ctx context.Context, r *http.Request, d driver.Driver, ref fleet.SessionRef) fleet.SessionState {
	st, err := d.State(ctx, requestFrom(r), ref)
	why := ""
	switch {
	case err != nil:
		why = "the state could not be read during the create: " + logtext.Clip(err.Error(), auditErrorMax)
	case halfFilled(st):
		why = "the state read during the create named no status or no confidence"
	default:
		return st
	}
	log.Printf("muster: create: session %q is answered as unknown: %s (#774)",
		ref.ID, logtext.Text(why, auditErrorMax))
	return fleet.UnknownState(fleet.ConfidenceInferred, why)
}

// drainCreateExits settles the exits a driver captured while a create ran, the
// way a listing does (muster #611): the credential of an exited session ends,
// its final figure is kept, and its record is closed.
func (s *Service) drainCreateExits(d driver.Driver, rt fleet.RuntimeId) {
	er, ok := d.(driver.ExitReporter)
	if !ok {
		return
	}
	exits := er.DrainExits()
	if len(exits) == 0 {
		return
	}
	// muster #750: a captured exit ends the session's count at the time the
	// exit happened, so a session that took the name after it keeps its own.
	if s.turnLimit != nil {
		for _, e := range exits {
			if s.relaunch.markedID(e.ID) {
				s.turnLimit.spare(rt, e.ID)
			} else {
				s.endTurnLimitAt(rt, e.ID, e.Exit.At)
			}
		}
	}
	for _, e := range exits {
		s.speakers.end(rt, e.ID, e.Exit.At) // muster #605
	}
	if s.sessionCreds != nil {
		for _, e := range exits {
			s.sessionCreds.End(rt, e.ID, e.Exit.At)
		}
	}
	if fr, ok := d.(driver.FinalUsageReporter); ok {
		s.history.stashFinal(rt, fr.DrainFinalUsage())
	}
	s.history.captured(rt, exits)
}

// handleSessionEnvironment reports what a session's process actually received
// (fleet.SessionEnvironment).
//
// It answers "did this session get what a launcher-created one gets" from a
// read rather than from an ssh session and two process-manager unit files, and
// it is the reason the login-shell wrapping is an accepted dependency rather
// than an invisible one: the service still does not own the shell startup file,
// but it can now say what came out of it.
//
// A driver that cannot answer is reported as such, not as an empty
// environment — §5.7, and doubly so here, where "no variables" and "we did not
// look" would otherwise be the same response.
func handleSessionEnvironment(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))
		req := requestFrom(r)

		a, ok := svc.address(w, r, actsOnOldName)
		if !ok {
			return
		}
		defer a.Release()
		d := a.Target.Driver
		id := a.Target.Ref.ID
		reporter, ok := d.(driver.EnvironmentReporter)
		if !ok {
			writeError(w, &fleet.Error{
				Kind:    fleet.ErrorUnsupported,
				Message: "this runtime cannot report a session's environment",
				Machine: machine,
			})
			return
		}

		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
		ctx, cancel := context.WithTimeout(a.Ctx, deadline)
		defer cancel()

		env, err := reporter.Environment(ctx, req, fleet.SessionRef{Machine: machine, ID: id})
		if err != nil {
			writeDriverError(w, machine, deadline, err)
			return
		}
		writeJSON(w, http.StatusOK, env)
	}
}

func handleGetSession(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))
		a, ok := svc.address(w, r, actsOnOldName)
		if !ok {
			return
		}
		defer a.Release()
		target := a.Target
		// The single-session GET returns the names in its body, so it is the one
		// route that does not need the moved-name header (muster #871 §6).
		w.Header().Del("Fleet-Name-Moved")

		d := target.Driver
		resolvedRuntime := target.Runtime
		via := target.Via
		id := target.Ref.ID
		req := requestFrom(r)

		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
		ctx, cancel := context.WithTimeout(a.Ctx, deadline)
		defer cancel()

		ref := fleet.SessionRef{Machine: machine, ID: id}
		if target.Ref.Name != "" {
			ref.Name = target.Ref.Name
			ref.PreviousNames = target.Ref.PreviousNames
		}

		// Answered from a read the resolver already made (a name match, or an
		// id probed across runtimes), so a GET does not ask the same question
		// twice (muster #876). A FromState read that says the session is live
		// carries no Session fields, so it falls through to the listing below.
		if target.read != nil && target.read.Err == nil {
			if s := target.read.Read.Session; s != nil {
				svc.decorateSession(ctx, resolvedRuntime, d, s, via)
				writeJSON(w, http.StatusOK, *s)
				return
			}
			if deadAnswer(*target.read) {
				fallback := fleet.Session{SessionRef: ref, Runtime: resolvedRuntime, State: target.read.Read.State}
				if via != resolvedPeer {
					svc.stampMessageLimit(resolvedRuntime, id, &fallback.State)
				}
				writeJSON(w, http.StatusOK, fallback)
				return
			}
		}
		// The resolver's read already said this id is absent (never had, or
		// structurally not this driver's), so answer that rather than reading
		// the same id again (muster #876).
		if target.read != nil && target.read.Err != nil {
			writeDriverError(w, machine, deadline, target.read.Err)
			return
		}

		// A driver that can read one session answers in a single pass
		// (muster #876). State() alone returns no Session fields (cwd, agent,
		// model, startedAt), which api-http.md §3.3 requires. A peer's
		// ReadSession is one GET of this route on the owning machine, so the
		// owner resolves the address — an earlier name included — and returns
		// its own decorated answer (muster #871).
		if rd, ok := d.(driver.SessionReader); ok {
			read, err := rd.ReadSession(ctx, req, ref, nil)
			if err != nil {
				writeDriverError(w, machine, deadline, err)
				return
			}
			if s := read.Session; s != nil {
				svc.decorateSession(ctx, resolvedRuntime, d, s, via)
				writeJSON(w, http.StatusOK, *s)
				return
			}
			fallback := fleet.Session{SessionRef: ref, Runtime: resolvedRuntime, State: read.State}
			if via != resolvedPeer {
				svc.stampMessageLimit(resolvedRuntime, id, &fallback.State)
			}
			writeJSON(w, http.StatusOK, fallback)
			return
		}

		// Answered from a listing rather than from State(), because State()
		// returns only a SessionState and this endpoint must return a
		// Session (api-http.md §3.3: cwd, agent, model, startedAt).
		//
		// The omission was not cosmetic. `startedAt` is what a caller quotes
		// back to make a destroy corroborable (§5.4), so a response without
		// it left the strong guarantee unreachable through the very endpoint
		// a caller would read before destroying something — a guarantee is
		// only as reachable as the data needed to invoke it.
		//
		// The cost is one enumeration, which is a constant number of
		// subprocess spawns on the driver that motivated that design; a
		// per-session query would not be cheaper.
		//
		// Narrowed to the one id (#339): without it every poll of one session
		// read the runtime record of every session on the machine. A driver
		// that cannot narrow ignores the field, hence the id check below.
		//
		// A peer's listing spans all of the peer's runtimes, and an id is only
		// unique within one (§2.2). When the caller named a runtime, the row
		// is the one that runtime holds (#461); without that, the first row
		// with the id answered for a caller who asked about the other.
		if col, err := d.List(ctx, req, driver.ListFilter{ID: id}); err == nil {
			peerHint := fleet.RuntimeId("")
			if via == resolvedPeer {
				peerHint = fleet.RuntimeId(r.URL.Query().Get("runtime"))
			}
			if s, ok := listedSession(col.Items(), id, peerHint); ok {
				if via != resolvedPeer {
					svc.decorateSession(ctx, resolvedRuntime, d, &s, via)
				}
				writeJSON(w, http.StatusOK, s)
				return
			}
		}

		// Not in the listing: fall through to the driver's own answer, which
		// distinguishes "looked and it is gone" from "could not look" (§5.7).
		state, err := d.State(ctx, req, ref)
		if err != nil {
			writeDriverError(w, machine, deadline, err)
			return
		}
		fallback := fleet.Session{SessionRef: ref, Runtime: resolvedRuntime, State: state}
		if via != resolvedPeer {
			svc.stampMessageLimit(resolvedRuntime, id, &fallback.State)
		}
		writeJSON(w, http.StatusOK, fallback)
	}
}

// decorateSession fills in the parts of a session that this service owns, not
// the driver: its labels, any switch it has since settled, its name history, and
// the message limit. It is a no-op for a peer, whose session is already the
// peer's own decorated answer.
func (svc *Service) decorateSession(ctx context.Context, rt fleet.RuntimeId, d driver.Driver, s *fleet.Session, via runtimeResolution) {
	if via == resolvedPeer {
		return
	}
	s.Runtime = rt
	s.Labels = svc.labels.get(rt, s.ID, s.StartedAt)
	svc.settleSwitches(ctx, rt, d, s.ID, []fleet.Session{*s}) // muster #775
	svc.history.describe(rt, s)
	svc.stampMessageLimit(rt, s.ID, &s.State)
}

// listedSession picks the row for id out of a listing. peerHint is the runtime
// the caller named for a PEER's session, empty for a local one or when none was
// named; with it empty the first row with the id is the answer, as it always
// was.
//
// With a hint, a peer's listing can hold the id under two runtimes, so the row
// must be the one the hint names. A row that does not state its runtime (an
// older peer, a driver that does not report it) cannot be told apart, so it
// stands only when it is the single row with that id: nothing else could have
// been meant. When no row qualifies the caller falls through to the peer's own
// answer for the hinted call, which says "not found" for a runtime that does
// not hold the id (§13.1).
func listedSession(items []fleet.Session, id string, peerHint fleet.RuntimeId) (fleet.Session, bool) {
	var rows []fleet.Session
	for _, s := range items {
		if s.ID == id {
			rows = append(rows, s)
		}
	}
	if len(rows) == 0 {
		return fleet.Session{}, false
	}
	if peerHint == "" {
		return rows[0], true
	}
	for _, s := range rows {
		if s.Runtime == peerHint {
			return s, true
		}
	}
	if len(rows) == 1 && rows[0].Runtime == "" {
		return rows[0], true
	}
	return fleet.Session{}, false
}

// sendBody is the body of POST …/input. A reply fills Text and From only.
type sendBody struct {
	Text string `json:"text"`
	// Submit (#257): absent or null means true. An explicit false
	// keeps its meaning (stage the text, do not submit it).
	Submit *bool `json:"submit"`
	// ResumeIfStranded completes a delivery this service already made
	// and could not confirm. It never submits text the service did not
	// place there — see driver.SendOptions.
	ResumeIfStranded bool `json:"resumeIfStranded,omitempty"`
	// ReplaceIfStranded (muster #112) clears a composer this
	// service's own record shows it stranded, and delivers THIS
	// call's DIFFERENT text in its place — see driver.SendOptions.
	// Easy to forget forwarding, the same way #33 already warned
	// ResumeIfStranded is: it has no effect unless explicitly set,
	// so a caller that never sets it sees no symptom at all.
	ReplaceIfStranded bool `json:"replaceIfStranded,omitempty"`
	// Expect (#180) is the composer digest the caller read and is
	// prepared to have cleared or submitted — the draft rule's
	// caller-supplied proof. See driver.SendOptions.
	Expect string `json:"expect,omitempty"`
	// From (muster #158) labels the message with who it says
	// it comes from. Its Machine is replaced by stampSender below,
	// never passed through.
	From *fleet.MessageFrom `json:"from,omitempty"`
	// Route (terminal path v2, item g / D7; #184) chooses the delivery
	// path: "" or "auto" (the service picks by who is sending),
	// "terminal" (the session's composer), or an enabled delivery module's
	// name. Anything else is a
	// caller error, rejected below rather than silently ignored — the
	// same discipline this service already applies to a malformed body.
	Route string `json:"route,omitempty"`
	// ExpectsReply (muster #638) says whether a session's send records a
	// request the receiver can answer by number: absent or null means true. It
	// is read on the machine the send enters and changes nothing for any other
	// caller.
	ExpectsReply *bool `json:"expectsReply,omitempty"`
	// Turn (muster #749) says whether the message may start a turn: "" or
	// "start" delivers it as ever; "next" keeps it for a turn something else
	// starts (waiting.go).
	Turn string `json:"turn,omitempty"`
}

// composerBoundCause names the field that ties a send to the composer as it is
// right now, so a refusal over the message bound can say why it could not be
// kept (muster #750, plan §3). The caller checks composerBound first, so one of
// the three is set.
func composerBoundCause(b sendBody) string {
	switch {
	case b.ResumeIfStranded:
		return "the send uses resumeIfStranded, which is bound to the composer and cannot be kept"
	case b.ReplaceIfStranded:
		return "the send uses replaceIfStranded, which is bound to the composer and cannot be kept"
	default:
		return "the send uses expect, which is bound to the composer and cannot be kept"
	}
}

func handleSendInput(svc *Service, cfg Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))
		var body sendBody
		// #320: strict decoding. A field this endpoint does not define is a
		// caller error, refused with the field named and the one field a
		// message goes in — never ignored. Before this, {"prompt": "..."} (the
		// name create uses) decoded to an empty text and was reported "queued":
		// the sender believed a message was delivered that carried nothing.
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			msg := "malformed JSON body"
			// encoding/json has no typed error for this case; its message is
			// `json: unknown field "name"`, stable since DisallowUnknownFields
			// was added.
			if field, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
				msg = fmt.Sprintf("unknown field %s: a send's message goes in \"text\", and the "+
					"only other fields are submit, resumeIfStranded, replaceIfStranded, expect, "+
					"from, route, expectsReply and turn", field)
			}
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: msg, Machine: machine})
			return
		}
		svc.serveSend(w, r, cfg, body, nil)
	}
}

// maxSessionIDBytes bounds the session id a send names (muster #638). The id is
// stored with the request, the hold and the audit record before anything says
// whether such a session exists, so its length is checked first.
const maxSessionIDBytes = 512

// maxSenderAgentBytes bounds from.agent (muster #760). The name is the caller's
// own, and a held send keeps it in the holds file, so it is checked before
// anything is stored. It is far above what a label prints (64 code points).
const maxSenderAgentBytes = 256

// rejectOverLongSender refuses a `from` whose caller-given parts are too long:
// from.agent, and from.session, which is also the caller's own statement unless
// a session credential stamps over it. machine is never the caller's to set.
func rejectOverLongSender(from *fleet.MessageFrom, machine fleet.MachineId) *fleet.Error {
	if from == nil {
		return nil
	}
	for _, f := range []struct {
		name, value string
		limit       int
	}{
		{"from.agent", from.Agent, maxSenderAgentBytes},
		{"from.session", from.Session, maxSessionIDBytes},
	} {
		if len(f.value) > f.limit {
			return &fleet.Error{Kind: fleet.ErrorInvalid, Machine: machine,
				Message: fmt.Sprintf("%s is %d bytes, over the %d-byte limit: nothing was delivered",
					f.name, len(f.value), f.limit)}
		}
	}
	return nil
}

// serveSend is POST …/input after its body is read, and the whole of a reply
// (reply non-nil), a stop notice among them: the same grants, holds, labels and
// audit for all.
func (svc *Service) serveSend(w http.ResponseWriter, r *http.Request, cfg Config, body sendBody, reply *replyTarget) {
	machine := fleet.MachineId(r.PathValue("machine"))
	id := r.PathValue("id")
	began := time.Now()
	if len(id) > maxSessionIDBytes {
		writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Machine: machine,
			Message: fmt.Sprintf("the session id is longer than %d bytes: nothing was delivered", maxSessionIDBytes)})
		return
	}
	runtimeHint := fleet.RuntimeId(r.URL.Query().Get("runtime"))
	replyTo, senderHandle := "", ""
	if reply != nil {
		replyTo, senderHandle = reply.request, reply.handle
		runtimeHint = reply.runtime
	}

	// #320: an empty message is refused up front, as the request's own
	// shape — before any driver is resolved and whatever session or
	// runtime it targets. A resumeIfStranded retry repeats the same text
	// (api-http.md), so it never needs an empty one.
	if body.Text == "" {
		writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid,
			Message: "text is required and must not be empty: nothing was delivered",
			Machine: machine})
		return
	}
	// #760: checked on the body as the caller wrote it, for a send and a reply
	// alike, before the sender is stamped or anything records it.
	if ferr := rejectOverLongSender(body.From, machine); ferr != nil {
		writeError(w, ferr)
		return
	}
	from := svc.stampSender(r, body.From)
	// A reply (muster #638) is a session's answer: it is always labelled, and
	// neither the human-relay assertion nor a proof is read for it.
	var (
		humanRelay, humanRelayByPerson bool
		humanRelayVia                  string
		proof                          proofDecision
	)
	if reply == nil {
		humanRelay, humanRelayByPerson, humanRelayVia = svc.humanRelay(r)
		// #565: a signed proof for this exact input makes it the user's own turn,
		// whatever the client holds. It never narrows: a grant that already made
		// the call a human relay still does. Under proof-only it is the only path.
		proof = svc.humanProofOf(r, string(machine), id, body.Text)
		if proof.Valid {
			humanRelay, humanRelayByPerson = true, false
		}
	}
	submit := body.Submit == nil || *body.Submit

	// muster #749: whether the message may start a turn. Refused here for every
	// shape that names something a waiting message does not have: the composer or
	// a lane. It is nobody's own turn either, whatever grant or proof the caller
	// holds: it is read beside whatever does start the turn, so it is labelled
	// with its sender like any other message.
	nextTurn := false
	switch body.Turn {
	case "", turnStart:
	case turnNext:
		var why string
		switch {
		case !submit || body.ResumeIfStranded || body.ReplaceIfStranded || body.Expect != "":
			why = "turn \"next\" writes nothing into the composer: it cannot be combined with submit:false, " +
				"resumeIfStranded, replaceIfStranded or expect"
		case body.Route != "" && fleet.Route(body.Route) != fleet.RouteAuto:
			why = "turn \"next\" has one way in: leave route out"
		}
		if why != "" {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Machine: machine, Message: why + ": nothing was delivered"})
			return
		}
		nextTurn = true
		humanRelay, humanRelayByPerson, humanRelayVia = false, false, ""
	default:
		writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Machine: machine,
			Message: fmt.Sprintf("turn %q is not recognised; the accepted values are \"start\" (or omitted) and \"next\": "+
				"nothing was delivered", body.Turn)})
		return
	}

	if ferr := rejectOverLength("text", body.Text, machine, svc.MaxInputBytes()); ferr != nil {
		writeError(w, ferr)
		return
	}

	// "route" is a closed set (#184). Rejected here, before a driver ever
	// sees it, for the same reason #112's contradictory-flags check runs
	// ahead of everything in Send: a caller error about the REQUEST'S OWN
	// SHAPE should never depend on which session exists or whether a
	// driver can be resolved for it.
	route := fleet.RouteAuto
	switch fleet.Route(body.Route) {
	case "", fleet.RouteAuto:
	case fleet.RouteTerminal:
		// #257: an explicit terminal route from a caller with no printable
		// `from` and no human-relay grant is labelled with the
		// authenticated principal below (labelledSender), not refused: the
		// #180 M8 guarantee that an agent's send is never recorded as
		// human-typed input holds because the label prints.
		route = fleet.RouteTerminal
	default:
		// #185: an enabled delivery module's own name forces that module.
		// The set is this machine's configuration, so it is checked here,
		// in the request-shape switch, before any driver is resolved — an
		// unknown name is a 400 whatever session or runtime it targets.
		if svc.isDeliveryModuleRoute(body.Route) {
			// A module carries the user's own turn exactly as the
			// terminal path does; a caller with no printable `from` and no
			// human-relay grant is labelled with its principal below
			// (#257), not refused.
			// A module has no composer: submit:false, or a resume/replace
			// of a delivery stranded in one, names a concept it cannot
			// honour. Refused up front, never discovered per session.
			if !submit || body.ResumeIfStranded || body.ReplaceIfStranded {
				writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid,
					Message: fmt.Sprintf("route %q delivers a message as a turn: it cannot be combined with "+
						"submit:false, resumeIfStranded or replaceIfStranded, which name a composer a "+
						"delivery module does not have", body.Route),
					Machine: machine})
				return
			}
			route = fleet.Route(body.Route)
			break
		}
		accepted := `"auto" (or omitted) and "terminal"`
		if names := svc.deliveryModuleRouteNames(); len(names) > 0 {
			quoted := make([]string, len(names))
			for i, n := range names {
				quoted[i] = strconv.Quote(n)
			}
			accepted = `"auto" (or omitted), "terminal" and ` + strings.Join(quoted, ", ")
		}
		writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid,
			Message: fmt.Sprintf("route %q is not recognised; the accepted values are %s", body.Route, accepted),
			Machine: machine})
		return
	}

	// #184, #257: the service decides who is sending and labels; the driver
	// decides lane and terminal. A human relay's message is the
	// user's own words: it stays unlabelled and keeps its route (an auto
	// stays auto and crosses a peer as auto, the machine that owns the
	// session decides). Anyone else's is labelled, with what the service
	// actually knows when the caller said nothing, on every route. The
	// decision reads the principal's own grant (or a trusted relay's
	// assertion of it), never a header or a `from` a caller set.
	// A proof for a session another machine owns is that machine's to judge, so
	// this one does not label ahead of it: the owner labels when it refuses.
	if !humanRelay && !proof.Forward {
		from = svc.labelledSender(r, from)
	}

	// #604: a proven person's line, on a machine whose people file says more
	// than one person holds sessions here. A labelled send keeps only its
	// `from` line — the person is the one fact a `from` already implies — so
	// this is computed only when the settled `from` renders no label.
	person := ""
	if driver.PrintedSender(from) == "" {
		person = svc.personLine(proof)
	}
	// #738: the proven id travels whether or not a line prints, so a repeat is
	// matched to the person and not to the text alone. A retry's proof is spent
	// or expired by then, and still says whose retry it is.
	repeatPerson := proof.repeatPerson()

	// muster #739: a peer's session sent this, and said what it calls the
	// message. It is kept on the audit record, which a hold carries, and the
	// receipt tells the peer which session it reached.
	messageOrigin, messageID, relayedMessage := svc.relayedMessage(r, from)

	req := requestFrom(r)
	// muster #938: only a reply binds its write to one run, the one its sender
	// was verified as. A plain send goes by the name its caller addressed.
	req.Expect = fleet.Expectation{}
	if reply != nil {
		req.Expect.StartedAt = reply.startedAt
	}
	callCtx := r.Context()
	var (
		d               driver.Driver
		resolvedRuntime fleet.RuntimeId
		via             runtimeResolution
		resErr          *fleet.Error
	)
	if reply != nil {
		// A reply names the id its request carried, never a name: the caller's
		// own answer must land on the session the request was recorded against.
		if machine != svc.Self() {
			// A reply to another machine's request names no session: the peer's
			// driver carries it to that machine's reply route.
			d, resolvedRuntime, via, resErr = svc.resolveSessionDriver(r.Context(), req, machine, "", "", parseDeadline(r))
		} else {
			d, resolvedRuntime, via, resErr = svc.resolveSessionDriver(r.Context(), req, machine, id, runtimeHint, parseDeadline(r))
		}
		if resErr != nil {
			writeError(w, resErr)
			return
		}
		setResolutionHeaders(w, resolvedRuntime, via)
	} else {
		// A direct send resolves its address, which may be a current name or
		// one the session held earlier (muster #871). Everything after this
		// uses the resolved id, never the string in the path.
		a, ok := svc.address(w, r, actsOnOldName)
		if !ok {
			return
		}
		defer a.Release()
		d, resolvedRuntime, via = a.Target.Driver, a.Target.Runtime, a.Target.Via
		id = a.Target.Ref.ID
		callCtx = a.Ctx
	}

	deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
	ctx, cancel := context.WithTimeout(callCtx, deadline)
	defer cancel()

	// #588: a send that waits for a session state that clears by itself is held
	// by the machine that owns the session, so a relayed send is never held
	// here. A send whose meaning is bound to the composer as it is right now
	// (a resume, a replace, an expect digest, staging without a submit) is not
	// held.
	deferrable := via != resolvedPeer && submit && !body.ResumeIfStranded && !body.ReplaceIfStranded &&
		body.Expect == "" && !nextTurn
	// A send whose meaning is bound to the composer as it is right now — a
	// resume, a replace, or an expect digest — cannot be handed to a later turn.
	// When the bound is reached it is refused, never kept, and it is never
	// answered with another message's hold (muster #750, plan §3).
	composerBound := body.ResumeIfStranded || body.ReplaceIfStranded || body.Expect != ""
	// muster #749: the machine that owns the session keeps a waiting message; a
	// relayed one only carries the choice across.
	waits := nextTurn && via != resolvedPeer
	holdPrincipal := svc.auditPrincipal(r)
	holdKey := r.Header.Get("Idempotency-Key")
	// #609: input the service accepts is new work, so it clears the
	// caller's own `done` label. A send relayed to a peer is not this
	// machine's to clear: the machine that owns the session clears there
	// (via == resolvedPeer), so this one leaves its store alone. A held
	// send is cleared here when the service takes it as `deferred`, and
	// again on the release path if `done` was set while the hold was open
	// (#683, holds.go's finishHold): `done` set after a send was held must
	// not survive the release that delivers it.
	// limited is set when the receiver's message bound keeps this send
	// (muster #750); like a waiting message, it starts nothing.
	limited := false
	clearDone := func() {
		// muster #749: a waiting message starts nothing, so it is not new work
		// until it is delivered — finishHold clears then. A limited message is
		// the same (#750).
		if via != resolvedPeer && !waits && !limited {
			svc.clearDoneOnAcceptedInput(machine, resolvedRuntime, id, nil)
		}
	}
	// messageFor is the receipt's note to the sending machine. A session this
	// machine owns is the only one it can speak for.
	var peerMessage *fleet.MessageReceipt
	if relayedMessage && via != resolvedPeer {
		peerMessage = svc.messageReceipt(cfg, messageOrigin, resolvedRuntime, id)
		// A peer this machine lets send and not read is not told the name.
		if !namesVisible(r) {
			peerMessage.Name = ""
		}
	}
	if deferrable {
		// A repeat while its hold is open is the same send: it gets that hold's
		// receipt and nothing is queued twice.
		current, _ := svc.sessionCredentialStore().HandleOf(resolvedRuntime, id)
		if dup, ok := svc.holds.duplicate(id, holdPrincipal, textSHA256(body.Text), holdKey, repeatPerson, proof.repeatLapsed(), replyTo, current); ok {
			clearDone()
			svc.replyAccepted(r, machine, replyTo, fleet.OutcomeDeferred, via, "")
			noteAuditOutcome(w, string(fleet.OutcomeDeferred))
			writeJSON(w, http.StatusOK, fleet.DeliveryReceipt{Outcome: fleet.OutcomeDeferred, Reason: dup.Reason, HoldID: dup.ID, Reply: dup.Reply, Message: peerMessage})
			return
		}
	}

	// muster #638: the request is recorded, and the receiver's number
	// assigned, before the message goes anywhere. A reply records none, and
	// neither does input that is not submitted or is a person's own turn,
	// which carries no label to put a number in.
	var sr sendRequest
	if reply == nil && submit && !humanRelay {
		p := principalOrZero(r)
		switch {
		case p.isSession():
			want := body.ExpectsReply == nil || *body.ExpectsReply
			sr = svc.recordRequest(r.Context(), cfg, req, p, via == resolvedPeer, machine, resolvedRuntime, id, textSHA256(body.Text), want)
		case via != resolvedPeer:
			sr = svc.relayedRequest(cfg, r, from, resolvedRuntime, id)
		}
	}

	// #330: the call is written down BEFORE the driver is asked to deliver,
	// and given its outcome after — see inputaudit.go for why two phases.
	auditRec := InputRecord{
		Principal:  holdPrincipal,
		Machine:    machine,
		Session:    id,
		SHA256:     textSHA256(body.Text),
		Bytes:      len(body.Text),
		HumanRelay: humanRelay,
		Via:        humanRelayVia,
		Route:      body.Route,
		Direction:  svc.directionOf(r, machine),
	}.withActing(actingOf(r)).withProof(proof)
	// #738: who sent it, as this service established it. The record entry this
	// call's text becomes reads it from here.
	caller := svc.sendCallerFacts(r)
	// muster #750: who is a session and who is a person, decided once. A
	// session's own message is never a person's, even behind a peer whose
	// principal holds the human-relay grant (auth.go): otherwise a loop across
	// that peer would clear its own count. A reply is always a session's.
	behalf := r.Header.Get(onBehalfOfHeader)
	fromSession := reply != nil || (!proof.Valid && (caller.Kind == fleet.OpenerSession ||
		(behalf != "" && svc.relayTrusted(r) && strings.HasPrefix(behalf, sessionPrincipalPrefix))))
	byPerson := humanRelay && !fromSession
	counted := fromSession && submit && !waits && via != resolvedPeer
	auditRec.Sender = svc.recordSender(caller, proof, from)
	// muster #739: what links the record entry this text becomes to the lists of
	// what each side sent.
	if peerMessage != nil {
		auditRec.RelayedID = string(messageOrigin) + "/" + messageID
	}
	if sr.watched != (stopKey{}) {
		auditRec.Opens = &fleet.RequestRef{Machine: sr.watched.origin, Request: sr.watched.request}
	}
	if replyTo != "" {
		auditRec.Answers = &fleet.RequestRef{Machine: machine, Request: replyTo}
	}
	auditID := svc.inputAudit.begin(auditRec)
	// begin takes the record by value, and a hold keeps this copy: its release
	// writes into the session under the id of the call that was answered.
	auditRec.ID = auditID
	// muster #739: a session's own send is listed for it from before the driver
	// is asked. Its text is kept only where this machine serves records.
	sentID := ""
	if p := principalOrZero(r); p.isSession() && submit {
		sentID = auditID
		entry := sentRecord{ID: auditID, Handle: p.session.Handle, Machine: machine, Session: id,
			Name: svc.sentTargetName(via, resolvedRuntime, id), Request: sr.outbound, Answers: auditRec.Answers}
		if sr.outbound != "" && via != resolvedPeer && sr.number == 0 {
			entry.Request = "" // no number was given, so no answer can come by it
		}
		svc.sent.begin(entry, body.Text, !svc.refuseRecord.Load())
	}
	forwardProof := ""
	if proof.Forward {
		forwardProof = proof.Header
	}
	record := func(turn, reason string) holdRecord {
		return holdRecord{
			Turn:    turn,
			Runtime: resolvedRuntime, Session: id, Principal: holdPrincipal, Key: holdKey,
			Text: body.Text, SHA256: auditRec.SHA256, Bytes: auditRec.Bytes,
			From: from, Person: person, RepeatPerson: repeatPerson,
			ReplyTo: replyTo, SenderHandle: senderHandle, TargetHandle: sr.target, Reply: sr.reply,
			Route: route, HumanRelay: humanRelay, HumanRelayPerson: humanRelay && humanRelayByPerson,
			ByPerson: byPerson, RemoteControl: svc.remoteControl(r), Audit: auditRec, Reason: reason,
		}
	}
	// kept is the receipt of a message a queue has taken in.
	kept := func(h holdRecord, reason string) fleet.DeliveryReceipt {
		svc.inputAudit.finishHeld(auditID, string(fleet.OutcomeDeferred), h.ID)
		svc.publishHold(h, fleet.EventDeliveryDeferred, fleet.HoldOpen, "", reason)
		svc.kickHolds()
		noteAuditOutcome(w, string(fleet.OutcomeDeferred))
		svc.sent.settle(sentID, sentUpdate{outcome: fleet.SentHeld, receipt: fleet.OutcomeDeferred, reason: reason, holdID: h.ID})
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeDeferred, Reason: reason, HoldID: h.ID, Limited: h.Limited}
	}
	hold := func(reason string) fleet.DeliveryReceipt {
		return kept(svc.holds.add(record("", reason), began), reason)
	}
	var receipt fleet.DeliveryReceipt
	var err error
	// A waiting message needs this read before it is queued; a limited message
	// is queued by the same mechanism and needs it too (muster #750).
	var (
		instance, cannot string
		cerr             error
		// closed is the refusal of a reply whose session was found closed
		// while this call was under way (muster #938).
		closed *fleet.Error
	)
	// 1. A repeat of a limited message already waiting is the same send.
	// Answered before a place is taken, or a retry after the window moved
	// would be delivered twice. A composer-bound send is never kept, so it is
	// never answered with a hold either (muster #750).
	if counted && !composerBound {
		current, _ := svc.sessionCredentialStore().HandleOf(resolvedRuntime, id)
		if dup, ok := svc.waiting.duplicate(id, holdPrincipal, textSHA256(body.Text), holdKey, repeatPerson,
			proof.repeatLapsed(), replyTo, current,
			func(h holdRecord) bool { return h.Limited }); ok {
			svc.sent.drop(sentID)
			svc.replyAccepted(r, machine, replyTo, fleet.OutcomeDeferred, via, "")
			noteAuditOutcome(w, string(fleet.OutcomeDeferred))
			writeJSON(w, http.StatusOK, fleet.DeliveryReceipt{Outcome: fleet.OutcomeDeferred, Reason: dup.Reason, HoldID: dup.ID, Limited: true, Reply: dup.Reply, Message: peerMessage})
			return
		}
	}
	// 2. Take a place in the hour, under one lock and before the driver is
	// asked. A held send is counted once, here; its release is not counted
	// again.
	release := func() {}
	if counted {
		var ok bool
		release, ok = svc.turnLimit.reserve(resolvedRuntime, id, auditID)
		limited = !ok
	}
	// 3. What a waiting message needs to know before it is kept. A limited
	// message is queued the same way — but a composer-bound one is refused, not
	// kept, so it needs no check (muster #750).
	if (waits || limited) && !(limited && composerBound) {
		ref := fleet.SessionRef{Machine: machine, ID: id}
		instance, cannot, cerr = svc.nextTurnCheck(ctx, d, ref, driver.LabelledBlock(body.Text, from, person, sr.number))
		// muster #938: that run was read by name. It is the sender's only if the
		// sender is still under the name afterwards.
		if senderHandle != "" && cerr == nil && cannot == "" {
			switch now, ferr := svc.resolveSender(r.Context(), req, senderHandle, parseDeadline(r)); {
			case ferr != nil && ferr.Reason == fleet.ReasonSenderClosed:
				closed = ferr
			case ferr != nil:
				cerr = ferr
			case now.ID != id:
				cerr = errors.New("the session being answered changed its name meanwhile: send the reply again")
			}
		}
		if cerr == nil && waits {
			// One kept for an earlier run of the name is not this send.
			current, _ := svc.sessionCredentialStore().HandleOf(resolvedRuntime, id)
			if dup, ok := svc.waiting.duplicate(id, holdPrincipal, textSHA256(body.Text), holdKey, repeatPerson,
				proof.repeatLapsed(), replyTo, current,
				func(h holdRecord) bool { return h.Carrying || h.Instance == instance }); ok {
				svc.sent.drop(sentID)
				svc.replyAccepted(r, machine, replyTo, fleet.OutcomeDeferred, via, "")
				noteAuditOutcome(w, string(fleet.OutcomeDeferred))
				writeJSON(w, http.StatusOK, fleet.DeliveryReceipt{Outcome: fleet.OutcomeDeferred, Reason: dup.Reason, HoldID: dup.ID, Reply: dup.Reply, Message: peerMessage})
				return
			}
		}
	}
	// The kept text says the message waits; a refusal says it was not delivered
	// or kept and, when keeping failed, names the cause too. A refusal must
	// never be silent about which one it is, and must never claim a lost
	// message is queued (muster #750).
	keptReason := turnLimitKeptReason(svc.turnLimit.bound())
	refusedReason := func(cause string) string {
		return turnLimitRefusedReason(svc.turnLimit.bound(), cause)
	}
	// muster #718: the watch exists before the message does, so a process that
	// stops in between still tells the sender what becomes of it.
	svc.prepareStop(ctx, d, resolvedRuntime, id, auditID, sr)
	switch {
	case closed != nil:
		err = closed
	case limited:
		switch {
		case composerBound:
			// The send is bound to the composer as it is right now, so it
			// cannot be kept for a later turn: refused with the bound and that
			// cause, never queued. The repeat lookup above was skipped for it,
			// so it is never answered with another message's hold.
			release()
			receipt = fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: refusedReason(composerBoundCause(body))}
		case cerr != nil:
			// The bound stopped this message but it cannot be kept here (a
			// runtime without next-turn delivery, a session that is gone, a
			// deadline). The sender is refused with the limit and the cause in
			// the reason, rather than an HTTP error that never mentions it.
			release()
			receipt = fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: refusedReason(cerr.Error())}
		case cannot != "":
			release()
			receipt = fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: refusedReason(cannot)}
		default:
			// The kept record is always labelled with its sender, and is
			// nobody's person: no person line, no route, no clear of `done`.
			rec := record(turnNext, keptReason)
			rec.Instance = instance
			rec.Limited = true
			rec.From = svc.labelledSender(r, from)
			rec.Person = ""
			rec.RepeatPerson = ""
			rec.HumanRelay = false
			rec.HumanRelayPerson = false
			rec.ByPerson = false
			rec.Route = ""
			if senderHandle != "" {
				// A reply follows the session it answers through a rename.
				rec.TargetHandle = senderHandle
			}
			if h, full := svc.waiting.addWaiting(rec, began); full != "" {
				release()
				receipt = fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: refusedReason(full)}
			} else {
				if svc.turnLimit.noteStopped(resolvedRuntime, id) {
					svc.publishSessionLimited(resolvedRuntime, id)
				}
				receipt = kept(h, keptReason)
			}
		}
	case waits:
		// muster #749: nothing is written, whatever the session is doing. It is
		// kept once the driver says this session can take it.
		switch {
		case cerr != nil:
			err = cerr
		case cannot != "":
			receipt = fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: cannot}
		default:
			rec := record(turnNext, waitingReason)
			rec.Instance = instance
			if h, full := svc.waiting.addWaiting(rec, began); full != "" {
				receipt = fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: full}
			} else {
				receipt = kept(h, waitingReason)
			}
		}
	case deferrable && svc.holds.openFor(id):
		// FIFO: an earlier send of this session is waiting, so this one goes
		// behind it even if the session could take it now.
		receipt = hold("an earlier send to this session is held ahead of this one; held sends are delivered in order")
	default:
		// muster #605: the turn this starts is the proven person's. A reply is a
		// session's, and text only staged starts no turn: both name nobody. A
		// relayed send is judged by the machine that owns the session.
		var spoken *speakerTicket
		if via != resolvedPeer {
			proven := ""
			if submit && reply == nil {
				proven = auditRec.provenPerson()
			}
			spoken = svc.beginSpeaker(resolvedRuntime, id, auditID, proven, auditRec.Issuer)
		}
		receipt, err = d.Send(ctx, req, fleet.SessionRef{Machine: machine, ID: id}, body.Text, driver.SendOptions{OnWrite: svc.onWrite(spoken), DeliveryID: auditID, MessageID: sentID, Sender: &caller, PersonID: repeatPerson, PersonLapsed: proof.repeatLapsed(), ReplyNumber: sr.number, ReplyRequest: sr.forward, ReplyTo: replyTo, HumanProof: forwardProof, Submit: submit, ResumeIfStranded: body.ResumeIfStranded, ReplaceIfStranded: body.ReplaceIfStranded, ExpectComposerDigest: body.Expect, From: from, Person: person, Route: route, HumanRelay: humanRelay, HumanRelayPerson: humanRelay && humanRelayByPerson, RemoteControl: svc.remoteControl(r), LiveLaneOnly: true, NextTurn: nextTurn})
		// Before any turning into a hold below: this is what the driver did.
		svc.finishSpeaker(spoken, receipt, err)
		// muster #938: another run took the sender's name between its check and
		// the write, and nothing was written. The handle says what became of the
		// sender. Closed is the answer. Otherwise the reply is kept, under the
		// name the sender has now where that is known, and the release looks again.
		if reply != nil && errors.Is(err, driver.ErrAnotherSession) {
			now, ferr := svc.resolveSender(r.Context(), req, senderHandle, parseDeadline(r))
			if ferr != nil && ferr.Reason == fleet.ReasonSenderClosed {
				err = ferr
			} else {
				if ferr == nil {
					id = now.ID
				}
				receipt, err = fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused,
					Reason: "the name of the session being answered held another session when the reply was to be " +
						"written; nothing was written"}.Clearing(), nil
			}
		}
		switch {
		case deferrable && err == nil && receipt.Outcome == fleet.OutcomeRefused && receipt.ClearsByItself:
			receipt = hold(receipt.Reason)
		case deferrable && errors.Is(err, driver.ErrSessionNotReady):
			receipt, err = hold("the session is not ready to take input yet: its delivery lane is still coming up"), nil
		}
	}
	// A message that did not arrive is not counted. `unknown` may have
	// arrived, so it stays counted.
	if err != nil || !(receipt.Outcome.Accepted() || receipt.Outcome == fleet.OutcomeUnknown) {
		release()
	}
	if err != nil {
		svc.inputAudit.finish(auditID, inputOutcomeError)
		// The driver was never asked when the call was refused before it.
		svc.sent.settle(sentID, sentUpdate{outcome: sentOutcomeOfError(err, closed == nil && !(waits && cerr != nil)),
			reason: err.Error()})
		// A call that ran out of time may have written the message (muster #718).
		svc.settleStop(sr, isDeadlineExceeded(err) || isCancelled(err))
		// A refusal from the driver is not this branch — Send returns
		// it as a DeliveryReceipt value, not an error. Only a
		// driver-level failure (unsupported, deadline exceeded, ...)
		// reaches here.
		writeDriverError(w, machine, deadline, err)
		return
	}
	// muster #750: a person's message is never counted and clears what the
	// sessions had used up. A held one clears on release (finishHold), and a
	// `turn: "next"` one never clears.
	if byPerson && ((receipt.Outcome.Accepted() && receipt.Outcome != fleet.OutcomeDeferred) ||
		receipt.Outcome == fleet.OutcomeUnknown) {
		svc.clearMessageLimit(resolvedRuntime, id)
	}
	// #609: an accepted receipt — submitted, queued, delivered, or a held
	// `deferred` — is new input, so the `done` label goes. A refusal,
	// stall, unknown or ended accepted nothing and leaves it in place.
	if receipt.Outcome.Accepted() {
		clearDone()
	}
	svc.settleStop(sr, receipt.Outcome.Accepted() || receipt.Outcome == fleet.OutcomeUnknown)
	svc.settle(sr, &receipt)
	// muster #739: what the list says, before the reply is marked and before the
	// note meant for this machine is taken off the receipt.
	if sentID != "" {
		svc.sent.settle(sentID, svc.sentUpdateOf(cfg, via, machine, sr, receipt))
	}
	if via == resolvedPeer {
		receipt.Message = nil
	} else {
		receipt.Message = peerMessage
	}
	svc.replyAccepted(r, machine, replyTo, receipt.Outcome, via, auditID)
	if receipt.Outcome != fleet.OutcomeDeferred || receipt.HoldID == "" || via == resolvedPeer {
		svc.inputAudit.finish(auditID, string(receipt.Outcome))
	}
	// #551: §3.3 requires a refusal to answer 200, so the mutation audit's
	// status-derived outcome would read `performed` for text that never
	// reached the composer. The receipt is the fact; say so in the audit,
	// with its reason (#416).
	noteAuditReceipt(w, receipt)
	// api-http.md §3.3: a refusal is 200, not an HTTP error — this is
	// the same 200 whether Outcome is submitted, queued, refused, or
	// unknown.
	writeJSON(w, http.StatusOK, receipt)
}

// sentTargetName is what a session this machine owns is called; a peer's says
// so itself in the receipt, and until then the address stands.
func (svc *Service) sentTargetName(via runtimeResolution, runtime fleet.RuntimeId, id string) string {
	if via == resolvedPeer || id == "" {
		return ""
	}
	if name := svc.history.nameOf(runtime, id); name != "" {
		return name
	}
	return id
}

// sentUpdateOf reads a send's receipt for the sender's list (muster #739).
func (svc *Service) sentUpdateOf(cfg Config, via runtimeResolution, machine fleet.MachineId, sr sendRequest,
	receipt fleet.DeliveryReceipt) sentUpdate {
	u := sentUpdate{outcome: sentOutcomeOf(receipt.Outcome), receipt: receipt.Outcome, reason: receipt.Reason,
		holdID: receipt.HoldID,
		// A request no number was given for is one nothing can answer.
		noRequest: sr.outbound != "" && (receipt.Reply == nil || receipt.Reply.Number == 0)}
	if via != resolvedPeer {
		return u
	}
	got := receipt.Message
	if got != nil && got.Session != "" && len(got.Session) <= maxSessionIDBytes && len(got.Name) <= maxSessionIDBytes {
		u.session, u.name = got.Session, got.Name
	}
	if u.outcome != fleet.SentHeld {
		return u
	}
	switch {
	case got == nil:
		u.noUpdate = "that machine does not report how a held message ends: it runs a version that does not"
	case !got.OutcomeFollows:
		u.noUpdate = "that machine cannot send back to this one, so it cannot report how the held message ends"
	case !peerMayReply(cfg, machine):
		u.noUpdate = fmt.Sprintf("this machine does not let %q send to it, so no report of how the held message ends can arrive", machine)
	}
	return u
}

// replyAccepted records a reply that was accepted (muster #638). On the replying
// machine a held one counts: the replier was told not to send again. On the
// machine of the sending session only text handed to it counts; a held reply is
// marked when its hold is released (finishHold).
func (svc *Service) replyAccepted(r *http.Request, machine fleet.MachineId, request string, outcome fleet.Outcome,
	via runtimeResolution, auditID string) {
	if request == "" || !outcome.Accepted() {
		return
	}
	if p := principalOrZero(r); p.isSession() {
		svc.requests.answeredInbound(p.session.Handle, machine, request)
		// The reply is the answer: nothing more is said about this request
		// (muster #718).
		svc.stops.end(stopKey{machine, request}, stopReplied)
	}
	if via != resolvedPeer && outcome != fleet.OutcomeDeferred {
		if rec, ok := svc.inputAudit.record(auditID); ok {
			svc.sent.answered(request, svc.answerOf(rec))
		}
		svc.requests.answeredOutbound(request)
	}
}

// labelledSender makes a non-human sender's label real (#184). The terminal
// path puts the label on the message as its first line, and it is what lets a
// receiver tell an agent's text from a person's. A caller that names itself keeps exactly what it said;
// a caller that names nothing gets the one fact this service actually holds —
// the authenticated principal's name — instead of arriving as an anonymous
// message that reads like a human typed it.
//
// `from` is the value stampSender already produced, so Machine is settled. Only
// a missing self-description is filled: when the caller gave neither an agent
// nor a session, Agent becomes the principal (on a trusted relay, the principal
// the request is made on behalf of). With no principal table the request has no
// authenticated identity at all, and the label is the machine alone; if even
// that is empty the agent reads "unidentified" rather than sending nothing.
// Beyond that, only a part that would stop the line from printing is changed
// (driver.Labelable).
//
// The result is a pure function of the request, so a resumeIfStranded retry
// carrying the same body is labelled identically and still matches the record
// it is resuming.
func (svc *Service) labelledSender(r *http.Request, from *fleet.MessageFrom) *fleet.MessageFrom {
	out := fleet.MessageFrom{}
	if from != nil {
		out = *from
	}
	behalf := r.Header.Get(onBehalfOfHeader)
	relayed := behalf != "" && svc.relayTrusted(r)
	if from == nil && !relayed {
		// stampSender is nil-in, nil-out, so a request that named nobody was
		// never stamped. A direct request entered HERE; a relayed one entered
		// somewhere this service was not told, and naming the owning machine as
		// its origin would be a guess.
		out.Machine = svc.Self()
	}
	if strings.TrimSpace(out.Agent) == "" && strings.TrimSpace(out.Session) == "" {
		if relayed {
			out.Agent = behalf
		} else if p, ok := principalOf(r); ok {
			out.Agent = p.Name
		}
	}
	// muster #787: any part of from can be what stops the line, the session
	// included, so the whole sender is made printable and not the agent alone.
	out = driver.Labelable(out)
	return &out
}

// stampSender applies muster #158's one rule about a sender's machine:
// the service stamps it, the caller never supplies it.
//
// The machine is where the request ENTERED the fleet. For a direct request
// that is this machine. For a relayed one it is the machine that relayed it,
// which forwarded its own stamp in from.machine — accepted here only because
// the request arrives as a relay (it carries the on-behalf-of assertion) and
// only when it names one of this machine's configured peers. That is the same
// bound the on-behalf-of assertion itself has: trusted exactly as far as the
// relay is. Anything else, and the machine is omitted rather than guessed —
// including a peer whose configured name here differs from its own name for
// itself, which FLEET_PEERS permits.
//
// Nil in, nil out: no `from` means unlabelled, exactly as before #158.
//
// muster #637 adds one exception to "the caller's own statement": a session
// acting with its own credential cannot misstate WHICH session it is, so
// from.Session is overwritten with the authenticated id (and `from` is created
// if the caller sent none). Agent and RelayOfHuman stay the caller's own
// statement — only the identity it authenticated as is stamped over it.
func (svc *Service) stampSender(r *http.Request, from *fleet.MessageFrom) *fleet.MessageFrom {
	p, _ := principalOf(r)
	if from == nil && !p.isSession() {
		return nil
	}
	var out fleet.MessageFrom
	if from != nil {
		out = *from
	}
	if p.isSession() {
		_, id := p.sessionRuntimeAndID()
		out.Session = id
	}
	out.Machine = ""
	// #180 M8: an on-behalf-of header from a caller this service does not
	// trust to relay is ignored — the request is treated as direct, and
	// stamped with this machine, rather than letting any caller blank its
	// own label's machine by claiming to be a relay.
	if r.Header.Get(onBehalfOfHeader) == "" || !svc.relayTrusted(r) {
		out.Machine = svc.Self()
	} else if claimed := from.Machine; claimed != "" && claimed != svc.Self() {
		if _, isPeer := svc.peerDrivers()[claimed]; isPeer {
			out.Machine = claimed
		}
	}
	return &out
}

// handleRespond answers a prompt a session is blocked on (§3).
//
// A refusal is a 200 carrying an outcome, exactly as for input (api-http.md
// §3.3): "this session is not at a prompt" is a fact about the session, not a
// fault in the request, and mapping it to 4xx would train callers to retry it.
func handleRespond(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))
		req := requestFrom(r)
		a, ok := svc.address(w, r, actsOnOldName)
		if !ok {
			return
		}
		defer a.Release()
		d := a.Target.Driver
		id := a.Target.Ref.ID
		var body fleet.Response
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "malformed body: " + err.Error()})
			return
		}
		// Before any driver sees it, local or peer: a contradictory body is
		// the caller's fault, and an empty choices set would be marshalled
		// away on the way to a peer and arrive there as "accept the
		// highlighted option" (see fleet.Response.Validate).
		if err := body.Validate(); err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error()})
			return
		}
		// muster#206: a free-text answer is typed into a field of the same
		// runtime input reads, so it is bounded by the same limit and for the
		// same reason (#114) — at this boundary, for a local and a relayed
		// request alike, before a driver is asked to type it.
		if body.Text != nil {
			if ferr := rejectOverLength("text", *body.Text, machine, svc.MaxInputBytes()); ferr != nil {
				writeError(w, ferr)
				return
			}
		}
		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
		ctx, cancel := context.WithTimeout(a.Ctx, deadline)
		defer cancel()

		receipt, err := d.Respond(ctx, req, fleet.SessionRef{Machine: machine, ID: id}, body)
		if err != nil {
			writeDriverError(w, machine, deadline, err)
			return
		}
		// #551: a respond that typed nothing is a refusal answered 200 (§3.3);
		// record the receipt's outcome rather than the status's, and its reason
		// (#416). Past a refusal the reason can name the option that was pressed
		// in the prompt's own words, which is the session's text, so only the
		// outcome goes to the log.
		logged := receipt
		if logged.Outcome != fleet.OutcomeRefused {
			logged.Reason = ""
		}
		noteAuditReceipt(w, logged)
		writeJSON(w, http.StatusOK, receipt)
	}
}

func handleInterrupt(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))
		req := requestFrom(r)

		a, ok := svc.address(w, r, refusesOldName)
		if !ok {
			return
		}
		defer a.Release()
		d := a.Target.Driver
		id := a.Target.Ref.ID

		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
		ctx, cancel := context.WithTimeout(a.Ctx, deadline)
		defer cancel()

		ack, err := d.Interrupt(ctx, req, fleet.SessionRef{Machine: machine, ID: id})
		if err != nil {
			writeDriverError(w, machine, deadline, err)
			return
		}
		writeJSON(w, http.StatusAccepted, ack)
	}
}

// closeReasonOf reads a close's `reason` query parameter (muster #993): a
// label, not content, so one that is not one bounded line is refused rather
// than cut. An empty one is none.
func closeReasonOf(r *http.Request) (string, *fleet.Error) {
	invalid := func(msg string) *fleet.Error { return &fleet.Error{Kind: fleet.ErrorInvalid, Message: msg} }
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", invalid("malformed query: " + err.Error())
	}
	values := q["reason"]
	switch {
	case len(values) == 0:
		return "", nil
	case len(values) > 1:
		return "", invalid("reason may be given once")
	case values[0] == "":
		return "", nil
	case !validCloseReason(values[0]):
		return "", invalid(fmt.Sprintf("reason must be one line of at most %d bytes, without control characters", fleet.MaxCloseReasonBytes))
	}
	return values[0], nil
}

func handleClose(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))
		req := requestFrom(r)
		// muster #993: a bad reason refuses the close before anything is asked.
		reason, ferr := closeReasonOf(r)
		if ferr != nil {
			ferr.Machine = machine
			writeError(w, ferr)
			return
		}
		noteCloseReason(w, reason)

		a, ok := svc.address(w, r, refusesOldName)
		if !ok {
			return
		}
		defer a.Release()
		d, resolvedRuntime, via := a.Target.Driver, a.Target.Runtime, a.Target.Via
		id := a.Target.Ref.ID

		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
		ctx, cancel := context.WithTimeout(a.Ctx, deadline)
		defer cancel()

		// muster #993: who is asking. A close served here records it; one for a
		// peer carries what was verified, for the owner to judge.
		caller := svc.callerOf(r)
		var intent *closeIntent
		if via == resolvedPeer {
			req.CloseReason = reason
			req.ActingSession = caller.parent
			req.Sender = &fleet.Opener{Kind: caller.sender.Kind, ID: caller.sender.Name, Machine: caller.sender.Machine}
		} else {
			intent = svc.history.beginClose(resolvedRuntime, id, closedForOf(caller.openedBy, reason))
			defer svc.history.endClose(resolvedRuntime, id, intent)
		}

		// Read the time BEFORE the driver's Close (muster #637): if a create
		// grabs the same name the instant Close returns, End must not take the
		// new session's credential. The earlier time spares it.
		closedAt := svc.history.now()
		// muster #749: what waits for this session is taken back while the driver
		// still knows what it had taken.
		var waiting *closingWaiting
		if via != resolvedPeer {
			waiting = svc.closeWaiting(ctx, d, id)
			// muster #718: likewise what its turns say to those who wait on it.
			svc.readBeforeClose(ctx, d, resolvedRuntime, id)
		}
		ack, err := d.Close(ctx, req, fleet.SessionRef{Machine: machine, ID: id})
		if waiting != nil {
			if err != nil {
				waiting.abort()
			} else {
				defer waiting.ended()
			}
		}
		if err != nil {
			writeDriverError(w, machine, deadline, err)
			return
		}
		if via != resolvedPeer {
			svc.afterLocalClose(d, resolvedRuntime, id, closedAt, intent)
		}
		writeJSON(w, http.StatusAccepted, ack)
	}
}

// afterLocalClose is what this service keeps up after a driver accepted the
// close of one of its own sessions: the labels, the final usage figure, the
// history record, the held sends and the session's credential. The API's close
// and the closer (muster #694) both end here.
//
// at is the time read BEFORE the driver's Close (muster #637): a close that
// accepted and then a create of the same name would otherwise let the close's
// End take the new session's credential. Passing the earlier time spares any
// record that claimed the name after it.
func (s *Service) afterLocalClose(d driver.Driver, runtime fleet.RuntimeId, id string, at time.Time, by *closeIntent) {
	s.labels.remove(runtime, id, at)
	s.speakers.end(runtime, id, at) // muster #605
	// muster #750: a session's count ends with it, but what a paced relaunch
	// will bring back keeps it: spare moves it to the id key for the new
	// credential to adopt. Both read the handle BEFORE End, and the end reads
	// the time the close was accepted so a session that claimed the name after
	// it keeps its own count.
	if s.turnLimit != nil {
		if s.relaunch.markedID(id) {
			s.turnLimit.spare(runtime, id)
		} else {
			s.endTurnLimitAt(runtime, id, at)
		}
	}
	if s.sessionCreds != nil {
		s.sessionCreds.End(runtime, id, at)
	}
	// muster #485: the figure the driver kept as it removed the session, taken
	// before the record is written. Everything drained is stashed, not only
	// this id's: another session the runtime removed a moment ago has its
	// figure waiting too, and its tombstone is written by a later listing.
	if fr, ok := d.(driver.FinalUsageReporter); ok {
		s.history.stashFinal(runtime, fr.DrainFinalUsage())
	}
	// muster #775: the record the runtime wrote outlives the session, so an
	// answer not yet read still reaches the closed record.
	s.settleSwitches(context.Background(), runtime, d, id, nil)
	s.history.recordClose(runtime, id, at, by)
	s.endSessionHolds(id)
	// muster #718: whoever waits on this session is told now.
	s.readStopsNow(runtime)
}

// closeLocalSession closes one of this machine's own sessions on behalf of the
// service itself (the closer, muster #694), through the same driver call and the
// same bookkeeping as the API's close.
func (s *Service) closeLocalSession(ctx context.Context, req fleet.Request, id string, runtimeHint fleet.RuntimeId, by fleet.ClosedFor) error {
	return s.closeLocal(ctx, req, id, runtimeHint, by, false, (*closingWaiting).ended, (*closingWaiting).abort)
}

// closeForRelaunch closes a session a paced relaunch is about to start again
// (muster #714): what waits for its next turn is kept for the run that replaces
// it (muster #749), also when the close reports an error, since the row then
// settles whether the session is still there.
func (s *Service) closeForRelaunch(ctx context.Context, req fleet.Request, id string, runtimeHint fleet.RuntimeId, by fleet.ClosedFor) error {
	return s.closeLocal(ctx, req, id, runtimeHint, by, true, (*closingWaiting).carried, (*closingWaiting).carried)
}

func (s *Service) closeLocal(ctx context.Context, req fleet.Request, id string, runtimeHint fleet.RuntimeId,
	by fleet.ClosedFor, relaunch bool, closed, refused func(*closingWaiting)) error {
	d, runtime, via, rerr := s.resolveSessionDriver(ctx, req, s.self, id, runtimeHint, 0)
	if rerr != nil {
		return rerr
	}
	if via == resolvedPeer {
		return errors.New("not a local session")
	}
	cctx, cancel := context.WithTimeout(ctx, effectiveDeadline(d.Capabilities().DeadlineMs, 0))
	defer cancel()
	// Read the time before the driver acts, the same rule afterLocalClose's own
	// doc records (muster #637).
	closedAt := s.history.now()
	waiting := s.closeWaiting(cctx, d, id)
	s.readBeforeClose(cctx, d, runtime, id)
	if relaunch {
		s.carryStops(runtime, id)
	}
	intent := s.history.beginClose(runtime, id, by)
	defer s.history.endClose(runtime, id, intent)
	if _, err := d.Close(cctx, req, fleet.SessionRef{Machine: s.self, ID: id}); err != nil {
		refused(waiting)
		return err
	}
	s.afterLocalClose(d, runtime, id, closedAt, intent)
	closed(waiting)
	return nil
}

func handleDiscard(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))
		req := requestFrom(r)
		a, ok := svc.address(w, r, refusesOldName)
		if !ok {
			return
		}
		defer a.Release()
		d := a.Target.Driver
		id := a.Target.Ref.ID
		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
		ctx, cancel := context.WithTimeout(a.Ctx, deadline)
		defer cancel()

		// muster#136: force is the escape hatch past a proven-futile
		// ordinary pass. It is its own query parameter, deliberately not
		// folded into expect — expect keeps meaning exactly what it always
		// has (the digest the caller last saw), and force is a SEPARATE
		// opt-in a caller adds on top, never inferred from the presence or
		// shape of expect.
		opts := driver.DiscardOptions{Force: r.URL.Query().Get("force") == "true"}
		ack, err := d.Discard(ctx, req, fleet.SessionRef{Machine: machine, ID: id},
			r.URL.Query().Get("expect"), opts)
		if err != nil {
			writeDriverError(w, machine, deadline, err)
			return
		}
		writeJSON(w, http.StatusAccepted, ack)
	}
}

func handleRename(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))

		var body renameBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "malformed JSON body", Machine: machine})
			return
		}
		// Trimmed ONCE, here, and used everywhere below (muster #222 review
		// fix): before this, publishRename/labels.rekey/history.renamed read the
		// UNTRIMMED body.Name while tmux's own Rename renamed to the trimmed one
		// (tmux.go strips it independently), so a name with incidental leading or
		// trailing whitespace announced and labelled a DIFFERENT string than the
		// one the multiplexer actually carried.
		name := strings.TrimSpace(body.Name)
		if name == "" {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "rename needs a non-empty name", Machine: machine})
			return
		}

		req := requestFrom(r)
		a, ok := svc.address(w, r, refusesOldName)
		if !ok {
			return
		}
		defer a.Release()
		d, resolvedRuntime, via := a.Target.Driver, a.Target.Runtime, a.Target.Via
		id := a.Target.Ref.ID

		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
		ctx, cancel := context.WithTimeout(a.Ctx, deadline)
		defer cancel()

		releaseName := func() {}
		if via != resolvedPeer {
			// muster #872: a fixed id stays; only the name the service holds
			// changes. A peer decides this for its own sessions.
			if fixedIDs(d) {
				svc.renameFixed(ctx, w, req, a, name, deadline)
				return
			}
			// The rename below moves the id, and its runtime cannot see a name
			// the service holds for another runtime's session, or one that is
			// being created (muster #926).
			if name != id {
				release, ok := svc.claimMovingName(ctx, req, resolvedRuntime, id, name)
				if !ok {
					writeError(w, nameInUse(machine, name))
					return
				}
				releaseName = release
				defer releaseName()
			}
		}

		// Read the time BEFORE the driver's Rename (muster #637, revision 2):
		// a create that takes the OLD name between the driver renaming and this
		// bookkeeping must not be moved along by the service's Rename, so the
		// store only moves records that claimed the name no later than this.
		renameAt := svc.history.now()
		// muster #638: until the holds have moved, "no session under the old
		// id" says nothing about a held send.
		renamed := func() {}
		if via != resolvedPeer {
			held, waiting := svc.holds.beginRename(id), svc.waiting.beginRename(id)
			renamed = func() { held(); waiting() }
		}
		defer renamed()
		// muster #873: read before the rename, which is what moves it.
		previous := ""
		if namer, ok := d.(driver.HandleNamer); ok && via != resolvedPeer {
			previous, _ = namer.HandleName(id)
		}
		ack, err := d.Rename(ctx, req, fleet.SessionRef{Machine: machine, ID: id}, name)
		if err != nil {
			writeDriverError(w, machine, deadline, err)
			return
		}
		// muster #873: an ack carrying an id from a local driver is a session
		// with a fixed id whose handle moved. Nothing kept by the id moves.
		if via != resolvedPeer && ack.ID != "" {
			startedAt := req.Expect.StartedAt
			if r, ok := svc.history.seenRecipe(resolvedRuntime, id); ok {
				startedAt = cmp.Or(startedAt, r.StartedAt)
				previous = cmp.Or(previous, r.Name)
			}
			if previous != name {
				svc.history.handleRenamed(resolvedRuntime, id, previous, name, startedAt)
			}
			releaseName()
			if previous != name {
				svc.publishFixedRename(machine, id, name, previous, startedAt)
			}
			renamed()
			ack.Title = syncTitle(ctx, d, req, fleet.SessionRef{Machine: machine, ID: id, Name: name})
			writeJSON(w, http.StatusAccepted, ack)
			return
		}

		// The name the session left is recorded BEFORE the announcement below
		// (muster #871): a subscriber that reacts to the rename at once must
		// find the old name already resolving. This is a local write — via ==
		// resolvedPeer means the peer's own service already ran it against its
		// store, by a runtime id this machine never resolved.
		if via != resolvedPeer {
			if !svc.history.renamed(resolvedRuntime, id, name, renameAt) {
				svc.history.renamedUnseen(resolvedRuntime, id, name, req.Expect.StartedAt)
			}
		}
		// The record holds the name now.
		releaseName()

		// Announce it. A subscriber filtering by id would otherwise see the old
		// id go quiet and a stranger appear — indistinguishable from a session
		// dying and another being created, which is exactly the wrong reading.
		//
		// This is the accept-time half only (RenameAccepted). muster #103:
		// a rename that reverts still needs a later, honest word on the stream
		// about it, which publishRename's own corroboration watch supplies —
		// see rename_corroboration.go.
		//
		// Deliberately BEFORE the title-sync step below (muster #222): the
		// id-change announcement must stay exactly as timely as it was before
		// that step existed — nothing about bringing the runtime's title along
		// is allowed to delay a subscriber learning the id itself already moved.
		// muster #872: an ack carrying an id is a peer saying the id did not
		// move. Its own session.renamed arrives on its event stream, so nothing
		// is announced here: from/to would report a move that did not happen.
		if ack.ID == "" {
			svc.publishRename(machine, id, name, req.Expect.StartedAt)
		}
		// Labels follow the session to its new id (muster #153), and the
		// title half is synced on the runtime, on a LOCAL driver only — via ==
		// resolvedPeer means d is a remote driver, and the peer machine's own
		// service already ran both of these against its own state; running them
		// again here would rekey by a runtime id this machine never resolved,
		// and ack.Title is already exactly what the peer answered (see
		// remote.Driver.Rename). A rename that later reverts is caught by the
		// label store's retain either way.
		if via != resolvedPeer {
			svc.labels.rekey(resolvedRuntime, id, name)
			if svc.sessionCreds != nil {
				svc.sessionCreds.Rename(resolvedRuntime, id, name, renameAt)
			}
			// muster #638: a held send follows its session to the new id.
			svc.holds.rekey(resolvedRuntime, id, name)
			svc.waiting.rekey(resolvedRuntime, id, name)
			svc.turnLimit.rekey(resolvedRuntime, id, name)
			svc.speakers.rekey(resolvedRuntime, id, name) // muster #605
			renamed()
			ack.Title = syncTitle(ctx, d, req, fleet.SessionRef{Machine: machine, ID: name})
		}
		writeJSON(w, http.StatusAccepted, ack)
	}
}

// handleLabels changes a session's labels after it exists (POST …/labels,
// muster #153): merge semantics, and a null value deletes its key.
//
// It corroborates against startedAt the way rename does, for the same
// reason: labelling the wrong session succeeds silently and binds a stranger
// to somebody's work. With ?startedAt= a disagreement — or a live session
// whose startedAt nobody knows — is a 409. Without it the write gets the
// weaker id-only guarantee.
//
// The answer is the whole session, labels included, so a caller never has to
// read back what it just wrote.
func handleLabels(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))

		var body labelsBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "malformed JSON body", Machine: machine})
			return
		}
		if body.Labels == nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid,
				Message: `labels needs a "labels" object; a null value deletes that key`, Machine: machine})
			return
		}
		for k := range body.Labels {
			if err := fleet.ValidateLabelKey(k); err != nil {
				writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error() + " (#153)", Machine: machine})
				return
			}
		}

		req := requestFrom(r)
		a, ok := svc.address(w, r, actsOnOldName)
		if !ok {
			return
		}
		defer a.Release()
		d, resolvedRuntime, via := a.Target.Driver, a.Target.Runtime, a.Target.Via
		id := a.Target.Ref.ID

		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
		ctx, cancel := context.WithTimeout(a.Ctx, deadline)
		defer cancel()
		ref := fleet.SessionRef{Machine: machine, ID: id}

		if via == resolvedPeer {
			relayer, ok := d.(driver.LabelRelayer)
			if !ok {
				writeDriverError(w, machine, deadline, driver.ErrUnsupported)
				return
			}
			sess, err := relayer.Labels(ctx, req, ref, body.Labels)
			if err != nil {
				writeDriverError(w, machine, deadline, err)
				return
			}
			writeJSON(w, http.StatusOK, sess)
			return
		}

		// muster #611: read before the evidence below. A close that completes
		// after that evidence was read is newer than it, and stands.
		began := svc.history.now()
		// The live session, read the way handleGetSession reads it: from a
		// listing, because that is where startedAt is.
		var live *fleet.Session
		if col, err := d.List(ctx, req, driver.ListFilter{}); err == nil {
			for _, s := range col.Items() {
				if s.ID == id {
					s := s
					live = &s
					break
				}
			}
		}
		if live == nil {
			state, err := d.State(ctx, req, ref)
			if err != nil {
				writeDriverError(w, machine, deadline, err)
				return
			}
			live = &fleet.Session{SessionRef: ref, State: state}
		}
		if want := req.Expect.StartedAt; want != nil && !startedAtMatches(want, live.StartedAt) {
			msg := "startedAt disagrees with the live session: it has been replaced since you looked (§5.4)"
			if live.StartedAt == nil {
				msg = "startedAt was supplied and this session's start time is unknown, so the write cannot be corroborated (§5.4)"
			}
			writeError(w, &fleet.Error{Kind: fleet.ErrorConflict, Message: msg, Machine: machine})
			return
		}

		// muster #611: the write answers before any listing may have shown that
		// a session recorded as ended is alive, so it restores it first: the
		// patch then applies to the labels the session really has.
		svc.restoreLabels(svc.history.resume(resolvedRuntime, id, live.StartedAt, began))

		merged, err := svc.labels.merge(resolvedRuntime, id, live.StartedAt, body.Labels)
		if err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error() + " (#153)", Machine: machine})
			return
		}
		live.Labels = merged
		if live.Runtime == "" {
			live.Runtime = resolvedRuntime
		}
		if live.Machine == "" {
			live.Machine = machine
		}
		// Keep the closed-session record's copy of these labels current
		// (muster #613), so a session that ends later still reads with the
		// labels it was last written with.
		svc.history.relabel(resolvedRuntime, *live, began)
		svc.settleSwitches(ctx, resolvedRuntime, d, id, []fleet.Session{*live}) // muster #775
		svc.history.describe(resolvedRuntime, live)
		svc.stampMessageLimit(resolvedRuntime, id, &live.State)
		svc.publishLabels(machine, *live)
		writeJSON(w, http.StatusOK, *live)
	}
}

// handleRemoteControl turns a running session's remote control on or off
// (api-http.md §3.3, muster #269).
//
// It returns 202, intent only, like interrupt: the confirmation is the session's
// controlChannel changing, delivered on the event stream. The body is
// {"enabled": true|false}; a body without it is invalid, because a default here
// would be a default for "publish this session off the machine".
//
// # Declared, not assumed
//
// A driver answers this only when it declares DriverCapabilities.RemoteControl.
// A driver without the optional interface is `unsupported`, and so is
// enabled:false against a driver that declared it can turn remote control on
// but not off — refused rather than emulated (§5.6).
//
// # Relay
//
// mutating() has already required the `relay` grant for a peer target, and the
// peer applies its own `remote-control` grant to this service's credential. A
// peer built before the route answers with its router's bare 404; the remote
// driver reports that as unsupported, never as a missing session.
func handleRemoteControl(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))

		var body remoteControlBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "malformed JSON body", Machine: machine})
			return
		}
		if body.Enabled == nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid,
				Message: `remote-control needs {"enabled": true|false}`, Machine: machine})
			return
		}

		req := requestFrom(r)
		a, ok := svc.address(w, r, actsOnOldName)
		if !ok {
			return
		}
		defer a.Release()
		d, via := a.Target.Driver, a.Target.Via
		id := a.Target.Ref.ID

		setter, ok := d.(driver.RemoteControlSetter)
		if !ok {
			writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported,
				Message: "this runtime cannot turn remote control on or off on a running session", Machine: machine})
			return
		}
		// A local driver's declaration is known here; a peer's is checked by the
		// peer itself (the call is relayed), so only refuse on what is certain.
		if rc := d.Capabilities().RemoteControl; via != resolvedPeer && !*body.Enabled && (rc == nil || !rc.Off) {
			writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported,
				Message: "this runtime can turn remote control on but declares no way to turn it off (capabilities.remoteControl.off is false)", Machine: machine})
			return
		}

		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
		ctx, cancel := context.WithTimeout(a.Ctx, deadline)
		defer cancel()

		ack, err := setter.SetRemoteControl(ctx, req, fleet.SessionRef{Machine: machine, ID: id}, *body.Enabled)
		if err != nil {
			writeDriverError(w, machine, deadline, err)
			return
		}
		writeJSON(w, http.StatusAccepted, ack)
	}
}

// sleepBody is the body of POST …/sleep (muster #1026). The key is required: a
// default here would be a default for "publish this session's engine off", the
// same reason remote-control has none.
type sleepBody struct {
	SleepAfter fleet.SleepAfter `json:"sleepAfter"`
}

// handleSleep changes how long a running session's engine may stay idle before
// it is stopped (POST /v1/machines/{machine}/sessions/{id}/sleep, muster #1026;
// docs/adr/engine-sleep.md, decision 1).
//
// It answers 202, intent only, like interrupt: the confirmation is the session's
// engine state changing, delivered on the event stream. The body is
// {"sleepAfter": "never" | <duration>}.
//
// # Declared, not assumed
//
// A local driver answers this only when it implements driver.Sleeper and declares
// DriverCapabilities.Sleep. A runtime that cannot sleep is `501` for EVERY value,
// `never` included: nothing was changed and the caller is told. The value is then
// held to the operator's bounds (`400 sleep-out-of-bounds`, the message naming
// both). A peer's session is forwarded, and the peer judges with its own config.
func handleSleep(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))

		var body sleepBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "malformed JSON body", Machine: machine})
			return
		}
		if body.SleepAfter == "" {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid,
				Message: `sleep needs {"sleepAfter": "never"} or {"sleepAfter": "<duration like \"5m\">"} (#1026)`, Machine: machine})
			return
		}
		if err := body.SleepAfter.Validate(); err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: err.Error() + " (#1026)", Machine: machine})
			return
		}

		req := requestFrom(r)
		a, ok := svc.address(w, r, actsOnOldName)
		if !ok {
			return
		}
		defer a.Release()
		d, resolvedRuntime, via := a.Target.Driver, a.Target.Runtime, a.Target.Via
		id := a.Target.Ref.ID

		sleeper, ok := d.(driver.Sleeper)
		if !ok {
			writeError(w, sleepUnsupported(machine, resolvedRuntime))
			return
		}
		// A local driver's declaration is known here; a peer's is checked by the
		// peer itself (the call is relayed), so only refuse on what is certain.
		if via != resolvedPeer {
			caps := d.Capabilities()
			if caps.Sleep == nil || !*caps.Sleep {
				writeError(w, sleepUnsupported(machine, resolvedRuntime))
				return
			}
			if ferr := svc.judgeSleepValue(machine, body.SleepAfter); ferr != nil {
				writeError(w, ferr)
				return
			}
		}

		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
		ctx, cancel := context.WithTimeout(a.Ctx, deadline)
		defer cancel()

		ack, err := sleeper.SetSleep(ctx, req, fleet.SessionRef{Machine: machine, ID: id}, body.SleepAfter)
		if err != nil {
			writeDriverError(w, machine, deadline, err)
			return
		}
		writeJSON(w, http.StatusAccepted, ack)
	}
}

// switchKind names which setting a switch verb changes (muster #526).
type switchKind string

const (
	switchModel  switchKind = "model"
	switchEffort switchKind = "effort"
)

// handleSwitch switches a running session's model or effort level (POST …/model,
// POST …/effort, api-http.md §3.3, muster #526).
//
// The body is {"model": "<value>"} or {"effort": "<value>"}. Every refusal that
// can be made BEFORE anything reaches the session is made first and answers an
// error: a missing value, one that is not a plain token, or one outside the
// runtime's advertised set is 400 with ReasonSwitchValueNotOffered, and a
// runtime or peer with no such verb is 501 with ReasonSwitchUnsupported. Once the
// driver has been asked, the answer is the usual 200 DeliveryReceipt whose
// outcome says what happened.
//
// The check order matters: the value is validated against the closed token rule
// before the driver is even resolved, because the value becomes part of a slash
// command typed into the session, and a caller holding only this grant must not
// be able to make that text say anything else.
//
// # Relay
//
// mutating() has required `relay` for a peer target; the peer applies its own
// grant and its own allow-list, so a local allow-list check is made only for a
// driver this machine owns.
func handleSwitch(svc *Service, kind switchKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))

		var raw map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "malformed JSON body", Machine: machine})
			return
		}
		var value string
		if v, ok := raw[string(kind)]; ok {
			if err := json.Unmarshal(v, &value); err != nil {
				value = ""
			}
		}
		// A value that is typed into a session is a plain token (muster #526). One
		// that is not is judged again once the session's driver is known: a
		// runtime that takes it as data may list such a value (muster #936).
		plain := fleet.ValidSwitchValue(value)
		notAValue := func() {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Reason: fleet.ReasonSwitchValueNotOffered, Machine: machine,
				Message: fmt.Sprintf(`%s needs {"%s": "<one of capabilities.switch.%s.values>"}; the value must be a plain token`, kind, kind, kind)})
		}
		if !plain && !fleet.ValidListedSwitchValue(value) {
			notAValue()
			return
		}

		req := requestFrom(r)
		a, ok := svc.address(w, r, actsOnOldName)
		if !ok {
			return
		}
		defer a.Release()
		d, resolvedRuntime, via := a.Target.Driver, a.Target.Runtime, a.Target.Via
		id := a.Target.Ref.ID

		// A peer's session is the peer's to judge: it applies the same rule with
		// its own driver.
		if !plain && via != resolvedPeer {
			if _, byData := d.(driver.DataSwitcher); !byData {
				notAValue()
				return
			}
		}

		unsupported := func(msg string) {
			writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported, Reason: fleet.ReasonSwitchUnsupported, Machine: machine, Message: msg})
		}
		sw, ok := d.(driver.Switcher)
		if !ok {
			unsupported("this runtime cannot switch a running session's " + string(kind))
			return
		}
		if via != resolvedPeer {
			var offered *fleet.SwitchValues
			if sup := d.Capabilities().Switch; sup != nil {
				if kind == switchModel {
					offered = sup.Model
				} else {
					offered = sup.Effort
				}
			}
			if offered == nil {
				unsupported("this runtime declares no way to switch a running session's " + string(kind) + " (capabilities.switch." + string(kind) + " is absent)")
				return
			}
			if !offered.Offers(value) {
				writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Reason: fleet.ReasonSwitchValueNotOffered, Machine: machine,
					Message: fmt.Sprintf("%q is not one of capabilities.switch.%s.values", value, kind)})
				return
			}
		}

		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
		ctx, cancel := context.WithTimeout(r.Context(), deadline)
		defer cancel()

		ref := fleet.SessionRef{Machine: machine, ID: id}
		var (
			receipt fleet.DeliveryReceipt
			err     error
		)
		// muster #775: an earlier switch is read before a new one can replace it.
		if via != resolvedPeer {
			svc.settleSwitches(ctx, resolvedRuntime, d, id, nil)
		}
		began := svc.history.now()
		if kind == switchModel {
			receipt, err = sw.SwitchModel(ctx, req, ref, value)
		} else {
			receipt, err = sw.SwitchEffort(ctx, req, ref, value)
		}
		// muster #611: a confirmed value is kept with the session's record, by
		// the machine that holds the session; one typed and not yet answered is
		// kept there too, a failed call's included (muster #775).
		if via != resolvedPeer {
			switch typed := receipt.TypedSwitch; {
			case err == nil && receipt.SwitchedRun != nil:
				var typedAt time.Time
				if typed != nil {
					typedAt = typed.TypedAt
				}
				svc.restoreLabels(svc.history.switchedAt(resolvedRuntime, id, receipt.SwitchedRun, kind, value, typedAt, began))
				// muster #936: the model taken has not the effort level the run
				// was switched to, so none is reported any more.
				if kind == switchModel && receipt.EffortDropped {
					svc.restoreLabels(svc.history.switchedAt(resolvedRuntime, id, receipt.SwitchedRun, switchEffort, "", typedAt, began))
				}
			case typed != nil:
				svc.restoreLabels(svc.history.awaitSwitch(resolvedRuntime, id, *typed, began))
			}
		}
		if err != nil {
			writeDriverError(w, machine, deadline, err)
			return
		}
		noteAuditReceipt(w, receipt)
		writeJSON(w, http.StatusOK, receipt)
	}
}

// handleKeys delivers one raw key event to a session's screen (api-http.md
// §3.3).
//
// # Why this is not a flag on respond
//
// `respond` refuses whenever the driver sees no prompt, and that refusal is the
// whole of its safety: a keypress delivered to a session that is not asking
// anything is consumed invisibly by whatever it is doing. The screens this
// endpoint exists for are exactly the ones the classifier does not recognise,
// so folding it into `respond` would mean relaxing that check for precisely the
// case it was written to exclude. A separate route pays for its own safety —
// `expect`, and the driver's refusals — instead of spending `respond`'s.
//
// A refusal is a 200 carrying an outcome, as for input and respond. A stale or
// missing `expect` is a 409: the request is well formed and the caller's belief
// is out of date (§5.4), which is the same answer `discard` gives for the same
// reason.
func handleKeys(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))

		var body keysBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			// The decoder rejects an unknown key name itself (fleet.KeyName's
			// UnmarshalJSON), which is why this message names the vocabulary:
			// a caller told only "malformed body" would go looking at its JSON.
			writeError(w, &fleet.Error{
				Kind: fleet.ErrorInvalid,
				Message: "malformed body: " + err.Error() + " (keys this API delivers: " +
					keyVocabulary() + ")",
				Machine: machine,
			})
			return
		}
		if !body.Key.Valid() {
			writeError(w, &fleet.Error{
				Kind:    fleet.ErrorInvalid,
				Message: "key is required; one of " + keyVocabulary(),
				Machine: machine,
			})
			return
		}

		req := requestFrom(r)
		a, ok := svc.address(w, r, refusesOldName)
		if !ok {
			return
		}
		defer a.Release()
		d := a.Target.Driver
		id := a.Target.Ref.ID
		sender, ok := d.(driver.KeySender)
		if !ok {
			// §5.6: a driver that cannot press a key says so, and nothing here
			// approximates one out of `input` — which would break input's own
			// guarantee that a message never becomes a keystroke.
			writeError(w, &fleet.Error{
				Kind:    fleet.ErrorUnsupported,
				Message: "this runtime cannot deliver a raw key event",
				Machine: machine,
			})
			return
		}

		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
		ctx, cancel := context.WithTimeout(r.Context(), deadline)
		defer cancel()

		receipt, err := sender.Keys(ctx, req, fleet.SessionRef{Machine: machine, ID: id},
			body.Key, r.URL.Query().Get("expect"))
		if err != nil {
			writeDriverError(w, machine, deadline, err)
			return
		}
		noteAuditReceipt(w, receipt)
		writeJSON(w, http.StatusOK, receipt)
	}
}

func keyVocabulary() string {
	names := fleet.KeyNames()
	out := make([]string, 0, len(names))
	for _, k := range names {
		out = append(out, string(k))
	}
	return strings.Join(out, ", ")
}

// handleEvents streams events as Server-Sent Events (api-http.md §4).
//
// # The framing question, resolved
//
// fleet.Event's doc comment recorded an open question: does Kind travel as the
// SSE "event:" line, as a JSON property inside "data:", or both? Both.
//
//   - "event:" so a browser EventSource can addEventListener by kind, which
//     is the entire reason SSE has the field;
//   - "kind" inside the payload so a client reading the stream as newline
//     framed JSON — every non-browser consumer — does not have to parse SSE
//     framing to learn what it received;
//   - "id:" carries the cursor, so a reconnecting EventSource sends
//     Last-Event-ID automatically and resumption works without the client
//     writing any resumption code.
//
// Duplicating kind is redundancy chosen deliberately: the alternative is a
// stream that is only usable from one kind of client, and the cost is a short
// string per event.
func handleEvents(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported,
				Message: "this server cannot stream"})
			return
		}

		q := r.URL.Query()
		filter := driver.SubscribeFilter{
			Sessions:  q["session"],
			CwdPrefix: q.Get("cwdPrefix"),
			Machine:   fleet.MachineId(q.Get("machine")),
		}
		fromCursor, _ := strconv.ParseInt(q.Get("cursor"), 10, 64)
		fromEpoch := q.Get("epoch")
		// A browser reconnecting supplies Last-Event-ID rather than a query
		// parameter; honour it so resumption needs no client code.
		if lastID := r.Header.Get("Last-Event-ID"); lastID != "" && fromCursor == 0 {
			fromCursor, _ = strconv.ParseInt(lastID, 10, 64)
			if fromEpoch == "" {
				fromEpoch = svc.Epoch()
			}
		}

		// §13.1: a proxied subscription asks for the peer's LOCAL view, and
		// a peer receiving it answers for itself without forwarding. The
		// default is fleet, matching plural reads (api-http.md §3.2).
		scope := ScopeFleet
		if q.Get("scope") == string(ScopeLocal) {
			scope = ScopeLocal
		}
		scope = scopeFor(r, scope) // a principal pinned to this machine is answered locally (#395)
		if !svc.KnownMachine(filter.Machine, scope) {
			writeError(w, unknownMachineFilter(filter.Machine))
			return
		}
		// Bound to the caller's credential: revoking it closes this stream (#347).
		ctx, release := svc.streamContext(r, scope)
		defer release()
		ch, backlog, needResync, cancel := svc.Events(ctx, scope, filter, fromCursor, fromEpoch)
		defer cancel()

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("Fleet-Clock", time.Now().Format(time.RFC3339Nano))
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		if needResync {
			// §7.3: announce the gap. A subscriber told this refetches
			// state; one silently resumed from an arbitrary point believes
			// it has a complete history and does not.
			reason := fleet.ResyncCursorExpired
			if fromEpoch != svc.Epoch() {
				reason = fleet.ResyncEpochChanged
			}
			writeSSE(w, flusher, fleet.Event{
				Epoch: svc.Epoch(), Machine: svc.Self(), Kind: fleet.EventControlResync,
				Payload: fleet.ControlResyncPayload{Reason: reason},
			})
		}
		for _, ev := range backlog {
			writeSSE(w, flusher, ev)
		}

		for {
			select {
			case <-ctx.Done():
				return
			case ev, open := <-ch:
				if !open {
					return
				}
				writeSSE(w, flusher, ev)
			}
		}
	}
}

// writeSSE encodes one event. Encoding failure ends the stream rather than
// emitting a partial frame: a truncated event is worse than a closed
// connection, because the client cannot tell it happened.
func writeSSE(w http.ResponseWriter, f http.Flusher, ev fleet.Event) {
	body, err := json.Marshal(envelopeOf(ev))
	if err != nil {
		return
	}
	if ev.Cursor > 0 {
		fmt.Fprintf(w, "id: %d\n", ev.Cursor)
	}
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Kind, body)
	f.Flush()
}

// eventEnvelope is fleet.Event's wire form, shared by BOTH transports: it is
// what an SSE frame's "data:" line carries and what an entry of the long
// poll's "events" array is.
//
// One shape, deliberately. The long poll is a transport for the event
// vocabulary, not a second event model, and the moment it grew an envelope of
// its own the two would begin answering the same question differently. It
// exists rather than marshalling fleet.Event directly so the JSON shape is
// stated in one place and cannot drift with the in-memory type.
type eventEnvelope struct {
	Cursor  int64           `json:"cursor"`
	Epoch   string          `json:"epoch"`
	Machine fleet.MachineId `json:"machine"`
	Kind    fleet.EventKind `json:"kind"`
	Payload any             `json:"payload,omitempty"`
	// Origin is the relayed event's coordinates in its originating
	// service's sequence. Omitting it here once cost a live test its
	// provenance while every unit test still passed — a separate wire type
	// keeps the stream's shape in one place, but only if it is kept in step
	// with what it encodes.
	Origin *fleet.EventOrigin `json:"origin,omitempty"`
}

func isConversationIdError(err error) bool {
	var ce *fleet.ConversationIdError
	return errors.As(err, &ce)
}

// createPermissionMode is the permission mode a create asks for once its posture
// is resolved (muster #597): the literal permissionMode when one is sent, else
// what the posture lowers to. Posture and permissionMode are refused together, so
// at most one of them speaks.
func createPermissionMode(body createSessionBody) string {
	if body.PermissionMode == "" && body.Posture != nil {
		return body.Posture.ResolvedPermissionMode()
	}
	return body.PermissionMode
}
