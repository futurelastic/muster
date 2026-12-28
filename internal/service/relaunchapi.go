package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The routes of the paced relaunch (muster #714). The run itself is relaunch.go.

// relaunchMaxIds bounds the id lists of a request, each of which becomes a row
// of the persisted run.
const relaunchMaxIds = 1000

// relaunchStartBody is fleet.RelaunchRequest as it is decoded: the knobs stay raw
// so that one with a bad value falls back to its default instead of refusing the
// whole request.
type relaunchStartBody struct {
	Sessions             []string                     `json:"sessions"`
	Exclude              []string                     `json:"exclude"`
	When                 fleet.RelaunchWhen           `json:"when"`
	AssumeOrdinaryLaunch bool                         `json:"assumeOrdinaryLaunch"`
	IgnoreOpenTasks      bool                         `json:"ignoreOpenTasks"`
	Env                  map[string]map[string]string `json:"env"`

	FirstBatch      json.RawMessage `json:"firstBatch"`
	BatchStep       json.RawMessage `json:"batchStep"`
	MaxBatch        json.RawMessage `json:"maxBatch"`
	GapSeconds      json.RawMessage `json:"gapSeconds"`
	MaxGapSeconds   json.RawMessage `json:"maxGapSeconds"`
	RetryLimit      json.RawMessage `json:"retryLimit"`
	RetryGapSeconds json.RawMessage `json:"retryGapSeconds"`
	StopAfter       json.RawMessage `json:"stopAfter"`
	ExpiresInHours  json.RawMessage `json:"expiresInHours"`
}

// knobs resolves the pacing values, with a warning for every one replaced.
func (b relaunchStartBody) knobs() (fleet.RelaunchKnobs, []string) {
	var warnings []string
	knob := func(name string, raw json.RawMessage, def, lo, hi int) int {
		if len(raw) == 0 || string(raw) == "null" {
			return def
		}
		var v int
		if err := json.Unmarshal(raw, &v); err != nil || v < lo || v > hi {
			warnings = append(warnings, fmt.Sprintf("%s must be a whole number from %d to %d; the default %d is used", name, lo, hi, def))
			return def
		}
		return v
	}
	k := fleet.RelaunchKnobs{
		FirstBatch:      knob("firstBatch", b.FirstBatch, 4, 1, 64),
		BatchStep:       knob("batchStep", b.BatchStep, 4, 0, 64),
		MaxBatch:        knob("maxBatch", b.MaxBatch, 8, 1, 64),
		GapSeconds:      knob("gapSeconds", b.GapSeconds, 25, 0, 3600),
		MaxGapSeconds:   knob("maxGapSeconds", b.MaxGapSeconds, 120, 0, 3600),
		RetryLimit:      knob("retryLimit", b.RetryLimit, 3, 0, 20),
		RetryGapSeconds: knob("retryGapSeconds", b.RetryGapSeconds, 20, 1, 600),
		StopAfter:       knob("stopAfter", b.StopAfter, 4, 1, 1000),
		ExpiresInHours:  knob("expiresInHours", b.ExpiresInHours, 24, 1, 168),
	}
	if k.MaxBatch < k.FirstBatch {
		warnings = append(warnings, fmt.Sprintf("maxBatch %d is below firstBatch; %d is used", k.MaxBatch, k.FirstBatch))
		k.MaxBatch = k.FirstBatch
	}
	if k.MaxGapSeconds < k.GapSeconds {
		warnings = append(warnings, fmt.Sprintf("maxGapSeconds %d is below gapSeconds; %d is used", k.MaxGapSeconds, k.GapSeconds))
		k.MaxGapSeconds = k.GapSeconds
	}
	return k, warnings
}

// handleRelaunchStart serves POST /v1/runtimes/{runtime}/relaunch. mutating()
// has checked the close grant; a run also creates sessions and resumes them into
// whatever posture they had, so it needs create and send as well.
func handleRelaunchStart(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := svc.Self()
		rt := fleet.RuntimeId(r.PathValue("runtime"))
		principal := ""
		if p, ok := principalOf(r); ok {
			principal = p.Name
			for _, g := range []Grant{GrantCreate, GrantSend} {
				if !p.Allows(g) {
					denied := &fleet.Error{
						Kind: fleet.ErrorUnauthorized,
						Message: "principal " + p.Name + " does not hold the " + string(g) +
							" grant (§6). A relaunch closes sessions, creates them again and resumes them: it needs close, create and send.",
						Machine: machine,
					}
					logDenied(p, g, machine, r, denied)
					writeError(w, denied)
					return
				}
			}
		}
		key := r.Header.Get("Idempotency-Key")
		if key == "" {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "Idempotency-Key header is required (§10)", Machine: machine})
			return
		}
		var body relaunchStartBody
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "malformed JSON body: " + err.Error(), Machine: machine})
			return
		}
		if len(body.Sessions) > relaunchMaxIds || len(body.Exclude) > relaunchMaxIds {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: fmt.Sprintf("sessions and exclude take at most %d ids each", relaunchMaxIds), Machine: machine})
			return
		}
		switch body.When {
		case "":
			body.When = fleet.RelaunchNow
		case fleet.RelaunchNow, fleet.RelaunchAtIdle:
		default:
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Message: fmt.Sprintf("unknown when %q (accepted values: now, at-idle)", body.When), Machine: machine})
			return
		}
		run, ferr := svc.startRelaunch(r.Context(), rt, key, principal, svc.callerOf(r).openedBy, body)
		if ferr != nil {
			writeError(w, ferr)
			return
		}
		writeJSON(w, http.StatusAccepted, run)
	}
}

