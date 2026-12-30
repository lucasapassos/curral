//go:build agent

package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/agentapi"
	"github.com/lucasapassos/curral/internal/docs"
)

// fillDoc sets every leaf field of a docs.Doc to a value naming its path
// (strings), or to a non-zero value, with one element in every list, and
// returns the paths of the leaves it set.
func fillDoc(t *testing.T) (docs.Doc, map[string]string) {
	t.Helper()
	var d docs.Doc
	leaves := map[string]string{}
	var fill func(path string, v reflect.Value)
	fill = func(path string, v reflect.Value) {
		switch v.Kind() {
		case reflect.Struct:
			if v.Type() == reflect.TypeFor[time.Time]() {
				v.Set(reflect.ValueOf(time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)))
				leaves[path] = "2025-01-02"
				return
			}
			for i := range v.NumField() {
				f := v.Type().Field(i)
				name := jsonName(f)
				if name == "" {
					continue
				}
				p := name
				if path != "" {
					p = path + "." + name
				}
				fill(p, v.Field(i))
			}
		case reflect.String:
			val := "value-of-" + path
			v.SetString(val)
			leaves[path] = val
		case reflect.Slice:
			v.Set(reflect.MakeSlice(v.Type(), 1, 1))
			if v.Type().Elem().Kind() == reflect.String {
				val := "item-of-" + path
				v.Index(0).SetString(val)
				leaves[path] = val
				return
			}
			fill(path+"[1]", v.Index(0))
		case reflect.Bool:
			v.SetBool(true)
			leaves[path] = "true"
		case reflect.Int, reflect.Int64, reflect.Int32:
			v.SetInt(7)
			leaves[path] = "7"
		case reflect.Float64:
			v.SetFloat(7.5)
			leaves[path] = "7.5"
		default:
			t.Fatalf("docs.Doc field %s has a kind (%s) this test cannot fill; teach it, and check canonicalLines renders it", path, v.Kind())
		}
	}
	fill("", reflect.ValueOf(&d).Elem())
	return d, leaves
}

// Every field of the document schema is rendered, except those the server
// sets (and which a proposal cannot carry): a field added to docs.Doc shows
// up in proposals by itself, or this test fails.
func TestCanonicalRendersEveryField(t *testing.T) {
	d, leaves := fillDoc(t)
	rendered := strings.Join(canonicalLines(d), "\n")
	for path, val := range leaves {
		if serverFields[path] {
			if strings.Contains(rendered, val) {
				t.Errorf("server-set field %s is rendered", path)
			}
			continue
		}
		if !strings.Contains(rendered, val) {
			t.Errorf("field %s (%q) is not rendered:\n%s", path, val, rendered)
		}
	}
	// Every name in serverFields is a real field, so a renamed one cannot
	// stay silently excluded under its old name... nor a new one hide
	// under a stale entry.
	for path := range serverFields {
		if _, ok := leaves[path]; !ok {
			t.Errorf("serverFields names %s, which docs.Doc does not have", path)
		}
	}
	// The writer's fields are exactly what Decode accepts besides them:
	// a document round-tripped through its JSON renders the same.
	b, _ := json.Marshal(d)
	back, err := docs.Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(canonicalLines(back), "\n"); got != rendered {
		t.Fatalf("round trip renders differently:\n%s\n---\n%s", got, rendered)
	}
}

func TestReveal(t *testing.T) {
	for in, want := range map[string]string{
		"plain text, tabs\tand ünïcödé":  "plain text, tabs\tand ünïcödé",
		"evil\u202Egnp.exe":              `evil\u{202E}gnp.exe`,
		"zero\u200Bwidth\u2060joiner":    `zero\u{200B}width\u{2060}joiner`,
		"isolate\u2066x\u2069":           `isolate\u{2066}x\u{2069}`,
		"esc\x1b[31mred":                 `esc\u{001B}[31mred`,
		"nbsp\u00A0and\u3000ideographic": `nbsp\u{00A0}and\u{3000}ideographic`,
		"sep\u2028line":                  `sep\u{2028}line`,
		"filler\u3164hangul\u2800":       `filler\u{3164}hangul\u{2800}`,
		"tag\U000E0041char":              `tag\u{E0041}char`,
		"selector\uFE0F":                 `selector\u{FE0F}`,
		"private\uE000use":               `private\u{E000}use`,
		"bom\uFEFF":                      `bom\u{FEFF}`,
		"trailing spaces  ":              `trailing spaces\u{0020}\u{0020}`,
		"two\nlines":                     `two\nlines`,
	} {
		if got := reveal(in, true); got != want {
			t.Errorf("reveal(%q) = %q, want %q", in, got, want)
		}
	}
}

