//go:build agent

package telegram

import (
	"html"
	"regexp"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/lucasapassos/curral/internal/agentapi"
)

// Messages go out with parse_mode HTML: of Telegram's three markups it is
// the one with the fewest characters to escape (&, < and >), where
// MarkdownV2 reserves eighteen and a single missed one rejects the message.

var escaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

func escape(s string) string { return escaper.Replace(s) }

// Markup implements agentapi.Channel. MaxLen is Telegram's 4096; Telegram
// counts it in UTF-16 code units of the text left after parsing the tags,
// which is never more than the HTML's length in bytes, so a caller keeping
// to MaxLen bytes never needs a split. Send measures the real thing anyway
// and splits when it must.
func (c *Channel) Markup() agentapi.Markup {
	return agentapi.Markup{
		Escape: escape,
		Bold:   func(s string) string { return "<b>" + s + "</b>" },
		Code:   func(s string) string { return "<code>" + s + "</code>" },
		Pre:    func(s string) string { return "<pre>" + escape(s) + "</pre>" },
		MaxLen: maxText,
	}
}

// token is one piece of an HTML message: a tag (vis 0), an entity or a
// character (vis its UTF-16 length once parsed).
type token struct {
	raw string
	vis int
	tag string // the tag's name, for tags
	end bool   // a closing tag
}

var (
	tagRe    = regexp.MustCompile(`^<(/?)([a-zA-Z][a-zA-Z0-9-]*)(?:\s[^<>]*)?>`)
	entityRe = regexp.MustCompile(`^&(?:#[0-9]{1,7}|#x[0-9a-fA-F]{1,6}|[a-zA-Z]{2,8});`)
)

// tokenize splits s into tokens. Anything that is not a well-formed tag or
// entity is text, so a stray "<" costs a rejected parse (and the plain text
// retry), never a wrong split.
func tokenize(s string) []token {
	var out []token
	for i := 0; i < len(s); {
		switch s[i] {
		case '<':
			if m := tagRe.FindStringSubmatch(s[i:]); m != nil {
				out = append(out, token{raw: m[0], tag: strings.ToLower(m[2]), end: m[1] == "/"})
				i += len(m[0])
				continue
			}
		case '&':
			if m := entityRe.FindString(s[i:]); m != "" {
				out = append(out, token{raw: m, vis: utf16Len(html.UnescapeString(m))})
				i += len(m)
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		out = append(out, token{raw: s[i : i+size], vis: utf16.RuneLen(r)})
		i += size
	}
	return out
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// visibleLen is the length Telegram checks against its limits.
func visibleLen(s string) int {
	n := 0
	for _, t := range tokenize(s) {
		n += t.vis
	}
	return n
}

// plainText is the text a person sees of an HTML message: tags dropped and
// entities decoded. It is what goes out when Telegram rejects the markup,
// so an answer is never lost to a formatting mistake.
func plainText(s string) string {
	var b strings.Builder
	for _, t := range tokenize(s) {
		switch {
		case t.tag != "":
		case strings.HasPrefix(t.raw, "&") && len(t.raw) > 1:
			b.WriteString(html.UnescapeString(t.raw))
		default:
			b.WriteString(t.raw)
		}
	}
	return b.String()
}

// openTag is an element open at some point of the message.
type openTag struct{ name, raw string }

// splitHTML cuts s into messages of at most limit visible characters. It
// cuts at the last line break that fits, or mid-line when a single line is
// too long, and never inside a tag or an entity. Elements open at a cut,
// typically a <pre> block holding a long query result, are closed at the end
// of one part and reopened (with their attributes) at the start of the
// next, so each part is valid HTML on its own and the block reads on.
func splitHTML(s string, limit int) []string {
	var (
		parts []string
		cur   []token // the part being built
		vis   int     // its visible length
		stack []openTag
		// brk is the position just after the last line break of cur, with
		// the visible length and the open elements at that point.
		brk      int
		brkVis   int
		brkStack []openTag
	)
	emit := func(toks []token, open []openTag) {
		var b strings.Builder
		for _, t := range toks {
			b.WriteString(t.raw)
		}
		for i := len(open) - 1; i >= 0; i-- {
			b.WriteString("</" + open[i].name + ">")
		}
		if p := b.String(); strings.TrimSpace(plainText(p)) != "" {
			parts = append(parts, p)
		}
	}
	reopen := func(open []openTag) []token {
		toks := make([]token, 0, len(open))
		for _, o := range open {
			toks = append(toks, token{raw: o.raw, tag: o.name})
		}
		return toks
	}
	for _, t := range tokenize(s) {
		for t.vis > 0 && vis > 0 && vis+t.vis > limit {
			if brkVis > 0 {
				emit(cur[:brk], brkStack)
				rest := append(reopen(brkStack), cur[brk:]...)
				cur, vis = rest, vis-brkVis
			} else {
				emit(cur, stack)
				cur, vis = reopen(stack), 0
			}
			brk, brkVis, brkStack = 0, 0, nil
		}
		cur = append(cur, t)
		vis += t.vis
		if t.tag != "" {
			if t.end {
				for i := len(stack) - 1; i >= 0; i-- {
					if stack[i].name == t.tag {
						stack = stack[:i]
						break
					}
				}
			} else {
				stack = append(stack, openTag{name: t.tag, raw: t.raw})
			}
		}
		if t.raw == "\n" {
			brk, brkVis, brkStack = len(cur), vis, append([]openTag(nil), stack...)
		}
	}
	emit(cur, stack) // closes what the input left open, which Telegram would refuse
	return parts
}
