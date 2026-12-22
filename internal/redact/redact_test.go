package redact

import (
	"strings"
	"testing"
)

var (
	fake  = Prefix + strings.Repeat("A", BodyLen)
	other = Prefix + strings.Repeat("b", 20) + "-_" + strings.Repeat("9", 21)
)

func TestTheMaskKeepsThePrefixAndTheLength(t *testing.T) {
	if len(Mask) != TokenLen || len(fake) != TokenLen || len(other) != TokenLen {
		t.Fatalf("lengths %d %d %d", len(Mask), len(fake), len(other))
	}
	if Mask != "qits_tok_*******************************************" {
		t.Fatalf("mask %q", Mask)
	}
}

func TestTokensMasksEveryTokenAndNothingElse(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"alone":            {fake, Mask},
		"at the start":     {fake + ` is the token`, Mask + ` is the token`},
		"at the end":       {`QITS_TOKEN=` + fake, `QITS_TOKEN=` + Mask},
		"inside json":      {`{"out":"Bearer ` + other + `\n"}`, `{"out":"Bearer ` + Mask + `\n"}`},
		"two adjacent":     {fake + other, Mask + Mask},
		"two apart":        {fake + " and " + other, Mask + " and " + Mask},
		"unrelated":        {`{"type":"user","message":"qits_tok_ is a prefix"}`, `{"type":"user","message":"qits_tok_ is a prefix"}`},
		"too short":        {Prefix + strings.Repeat("A", BodyLen-1), Prefix + strings.Repeat("A", BodyLen-1)},
		"not base64url":    {Prefix + strings.Repeat("A", 20) + "." + strings.Repeat("A", 22), Prefix + strings.Repeat("A", 20) + "." + strings.Repeat("A", 22)},
		"a longer run":     {fake + "ZZ", Mask + "ZZ"},
		"already masked":   {Mask, Mask},
		"empty":            {"", ""},
		"multibyte around": {"é" + fake + "ü", "é" + Mask + "ü"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got := Tokens(c.in)
			if got != c.want {
				t.Fatalf("Tokens(%q) = %q, want %q", c.in, got, c.want)
			}
			if len(got) != len(c.in) {
				t.Fatalf("length %d became %d", len(c.in), len(got))
			}
			b := []byte(c.in)
			TokensBytes(b)
			if string(b) != c.want {
				t.Fatalf("TokensBytes = %q, want %q", b, c.want)
			}
		})
	}
}

func TestTokensBytesCountsWhatItMasked(t *testing.T) {
	b := []byte("a " + fake + " b " + other + other)
	if n := TokensBytes(b); n != 3 {
		t.Fatalf("masked %d", n)
	}
	if n := TokensBytes(b); n != 0 {
		t.Fatalf("masked %d the second time", n)
	}
}
