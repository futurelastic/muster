package service

import (
	"net/http"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The saved-credentials routes (muster #628): the token files saved on this
// machine that belong to no account, listed and removed by digest. They are
// behind the credentials grant and local, like the rest of the credentials
// routes (credentialadmin.go).

// savedCredentialsSegment is the path segment after {runtime} these routes use.
const savedCredentialsSegment = "saved-credentials"

// isSavedCredentialsPath reports whether path is one of these routes.
func isSavedCredentialsPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/v1/runtimes/")
	if !ok {
		return false
	}
	_, after, ok := strings.Cut(rest, "/")
	first, _, _ := strings.Cut(after, "/")
	return ok && first == savedCredentialsSegment
}

// savedCredentialManager resolves the runtime named in the path to a driver
// that keeps saved credentials, or writes the refusal.
func savedCredentialManager(svc *Service, w http.ResponseWriter, r *http.Request) (driver.SavedCredentialManager, bool) {
	if refusedOtherMachine(svc, w, r) {
		return nil, false
	}
	d, derr := svc.localDriverFor(fleet.RuntimeId(r.PathValue("runtime")))
	if derr != nil {
		writeError(w, derr)
		return nil, false
	}
	m, ok := d.(driver.SavedCredentialManager)
	if !ok {
		writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: svc.Self(),
			Message: "the \"" + clipID(r.PathValue("runtime")) + "\" runtime does not list saved credentials through this service"})
		return nil, false
	}
	return m, true
}

// handleSavedCredentials answers GET …/saved-credentials.
func handleSavedCredentials(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		m, ok := savedCredentialManager(svc, w, r)
		if !ok {
			return
		}
		out, err := m.SavedCredentials(r.Context())
		if err != nil {
			writeCredentialError(svc, w, err)
			return
		}
		out.Machine, out.Runtime = svc.Self(), fleet.RuntimeId(r.PathValue("runtime"))
		if out.Credentials == nil {
			out.Credentials = []fleet.SavedCredential{}
		}
		writeJSON(w, http.StatusOK, out)
	}
}

// savedDigest reports whether s has the shape of a digest. Only such a string
// reaches the audit line: a caller can put anything in a path, a token included.
func savedDigest(s string) bool {
	hex, ok := strings.CutPrefix(s, "c-")
	if !ok || len(hex) != 12 {
		return false
	}
	return strings.Trim(hex, "0123456789abcdef") == ""
}

// handleRemoveSavedCredential answers DELETE …/saved-credentials/{digest}.
func handleRemoveSavedCredential(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		m, ok := savedCredentialManager(svc, w, r)
		if !ok {
			return
		}
		digest := r.PathValue("digest")
		if !savedDigest(digest) {
			writeError(w, &fleet.Error{Kind: fleet.ErrorNotFound, Machine: svc.Self(),
				Message: "no saved credential has that digest; list them again"})
			return
		}
		aw, audited := w.(*auditWriter)
		if audited {
			aw.credential = digest
		}
		out, err := m.RemoveSavedCredential(r.Context(), digest, r.URL.Query().Get("force") == "true")
		if audited {
			aw.credentialType = string(out.Kind)
		}
		if err != nil {
			writeCredentialError(svc, w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	}
}
