package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #1061: a peer's error answer is read through a fixed limit. A body
// over the limit is handled like one that cannot be read: the kind comes from
// the HTTP status and none of the peer's text is passed on; reading stops at
// the limit. An ordinary envelope keeps its kind, message and Retry-After.

type errorBodyCountingTransport struct {
	base http.RoundTripper
	path string
	read atomic.Int64
}

func (t *errorBodyCountingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || req.URL.Path != t.path {
		return resp, err
	}
	resp.Body = &errorBodyCountingReader{ReadCloser: resp.Body, read: &t.read}
	return resp, nil
}

type errorBodyCountingReader struct {
	io.ReadCloser
	read *atomic.Int64
}

func (r *errorBodyCountingReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.read.Add(int64(n))
	return n, err
}

func TestDecodeError_BoundsAPeersErrorAnswer(t *testing.T) {
	const sessionPath = "/v1/machines/peerbox/sessions/s1"
	const marker = "oversized-peer-message-6f1c2a"
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != sessionPath {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"kind":"unreachable","message":"`+marker+`-`)
		chunk := bytes.Repeat([]byte("x"), 32<<10)
		for sent := 0; sent < 1<<20; sent += len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
		_, _ = io.WriteString(w, `"}}`)
	}))
	t.Cleanup(peer.Close)

	base := &http.Transport{}
	t.Cleanup(base.CloseIdleConnections)
	tr := &errorBodyCountingTransport{base: base, path: sessionPath}
	d := New("peerbox", peer.URL, WithHTTPClient(&http.Client{Transport: tr}))
	t.Cleanup(d.Shutdown)

	_, err := d.State(context.Background(), caller, fleet.SessionRef{Machine: "peerbox", ID: "s1"})
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("State error = %v (%T); want *fleet.Error by status", err, err)
	}
	if want := fmt.Sprintf(noEnvelopeFormat, http.StatusInternalServerError); fe.Message != want {
		t.Errorf("message = %q; want %q", fe.Message, want)
	}
	if fe.Kind != fleet.ErrorInvalid || fe.Machine != "peerbox" {
		t.Errorf("error = %+v; want kind invalid, machine peerbox", fe)
	}
	if strings.Contains(err.Error(), marker) {
		t.Errorf("the peer's oversized text reached the error: %q", err.Error())
	}
	if got := tr.read.Load(); got != maxPeerErrorBytes+1 {
		t.Errorf("read %d bytes of the peer's error answer; want reading to stop at the limit (%d+1)", got, maxPeerErrorBytes)
	}
}

func TestDecodeError_OrdinaryEnvelopeKeepsKindMessageAndRetryAfter(t *testing.T) {
	const sessionPath = "/v1/machines/peerbox/sessions/s1"
	const body = `{"error":{"kind":"conflict","message":"still running","retryable":false}}`
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != sessionPath {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(peer.Close)

	d := New("peerbox", peer.URL)
	t.Cleanup(d.Shutdown)

	_, err := d.State(context.Background(), caller, fleet.SessionRef{Machine: "peerbox", ID: "s1"})
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("State error = %v (%T); want *fleet.Error", err, err)
	}
	if fe.Kind != fleet.ErrorConflict || fe.Message != "still running" || fe.Machine != "peerbox" {
		t.Errorf("error = %+v; want kind conflict, message %q, machine peerbox", fe, "still running")
	}
	if fe.RetryAfter != 7*time.Second {
		t.Errorf("RetryAfter = %v; want 7s", fe.RetryAfter)
	}
	if fe.Retryable {
		t.Errorf("Retryable = true; want false")
	}
}
