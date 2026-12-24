// Package enum turns the texts the service stores and counts with into the
// values of the document's enums.
package enum

// Of is the value of the document's enum that a stored text names. One the
// document lacks is no value, and an answer with it is a 500, not a word the
// document does not have.
func Of[E any](parse func(string) (E, error), text string) E {
	e, _ := parse(text)
	return e
}

// Ptr is Of, nil for nil.
func Ptr[E any](parse func(string) (E, error), text *string) *E {
	if text == nil {
		return nil
	}
	e := Of(parse, *text)
	return &e
}

// Or is what p points to, and the zero value for nil.
func Or[T any](p *T) T {
	if p == nil {
		var none T
		return none
	}
	return *p
}

// Set is true as an optional field sends it, and nothing for false.
func Set(v bool) *bool {
	if !v {
		return nil
	}
	return &v
}
