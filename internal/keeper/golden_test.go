package keeper

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
)

// newReader wraps bytes in the buffered reader the wire codec expects.
func newReader(b []byte) *bufio.Reader { return bufio.NewReader(bytes.NewReader(b)) }

// readSegmentFromBytes parses one segment's bytes as the newest segment.
func readSegmentFromBytes(b []byte) ([]Record, int64, error) { return parseSegment(b, true) }

// updateGolden regenerates the files under testdata/v1 when -update is passed.
var updateGolden = flag.Bool("update-golden", false, "rewrite testdata/v1 golden files")

// goldenCase is one pinned byte string of version 1.
type goldenCase struct {
	name string
	file string
	// render returns the exact bytes; check decodes them and, where useful,
	// confirms the decoded value round-trips.
	render func() []byte
	check  func(t *testing.T, b []byte)
}

func goldenCases() []goldenCase {
	code := 3
	sig := &Exit{Signal: "killed"}
	return []goldenCase{
		{
			name: "hello",
			file: "hello.json",
			render: func() []byte {
				f := Frame{K: kHello, Protocols: []int{1}, Run: "run-1", Pid: 42, Build: "dev",
					Agent: &AgentInfo{Pid: 7, Started: "2026-01-02T03:04:05Z", Pgrp: 7}, First: 1, Last: 9}
				var buf bytes.Buffer
				_ = writeFrame(&buf, f, nil, nil)
				return buf.Bytes()
			},
			check: func(t *testing.T, b []byte) {
				f, body, rec, err := readFrame(newReader(b))
				if err != nil {
					t.Fatal(err)
				}
				if f.K != kHello || f.Pid != 42 || len(f.Protocols) != 1 || f.Agent == nil || body != nil || rec != nil {
					t.Fatalf("decoded %+v", f)
				}
			},
		},
		{
			name: "send-with-recorded-form",
			file: "send.json",
			render: func() []byte {
				f := Frame{K: kSend, ID: "id-1", Mask: []Mask{{Name: "TOKEN", Value: "abcd1234"}}}
				var buf bytes.Buffer
				_ = writeFrame(&buf, f, []byte(`{"x":1}`), []byte(`{"x":"[secret:TOKEN]"}`))
				return buf.Bytes()
			},
			check: func(t *testing.T, b []byte) {
				f, body, rec, err := readFrame(newReader(b))
				if err != nil {
					t.Fatal(err)
				}
				if f.K != kSend || f.ID != "id-1" || string(body) != `{"x":1}` || string(rec) != `{"x":"[secret:TOKEN]"}` {
					t.Fatalf("decoded %+v body=%q rec=%q", f, body, rec)
				}
			},
		},
		{
			name: "exit-code",
			file: "exit-code.json",
			render: func() []byte {
				var buf bytes.Buffer
				_ = writeFrame(&buf, Frame{K: kExit, S: 11, T: "2026-01-02T03:04:10Z", Exited: &Exit{Code: &code}}, nil, nil)
				return buf.Bytes()
			},
		},
		{
			name: "exit-signal",
			file: "exit-signal.json",
			render: func() []byte {
				var buf bytes.Buffer
				_ = writeFrame(&buf, Frame{K: kExit, S: 11, T: "2026-01-02T03:04:10Z", Exited: sig}, nil, nil)
				return buf.Bytes()
			},
		},
		{
			name: "run",
			file: "run.json",
			render: func() []byte {
				run := Run{
					V: RunVersion, Boot: "boot-1", Run: "run-1", Socket: "/state/k/0123456789abcdef.s",
					Keeper: KeeperInfo{Pid: 100, Started: "2026-01-02T03:04:05Z"},
					Agent:  &AgentInfo{Pid: 101, Started: "2026-01-02T03:04:06Z", Pgrp: 101},
				}
				b, _ := json.Marshal(run)
				return append(b, '\n')
			},
			check: func(t *testing.T, b []byte) {
				var r Run
				if err := json.Unmarshal(b, &r); err != nil {
					t.Fatal(err)
				}
				if r.V != 1 || r.Agent == nil || r.Agent.Pid != 101 {
					t.Fatalf("run = %+v", r)
				}
			},
		},
		{
			name: "floor",
			file: "floor.json",
			render: func() []byte {
				b, _ := json.Marshal(floor{Journal: segmentVersion, Through: 40, Trimmed: 20, Lines: 5, Bytes: 100})
				return append(b, '\n')
			},
			check: func(t *testing.T, b []byte) {
				var fl floor
				if err := json.Unmarshal(b, &fl); err != nil {
					t.Fatal(err)
				}
				if fl.Journal != 1 || fl.Through != 40 || fl.Trimmed != 20 {
					t.Fatalf("floor = %+v", fl)
				}
			},
		},
		{
			name:   "segment-header",
			file:   "segment-header.txt",
			render: func() []byte { return []byte(`{"journal":1}` + "\n") },
		},
		{
			name: "record-out",
			file: "record-out.txt",
			render: func() []byte {
				return encodeRecord(Record{Kind: kOut, Seq: 3, T: "2026-01-02T03:04:05Z", Body: []byte("hi")})
			},
			check: func(t *testing.T, b []byte) {
				seg := append([]byte(`{"journal":1}`+"\n"), b...)
				recs, _, err := readSegmentFromBytes(seg)
				if err != nil {
					t.Fatal(err)
				}
				if len(recs) != 1 || recs[0].Kind != kOut || string(recs[0].Body) != "hi" || recs[0].Seq != 3 {
					t.Fatalf("recs = %+v", recs)
				}
			},
		},
	}
}

// TestGolden pins the bytes of every version 1 message and file (acceptance
// oracle 8). Run with -update-golden to regenerate.
func TestGolden(t *testing.T) {
	dir := filepath.Join("testdata", "v1")
	if *updateGolden {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range goldenCases() {
		t.Run(c.name, func(t *testing.T) {
			got := c.render()
			path := filepath.Join(dir, c.file)
			if *updateGolden {
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read golden (re-run with -update-golden): %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("encoding changed:\n got %q\nwant %q", got, want)
			}
			if c.check != nil {
				c.check(t, want)
			}
		})
	}
}
