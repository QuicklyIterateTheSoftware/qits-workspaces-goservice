// Package reqbody reads a JSON request body the way the Java service's
// Jackson does (unknown fields ignored, an empty body is no object), bounded,
// and answers a body it cannot read.
package reqbody

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apijson"
)

// Max bounds a JSON request body.
const Max = 1 << 20

// Decode reads the body into v. An empty body leaves v as it is and answers
// false for present. A body over max is 413, one that is not JSON of v's
// shape 400; both are answered here, and ok is false.
func Decode(w http.ResponseWriter, r *http.Request, max int64, v any) (present, ok bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			apijson.Write(w, http.StatusRequestEntityTooLarge, apijson.Problem{Message: "The request body is too large."})
			return false, false
		}
		apijson.Write(w, http.StatusBadRequest, apijson.Problem{Message: "The request body could not be read."})
		return false, false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return false, true
	}
	if err := json.Unmarshal(raw, v); err != nil {
		apijson.Write(w, http.StatusBadRequest, apijson.Problem{Message: "The request body is not valid JSON for this request."})
		return false, false
	}
	return true, true
}
