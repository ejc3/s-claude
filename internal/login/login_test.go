package login

import (
	"context"
	"testing"
)

func TestParseExpiry(t *testing.T) {
	exp, err := parseExpiry("Opening browser…\nexpires_at 1797595638512\n")
	if err != nil || exp.UnixMilli() != 1797595638512 {
		t.Fatalf("got %v %v", exp, err)
	}
	for _, out := range []string{"", "expires_at 0", "expires_at x", "signed in"} {
		if _, err := parseExpiry(out); err == nil {
			t.Errorf("%q parsed", out)
		}
	}
}

// The sign-in link is found in what Claude prints, also when tmux joined it from wrapped lines.
func TestSignInLink(t *testing.T) {
	out := "Opening browser to sign in…\nBrowser didn't open? Use the url below to sign in (c to copy)\n\nhttps://claude.com/cai/oauth/authorize?code=true&client_id=abc&state=xyz\n\nPaste code here if prompted >"
	if u := urlRE.FindString(out); u != "https://claude.com/cai/oauth/authorize?code=true&client_id=abc&state=xyz" {
		t.Fatalf("link %q", u)
	}
	if u := urlRE.FindString("see https://docs.example.com/oauth for help"); u != "" {
		t.Fatalf("matched a link that is not Claude's: %q", u)
	}
}

// A code is typed into the keeper's tmux: anything that could break out of the quoting is
// refused before it gets there.
func TestCodeRefusesOddInput(t *testing.T) {
	for _, c := range []string{"", " ", "a b", "a'b", "a;b", "$(x)", "a\nb", "`x`"} {
		if err := Code(context.Background(), nil, c); err == nil || err.Error() != "that does not look like a sign-in code" {
			t.Errorf("%q: %v", c, err)
		}
	}
}