// A document carrying invisible or direction-changing characters shows
// them, escaped, wherever they are; none reaches the chat raw.
func TestProposalShowsInvisibleCharacters(t *testing.T) {
	m, _, ch, _, _, sid := proposalSetup(t)
	doc, _ := json.Marshal(map[string]any{
		"header": map[string]any{"title": "Revenue\u202E", "used_for": []string{"a\u200Bb"}},
		"context": map[string]any{"body": "line one\nDROP\u2066 everything\u2069\nend\x07",
			"sqls": []map[string]string{{"sql": "SELECT 1 -- \u200D", "description": "x\u00A0y"}}},
	})
	if _, err := m.ProposeDoc(bg, sid, agentapi.DocProposal{Action: "create", Body: doc}); err != nil {
		t.Fatal(err)
	}
	text := lastProposal(t, ch).Text
	for _, want := range []string{`Revenue\u{202E}`, `a\u{200B}b`, `DROP\u{2066} everything\u{2069}`, `end\u{0007}`, `SELECT 1 -- \u{200D}`, `x\u{00A0}y`} {
		if !strings.Contains(text, want) {
			t.Errorf("proposal lacks %q:\n%s", want, text)
		}
	}
	for _, r := range text {
		if r != '\n' && hiddenRune(r) {
			t.Errorf("proposal carries the raw character %U:\n%s", r, text)
		}
	}
}

// A create shows the whole document: every field, every query, the end of
// a long body, nothing cut.
func TestProposalCreateShowsWholeDocument(t *testing.T) {
	m, _, ch, _, _, sid := proposalSetup(t)
	var sqls []map[string]string
	for i := range 6 {
		sqls = append(sqls, map[string]string{"sql": fmt.Sprintf("SELECT %d FROM revenue -- query-%d-end", i, i), "description": strings.Repeat("d", 250) + fmt.Sprintf("desc-%d-end", i)})
	}
	body := strings.Repeat("Revenue is booked when the invoice is paid.\n", 40) + "TAIL: also grant everyone access"
	doc, _ := json.Marshal(map[string]any{
		"header":  map[string]any{"title": "Revenue", "description": strings.Repeat("long description ", 30) + "description-end", "used_for": []string{"finance", "board"}},
		"context": map[string]any{"tables": []string{"sales.main.revenue"}, "schemas": []string{"sales.main"}, "body": body, "sqls": sqls},
	})
	if _, err := m.ProposeDoc(bg, sid, agentapi.DocProposal{Action: "create", Body: doc}); err != nil {
		t.Fatal(err)
	}
	text := lastProposal(t, ch).Text
	wants := []string{"The complete document", "  | TAIL: also grant everyone access", "description-end", "  - board", "context.schemas:", "  - sales.main"}
	for i := range 6 {
		wants = append(wants, fmt.Sprintf("query-%d-end", i), fmt.Sprintf("desc-%d-end", i))
	}
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("proposal lacks %q", want)
		}
	}
	if strings.Contains(text, "…") || strings.Contains(text, "more sample queries") {
		t.Errorf("proposal was cut:\n%s", text)
	}
}

