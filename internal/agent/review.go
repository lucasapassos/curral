//go:build agent

package agent

import (
	"encoding"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lucasapassos/curral/internal/agentapi"
	"github.com/lucasapassos/curral/internal/docs"
)

// A person may approve only what they were shown in full. The proposal
// therefore shows the whole document for a create and, for an update, a
// line diff of every field that will be written; it is never cut. A change
// whose rendering does not fit what the channel shows in one proposal is
// refused (agentapi.ErrProposalTooLarge) before it is stored, and the model
// is told to propose something smaller.
//
// Both views come from one canonical rendering of a docs.Doc, built by
// walking the struct, so a field added to the document schema is rendered
// without anyone remembering to add it here (TestCanonicalRendersEveryField
// fails otherwise). Characters that would not show, or would show as
// something else, are written as escapes (reveal).

// proposalParts is how many channel messages (Markup.MaxLen each) a proposal
// may take. Slack's SendProposal lays the text out in section blocks of
// 3000 bytes, up to 49 before it cuts, in one message; Telegram's sends the
// parts that do not fit 4096 as messages of their own above the one with the
// buttons. Three messages' worth keeps far below Slack's cut and leaves
// Telegram's proposal a few messages long at most.
const proposalParts = 3

// proposalBudget is the longest proposal text, in bytes, a channel with
// this Markup is handed.
func proposalBudget(mk agentapi.Markup) int { return proposalParts * mk.MaxLen }

// reviewBlock wraps before channel splitting, so every continuation carries
// its own prefix and cannot look like a separate field or diff line.
func reviewBlock(mk agentapi.Markup, text string) string {
	const maxLine = 2800 // leaves room for a Slack section's fences
	const continuation = "  | (continued) "
	var out strings.Builder
	for i, line := range strings.Split(text, "\n") {
		if i > 0 {
			out.WriteByte('\n')
		}
		for len(mk.Pre(line)) > maxLine {
			// The channel encoders expand a character to at most five bytes
			// per source byte for this preformatted text.
			cut := (maxLine - 32) / 5
			for !utf8.RuneStart(line[cut]) {
				cut--
			}
			out.WriteString(line[:cut])
			out.WriteByte('\n')
			line = continuation + line[cut:]
		}
		out.WriteString(line)
	}
	return mk.Pre(out.String())
}

func reviewTitle(mk agentapi.Markup, label, title string) string {
	title = reveal(title, true)
	if strings.ContainsAny(title, "`*_~") || len(mk.Escape(title)) > 1000 {
		return mk.Escape(label) + "\n" + reviewBlock(mk, title)
	}
	return mk.Escape(label+" ") + mk.Bold(mk.Escape(title))
}

// diffContext is how many unchanged lines are shown around each change.
const diffContext = 2

// maxDiffCells caps the work of the line diff (lines of the old version
// times lines of the new, once the common start and end are set aside): a
// change spread that wide could not be reviewed in a chat anyway.
const maxDiffCells = 4_000_000

// serverFields are the document fields the server sets on every write
// (docs.Doc: author, author namespace, timestamps, updated_by) and the id, which a proposal
// shows on a line of its own. Nothing a proposal carries can set them, so
// they are not part of what is reviewed.
var serverFields = map[string]bool{
	"id":                                  true,
	"header.author":                       true,
	"header.author_namespace.auth_method": true,
	"header.author_namespace.issuer":      true,
	"header.author_namespace.actor":       true,
	"header.created_at":                   true,
	"header.updated_at":                   true,
	"header.updated_by":                   true,
}

// canonicalLines renders the writer's fields of d, one per line, in the
// struct's order: "path: value" for a one-line string or a scalar, "path:"
// followed by "  | line" for a multi-line string and "  - item" for a list
// of strings, and path[n].field for lists of structs. Empty fields are left
// out. Every value goes through reveal, so a value can neither hide
// characters nor pass for another line (a newline in a one-line value is
// shown as \n; the lines of a multi-line value are marked with "|").
func canonicalLines(d docs.Doc) []string {
	var out []string
	renderValue("", reflect.ValueOf(d), &out)
	return out
}

var (
	jsonMarshaler = reflect.TypeFor[json.Marshaler]()
	textMarshaler = reflect.TypeFor[encoding.TextMarshaler]()
)