// existingRunLocked is the run a start would collide with: the one its own key
// already started (returned as same), or another still active on the runtime.
func (rr *relaunchRunner) existingRunLocked(rt fleet.RuntimeId, key string) (same, active *relaunchRun) {
	for _, run := range rr.runs {
		if run.Runtime != rt {
			continue
		}
		if run.Key == key {
			same = run
		}
		if run.active() {
			active = run
		}
	}
	return same, active
}

func activeRunRefusal(machine fleet.MachineId, id string) *fleet.Error {
	return &fleet.Error{
		Kind:    fleet.ErrorConflict,
		Message: "relaunch " + id + " of this runtime is still running; read it, or cancel it, before starting another",
		Machine: machine,
	}
}

// startRelaunch records a new run over the sessions the runtime lists now.
func (s *Service) startRelaunch(ctx context.Context, rt fleet.RuntimeId, key, principal string, by *fleet.Opener, body relaunchStartBody) (fleet.RelaunchRun, *fleet.Error) {
	ctx = driver.WithPassReason(ctx, driver.PassRelaunch) // #730
	machine := s.Self()
	rr := s.relaunch
	rr.mu.Lock()
	durable := rr.st != nil
	same, active := rr.existingRunLocked(rt, key)
	var sameView fleet.RelaunchRun
	if same != nil {
		sameView = rr.viewLocked(same)
	}
	activeID := ""
	if active != nil {
		activeID = active.ID
	}
	rr.mu.Unlock()

	if !durable {
		return fleet.RelaunchRun{}, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: machine,
			Message: "a relaunch closes sessions and must survive a restart; this service has no state directory to keep the run in"}
	}
	if same != nil {
		return sameView, nil
	}
	if activeID != "" {
		return fleet.RelaunchRun{}, activeRunRefusal(machine, activeID)
	}

	d, _, _, ferr := s.resolveSessionDriver(ctx, fleet.Request{RuntimeHint: rt}, machine, "", rt, 0)
	if ferr != nil {
		return fleet.RelaunchRun{}, ferr
	}
	cctx, cancel := s.driverCtx(ctx, d)
	defer cancel()
	if u, down := s.registeredRuntimeDown(cctx, rt, d); down {
		return fleet.RelaunchRun{}, unavailableError(machine, rt, u)
	}
	if caps := d.Capabilities(); caps.Relaunches == nil || !*caps.Relaunches {
		return fleet.RelaunchRun{}, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: machine,
			Message: "the " + string(rt) + " runtime cannot relaunch its sessions: it cannot resume a conversation, so closing one would lose it"}
	}
	items, complete := s.runtimeSessions(ctx, d, rt)
	if !complete {
		return fleet.RelaunchRun{}, &fleet.Error{Kind: fleet.ErrorUnreachable, Machine: machine, Retryable: true,
			Message: "the " + string(rt) + " runtime did not list all its sessions; a run over a partial list would leave some out"}
	}

	knobs, warnings := body.knobs()
	if !body.IgnoreOpenTasks && !d.Capabilities().ReportsOpenTasks {
		warnings = append(warnings, "the "+string(rt)+" runtime cannot tell which background tasks a session has open: any such work is lost with the close")
	}
	now := rr.now()
	run := &relaunchRun{
		ID: "rl_" + randomHex(), Runtime: rt, Key: key, Principal: principal, StartedBy: by,
		When: body.When, Assume: body.AssumeOrdinaryLaunch, IgnoreOpenTasks: body.IgnoreOpenTasks,
		CreatedAt: now, ExpiresAt: now.Add(time.Duration(knobs.ExpiresInHours) * time.Hour),
		Status: fleet.RelaunchRunning, Knobs: knobs,
		Batch: knobs.FirstBatch, Gap: knobs.GapSeconds, Warnings: warnings,
	}
	env := map[int]map[string]string{}
	listed := map[string]fleet.Session{}
	for _, it := range items {
		listed[it.ID] = it
	}
	ids := body.Sessions
	if ids == nil {
		ids = slices.Sorted(maps.Keys(listed))
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] || slices.Contains(body.Exclude, id) {
			continue
		}
		seen[id] = true
		row := &relaunchRow{ID: id, State: fleet.RelaunchRowWaiting}
		sess, ok := listed[id]
		if !ok {
			row.State, row.Reason = fleet.RelaunchRowSkipped, fleet.RelaunchSessionGone
		} else {
			s.recordRow(rt, row, sess)
			if values := body.Env[id]; len(values) > 0 {
				env[len(run.Rows)] = maps.Clone(values)
				row.EnvNames = envNames(values)
			}
		}
		run.Rows = append(run.Rows, row)
	}
	var unused []string
	for id := range body.Env {
		if !seen[id] {
			unused = append(unused, id)
		}
	}
	if len(unused) > 0 {
		slices.Sort(unused)
		run.Warnings = append(run.Warnings, "env names sessions that are not part of this run: "+strings.Join(unused, ", "))
	}

	rr.mu.Lock()
	// Checked again: another start may have landed while the sessions were read.
	same, active = rr.existingRunLocked(rt, key)
	if same != nil {
		defer rr.mu.Unlock()
		return rr.viewLocked(same), nil
	}
	if active != nil {
		defer rr.mu.Unlock()
		return fleet.RelaunchRun{}, activeRunRefusal(machine, active.ID)
	}
	wasDirty := rr.dirty
	rr.runs = append(rr.runs, run)
	for i, values := range env {
		rr.env[relaunchRowRef{run.ID, i}] = values
	}
	if err := rr.saveLocked(); err != nil {
		// A run that is not on disk closes nothing: it is not started.
		rr.runs = slices.DeleteFunc(rr.runs, func(r *relaunchRun) bool { return r == run })
		for i := range env {
			delete(rr.env, relaunchRowRef{run.ID, i})
		}
		rr.dirty = wasDirty
		rr.mu.Unlock()
		return fleet.RelaunchRun{}, &fleet.Error{Kind: fleet.ErrorUnreachable, Machine: machine, Retryable: true,
			Message: "the run could not be saved, so it was not started"}
	}
	view := rr.viewLocked(run)
	rr.mu.Unlock()
	s.kickRelaunch()
	return view, nil
}