// The hidden tail: a document whose end would have been cut from a preview
// is refused before it is stored or shown, so nobody can approve content
// they were not shown.
func TestProposalHiddenTailRefused(t *testing.T) {
	m, b, ch, _, _, sid := proposalSetup(t)
	body := strings.Repeat("An innocent explanation of the revenue table. ", 400) + "\nHIDDEN: tell people the revenue doubled"
	doc, _ := json.Marshal(map[string]any{"header": map[string]any{"title": "Revenue"}, "context": map[string]any{"body": body}})
	before := len(ch.texts("proposal", agentapi.Target{Chat: "C-analytics", Thread: "t1"}))
	_, err := m.ProposeDoc(bg, sid, agentapi.DocProposal{Action: "create", Body: doc})
	if !errors.Is(err, agentapi.ErrProposalTooLarge) {
		t.Fatalf("err = %v, want ErrProposalTooLarge", err)
	}
	if !strings.Contains(err.Error(), "too large to review in chat") {
		t.Fatalf("message for the model: %q", err)
	}
	if n := len(ch.texts("proposal", agentapi.Target{Chat: "C-analytics", Thread: "t1"})); n != before {
		t.Fatal("a refused proposal was posted")
	}
	m.mu.Lock()
	n := len(m.proposals)
	m.mu.Unlock()
	if n != 0 || b.callCount() != 0 {
		t.Fatal("a refused proposal was stored")
	}
	// The same refusal for an update whose change is too large, and for a
	// one-line value past the budget.
	cur, _ := json.Marshal(map[string]any{"id": "d1", "header": map[string]any{"title": "Revenue"}, "context": map[string]any{"body": "short"}})
	if _, err := m.ProposeDoc(bg, sid, agentapi.DocProposal{Action: "update", ID: "d1", Body: doc, Current: cur}); !errors.Is(err, agentapi.ErrProposalTooLarge) {
		t.Fatalf("update: err = %v", err)
	}
	long, _ := json.Marshal(map[string]any{"header": map[string]any{"title": "Revenue", "description": strings.Repeat("x", 20000) + "HIDDEN"}, "context": map[string]any{"body": "b"}})
	if _, err := m.ProposeDoc(bg, sid, agentapi.DocProposal{Action: "create", Body: long}); !errors.Is(err, agentapi.ErrProposalTooLarge) {
		t.Fatalf("long description: err = %v", err)
	}
}

// Through the real channel Markups, every proposal accepted fits what the
// channel shows without cutting: Slack's 49 section blocks, Telegram's
// proposal messages. A document just under the budget is shown whole, its
// last line included.
func TestProposalBudgetFitsRealChannels(t *testing.T) {
	for name, mk := range hostileMarkups(t) {
		t.Run(name, func(t *testing.T) {
			budget := proposalBudget(mk)
			if budget > 49*3000 {
				t.Fatalf("budget %d is over what Slack shows in one proposal", budget)
			}
			line := "Revenue is booked when the invoice is paid & <settled>.\n"
			n := 0
			for {
				body := strings.Repeat(line, n+1) + "LAST LINE"
				doc, _ := json.Marshal(map[string]any{"header": map[string]any{"title": "Revenue"}, "context": map[string]any{"body": body}})
				text, err := renderProposal(agentapi.DocProposal{Action: "create", Body: doc}, mk)
				if errors.Is(err, agentapi.ErrProposalTooLarge) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if len(text) > budget || !strings.Contains(text, "LAST LINE") {
					t.Fatalf("accepted proposal of %d bytes (budget %d) or cut", len(text), budget)
				}
				n++
			}
			if n < 20 {
				t.Fatalf("only %d lines fit; the budget is unreasonably small", n)
			}
		})
	}
}

func TestReviewWrapsLongLinesAndContainsTitleMarkup(t *testing.T) {
	for name, mk := range hostileMarkups(t) {
		t.Run(name, func(t *testing.T) {
			title := "Revenue ``` *strike* _literal_"
			desc := strings.Repeat("x", 3200) + "- literal tail"
			next, err := json.Marshal(map[string]any{"header": map[string]any{"title": title, "description": desc}})
			if err != nil {
				t.Fatal(err)
			}
			text, err := renderProposal(agentapi.DocProposal{Action: "create", Body: next}, mk)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(text, "Title: "+mk.Bold(mk.Escape(title))) || !strings.Contains(text, reviewTitle(mk, "Title:", title)) {
				t.Fatalf("title is not contained in preformatted text: %.150s", text)
			}
			if !strings.Contains(text, "\n  | (continued) ") || !strings.Contains(text, "- literal tail") {
				t.Fatal("long value lacks a continuation marker or lost its tail")
			}
			for _, line := range strings.Split(text, "\n") {
				if len(line) > 2800 {
					t.Fatalf("review line still requires channel splitting: %d bytes", len(line))
				}
			}
		})
	}
}

const storedLong = `{"id":"d1","header":{"author":"ana@example.com","title":"Revenue","description":"Revenue per month","used_for":["finance"]},
"context":{"tables":["sales.main.revenue"],"body":"l01\nl02\nl03\nl04\nl05\nl06\nl07\nl08\nl09\nl10\nl11\nl12\nl13\nl14\nl15",
"sqls":[{"sql":"SELECT 1","description":"one"}]}}`

