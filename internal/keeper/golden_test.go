package keeper

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// updateGolden writes testdata/v1 again when -update-golden is passed. Version 1
// is frozen: once a release has written these bytes, a difference is a new
// version and not an update.
var updateGolden = flag.Bool("update-golden", false, "rewrite testdata/v1")

func ptr[T any](v T) *T { return &v }

const goldenTime = "2026-01-02T03:04:05.000000006Z"

// goldenFrames is every message and every record of version 1.
var goldenFrames = []struct {
	name      string
	f         Frame
	body, rec []byte
	onDisk    bool
}{
	{name: "hello", f: Frame{K: kHello, Protocols: []int{1}, Run: "0011223344556677", Pid: 42, Build: "dev", Agent: &AgentInfo{Pid: 43, Started: "1234567", Pgrp: 43}, First: 1, Last: 9}},
	{name: "hello-exited", f: Frame{K: kHello, Protocols: []int{1}, Run: "0011223344556677", Pid: 42, Build: "dev", Agent: &AgentInfo{Pid: 43, Started: "1234567", Pgrp: 43}, First: 5, Last: 9, Exited: &Exit{Code: ptr(0)}}},
	{name: "attach", f: Frame{K: kAttach, Protocol: 1, From: 3}},
	{name: "attach-all", f: Frame{K: kAttach, Protocol: 1}},
	{name: "send", f: Frame{K: kSend, ID: "id-1"}, body: []byte(`{"x":1}`)},
	{name: "send-with-form", f: Frame{K: kSend, ID: "id-1", Mask: []Mask{{Name: "TOKEN", Value: "abcd1234"}}}, body: []byte(`{"x":"abcd1234"}`), rec: []byte(`{"x":"[secret:TOKEN]"}`)},
	{name: "send-with-empty-form", f: Frame{K: kSend, ID: "id-1"}, body: []byte("x"), rec: []byte{}},
	{name: "trim", f: Frame{K: kTrim, Through: 5}},
	{name: "stop", f: Frame{K: kStop, GraceMs: 5000}},
	{name: "attached", f: Frame{K: kAttached, Last: 9}},
	{name: "attached-writing", f: Frame{K: kAttached, Last: 9, Writing: ptr(uint64(8))}},
	{name: "drop", f: Frame{K: kDrop, Through: 4, Trimmed: 2, Lines: 3, Bytes: 100}},
	{name: "live", f: Frame{K: kLive, Last: 9}},
	{name: "result", f: Frame{K: kResult, ID: "id-1", Error: "busy"}},
	{name: "trimmed", f: Frame{K: kTrimmed, Through: 5}},
	{name: "trimmed-failed", f: Frame{K: kTrimmed, Through: 5, Error: "journal"}},
	{name: "status-blocked", f: Frame{K: kStatus, Blocked: ptr(true)}},
	{name: "status-clear", f: Frame{K: kStatus, Blocked: ptr(false)}},
	{name: "stderr", f: Frame{K: kStderr}, body: []byte("the\ntail\n")},
	{name: "bye", f: Frame{K: kBye, Reason: "replaced"}},

	{name: "record-start", onDisk: true, f: Frame{K: kStart, S: 1, T: goldenTime, Run: "0011223344556677", Build: "dev", Agent: &AgentInfo{Pid: 43, Started: "1234567", Pgrp: 43}}},
	{name: "record-in", onDisk: true, f: Frame{K: kIn, S: 2, T: goldenTime, ID: "id-1"}, body: []byte("line")},
	{name: "record-in-empty", onDisk: true, f: Frame{K: kIn, S: 2, T: goldenTime, ID: "id-1"}},
	{name: "record-sent", onDisk: true, f: Frame{K: kSent, S: 3, T: goldenTime, Of: 2}},
	{name: "record-fail", onDisk: true, f: Frame{K: kFail, S: 3, T: goldenTime, Of: 2, Error: "broken pipe"}},
	{name: "record-out", onDisk: true, f: Frame{K: kOut, S: 4, T: goldenTime}, body: []byte("\xff reply \x00")},
	{name: "record-cut", onDisk: true, f: Frame{K: kCut, S: 5, T: goldenTime, Size: 99}, body: []byte("head")},
	{name: "record-exit-code", onDisk: true, f: Frame{K: kExit, S: 6, T: goldenTime, Code: ptr(0)}},
	{name: "record-exit-signal", onDisk: true, f: Frame{K: kExit, S: 6, T: goldenTime, Signal: "killed"}},
}

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", "v1", name)
	if *updateGolden {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("version 1 changed:\n got %q\nwant %q", got, want)
	}
}