// viewLocked is a run as the routes answer it.
func (rr *relaunchRunner) viewLocked(run *relaunchRun) fleet.RelaunchRun {
	out := fleet.RelaunchRun{
		ID: run.ID, Runtime: run.Runtime, Status: run.Status, When: run.When,
		CreatedAt: run.CreatedAt, ExpiresAt: run.ExpiresAt, FinishedAt: run.FinishedAt,
		Pace:     fleet.RelaunchPace{Batch: run.Batch, GapSeconds: run.Gap, Latched: run.Latched},
		Knobs:    run.Knobs,
		Sessions: make([]fleet.RelaunchRow, 0, len(run.Rows)),
		Warnings: slices.Clone(run.Warnings),
	}
	out.Counts.Total = len(run.Rows)
	for _, row := range run.Rows {
		switch row.State {
		case fleet.RelaunchRowWaiting:
			out.Counts.Waiting++
		case fleet.RelaunchRowResumed:
			out.Counts.Resumed++
		case fleet.RelaunchRowHeld:
			out.Counts.Held++
		case fleet.RelaunchRowFailed:
			out.Counts.Failed++
		case fleet.RelaunchRowSkipped:
			out.Counts.Skipped++
		default:
			out.Counts.InFlight++
		}
		if row.lost() {
			out.Counts.Lost++
		}
		out.Sessions = append(out.Sessions, fleet.RelaunchRow{
			Session: row.ID, NewSession: row.NewID, State: row.State, Reason: row.Reason, Error: row.Error,
			Closed: row.Closed, ConversationId: row.Conversation, PromptKind: row.PromptKind,
		})
	}
	return out
}

