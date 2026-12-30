package engine

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

type tokKind int

const (
	tokWord   tokKind = iota // bare identifier or keyword
	tokQuoted                // "quoted identifier"
	tokString                // 'string'
	tokPunct                 // single char
	tokNumber                // numeric literal
	tokOther
)

type token struct {
	kind tokKind
	text string // identifier text (unquoted) or punct char
	up   string // upper-cased text for ASCII bare words only
	pos  int    // byte offset of the token start
	end  int    // byte offset just past the token
}

// tokenize is a minimal SQL lexer: enough to find statement keywords and
// object names. It understands comments, strings and quoted identifiers so
// keywords inside them are never matched.
//
// ok is false when the input uses lexical constructs this lexer does not model
// exactly like DuckDB's parser (such as dollar-quoted strings, lone CR in
// a line comment, or Unicode whitespace outside quotes and comments). Those
// could make it see a different statement than DuckDB executes, so callers
// must fail closed.
func tokenize(s string) (out []token, ok bool) {
	if !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
		return nil, false
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f':
			i++
		case c == '-' && i+1 < len(s) && s[i+1] == '-':
			for i < len(s) && s[i] != '\n' && s[i] != '\r' {
				i++
			}
			if i < len(s) && s[i] == '\r' {
				if i+1 >= len(s) || s[i+1] != '\n' {
					return out, false
				}
				i += 2
			}
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return out, false
			}
			if strings.Contains(s[i+2:i+2+end], "/*") {
				return out, false // nested comment
			}
			i += end + 4
		case c == '$':
			// Only positional and ASCII named parameters are supported.
			start := i
			i++
			if i == len(s) || !isWordByte(s[i]) && !isDigit(s[i]) {
				return out, false
			}
			named := isWordByte(s[i])
			for i < len(s) && (isDigit(s[i]) || named && isWordByte(s[i])) {
				i++
			}
			if i < len(s) && (s[i] == '$' || isWordByte(s[i]) || s[i] >= utf8.RuneSelf) {
				return out, false
			}
			out = append(out, token{kind: tokOther, text: s[start:i], pos: start, end: i})
		case (c == 'u' || c == 'U') && i+2 < len(s) && s[i+1] == '&' && (s[i+2] == '\'' || s[i+2] == '"'):
			return out, false
		case c == '\'' || c == '"':
			if c == '\'' && len(out) > 0 {
				// E'...' strings honour backslash escapes.
				if prev := out[len(out)-1]; prev.kind == tokWord && prev.up == "E" && prev.end == i {
					return out, false
				}
			}
			start := i
			var b strings.Builder
			closed := false
			i++
			for i < len(s) {
				if s[i] == c {
					if i+1 < len(s) && s[i+1] == c {
						b.WriteByte(c)
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				b.WriteByte(s[i])
				i++
			}
			if !closed {
				return out, false
			}
			k := tokQuoted
			if c == '\'' {
				k = tokString
			}
			out = append(out, token{kind: k, text: b.String(), pos: start, end: i})
		case isWordByte(c) || c >= utf8.RuneSelf:
			start := i
			ascii := true
		word:
			for i < len(s) {
				b := s[i]
				switch {
				case isWordByte(b) || isDigit(b) || b == '$':
					i++
				case b >= utf8.RuneSelf:
					r, size := utf8.DecodeRuneInString(s[i:])
					if !isUnicodeWordRune(r) {
						return out, false
					}
					ascii = false
					i += size
				default:
					break word
				}
			}
			w := s[start:i]
			t := token{kind: tokWord, text: w, pos: start, end: i}
			if ascii {
				t.up = strings.ToUpper(w)
			}
			out = append(out, t)
		case isDigit(c) || (c == '.' && i+1 < len(s) && isDigit(s[i+1])):
			start := i
			i = scanNumber(s, i)
			out = append(out, token{kind: tokNumber, text: s[start:i], pos: start, end: i})
		case strings.IndexByte("().,;", c) >= 0:
			out = append(out, token{kind: tokPunct, text: string(c), pos: i, end: i + 1})
			i++
		case strings.IndexByte("[]{}+-*/%<>=!~^|&:#@?", c) >= 0:
			// Their contents are opaque to the statement-prefix parser.
			out = append(out, token{kind: tokOther, text: string(c), pos: i, end: i + 1})
			i++
		default:
			return out, false
		}
	}
	return out, true
}