func renderValue(path string, v reflect.Value, out *[]string) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			renderValue(path, v.Elem(), out)
		}
		return
	case reflect.String:
		renderString(path, v.String(), out)
		return
	case reflect.Struct:
		if path == "" || !(v.Type().Implements(jsonMarshaler) || v.Type().Implements(textMarshaler)) {
			t := v.Type()
			for i := range t.NumField() {
				f := t.Field(i)
				name := jsonName(f)
				if name == "" {
					continue
				}
				p := name
				if path != "" {
					p = path + "." + name
				}
				if serverFields[p] {
					continue
				}
				renderValue(p, v.Field(i), out)
			}
			return
		}
	case reflect.Slice, reflect.Array:
		if v.Len() == 0 {
			return
		}
		if v.Type().Elem().Kind() == reflect.String {
			*out = append(*out, path+":")
			for i := range v.Len() {
				*out = append(*out, "  - "+reveal(v.Index(i).String(), true))
			}
			return
		}
		for i := range v.Len() {
			renderValue(fmt.Sprintf("%s[%d]", path, i+1), v.Index(i), out)
		}
		return
	}
	// Anything else (numbers, booleans, maps, a struct with its own JSON
	// form) as its JSON, unless it is the zero value.
	if v.IsZero() {
		return
	}
	b, err := json.Marshal(v.Interface())
	if err != nil {
		b = []byte(fmt.Sprint(v.Interface()))
	}
	*out = append(*out, path+": "+reveal(string(b), true))
}

func renderString(path, s string, out *[]string) {
	if s == "" {
		return
	}
	if !strings.Contains(s, "\n") {
		*out = append(*out, path+": "+reveal(s, true))
		return
	}
	*out = append(*out, path+":")
	for _, l := range strings.Split(s, "\n") {
		*out = append(*out, "  | "+reveal(l, false))
	}
}

// jsonName is the field's name in the document's JSON, "" for a field that
// is not part of it.
func jsonName(f reflect.StructField) string {
	if !f.IsExported() {
		return ""
	}
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	switch name {
	case "-":
		return ""
	case "":
		return f.Name
	}
	return name
}

