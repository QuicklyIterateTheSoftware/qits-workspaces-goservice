package lifecycle

import "regexp"

// refGrammar is the ids a lookup puts in a path: a qualified id such as
// qits-123 or qits-ci-service-rr-7, or a uuid. It holds no '.', '/', '%' or
// space, so no ref can change the path of a call made with the service's
// bearer ("." and ".." are not escaped by url.PathEscape).
var refGrammar = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,199}$`)

// PathRef tells whether ref may be a path segment of a call to another service.
func PathRef(ref string) bool { return refGrammar.MatchString(ref) }
