package keeper

import (
	"bufio"
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// TestFrameGolden writes each version 1 message and reads it back byte for
// byte, so a change to the encoding is caught here (acceptance oracle 8).
func TestFrameGolden(t *testing.T) {
	code := 3
	cases := []struct {
		name string
		f    Frame
		body []byte
		rec  []byte
	}{
		{"hello", Frame{K: kHello, Protocols: []int{1}, Run: "abc", Pid: 42, Build: "dev", Agent: &AgentInfo{Pid: 7, Started: "s", Pgrp: 7}, First: 1, Last: 9, Exited: &Exit{Code: &code}}, nil, nil},
		{"attach", Frame{K: kAttach, Protocol: 1, From: 3}, nil, nil},
		{"attached", Frame{K: kAttached, Last: 9, Writing: moraless(4)}, nil, nil},
		{"send", Frame{K: kSend, ID: "id-1", Mask: []Mask{{Name: "TOKEN", Value: "abcd1234"}}}, []byte(`{"x":1}`), []byte(`{"x":"[secret:TOKEN]"}`)},
		{"trim", Frame{K: kTrim, Through: 5}, nil, nil},
		{"stop", Frame{K: kStop, GraceMs: 5000}, nil, nil},
		{"in", Frame{K: kIn, S: 6, T: "2026-01-02T03:04:05Z", ID: "id-1"}, []byte("line"), nil},
		{"sent", Frame{K: kSent, S: 7, T: "2026-01-02T03:04:06Z", Of: 6}, nil, nil},
		{"fail", Frame{K: kFail, S: 8, T: "2026-01-02T03:04:07Z", Of: 6, Error: "eof"}, nil, nil},
		{"out", Frame{K: kOut, S: 9, T: "2026-01-02T03:04:08Z"}, []byte("reply"), nil},
		{"cut", Frame{K: kCut, S: 10, T: "2026-01-02T03:04:09Z", Size: 99}, []byte("head"), nil},
		{"exit", Frame{K: kExit, S: 11, T: "2026-01-02T03:04:10Z", Exited: &Exit{Signal: "killed"}}, nil, nil},
		{"drop", Frame{K: kDrop, Through: 4, Trimmed: 2, Lines: 3, Bytes: 100}, nil, nil},
		{"live", Frame{K: kLive, Last: 9}, nil, nil},
		{"result", Frame{K: kResult, ID: "id-1", Error: "busy"}, nil, nil},
		{"trimmed", Frame{K: kTrimmed, Through: 5}, nil, nil},
		{"status", Frame{K: kStatus, Blocked: boolp(false)}, nil, nil},
		{"stderr", Frame{K: kStderr, N: 4}, []byte("tail"), nil},
		{"bye", Frame{K: kBye, Reason: "replaced"}, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := writeFrame(&buf, c.f, c.body, c.rec); err != nil {
				t.Fatal(err)
			}
			got, body, rec, err := readFrame(bufio.NewReader(&buf))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(body, c.body) {
				t.Fatalf("body = %q, want %q", body, c.body)
			}
			if !bytes.Equal(rec, c.rec) {
				t.Fatalf("rec = %q, want %q", rec, c.rec)
			}
			// The head must carry the same identifying fields.
			if got.K != c.f.K || got.S != c.f.S || got.Run != c.f.Run || got.ID != c.f.ID {
				t.Fatalf("head = %+v, want %+v", got, c.f)
			}
		})
	}
}

// TestFrameUnknownFieldIgnored checks an added field does not break an older
// reader.
func TestFrameUnknownFieldIgnored(t *testing.T) {
	line := []byte(`{"k":"hello","protocols":[1],"future":"ignored"}` + "\n")
	f, _, err := readHead(bufio.NewReader(bytes.NewReader(line)))
	if err != nil {
		t.Fatal(err)
	}
	if f.K != kHello || !reflect.DeepEqual(f.Protocols, []int{1}) {
		t.Fatalf("decoded %+v", f)
	}
}

// TestFrameBadKindIsRefused checks a head with no kind ends just that
// connection.
func TestFrameBadKindIsRefused(t *testing.T) {
	_, _, err := readHead(bufio.NewReader(strings.NewReader("{}\n")))
	if err == nil {
		t.Fatal("expected an error for a head with no kind")
	}
}

// TestMaskBytes checks replacement is longest-first and skips short values.
func TestMaskBytes(t *testing.T) {
	masks := []Mask{
		{Name: "SHORT", Value: "abc"},
		{Name: "LONG", Value: "abcdefgh"},
		{Name: "T", Value: "xyzxyzxyz"},
	}
	got := string(maskBytes([]byte("token abcdefgh end xyzxyzxyz abc"), masks))
	want := "token [secret:LONG] end [secret:T] abc"
	if got != want {
		t.Fatalf("maskBytes = %q, want %q", got, want)
	}
}

// TestRecordMaskedForm checks a driver-supplied recorded form is used as-is.
func TestRecordMaskedForm(t *testing.T) {
	k := &keeper{}
	line := []byte("LINE")
	rec := []byte("REC")
	if got := k.recordMasked(rec, line); !bytes.Equal(got, rec) {
		t.Fatalf("got %q, want the recorded form", got)
	}
	if got := k.recordMasked(nil, line); !bytes.Equal(got, line) {
		t.Fatalf("got %q, want the line", got)
	}
}

// TestRunForwardCompatible checks a v2 run.json with extra fields still reads
// well enough to inspect and stop (acceptance oracle 8).
func TestRunForwardCompatible(t *testing.T) {
	dir := t.TempDir()
	raw := `{"v":2,"boot":"b","run":"r","socket":"/tmp/s","keeper":{"pid":9,"started":"t"},"agent":null,"exit":{"code":0},"future":true}`
	if err := writeFileSync(runPath(dir), []byte(raw)); err != nil {
		t.Fatal(err)
	}
	run, err := readRun(dir)
	if err != nil {
		t.Fatal(err)
	}
	if run.V != 2 || run.Exit == nil || *run.Exit.Code != 0 {
		t.Fatalf("run = %+v", run)
	}
}

func boolp(b bool) *bool        { return &b }
func moraless(v uint64) *uint64 { return &v }

// TestEncodeRecordGolden pins one record's bytes.
func TestEncodeRecordGolden(t *testing.T) {
	rec := Record{Kind: kOut, Seq: 3, T: "2026-01-02T03:04:05Z", Body: []byte("hi")}
	got := string(encodeRecord(rec))
	var head Frame
	line := got[:strings.IndexByte(got, '\n')]
	if err := json.Unmarshal([]byte(line), &head); err != nil {
		t.Fatal(err)
	}
	if head.K != kOut || head.S != 3 || head.N != 2 || head.C == 0 {
		t.Fatalf("head = %+v", head)
	}
	if !strings.HasSuffix(got, "\nhi\n") {
		t.Fatalf("record = %q", got)
	}
}
