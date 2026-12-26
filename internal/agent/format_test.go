//go:build agent

package agent

import (
	"html"
	"strings"
	"testing"

	"github.com/lucasapassos/curral/internal/agentapi"
)

// htmlMarkup is a Telegram-like markup, where escaping changes lengths.
func htmlMarkup(maxLen int) agentapi.Markup {
	return agentapi.Markup{
		Escape: html.EscapeString,
		Bold:   func(s string) string { return "<b>" + s + "</b>" },
		Code:   func(s string) string { return "<code>" + s + "</code>" },
		Pre:    func(s string) string { return "<pre>" + html.EscapeString(s) + "</pre>" },
		MaxLen: maxLen,
	}
}

func TestFormatInlineAndBlocks(t *testing.T) {
	md := "## Revenue\n\nTotal was **$1.2M** in `monthly_revenue` (a < b).\n\n- first\n* second\n\nSee [docs](https://example.com/docs).\n\n```sql\nSELECT month, sum(amount) FROM monthly_revenue WHERE a < 1 GROUP BY 1\n```"
	out := Format(md, htmlMarkup(4000))
	if len(out) != 1 {
		t.Fatalf("parts = %d", len(out))
	}
	got := out[0]
	for _, want := range []string{
		"<b>Revenue</b>",
		"Total was <b>$1.2M</b> in <code>monthly_revenue</code> (a &lt; b).",
		"• first\n• second",
		"See docs (https://example.com/docs).",
		"<pre>SELECT month, sum(amount) FROM monthly_revenue WHERE a &lt; 1 GROUP BY 1</pre>",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "```") || strings.Contains(got, "##") {
		t.Fatalf("markdown left in output:\n%s", got)
	}
}

func TestFormatTable(t *testing.T) {
	md := "Here:\n\n| region | revenue |\n|---|---:|\n| North | 1,200 |\n| South-east | 30 |\n\nDone."
	out := Format(md, htmlMarkup(4000))[0]
	want := "<pre>region      revenue\n----------  -------\nNorth         1,200\nSouth-east       30</pre>"
	if !strings.Contains(out, want) {
		t.Fatalf("table:\n%s\nwant:\n%s", out, want)
	}
	if !strings.HasPrefix(out, "Here:") || !strings.HasSuffix(out, "Done.") {
		t.Fatalf("prose around the table lost:\n%s", out)
	}

	var b strings.Builder
	b.WriteString("| id | name |\n|----|------|\n")
	for i := range 50 {
		b.WriteString("| " + strings.Repeat("9", i%5+1) + " | " + strings.Repeat("x", 60) + " |\n")
	}
	out = Format(b.String(), htmlMarkup(8000))[0]
	if !strings.Contains(out, "… 20 more rows") || strings.Contains(out, strings.Repeat("x", 40)) {
		t.Fatalf("long table not cut:\n%s", out)
	}
}

func TestFormatSplitsWithoutBreakingCode(t *testing.T) {
	var md strings.Builder
	for i := range 40 {
		md.WriteString("Paragraph number " + strings.Repeat("words & more ", 8) + itoaTest(i) + ".\n\n")
	}
	md.WriteString("```\n")
	for range 120 {
		md.WriteString("SELECT a, b, c FROM t WHERE x < 10;\n")
	}
	md.WriteString("```\n\nThe end.")
	mk := htmlMarkup(1000)
	parts := Format(md.String(), mk)
	if len(parts) < 5 {
		t.Fatalf("parts = %d", len(parts))
	}
	joined := strings.Join(parts, "\n")
	for i, p := range parts {
		if len(p) > mk.MaxLen {
			t.Fatalf("part %d is %d bytes", i, len(p))
		}
		if strings.Count(p, "<pre>") != strings.Count(p, "</pre>") {
			t.Fatalf("part %d breaks a code block:\n%s", i, p)
		}
	}
	if strings.Count(joined, "SELECT a, b, c") != 120 || !strings.Contains(parts[len(parts)-1], "The end.") {
		t.Fatal("content lost in splitting")
	}
	// One enormous line is cut too.
	parts = Format(strings.Repeat("y", 5000), mk)
	total := 0
	for _, p := range parts {
		if len(p) > mk.MaxLen {
			t.Fatalf("part of %d bytes", len(p))
		}
		total += len(p)
	}
	if total != 5000 {
		t.Fatalf("total = %d", total)
	}
}

func TestFormatBoundsRenderedTableBytes(t *testing.T) {
	// Escaping the table's ampersands expands the answer past the output
	// budget even though the Markdown fits in the source budget.
	row := "|" + strings.Repeat("&&&&|", 1000) + "\n"
	md := row + "|---|\n" + strings.Repeat(row, 10)
	if len(md) >= maxAnswerBytes {
		t.Fatal("fixture exceeds the Markdown limit")
	}
	parts := Format(md, htmlMarkup(4000))
	if got := strings.Join(parts, ""); len(got) > maxAnswerBytes || !strings.HasSuffix(got, answerTooLong) {
		t.Fatalf("formatted answer has %d bytes and ends with %q", len(got), got[len(got)-50:])
	}
}

func TestFormatDefaults(t *testing.T) {
	out := Format("**hi**", agentapi.Markup{})
	if len(out) != 1 || out[0] != "hi" {
		t.Fatalf("out = %q", out)
	}
	if Format("   \n\n", htmlMarkup(100)) != nil {
		t.Fatal("blank answer should give no messages")
	}
}

func TestSummarizeSteps(t *testing.T) {
	got := summarizeSteps([]string{"searched the documentation", "ran a query", "checked the query", "ran a query"})
	if got != "Done: searched the documentation, ran 2 queries, checked the query." {
		t.Fatalf("got %q", got)
	}
	if d, _ := stepOf("mcp__curral__curral_get_doc"); d != "Reading the documentation" {
		t.Fatalf("step = %q", d)
	}
	if d, _ := stepOf("something_else"); d != "Working" {
		t.Fatalf("step = %q", d)
	}
}

func itoaTest(i int) string { return strings.Repeat("I", i%7+1) }