// TestGoldenFrames writes, reads and compares every message and record.
func TestGoldenFrames(t *testing.T) {
	for _, c := range goldenFrames {
		t.Run(c.name, func(t *testing.T) {
			var b []byte
			var err error
			if c.onDisk {
				b, err = encodeRecord(c.f, c.body)
			} else {
				var buf bytes.Buffer
				err = writeFrame(&buf, c.f, c.body, c.rec)
				b = buf.Bytes()
			}
			if err != nil {
				t.Fatal(err)
			}
			golden(t, c.name, b)
			f, body, rec, err := readFrame(newReader(b))
			if err != nil {
				t.Fatal(err)
			}
			f.N, f.R, f.C = 0, nil, 0
			if !reflect.DeepEqual(f, c.f) || !bytes.Equal(body, c.body) || !reflect.DeepEqual(rec, c.rec) {
				t.Fatalf("read back %+v %q %q, want %+v %q %q", f, body, rec, c.f, c.body, c.rec)
			}
			if c.onDisk {
				g, size, raw, err := readRecord(newReader(b), int64(len(b)), true)
				if err != nil || size != int64(len(b)) || !bytes.Equal(raw, b) || g.K != c.f.K {
					t.Fatalf("read as a record: %+v, %d, %q, %v", g, size, raw, err)
				}
			}
		})
	}
}

// TestGoldenFiles pins run.json, the floor file, the segment header and the
// socket's name.
func TestGoldenFiles(t *testing.T) {
	dir := t.TempDir()
	run := Run{
		V: 1, Boot: "boot-1", Run: "0011223344556677", Socket: "/state/k/0123456789abcdef.s",
		Keeper: KeeperInfo{Pid: 42, Started: "1234560"},
		Agent:  &AgentInfo{Pid: 43, Started: "1234567", Pgrp: 43},
	}
	for name, exit := range map[string]*Exit{"run": nil, "run-exit": {Code: ptr(3)}, "run-signal": {Signal: "killed"}} {
		run.Exit = exit
		if err := writeRun(dir, run); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(runPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		golden(t, name, b)
		back, err := readRun(dir)
		if err != nil || !reflect.DeepEqual(back, run) {
			t.Fatalf("read back %+v, %v", back, err)
		}
	}
	// What only a keeper that reaps writes (muster #917). The files above, which have
	// no "tree", are what every other keeper writes.
	run.Exit = &Exit{Code: ptr(0)}
	for name, tree := range map[string]string{"run-clear": treeClear, "run-lost": treeLost} {
		run.Tree = tree
		if err := writeRun(dir, run); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(runPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		golden(t, name, b)
	}
	if err := writeRun(dir, Run{Boot: "boot-1", Run: "0011223344556677", Socket: "/s", Keeper: KeeperInfo{Pid: 42, Started: "1"}}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(runPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "run-no-agent", b)

	j := &Journal{dir: dir, fl: floor{Journal: 1}, next: 1, segSize: 1 << 20, bound: 1 << 20, ch: make(chan struct{})}
	if err := j.setFloorLocked(floor{Journal: 1, Through: 40, Trimmed: 20, Lines: 5, Bytes: 100}); err != nil {
		t.Fatal(err)
	}
	if b, err = os.ReadFile(floorPath(dir)); err != nil {
		t.Fatal(err)
	}
	golden(t, "floor", b)
	if fl, err := readFloor(dir); err != nil || fl != j.fl {
		t.Fatalf("read back %+v, %v", fl, err)
	}
	if err := j.openSegmentLocked(); err != nil {
		t.Fatal(err)
	}
	_ = j.out.Close()
	if b, err = os.ReadFile(filepath.Join(dir, "0000000000000001.j")); err != nil {
		t.Fatal(err)
	}
	golden(t, "segment-header", b)

	if got, want := SocketPath("/state", "/homes/a/../agent"), "/state/k/595f9bbbf09eee1a.s"; filepath.ToSlash(got) != want && os.PathSeparator == '/' {
		t.Errorf("SocketPath = %s, want %s", got, want)
	}
}

// TestRunIsReadForward: a run.json of a later version, with more in it, still
// says enough to stop the keeper and check the agent.
func TestRunIsReadForward(t *testing.T) {
	var r Run
	raw := `{"v":2,"boot":"b","run":"r","socket":"/s","keeper":{"pid":9,"started":"t","x":1},"agent":{"pid":8,"started":"u","pgrp":8,"y":[]},"exit":{"code":0},"later":true}`
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatal(err)
	}
	if r.Socket != "/s" || r.Keeper != (KeeperInfo{9, "t"}) || *r.Agent != (AgentInfo{8, "u", 8}) || *r.Exit.Code != 0 {
		t.Fatalf("read %+v", r)
	}
}

// TestHelloIsReadForward: of a version nobody here speaks, only `k` and
// `protocols` are relied on.
func TestHelloIsReadForward(t *testing.T) {
	f, err := readHello(newReader([]byte(`{"k":"hello","protocols":[7,8],"run":{"now":"an object"},"last":"text"}` + "\n")))
	if err != nil || pickProtocol(f.Protocols) != 0 {
		t.Fatalf("read %+v, %v", f, err)
	}
	if pickProtocol([]int{3, 1, 2}) != 1 || pickProtocol(nil) != 0 {
		t.Fatal("the highest version both speak")
	}
	if _, err := readHello(newReader([]byte(`{"k":"attached"}` + "\n"))); err == nil {
		t.Fatal("something else was read as hello")
	}
}
