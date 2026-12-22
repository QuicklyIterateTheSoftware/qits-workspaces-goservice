// Package redact masks the platform's credentials in text this service keeps (qits-4720): an
// agent's transcript holds whatever a tool printed, and a stored transcript is readable by more
// accounts than the one whose token it was.
//
// The workspace daemon carries an identical function in its own repository. Keep the pattern
// and the mask exactly as they are: both sides must agree byte for byte.
package redact

import (
	"bytes"
	"regexp"
	"strings"
)

// Prefix opens every opaque platform token qits-idp mints.
const Prefix = "qits_tok_"

// BodyLen is the base64url characters after the prefix.
const BodyLen = 43

// TokenLen is a whole token's length in bytes.
const TokenLen = len(Prefix) + BodyLen

// Mask is what a token becomes: the prefix kept, the body starred, the same length.
var Mask = Prefix + strings.Repeat("*", BodyLen)

var (
	token     = regexp.MustCompile(`qits_tok_[A-Za-z0-9_-]{43}`)
	maskBytes = []byte(Mask)
)

// Tokens is s with every platform token masked. The result is exactly as long as s.
func Tokens(s string) string {
	if !strings.Contains(s, Prefix) {
		return s
	}
	return token.ReplaceAllLiteralString(s, Mask)
}

// TokensBytes is b with every platform token masked, in place, and answers how many it masked.
// b keeps its length.
func TokensBytes(b []byte) int {
	if !bytes.Contains(b, []byte(Prefix)) {
		return 0
	}
	found := token.FindAllIndex(b, -1)
	for _, m := range found {
		copy(b[m[0]:m[1]], maskBytes)
	}
	return len(found)
}

// Matches are the [start, end) byte ranges of every token in b.
func Matches(b []byte) [][]int {
	if !bytes.Contains(b, []byte(Prefix)) {
		return nil
	}
	return token.FindAllIndex(b, -1)
}
