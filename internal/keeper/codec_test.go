package keeper

import (
	"bufio"
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// newReader wraps bytes in the buffered reader the codec expects.
func newReader(b []byte) *bufio.Reader { return bufio.NewReader(bytes.NewReader(b)) }

// TestFrameSkipsWhatItDoesNotKnow: an unknown field is ignored, and an unknown
// message is passed over whole, because n and r are the only lengths there are.
func TestFrameSkipsWhatItDoesNotKnow(t *testing.T) {
	r := newReader([]byte(`{"k":"later","n":3,"r":2,"deep":{"n":99}}` + "\nab\ncd\n" + `{"k":"live","last":4,"later":[1]}` + "\n"))
	f, body, rec, err := readFrame(r)
	if err != nil || f.K != "later" || string(body) != "ab\n" || string(rec) != "cd" {
		t.Fatalf("read %+v %q %q, %v", f, body, rec, err)
	}
	f, _, _, err = readFrame(r)
	if err != nil || f.K != kLive || f.Last != 4 {
		t.Fatalf("read %+v, %v", f, err)
	}
	r = newReader([]byte(`{"k":"send","n":3,"r":2}` + "\nabcde\n" + `{"k":"stop"}` + "\n"))
	f, err = readHead(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := skipBody(r, f); err != nil {
		t.Fatal(err)
	}
	if f, err = readHead(r); err != nil || f.K != kStop {
		t.Fatalf("after a skipped body: %+v, %v", f, err)
	}
}

// TestFrameRecordedForm: no form, an empty form and an empty line are three
// different things.
func TestFrameRecordedForm(t *testing.T) {
	for _, c := range []struct{ body, rec []byte }{
		{[]byte("line"), nil}, {[]byte("line"), []byte{}}, {[]byte("line"), []byte("form")}, {nil, nil}, {nil, []byte{}}, {nil, []byte("form")},
	} {
		var b bytes.Buffer
		if err := writeFrame(&b, Frame{K: kSend, ID: "x"}, c.body, c.rec); err != nil {
			t.Fatal(err)
		}
		_, body, rec, err := readFrame(bufio.NewReader(&b))
		if err != nil || !bytes.Equal(body, c.body) || !reflect.DeepEqual(rec, c.rec) {
			t.Errorf("sent %q and %#v, read %q and %#v, %v", c.body, c.rec, body, rec, err)
		}
	}
}

func TestFrameRefusesWhatItCannotFollow(t *testing.T) {
	for name, in := range map[string]string{
		"no kind":         "{}\n",
		"not JSON":        "hello\n",
		"negative n":      `{"k":"out","n":-1}` + "\n",
		"n over the most": `{"k":"out","n":999999999999}` + "\n",
		"n overflows":     `{"k":"out","n":9223372036854775807,"r":9223372036854775807}` + "\n",
		"no LF at end":    `{"k":"out","n":2}` + "\nabc\n",
		"endless head":    strings.Repeat("x", maxHead+2),
	} {
		if _, _, _, err := readFrame(newReader([]byte(in))); !errors.Is(err, errBadFrame) {
			t.Errorf("%s: %v, want errBadFrame", name, err)
		}
	}
}

func TestMaskBytes(t *testing.T) {
	masks := []Mask{
		{Name: "SHORT", Value: "abc"},
		{Name: "LONG", Value: "abcdefgh"},
		{Name: "T", Value: "xyzxyzxyz"},
		{Name: "OVER", Value: "ghGHIJKLMN"},
		{Name: "SAME", Value: "aaaaaaaa"},
	}
	for in, want := range map[string]string{
		"token abcdefgh end xyzxyzxyz abc": "token [secret:LONG] end [secret:T] abc",
		"nothing here":                     "nothing here",
		// Two values that overlap are one: neither leaves a part.
		"<abcdefghGHIJKLMN>": "<[secret:OVER]>",
		// One value that overlaps itself, and two side by side.
		"<aaaaaaaaaaa>":            "<[secret:SAME]>",
		"xyzxyzxyzabcdefghabcdefg": "[secret:T][secret:LONG]abcdefg",
	} {
		if got := string(maskBytes([]byte(in), masks)); got != want {
			t.Errorf("maskBytes(%q) = %q, want %q", in, got, want)
		}
	}
	if holdsSecret([]byte("DEBUG=1 abc"), masks) {
		t.Error("a value under 8 bytes was looked for")
	}
}

// TestMaskEdges puts a value over the end of what was held of a line, and over
// the beginning of what was held of a stream, at every offset, with enough values
// before it that their shorter replacements pull that edge into what is kept.
func TestMaskEdges(t *testing.T) {
	const value = "SECRETSECRETSECRETVALUE!"
	masks := []Mask{{Name: "K", Value: value}, {Name: "SHORTER", Value: "12345678"}}
	many := strings.Repeat(value+".", 20)
	for k := 1; k < len(value); k++ {
		room := keepCut + len(value) - len(many)
		head := []byte(many + strings.Repeat("a", room-k) + value[:k])
		tail := []byte(value[k:] + strings.Repeat("b", room-len(value)+k) + many)
		for what, got := range map[string][]byte{"head": maskHead(head, true, masks), "tail": maskTail(tail, true, masks)} {
			if len(got) < keepCut/2 || len(got) > keepCut {
				t.Fatalf("%s keeps %d bytes", what, len(got))
			}
			if bytes.ContainsAny(got, "SRTVALU!") {
				t.Fatalf("%s at offset %d keeps a part of the value: %q", what, k, got[:30])
			}
		}
	}
	// What was not cut is kept to its last byte.
	if got := maskHead([]byte("x "+value[:20]), false, masks); string(got) != "x "+value[:20] {
		t.Errorf("a whole line = %q", got)
	}
}

func TestReadLine(t *testing.T) {
	long := strings.Repeat("y", 200_000)
	r := bufio.NewReaderSize(strings.NewReader("one\n\n"+long+"\nshort\nend"), 64)
	keep := func() int { return 50 }
	for _, c := range []struct {
		data string
		size int64
	}{{"one", 3}, {"", 0}, {long[:50], 200_000}, {"short", 5}, {"end", 3}} {
		data, size, err := readLine(r, 100, keep)
		if err != nil || string(data) != c.data || size != c.size {
			t.Fatalf("read %.20q (%d), %v, want %.20q (%d)", data, size, err, c.data, c.size)
		}
	}
	if _, _, err := readLine(r, 100, keep); err == nil {
		t.Fatal("read past the end")
	}
}
