package daemonhost

import (
	"strconv"
	"strings"
)

// ReleasedSince compares two release versions (2026.1222.221838) by their numbers. A version that is
// none, such as a development build's, is not since anything.
func ReleasedSince(version, since string) bool {
	v, w := strings.Split(version, "."), strings.Split(since, ".")
	if len(v) != len(w) {
		return false
	}
	order := 0
	for i := range v {
		a, errA := strconv.Atoi(v[i])
		b, errB := strconv.Atoi(w[i])
		if errA != nil || errB != nil {
			return false
		}
		if order == 0 {
			order = a - b
		}
	}
	return order >= 0
}
