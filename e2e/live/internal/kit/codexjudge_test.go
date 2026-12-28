package kit

import "testing"

func TestExactlyOnce(t *testing.T) {
	user := Entry{Kind: "text", Role: "user", Text: "say N1"}
	echo := Entry{Kind: "text", Role: "assistant", Text: "N1"}
	for name, c := range map[string]struct {
		entries []Entry
		ok      bool
	}{
		"lost":  {[]Entry{echo}, false},
		"once":  {[]Entry{user, echo}, true},
		"twice": {[]Entry{user, user}, false},
	} {
		if err := ExactlyOnce(c.entries, "N1"); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestMarked(t *testing.T) {
	entries := []Entry{
		{Role: "assistant", Text: "home=/wrong/from/the/model"},
		{Role: "assistant", Tool: &ToolEntry{Name: "shell", Result: "noise\n home=/seat/home \n"}},
	}
	got, ok := Marked(entries, "home")
	if !ok || got != "/seat/home" {
		t.Fatalf("Marked = %q %v", got, ok)
	}
	if _, ok := Marked(entries, "absent"); ok {
		t.Error("an absent mark was found")
	}
}

func TestPinHonoured(t *testing.T) {
	yes, no := true, false
	at := func(pin *Pin) *Session { return &Session{Pins: &Pins{Model: pin}} }
	if err := PinHonoured(at(&Pin{Applied: "m2", Honoured: &yes}), "model", "m2"); err != nil {
		t.Errorf("honoured: %v", err)
	}
	for name, sess := range map[string]*Session{
		"no pins":     {},
		"unconfirmed": at(&Pin{Applied: "m2"}),
		"refused":     at(&Pin{Applied: "m1", Honoured: &no}),
		"other value": at(&Pin{Applied: "m1", Honoured: &yes}),
	} {
		if PinHonoured(sess, "model", "m2") == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