// runLocked is the run with this id on this runtime.
func (rr *relaunchRunner) runLocked(rt fleet.RuntimeId, id string) *relaunchRun {
	for _, run := range rr.runs {
		if run.ID == id && run.Runtime == rt {
			return run
		}
	}
	return nil
}

func noSuchRelaunch(machine fleet.MachineId, id string) *fleet.Error {
	return &fleet.Error{Kind: fleet.ErrorNotFound, Message: "no relaunch " + id + " of this runtime", Machine: machine}
}

// handleRelaunchGet serves GET /v1/runtimes/{runtime}/relaunch/{id}.
func handleRelaunchGet(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rr := svc.relaunch
		id := r.PathValue("id")
		rr.mu.Lock()
		run := rr.runLocked(fleet.RuntimeId(r.PathValue("runtime")), id)
		var view fleet.RelaunchRun
		if run != nil {
			view = rr.viewLocked(run)
		}
		rr.mu.Unlock()
		if run == nil {
			writeError(w, noSuchRelaunch(svc.Self(), id))
			return
		}
		writeJSON(w, http.StatusOK, view)
	}
}

// handleRelaunchCancel serves DELETE /v1/runtimes/{runtime}/relaunch/{id}: what
// has not been closed yet is left alone, and what has is still brought back.
func handleRelaunchCancel(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rr := svc.relaunch
		id := r.PathValue("id")
		rr.mu.Lock()
		run := rr.runLocked(fleet.RuntimeId(r.PathValue("runtime")), id)
		var view fleet.RelaunchRun
		var saveErr error
		if run != nil {
			if run.active() {
				run.Cancel = true
			}
			// Asked again, this tries the write again, and says so again if the
			// disk still refuses it.
			if run.Cancel {
				saveErr = rr.saveLocked()
			}
			view = rr.viewLocked(run)
		}
		rr.mu.Unlock()
		if run == nil {
			writeError(w, noSuchRelaunch(svc.Self(), id))
			return
		}
		svc.kickRelaunch()
		if saveErr != nil {
			writeError(w, &fleet.Error{Kind: fleet.ErrorUnreachable, Machine: svc.Self(), Retryable: true,
				Message: "the run is cancelled, but that could not be saved: a restart of the service could take it up again"})
			return
		}
		writeJSON(w, http.StatusOK, view)
	}
}
