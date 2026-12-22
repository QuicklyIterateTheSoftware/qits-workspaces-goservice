package daemonproxy

import "net/http"

// msgLeaderOnly refuses everyone else the way into a person's machine.
const msgLeaderOnly = "This workspace runs on a person's own machine; only that person may open it."

// withoutCookies keeps the caller's session from a person's machine, and that machine from
// setting one.
func withoutCookies(h http.Header) {
	h.Del("Cookie")
	h.Del("Set-Cookie")
}
