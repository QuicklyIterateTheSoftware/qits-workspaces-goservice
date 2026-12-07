package drain

import (
	"crypto/x509"
	"net/http"
	"time"
)

// HasRule reports whether a route pattern has its rule.
func HasRule(pattern string) bool { _, ok := rules[pattern]; return ok }

// Rules is the number of rules.
func Rules() int { return len(rules) }

// StreamRetry sets the pause before the Java global stream is opened again.
func StreamRetry(d time.Duration) { javaStreamRetry = d }

// MergeJSON is mergeJSON.
func MergeJSON(goBody, javaBody []byte, javaFirst bool) ([]byte, error) {
	return mergeJSON(goBody, javaBody, javaFirst)
}

// JavaTransport is javaTransport.
func JavaTransport(roots *x509.CertPool) http.RoundTripper { return javaTransport(roots) }
