package humanproof

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type vector struct {
	Name  string `json:"name"`
	Op    string `json:"op"`
	Input struct {
		Aud    string          `json:"aud"`
		Target string          `json:"target"`
		Verb   string          `json:"verb"`
		Body   string          `json:"body"`
		NowMs  int64           `json:"nowMs"`
		Seen   []string        `json:"seen"`
		Proof  string          `json:"proof"`
		Keys   json.RawMessage `json:"keys"`
	} `json:"input"`
	Expect struct {
		Ok     bool           `json:"ok"`
		Code   string         `json:"code"`
		Subset map[string]any `json:"subset"`
	} `json:"expect"`
}

// The issuer's published vectors, copied verbatim into testdata/: a valid proof and
// one per refusal. Both sides of the contract run the same files.
func TestSharedVectors(t *testing.T) {
	files, err := filepath.Glob("testdata/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no vectors: %v", err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var v vector
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if v.Op != "humanProofVerify" {
			t.Fatalf("%s: unknown op %q", f, v.Op)
		}
		t.Run(filepath.Base(f), func(t *testing.T) {
			seen := map[string]bool{}
			for _, id := range v.Input.Seen {
				seen[id] = true
			}
			got, code := Verify(v.Input.Proof, ParseKeyList(v.Input.Keys), Input{
				Aud: v.Input.Aud, Target: v.Input.Target, Verb: v.Input.Verb, Body: v.Input.Body, NowMs: v.Input.NowMs,
			}, func(id string) bool { return seen[id] })
			if v.Expect.Ok {
				if code != "" {
					t.Fatalf("%s: refused %s", v.Name, code)
				}
				have := map[string]string{"person": got.Person, "app": got.App, "sid": got.Sid, "id": got.ID, "iss": got.Iss}
				for k, want := range v.Expect.Subset {
					if k == "expMs" {
						if float64(got.ExpMs) != want.(float64) {
							t.Errorf("expMs = %d, want %v", got.ExpMs, want)
						}
						continue
					}
					if have[k] != want {
						t.Errorf("%s = %q, want %v", k, have[k], want)
					}
				}
				return
			}
			if code != v.Expect.Code {
				t.Fatalf("%s: code %q, want %q", v.Name, code, v.Expect.Code)
			}
		})
	}
}

func goodVector(t *testing.T) vector {
	t.Helper()
	raw, err := os.ReadFile("testdata/a-good-proof-is-accepted.json")
	if err != nil {
		t.Fatal(err)
	}
	var v vector
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func writeKeys(t *testing.T, dir, name string, keys json.RawMessage) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, keys, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// A verified proof is good once: the verifier spends its id.
func TestVerifierSpendsTheProof(t *testing.T) {
	v := goodVector(t)
	dir := t.TempDir()
	vf := NewVerifier([]string{writeKeys(t, dir, "keys.json", v.Input.Keys)})
	in := Input{Aud: v.Input.Aud, Target: v.Input.Target, Verb: v.Input.Verb, Body: v.Input.Body, NowMs: v.Input.NowMs}
	if _, code := vf.Verify(v.Input.Proof, in); code != "" {
		t.Fatalf("first use refused: %s", code)
	}
	if _, code := vf.Verify(v.Input.Proof, in); code != CodeReplayed {
		t.Fatalf("second use: %q, want %s", code, CodeReplayed)
	}
}

// An id is remembered until expiry plus skew, and not longer.
func TestReplayForgetsAfterTheWindow(t *testing.T) {
	r := NewReplay(2)
	if ok, _ := r.Claim("a", 1000, 0); !ok {
		t.Fatal("first claim refused")
	}
	if ok, _ := r.Claim("a", 1000, 100); ok {
		t.Fatal("same id claimed twice")
	}
	if !r.Seen("a", 1000+SkewMs-1) || r.Seen("a", 1000+SkewMs) {
		t.Fatal("window is exp + skew")
	}
}

// A full cache refuses rather than forgetting an id that might still be replayed.
func TestReplayFailsClosedWhenFull(t *testing.T) {
	r := NewReplay(2)
	r.Claim("a", 100000, 0)
	r.Claim("b", 100000, 0)
	if ok, full := r.Claim("c", 100000, 1); ok || !full {
		t.Fatalf("claim in a full cache = ok %v full %v, want refused full", ok, full)
	}
	if ok, _ := r.Claim("c", 200000, 200000); !ok {
		t.Fatal("expired ids should have made room")
	}
}

// The key file is re-read when it changes, and a missing file trusts nothing.
func TestTrustRereadsAChangedFile(t *testing.T) {
	v := goodVector(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "keys.json")
	tr := NewTrust([]string{p})
	if len(tr.Keys()) != 0 {
		t.Fatal("a missing file trusted something")
	}
	if st := tr.Status(); len(st) != 1 || st[0].Err == nil {
		t.Fatalf("a missing file should report an error: %+v", st)
	}
	writeKeys(t, dir, "keys.json", v.Input.Keys)
	if len(tr.Keys()) != 1 {
		t.Fatal("a created file was not read")
	}
	writeKeys(t, dir, "keys.json", json.RawMessage(`{"v":1,"keys":[]}`))
	future := time.Now().Add(time.Hour)
	os.Chtimes(p, future, future)
	if len(tr.Keys()) != 0 {
		t.Fatal("a rewritten file was not re-read")
	}
	if st := tr.Status(); st[0].Err != nil || st[0].Keys != 0 {
		t.Fatalf("an empty list is readable and trusts nothing: %+v", st)
	}
}