// scanNumber returns the end of the numeric literal starting at i:
// decimal digits with an optional fraction and exponent, or a base-prefixed
// integer, all with optional _ separators.
func scanNumber(s string, i int) int {
	digits := func() {
		for i < len(s) && (isDigit(s[i]) || s[i] == '_') {
			i++
		}
	}
	if s[i] == '0' && i+1 < len(s) {
		var digits string
		switch s[i+1] {
		case 'x', 'X':
			digits = "0123456789abcdefABCDEF_"
		case 'o', 'O':
			digits = "01234567_"
		case 'b', 'B':
			digits = "01_"
		}
		if digits != "" {
			i += 2
			for i < len(s) && strings.IndexByte(digits, s[i]) >= 0 {
				i++
			}
			return i
		}
	}
	digits()
	if i < len(s) && s[i] == '.' {
		i++
		digits()
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		j := i + 1
		if j < len(s) && (s[j] == '+' || s[j] == '-') {
			j++
		}
		if j < len(s) && isDigit(s[j]) {
			i = j
			digits()
		}
	}
	return i
}

// RedactSQL replaces string and numeric literals with ? and drops comments,
// keeping the statement's shape for audit logs without the values (which may
// be personal data). ok is false when the SQL uses constructs the tokenizer
// cannot read safely; callers should then log only a hash.
func RedactSQL(q string) (string, bool) {
	toks, ok := tokenize(q)
	if !ok {
		return "", false
	}
	var b strings.Builder
	prev := 0
	for _, t := range toks {
		gap := q[prev:t.pos]
		if strings.TrimSpace(gap) != "" {
			gap = " " // a comment: drop it
		}
		b.WriteString(gap)
		switch t.kind {
		case tokString, tokNumber:
			b.WriteByte('?')
		default:
			b.WriteString(q[t.pos:t.end])
		}
		prev = t.end
	}
	return strings.TrimSpace(b.String()), true
}

