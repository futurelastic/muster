package keeper

import (
	"bufio"
	"net"
	"strings"
	"testing"
	"time"
)

// A write to a keeper that does not read has SendWait and no more, and the
// connection is not used again: part of the line may be on it (muster #942).
func TestClientSendIsBounded(t *testing.T) {
	ours, theirs := net.Pipe() // holds nothing: a write waits for the reader
	t.Cleanup(func() { _ = theirs.Close() })
	cl := &Client{c: ours, r: bufio.NewReader(ours), SendWait: 100 * time.Millisecond}

	read := make(chan struct{})
	go func() {
		defer close(read)
		br := bufio.NewReader(theirs)
		f, err := readHead(br)
		if err == nil {
			_, _, err = readBody(br, f)
		}
		if err != nil {
			t.Errorf("the first line: %v", err)
		}
	}()
	if err := cl.Send("a", []byte("read"), nil, nil); err != nil {
		t.Fatalf("a send to a keeper that reads: %v", err)
	}
	<-read
	// The first Send's limit is gone with it: what is written later has its own.
	time.Sleep(2 * cl.SendWait)
	go func() { _, _ = readHead(bufio.NewReader(theirs)) }()
	if err := cl.Trim(1); err != nil {
		t.Fatalf("a write after a send's limit has passed: %v", err)
	}

	failed := make(chan error, 1)
	go func() { failed <- cl.Send("b", []byte(strings.Repeat("x", 1<<20)), nil, nil) }()
	select {
	case err := <-failed:
		if err == nil {
			t.Fatal("a send to a keeper that does not read reports no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a send to a keeper that does not read did not return")
	}
	if _, err := theirs.Read(make([]byte, 1)); err == nil {
		t.Fatal("the connection is still open after a line was given up")
	}
}