// reveal writes s so that what a person reads is what is stored: every
// character that does not show, or shows as something it is not, becomes
// an escape such as \u{202E}. That covers control characters, bidirectional
// overrides and isolates, zero-width and other format characters, variation
// selectors and the other default-ignorable code points (fillers that look
// blank), spaces other than U+0020, line and paragraph separators, private
// use, surrogates and unassigned code points. A newline in a one-line value
// (oneLine) is written \n, so a value cannot pass for a line of its own,
// and whitespace at the end of a line is escaped, so a change made only of
// it is visible.
func reveal(s string, oneLine bool) string {
	var b strings.Builder
	trail := len(strings.TrimRight(s, " \t"))
	for i, r := range s {
		switch {
		case i >= trail:
			fmt.Fprintf(&b, `\u{%04X}`, r)
		case r == '\n' && oneLine:
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteRune(r)
		case hiddenRune(r):
			fmt.Fprintf(&b, `\u{%04X}`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// hiddenRune reports whether r does not show as itself.
func hiddenRune(r rune) bool {
	switch {
	case r == ' ':
		return false
	case r == unicode.ReplacementChar:
		return true // an invalid byte, or the character standing for one
	case unicode.In(r, unicode.Cc, unicode.Cf, unicode.Co, unicode.Cs, unicode.Zl, unicode.Zp, unicode.Zs):
		return true
	case unicode.In(r, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point):
		return true
	case r == '⠀': // braille blank, a common invisible filler
		return true
	case !unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S):
		return true // unassigned
	}
	return false
}

// documentView is the complete canonical rendering of a document, for a
// create.
func documentView(d docs.Doc) string {
	return strings.Join(canonicalLines(d), "\n")
}

// deleteView identifies a document to delete: its title and what it is
// about, the description cut short (nothing of it is written).
func deleteView(d docs.Doc) string {
	var lines []string
	add := func(k, v string) {
		if strings.TrimSpace(v) != "" {
			lines = append(lines, k+": "+reveal(v, true))
		}
	}
	add("title", d.Header.Title)
	add("description", truncate(d.Header.Description, 300))
	add("tables", strings.Join(d.Context.Tables, ", "))
	add("schemas", strings.Join(d.Context.Schemas, ", "))
	add("author", d.Header.Author)
	if !d.Header.UpdatedAt.IsZero() {
		add("updated", d.Header.UpdatedAt.UTC().Format("2006-01-02 15:04 UTC"))
	}
	return strings.Join(lines, "\n")
}

// diffView is a line diff of the canonical renderings of the stored (old)
// and proposed (next) documents: every removed line marked "- ", every
// added one "+ ", diffContext unchanged lines around each change marked
// "  ", and each run of unchanged lines left out marked "@@ … @@" (no
// rendered line can start with "@"). ok is false when the change is too
// spread out to compute (maxDiffCells).
func diffView(old, next docs.Doc) (string, bool) {
	a, b := canonicalLines(old), canonicalLines(next)
	ops, ok := diffLines(a, b)
	if !ok {
		return "", false
	}
	changed := false
	for _, o := range ops {
		if o.op != ' ' {
			changed = true
			break
		}
	}
	if !changed {
		return "(no field changes)", true
	}
	// Which unchanged lines are shown: those within diffContext of a change.
	show := make([]bool, len(ops))
	for i, o := range ops {
		if o.op == ' ' {
			continue
		}
		for j := max(0, i-diffContext); j <= min(len(ops)-1, i+diffContext); j++ {
			show[j] = true
		}
	}
	var out []string
	for i := 0; i < len(ops); {
		if show[i] {
			out = append(out, string(ops[i].op)+" "+ops[i].line)
			i++
			continue
		}
		j := i
		for j < len(ops) && !show[j] {
			j++
		}
		marker := fmt.Sprintf("@@ %d unchanged line%s", j-i, plural(j-i))
		// The next shown line may be part of a multi-line value or a list;
		// name the field it belongs to.
		if j < len(ops) {
			if field := ownerField(ops, j); field != "" {
				marker += ", in " + field
			}
		}
		out = append(out, marker+" @@")
		i = j
	}
	return strings.Join(out, "\n"), true
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// ownerField is the field a continuation line ("  | " or "  - ") at ops[i]
// belongs to: the closest field line above it in the same version, "" when
// ops[i] is a field line itself.
func ownerField(ops []diffOp, i int) string {
	if !strings.HasPrefix(ops[i].line, "  ") {
		return ""
	}
	side := ops[i].op
	for k := i - 1; k >= 0; k-- {
		o := ops[k]
		if side != ' ' && o.op != ' ' && o.op != side {
			continue // a line of the other version
		}
		if !strings.HasPrefix(o.line, "  ") {
			return strings.TrimSuffix(o.line, ":")
		}
	}
	return ""
}

type diffOp struct {
	op   byte // ' ' unchanged, '-' removed, '+' added
	line string
}

// diffLines is a longest-common-subsequence line diff of a and b. The
// common start and end are matched first; ok is false when what is left
// would take more than maxDiffCells to compare.
func diffLines(a, b []string) ([]diffOp, bool) {
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	ma, mb := a[pre:len(a)-suf], b[pre:len(b)-suf]
	if len(ma)*len(mb) > maxDiffCells {
		return nil, false
	}
	var ops []diffOp
	for _, l := range a[:pre] {
		ops = append(ops, diffOp{' ', l})
	}
	// lcs[i][j] is the length of the LCS of ma[i:] and mb[j:].
	n, m := len(ma), len(mb)
	lcs := make([][]int32, n+1)
	for i := range lcs {
		lcs[i] = make([]int32, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if ma[i] == mb[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	i, j := 0, 0
	for i < n || j < m {
		switch {
		case i < n && j < m && ma[i] == mb[j]:
			ops = append(ops, diffOp{' ', ma[i]})
			i++
			j++
		case j < m && (i == n || lcs[i][j+1] > lcs[i+1][j]):
			ops = append(ops, diffOp{'+', mb[j]})
			j++
		default:
			ops = append(ops, diffOp{'-', ma[i]})
			i++
		}
	}
	for _, l := range a[len(a)-suf:] {
		ops = append(ops, diffOp{' ', l})
	}
	return ops, true
}
