package tmux

import (
	"context"
	"testing"

	"github.com/futurelastic/muster/internal/driver"
)

func TestSanitizeName(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "drops control characters", in: "\x01alpha\x02", want: "alpha"},
		{name: "drops colon", in: "a:b", want: "ab"},
		{name: "turns dot to hyphen", in: "a.b", want: "a-b"},
		{name: "trims leading hyphens", in: "--alpha", want: "alpha"},
		{name: "keeps clean name", in: "already-clean", want: "already-clean"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeName(tc.in); got != tc.want {
				t.Errorf("sanitizeName(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestDecoration(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "all body chars", in: "alpha-1", want: ""},
		{name: "trailing non-body", in: "alpha💬", want: "💬"},
		{name: "entire non-body", in: "§", want: ""},
		{name: "mixed trailing non-body only", in: "alpha-§", want: "§"},

		// #360: a letter or number in any script is body, not decoration.
		{name: "accented Latin letter is body", in: "báo-cáo-quý", want: ""},
		{name: "accented Latin letter before a marker", in: "báo-cáo-quý💬", want: "💬"},
		{name: "Cyrillic letter is body", in: "отчёт", want: ""},
		{name: "Cyrillic letter before a marker", in: "отчёт💬", want: "💬"},
		{name: "CJK ideographs are body", in: "月次報告", want: ""},
		{name: "CJK ideographs before a marker", in: "月次報告💬", want: "💬"},
		{name: "kana is body", in: "ほうこく", want: ""},
		{name: "non-ASCII digit is body", in: "report-٣", want: ""},
		{name: "uppercase ASCII is body", in: "alphaB", want: ""},
		{name: "uppercase ASCII before a marker", in: "alphaB💬", want: "💬"},
		{name: "separators are body", in: "alpha_b.c-", want: ""},

		// A combining mark takes the class of the rune it follows.
		{name: "NFD accent stays with its letter", in: "quy\u0301", want: ""},
		{name: "NFD accent before a marker", in: "quy\u0301💬", want: "💬"},
		{name: "variation selector stays with its symbol", in: "alpha⚙\ufe0f", want: "⚙\ufe0f"},
		{name: "variation selector with a letter-ending name", in: "báo⚙\ufe0f", want: "⚙\ufe0f"},
		{name: "ZWJ sequence is carried whole", in: "alpha👨\u200d💻", want: "👨\u200d💻"},
		{name: "mark with no base is decoration", in: "\u0301", want: ""},
		{name: "leading orphan mark is not a body rune", in: "\u0301a", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := decoration(tc.in); got != tc.want {
				t.Errorf("decoration(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestNumberedName(t *testing.T) {
	cases := []struct {
		name   string
		inName string
		n      int
		want   string
	}{
		{name: "n < 2 returns name", inName: "alpha💬", n: 1, want: "alpha💬"},
		{name: "counter before non-ASCII marker", inName: "alpha💬", n: 2, want: "alpha-2💬"},
		{name: "ascii-alphabet suffix is not mistaken for a marker (issue #90)", inName: "append", n: 2, want: "append-2"},
		{name: "no marker, decoration empty", inName: "alpha", n: 2, want: "alpha-2"},

		// #360: the counter goes after the whole last word, never inside it.
		{name: "accented Latin name, no marker", inName: "báo-cáo-quý", n: 2, want: "báo-cáo-quý-2"},
		{name: "accented Latin name, counter before marker", inName: "báo-cáo-quý💬", n: 2, want: "báo-cáo-quý-2💬"},
		{name: "Cyrillic name, counter before marker", inName: "отчёт💬", n: 3, want: "отчёт-3💬"},
		{name: "CJK name, no marker", inName: "月次報告", n: 2, want: "月次報告-2"},
		{name: "CJK name, counter before marker", inName: "月次報告💬", n: 2, want: "月次報告-2💬"},
		{name: "uppercase ASCII name, counter before marker", inName: "alphaB💬", n: 2, want: "alphaB-2💬"},
		{name: "NFD name, counter after the combined letter", inName: "quy\u0301", n: 2, want: "quy\u0301-2"},
		{name: "marker with a variation selector moves as one unit", inName: "báo-cáo-quý⚙\ufe0f", n: 2, want: "báo-cáo-quý-2⚙\ufe0f"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := numberedName(tc.inName, tc.n); got != tc.want {
				t.Errorf("numberedName(%q, %d) = %q, want %q", tc.inName, tc.n, got, tc.want)
			}
		})
	}
}

func TestResolveNameIdempotent(t *testing.T) {
	ctx := context.Background()
	d := newTestDriver(&fakeMux{})
	first, ok := d.resolveName(ctx, "alpha-1")
	if !ok || first != "alpha-1" {
		t.Fatalf("first = %q, ok=%v, want %q", first, ok, "alpha-1")
	}
	second, ok := d.resolveName(ctx, first)
	if !ok || second != first {
		t.Fatalf("second = %q, ok=%v, want same %q", second, ok, first)
	}
}

// #360, end to end: a name typed in another script resolves to the same shape
// an ASCII one does, and the second resolution of an already-resolved name
// changes nothing.
func TestResolveNameNonASCII(t *testing.T) {
	ctx := context.Background()

	for _, requested := range []string{"báo-cáo-quý", "báo-cáo-tài-chính", "отчёт", "月次報告", "Report"} {
		t.Run(requested, func(t *testing.T) {
			d := newTestDriver(&fakeMux{})
			got, ok := d.resolveName(ctx, requested)
			if !ok || got != requested {
				t.Fatalf("resolveName(%q) = %q, ok=%v, want %q", requested, got, ok, requested)
			}
			again, ok := d.resolveName(ctx, got)
			if !ok || again != got {
				t.Fatalf("second resolve = %q, ok=%v, want the same %q", again, ok, got)
			}
		})
	}
}

// #360, the collision half: a second session asking for the same non-ASCII
// name is numbered after the last word, exactly as an ASCII name is. Before,
// "báo-cáo-quý" came back as "báo-cáo-qu-2ý".
func TestResolveNameNonASCIICollision(t *testing.T) {
	ctx := context.Background()

	for _, requested := range []string{"báo-cáo-quý", "отчёт", "月次報告"} {
		t.Run(requested, func(t *testing.T) {
			f := &fakeMux{captures: map[string]string{}}
			f.addSession(fakeSession{name: requested, paneID: "%1"}, "")
			d := newTestDriver(f)
			got, ok := d.resolveName(ctx, requested)
			if want := requested + "-2"; !ok || got != want {
				t.Fatalf("resolveName(%q) = %q, ok=%v, want %q", requested, got, ok, want)
			}
		})
	}
}

// muster #926: a create whose name the service holds for another session is
// numbered.
func TestClaimName_NumbersAroundANameTheServiceHolds(t *testing.T) {
	f := &fakeMux{captures: map[string]string{}}
	d := New("testbox", withExec(f.exec))
	ctx := driver.WithNameClaim(context.Background(), func(name string) bool { return name != "web" })

	claim, release, ok := d.claimName(ctx, "web")
	if !ok {
		t.Fatal("no name claimed")
	}
	defer release()
	if claim.name != "web-2" {
		t.Errorf("claim = %+v, want web-2", claim)
	}
}