func isWordByte(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isUnicodeWordRune(r rune) bool {
	// Hangul fillers, variation selectors and other default-ignorable
	// characters can be classified as letters or marks.
	return (unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsDigit(r)) &&
		!unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) &&
		!unicode.Is(unicode.Variation_Selector, r)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

type cursor struct {
	toks []token
	i    int
}

func (c *cursor) peek() token {
	if c.i < len(c.toks) {
		return c.toks[c.i]
	}
	return token{kind: tokOther}
}

// accept consumes the next token if it is one of the given keywords.
func (c *cursor) accept(words ...string) bool {
	t := c.peek()
	if t.kind != tokWord {
		return false
	}
	for _, w := range words {
		if t.up == w {
			c.i++
			return true
		}
	}
	return false
}

func (c *cursor) punct(text string) bool {
	if t := c.peek(); t.kind == tokPunct && t.text == text {
		c.i++
		return true
	}
	return false
}

func (c *cursor) identifier() bool {
	t := c.peek()
	if t.kind != tokWord && t.kind != tokQuoted {
		return false
	}
	c.i++
	return true
}

func (c *cursor) end() bool {
	if c.i == len(c.toks) {
		return true
	}
	return c.i == len(c.toks)-1 && c.punct(";")
}

// name reads a dotted identifier (1-3 parts).
func (c *cursor) name() ([]string, bool) {
	var parts []string
	for {
		t := c.peek()
		if t.kind != tokWord && t.kind != tokQuoted {
			return nil, false
		}
		parts = append(parts, t.text)
		c.i++
		if p := c.peek(); p.kind == tokPunct && p.text == "." {
			c.i++
			continue
		}
		break
	}
	if len(parts) > 3 {
		return nil, false
	}
	return parts, true
}

// stripExplain recognizes the supported EXPLAIN prefixes and returns the
// original statement suffix and whether the wrapper executes it.
func stripExplain(q string) (inner string, analyze, ok bool) {
	toks, lexOK := tokenize(q)
	if !lexOK {
		return "", false, false
	}
	c := &cursor{toks: toks}
	if !c.accept("EXPLAIN") {
		return "", false, false
	}
	analyze = c.accept("ANALYZE", "ANALYSE")
	if !analyze && c.punct("(") {
		format := false
		for {
			switch {
			case !analyze && c.accept("ANALYZE", "ANALYSE"):
				analyze = true
			case !format && c.accept("FORMAT") && c.accept("JSON"):
				format = true
			default:
				return "", false, false
			}
			if c.punct(")") {
				break
			}
			if !c.punct(",") {
				return "", false, false
			}
		}
	}
	t := c.peek()
	switch t.up {
	case "SELECT", "WITH", "VALUES", "FROM", "TABLE", "SHOW", "DESCRIBE", "DESC", "SUMMARIZE", "PIVOT", "UNPIVOT",
		"INSERT", "UPDATE", "DELETE", "MERGE", "TRUNCATE", "CREATE", "DROP", "ALTER", "COPY", "COMMENT":
		return q[t.pos:], analyze, true
	}
	return "", false, false
}

// secretMark tags a secret name so qualify renders it as "secret:<name>".
const secretMark = "\x00secret"

// schemaMark distinguishes a schema target from a table named "*".
const schemaMark = "\x00schema"

var objectKinds = []string{"TABLE", "VIEW", "SCHEMA", "SEQUENCE", "MACRO", "FUNCTION", "TYPE", "INDEX", "SECRET"}

// writeTargets finds the objects a DML/DDL statement writes, plus tables a
// COPY ... TO reads, and the statement verb it found. ok is false when the
// statement shape is not understood.
func writeTargets(q string) (verb string, targets, reads [][]string, ok bool) {
	toks, lexOK := tokenize(q)
	if !lexOK {
		return "", nil, nil, false
	}
	c := &cursor{toks: toks}
	if !c.skipWith() {
		return "", nil, nil, false
	}
	verb = c.peek().up
	targets, reads, ok = parseTarget(c)
	if !ok {
		return "", nil, nil, false
	}
	return verb, targets, reads, true
}

func (c *cursor) skipWith() bool {
	if !c.accept("WITH") {
		return true
	}
	c.accept("RECURSIVE")
	for {
		if !c.identifier() || (c.punct("(") && !c.columnList()) || !c.accept("AS") {
			return false
		}
		if c.accept("NOT") {
			if !c.accept("MATERIALIZED") {
				return false
			}
		} else {
			c.accept("MATERIALIZED")
		}
		if !c.skipParenthesized() {
			return false
		}
		if !c.punct(",") {
			return true
		}
	}
}

// columnList consumes identifier [, identifier] ... and the closing paren.
func (c *cursor) columnList() bool {
	for c.identifier() {
		if !c.punct(",") {
			return c.punct(")")
		}
	}
	return false
}

func (c *cursor) skipParenthesized() bool {
	if !c.punct("(") || c.punct(")") {
		return false
	}
	depth := 1
	for c.i < len(c.toks) {
		switch {
		case c.punct("("):
			depth++
		case c.punct(")"):
			depth--
			if depth == 0 {
				return true
			}
		case c.punct(";"):
			return false
		default:
			c.i++
		}
	}
	return false
}

// Statement verbs answered with a count (or nothing) rather than rows.
var countVerbs = map[string]bool{
	"INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true, "TRUNCATE": true,
	"CREATE": true, "DROP": true, "ALTER": true, "COMMENT": true, "COPY": true,
	"SET": true, "RESET": true, "USE": true, "VACUUM": true, "CHECKPOINT": true, "FORCE": true,
	"ANALYZE": true, "INSTALL": true, "LOAD": true, "ATTACH": true, "DETACH": true,
	"BEGIN": true, "START": true, "COMMIT": true, "END": true, "ROLLBACK": true, "ABORT": true,
	"EXPORT": true, "IMPORT": true, "PREPARE": true, "DEALLOCATE": true,
}

// ReturnsRows reports whether a statement's rows are its answer (SELECT,
// VALUES, SHOW, DESCRIBE, EXPLAIN, PRAGMA, CALL, a write with RETURNING...)
// rather than an update count (DML, DDL, SET...). It only guides how a
// client reads the result (Flight SQL's is_update), never what may run;
// when unsure it says true, which at worst shows a count as a one-row result.
func ReturnsRows(q string) bool {
	toks, _ := tokenize(q) // a partial token list still starts with the verb
	i := 0
	for i < len(toks) && toks[i].kind == tokPunct && toks[i].text == "(" {
		i++
	}
	if i < len(toks) && toks[i].kind == tokWord && toks[i].up == "WITH" {
		// WITH name [(columns)] AS [[NOT] MATERIALIZED] (body) [, ...] verb:
		// the verb is the first token after a closing parenthesis at depth 0
		// that is neither AS (after a column list) nor a comma.
		depth, verb := 0, -1
		for j := i + 1; j < len(toks) && verb < 0; j++ {
			t := toks[j]
			switch {
			case t.kind == tokPunct && t.text == "(":
				depth++
			case t.kind == tokPunct && t.text == ")":
				depth--
				if depth == 0 && j+1 < len(toks) {
					next := toks[j+1]
					if !(next.kind == tokWord && next.up == "AS") && !(next.kind == tokPunct && next.text == ",") {
						verb = j + 1
					}
				}
			}
		}
		if verb < 0 {
			return true
		}
		i = verb
	}
	if i >= len(toks) || toks[i].kind != tokWord || !countVerbs[toks[i].up] {
		return true
	}
	depth := 0
	for _, t := range toks[i:] {
		switch {
		case t.kind == tokPunct && t.text == "(":
			depth++
		case t.kind == tokPunct && t.text == ")":
			depth--
		case depth == 0 && t.kind == tokWord && t.up == "RETURNING":
			return true
		}
	}
	return false
}

// targetName rejects bare words that could be modifiers or delimiters in a
// write prefix. Quoted names and components after a qualification dot are
// unambiguous here.
func (c *cursor) targetName() ([]string, bool) {
	switch c.peek().up {
	case "AS", "IF", "FROM", "INTO", "ONLY", "SET", "TABLE":
		return nil, false
	}
	return c.name()
}

func parseTarget(c *cursor) (targets, reads [][]string, ok bool) {
	switch c.peek().up {
	case "INSERT", "UPDATE", "DELETE", "MERGE", "TRUNCATE":
		verb := c.peek().up
		c.i++
		switch verb {
		case "INSERT":
			if c.accept("OR") && !c.accept("REPLACE", "IGNORE") || !c.accept("INTO") {
				return nil, nil, false
			}
		case "DELETE":
			if !c.accept("FROM") {
				return nil, nil, false
			}
		case "MERGE":
			if !c.accept("INTO") {
				return nil, nil, false
			}
		case "TRUNCATE":
			c.accept("TABLE")
		}
		n, ok := c.targetName()
		if !ok || !dmlTargetFollower(c, verb) {
			return nil, nil, false
		}
		return [][]string{n}, nil, true
	case "ALTER":
		c.i++
		if !c.accept("TABLE", "VIEW", "SEQUENCE") {
			return nil, nil, false
		}
		if c.accept("IF") && !c.accept("EXISTS") {
			return nil, nil, false
		}
		n, ok := c.targetName()
		if !ok {
			return nil, nil, false
		}
		targets = [][]string{n}
		// RENAME TO creates an object under the new name, in the same
		// catalog and schema. (RENAME COLUMN/CONSTRAINT do not.)
		if c.accept("RENAME") {
			if c.accept("TO") {
				to, ok := c.targetName()
				if !ok || len(to) != 1 || !c.end() {
					return nil, nil, false
				}
				targets = append(targets, append(slices.Clone(n[:len(n)-1]), to[0]))
			} else if !(c.accept("COLUMN", "CONSTRAINT") && c.identifier() && c.accept("TO") && c.identifier() && c.end()) {
				return nil, nil, false
			}
		} else if !c.accept("ADD", "DROP", "ALTER", "SET", "RESET", "RESTART") {
			return nil, nil, false
		}
		return targets, nil, true
	case "COMMENT":
		c.i++
		if !c.accept("ON") {
			return nil, nil, false
		}
		kind := c.peek().up
		if !c.accept("TABLE", "VIEW", "SEQUENCE", "MACRO", "COLUMN") {
			return nil, nil, false // e.g. INDEX: its table is not in the statement
		}
		n, ok := c.targetName()
		if !ok || !c.accept("IS") {
			return nil, nil, false
		}
		if kind == "COLUMN" {
			// [catalog.][schema.]table.column: the table is what changes.
			if len(n) < 2 {
				return nil, nil, false
			}
			n = n[:len(n)-1]
		}
		return [][]string{n}, nil, true
	case "CREATE":
		c.i++
		if c.accept("OR") && !c.accept("REPLACE") {
			return nil, nil, false
		}
		temp := c.accept("TEMP", "TEMPORARY")
		c.accept("PERSISTENT")
		c.accept("UNIQUE")
		kind := c.peek().up
		if !c.accept(objectKinds...) {
			return nil, nil, false
		}
		if c.accept("IF") && !(c.accept("NOT") && c.accept("EXISTS")) {
			return nil, nil, false
		}
		n, ok := c.targetName()
		if !ok {
			return nil, nil, false
		}
		switch kind {
		case "INDEX":
			// The index lives on its table; that is what gets written.
			if !c.accept("ON") {
				return nil, nil, false
			}
			table, ok := c.targetName()
			if !ok || !c.punct("(") {
				return nil, nil, false
			}
			return [][]string{table}, nil, true
		case "SECRET":
			if len(n) != 1 || !c.punct("(") {
				return nil, nil, false
			}
			return [][]string{{secretMark, n[len(n)-1]}}, nil, true
		case "SCHEMA":
			if !c.end() {
				return nil, nil, false
			}
			return [][]string{append(n, schemaMark)}, nil, true
		case "TABLE", "VIEW":
			if !(c.punct("(") || c.accept("AS")) {
				return nil, nil, false
			}
		case "MACRO", "FUNCTION":
			if !c.punct("(") {
				return nil, nil, false
			}
		case "TYPE":
			if !c.accept("AS") {
				return nil, nil, false
			}
		case "SEQUENCE":
			if !c.end() && !c.accept("AS", "START", "INCREMENT", "MINVALUE", "MAXVALUE", "NO", "CYCLE") {
				return nil, nil, false
			}
		}
		if temp && len(n) == 1 {
			n = []string{"temp", "main", n[0]}
		}
		return [][]string{n}, nil, true
	case "DROP":
		c.i++
		kind := c.peek().up
		if !c.accept(objectKinds...) {
			return nil, nil, false
		}
		if c.accept("IF") && !c.accept("EXISTS") {
			return nil, nil, false
		}
		for {
			n, ok := c.targetName()
			if !ok {
				return nil, nil, false
			}
			switch kind {
			case "SECRET":
				n = []string{secretMark, n[len(n)-1]}
			case "SCHEMA":
				n = append(n, schemaMark)
			}
			targets = append(targets, n)
			if c.punct(",") {
				continue
			}
			c.accept("CASCADE", "RESTRICT")
			if !c.end() {
				return nil, nil, false
			}
			return targets, nil, true
		}
	case "COPY":
		c.i++
		if p := c.peek(); p.kind == tokPunct && p.text == "(" {
			// COPY (query) TO ...: the query's reads come from the plan.
			return nil, nil, c.skipParenthesized() && c.accept("TO")
		}
		n, ok := c.targetName()
		if !ok || (c.punct("(") && !c.columnList()) {
			return nil, nil, false
		}
		switch {
		case c.accept("FROM"):
			return [][]string{n}, nil, true
		case c.accept("TO"):
			return nil, [][]string{n}, true
		}
	}
	return nil, nil, false
}

func dmlTargetFollower(c *cursor, verb string) bool {
	switch verb {
	case "INSERT":
		if c.accept("AS") && !c.identifier() || c.accept("BY") && !c.accept("NAME", "POSITION") {
			return false
		}
		return c.punct("(") || c.accept("VALUES", "SELECT", "WITH", "FROM", "TABLE", "DEFAULT")
	case "UPDATE", "DELETE", "MERGE":
		if c.dmlTail(verb) {
			return true
		}
		c.accept("AS")
		return c.identifier() && c.dmlTail(verb)
	case "TRUNCATE":
		return c.end()
	}
	return false
}

func (c *cursor) dmlTail(verb string) bool {
	switch verb {
	case "UPDATE":
		return c.accept("SET")
	case "DELETE":
		return c.end() || c.accept("USING", "WHERE", "RETURNING")
	case "MERGE":
		return c.accept("USING")
	}
	return false
}
