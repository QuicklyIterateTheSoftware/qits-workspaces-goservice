package daemonproxy

import (
	"net/http"
	"testing"
	"unicode/utf8"
)

func TestWholeCharacters(t *testing.T) {
	// Split a 3-byte Euro sign (€ = E2 82 AC) and a 4-byte rocket (🚀 = F0 9F 9A 80).
	euro := []byte("€")
	rocket := []byte("🚀")

	w, cut := wholeCharacters("hi" + string(euro[:2]))
	if w != "hi" || cut != string(euro[:2]) {
		t.Fatalf("split 3-byte: whole=%q cut=%x", w, cut)
	}
	w, cut = wholeCharacters(cut + string(euro[2:]) + string(rocket[:1]))
	if w != "€" || cut != string(rocket[:1]) {
		t.Fatalf("complete 3-byte + split 4-byte: whole=%q cut=%x", w, cut)
	}
	w, cut = wholeCharacters(cut + string(rocket[1:]))
	if w != "🚀" || cut != "" {
		t.Fatalf("complete 4-byte: whole=%q cut=%x", w, cut)
	}

	// Invalid bytes become replacement runes while preserving trailing incomplete sequence.
	w, cut = wholeCharacters(string([]byte{0xff, 'a', euro[0]}))
	if w != string(utf8.RuneError)+"a" || cut != string(euro[:1]) {
		t.Fatalf("invalid byte: whole=%q cut=%x", w, cut)
	}
}

func TestIsServiceURLOverride(t *testing.T) {
	allowed := map[string]string{
		"QITS_WORKSPACES_URL": "https://workspaces.dev.test",
		"QITS_PROJECTS_URL":   "http://127.0.0.1:8081",
		"QITS_RELEASE_URL":    "https://release.dev.test",
		"QITS_EVENTS_URL":     "https://events.dev.test",
		"QITS_URL_SYSTEM":     "https://system.dev.test",
	}
	for k, v := range allowed {
		if !isServiceURLOverride(k, v) {
			t.Errorf("%s=%s should be allowed", k, v)
		}
	}
	denied := map[string]string{
		"QITS_RESOURCE_DB_URL":             "postgres://u:p@db/x",
		"QITS_RESOURCE_EVENTSTREAM_URL":    "https://u:p@db/x",
		"QITS_TRUST_ANCHORS_URL":           "https://certificates.qits.test/anchors",
		"QITS_WORKLOAD_CERTIFICATE_URL":    "https://certificates.qits.test/wl",
		"QITS_WORKSPACES_RELEASE_URL":      "https://release.qits.test",
		"QITS_PROJECTS_URL":                "https://user:pass@projects.test",
		"QITS_EVENTS_URL":                  "ftp://events.test",
		"QITS_TOKEN":                       "https://not-a-url-var.test",
		"OTHER_URL":                        "https://other.test",
	}
	for k, v := range denied {
		if isServiceURLOverride(k, v) {
			t.Errorf("%s=%s should be denied", k, v)
		}
	}
}

func TestOffersBearerProtocol(t *testing.T) {
	hdr := func(vals ...string) http.Header {
		h := http.Header{}
		for _, v := range vals {
			h.Add("Sec-WebSocket-Protocol", v)
		}
		return h
	}
	if offersBearerProtocol(http.Header{}) {
		t.Fatal("empty header should not offer bearer")
	}
	if !offersBearerProtocol(hdr("qits.bearer")) {
		t.Fatal("single qits.bearer should match")
	}
	if !offersBearerProtocol(hdr("other, qits.bearer")) {
		t.Fatal("comma-separated qits.bearer should match")
	}
	if offersBearerProtocol(hdr("qits.other")) {
		t.Fatal("qits.other should not match")
	}
}
