package selection

import (
	"strings"
	"unicode"
)

// Format is one group in the compact text form (Java
// EventSelectionGrammar.format): path=value, path^=value, path? and !path,
// separated by spaces; a value with a space or a quote, or an empty one, is
// quoted.
func Format(group []Condition) string {
	parts := make([]string, 0, len(group))
	for _, c := range group {
		switch c.Op {
		case Exact:
			parts = append(parts, c.Path+"="+quoteIfNeeded(c.Value))
		case Prefix:
			parts = append(parts, c.Path+"^="+quoteIfNeeded(c.Value))
		case Exists:
			parts = append(parts, c.Path+"?")
		case Absent:
			parts = append(parts, "!"+c.Path)
		}
	}
	return strings.Join(parts, " ")
}

// Describe is a one-line reading of a whole selection (Java
// EventSelectionGrammar.describe): "EntityTransitioned when
// entities[].status=VERIFIED or …".
func Describe(s Selection) string {
	if s.Unconditional() {
		return s.Event
	}
	groups := make([]string, 0, len(s.When))
	for _, g := range s.When {
		if len(s.When) > 1 {
			groups = append(groups, "("+Format(g)+")")
		} else {
			groups = append(groups, Format(g))
		}
	}
	return s.Event + " when " + strings.Join(groups, " or ")
}

func quoteIfNeeded(v string) string {
	plain := v != ""
	for _, r := range v {
		if javaWhitespace(r) || r == '"' {
			plain = false
			break
		}
	}
	if plain {
		return v
	}
	return `"` + strings.ReplaceAll(strings.ReplaceAll(v, `\`, `\\`), `"`, `\"`) + `"`
}

// javaWhitespace is Java's Character.isWhitespace.
func javaWhitespace(r rune) bool {
	switch r {
	case 0xa0, 0x2007, 0x202f, 0x85:
		return false
	case 0x1c, 0x1d, 0x1e, 0x1f:
		return true
	}
	return unicode.IsSpace(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Zs)
}

const (
	operatorCharacters = "=^?!\""
	forms              = "path=value, path^=value, path? or !path"
)

// ParseText builds a whole selection from the text form of its groups (Java
// EventSelectionGrammar.parse).
func ParseText(event string, groups []string) (Selection, error) {
	when := make([][]Condition, 0, len(groups))
	for _, g := range groups {
		group, err := ParseGroup(g)
		if err != nil {
			return Selection{}, err
		}
		when = append(when, group)
	}
	return New(event, when)
}

// ParseGroup reads one group of the text form (Java
// EventSelectionGrammar.parseGroup).
func ParseGroup(text string) ([]Condition, error) {
	tokens, err := tokens(text)
	if err != nil {
		return nil, err
	}
	if len(tokens) == 0 {
		return nil, fail("a group is empty; give conditions such as 'status=VERIFIED', or no group to match every event.")
	}
	if len(tokens) > MaxConditions {
		return nil, fail("'%s' has %d conditions; the most is %d.", strings.TrimFunc(text, javaWhitespace), len(tokens), MaxConditions)
	}
	out := make([]Condition, 0, len(tokens))
	for _, t := range tokens {
		c, err := tokenCondition(t)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

func usage(token, reason string) error { return &Error{Message: "'" + token + "' " + reason} }

func tokens(text string) ([]string, error) {
	var out []string
	var cur strings.Builder
	inToken, inQuotes := false, false
	runes := []rune(text)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		if inQuotes {
			cur.WriteRune(c)
			if c == '\\' && i+1 < len(runes) {
				i++
				cur.WriteRune(runes[i])
			} else if c == '"' {
				inQuotes = false
			}
			continue
		}
		if javaWhitespace(c) {
			if inToken {
				out = append(out, cur.String())
				cur.Reset()
				inToken = false
			}
			continue
		}
		inToken = true
		cur.WriteRune(c)
		inQuotes = c == '"'
	}
	if inQuotes {
		return nil, usage(cur.String(), "has a quote that is not closed.")
	}
	if inToken {
		out = append(out, cur.String())
	}
	return out, nil
}

func tokenCondition(token string) (Condition, error) {
	if path, ok := strings.CutPrefix(token, "!"); ok {
		if path == "" {
			return Condition{}, usage(token, "names no path. !path asks that the path is absent.")
		}
		if strings.ContainsAny(path, operatorCharacters) {
			return Condition{}, usage(token, "is not a condition. !path takes a path alone, and asks that it is absent.")
		}
		return checked(token, path, Absent, "")
	}
	end := strings.IndexAny(token, operatorCharacters)
	if end < 0 {
		end = len(token)
	}
	path, rest := token[:end], token[end:]
	if path == "" {
		return Condition{}, usage(token, "names no path. Write "+forms+".")
	}
	if rest == "" {
		return Condition{}, usage(token, "has no operator. Write "+forms+".")
	}
	if strings.HasPrefix(rest, "?") {
		if len(rest) > 1 {
			return Condition{}, usage(token, "has text after the ?. path? stands alone: it asks that the path is present.")
		}
		return checked(token, path, Exists, "")
	}
	var op Op
	var raw string
	switch {
	case strings.HasPrefix(rest, "^="):
		op, raw = Prefix, rest[2:]
	case strings.HasPrefix(rest, "=") && !strings.HasPrefix(rest, "=="):
		op, raw = Exact, rest[1:]
	default:
		return Condition{}, usage(token, "has an operator this grammar does not know. Write "+forms+".")
	}
	if raw == "" {
		return Condition{}, usage(token, "has an empty value. To match an empty string, write "+path+"=\"\".")
	}
	v, err := tokenValue(token, raw)
	if err != nil {
		return Condition{}, err
	}
	return checked(token, path, op, v)
}

func checked(token, path string, op Op, value string) (Condition, error) {
	c, err := NewCondition(path, op, value)
	if err != nil {
		return Condition{}, usage(token, "is not valid: "+err.Error())
	}
	return c, nil
}

func tokenValue(token, raw string) (string, error) {
	if !strings.HasPrefix(raw, `"`) {
		if strings.Contains(raw, `"`) {
			return "", usage(token, `has a quote inside the value. Quote the whole value: title="two words".`)
		}
		return raw, nil
	}
	var v strings.Builder
	r := []rune(raw)
	i := 1
	for ; i < len(r); i++ {
		c := r[i]
		if c == '\\' && i+1 < len(r) && (r[i+1] == '"' || r[i+1] == '\\') {
			i++
			v.WriteRune(r[i])
		} else if c == '"' {
			break
		} else {
			v.WriteRune(c)
		}
	}
	if i >= len(r) {
		return "", usage(token, "has a quote that is not closed.")
	}
	if i != len(r)-1 {
		return "", usage(token, "has text after the closing quote.")
	}
	return v.String(), nil
}