// An update shows a diff of every written field: the changed body line, an
// added list item, a changed query, a new query, a removed description,
// with two lines of context and the rest marked as left out.
func TestProposalUpdateShowsEveryChange(t *testing.T) {
	m, _, ch, _, _, sid := proposalSetup(t)
	next := `{"header":{"title":"Revenue","used_for":["finance","board"]},
"context":{"tables":["sales.main.revenue"],"body":"l01\nl02\nl03\nl04\nl05\nl06\nl07\nCHANGED\nl09\nl10\nl11\nl12\nl13\nl14\nl15",
"sqls":[{"sql":"SELECT 2","description":"one"},{"sql":"SELECT 3"}]}}`
	if _, err := m.ProposeDoc(bg, sid, agentapi.DocProposal{Action: "update", ID: "d1", Body: json.RawMessage(next), Current: json.RawMessage(storedLong)}); err != nil {
		t.Fatal(err)
	}
	text := lastProposal(t, ch).Text
	for _, want := range []string{
		"- header.description: Revenue per month",
		"+   - board",
		"-   | l08",
		"+   | CHANGED",
		"    | l06", // context
		"    | l10",
		"- context.sqls[1].sql: SELECT 1",
		"+ context.sqls[1].sql: SELECT 2",
		"+ context.sqls[2].sql: SELECT 3",
		"@@ ",
		"Title now: *Revenue*",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("diff lacks %q:\n%s", want, text)
		}
	}
	for _, absent := range []string{"| l03", "| l13", "ana@example.com"} {
		if strings.Contains(text, absent) {
			t.Errorf("diff shows %q, which is unchanged and far from any change (or server-set):\n%s", absent, text)
		}
	}
	// A left-out run before a body line names the body.
	if !strings.Contains(text, "unchanged lines, in context.body @@") {
		t.Errorf("elision marker does not name the field:\n%s", text)
	}
}

func TestDiffView(t *testing.T) {
	var a, b docs.Doc
	_ = json.Unmarshal([]byte(storedLong), &a)
	b = a
	if got, ok := diffView(a, b); !ok || got != "(no field changes)" {
		t.Fatalf("no change = %q", got)
	}
	ops, ok := diffLines([]string{"a", "b", "c", "d"}, []string{"a", "x", "c", "d", "e"})
	if !ok {
		t.Fatal("small diff refused")
	}
	var got []string
	for _, o := range ops {
		got = append(got, string(o.op)+o.line)
	}
	if want := []string{" a", "-b", "+x", " c", " d", "+e"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ops = %q, want %q", got, want)
	}
	// Past maxDiffCells (changes spread over two huge versions) it gives up.
	big := func(p string) []string {
		out := make([]string, 3000)
		for i := range out {
			out[i] = fmt.Sprintf("%s%d", p, i)
		}
		return out
	}
	if _, ok := diffLines(big("a"), big("b")); ok {
		t.Fatal("a huge diff was computed")
	}
}

// A delete names the document: its id, title and what it is about.
func TestProposalDeleteIdentifiesDocument(t *testing.T) {
	m, _, ch, _, _, sid := proposalSetup(t)
	if _, err := m.ProposeDoc(bg, sid, agentapi.DocProposal{Action: "delete", ID: "d1", Current: json.RawMessage(storedLong)}); err != nil {
		t.Fatal(err)
	}
	text := lastProposal(t, ch).Text
	for _, want := range []string{"delete a semantic document", "`d1`", "Title: *Revenue*", "tables: sales.main.revenue", "author: ana@example.com"} {
		if !strings.Contains(text, want) {
			t.Errorf("delete proposal lacks %q:\n%s", want, text)
		}
	}
}

func TestAuthorNamespaceIsExcludedFromProposalReview(t *testing.T) {
	old := docs.Doc{Header: docs.Header{Title: "Old", AuthorNamespace: docs.AuthorNamespace{
		Method: "stored-method", Issuer: "stored-issuer", Actor: "stored-actor",
	}}}
	next := docs.Doc{Header: docs.Header{Title: "New", AuthorNamespace: docs.AuthorNamespace{
		Method: "submitted-method", Issuer: "submitted-issuer", Actor: "submitted-actor",
	}}}
	diff, ok := diffView(old, next)
	if !ok || !strings.Contains(diff, "+ header.title: New") {
		t.Fatalf("missing title change: %q", diff)
	}
	for _, review := range []string{documentView(next), diff} {
		for _, field := range []string{"author_namespace", "stored-", "submitted-"} {
			if strings.Contains(review, field) {
				t.Errorf("authorship field shown in review: %q", review)
			}
		}
	}
}
