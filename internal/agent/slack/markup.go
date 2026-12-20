//go:build agent

package slack

import (
	"strings"
	"unicode/utf8"

	"github.com/lucasapassos/curral/internal/agentapi"
)

// maxLen is the longest text Send posts as one message. chat.postMessage
// documents (docs.slack.dev/reference/methods/chat.postMessage): "For best
// results, limit the text field to 4,000 characters"; longer text may be
// split by Slack itself, and past 40,000 it is truncated. The limit is in
// characters and ours is in bytes, so 3800 bytes is always under 3800
// characters, with room left for the fences a split adds.
const maxLen = 3800

// sectionLen is the longest text of a Block Kit section block: 3000
// characters (docs.slack.dev/reference/block-kit/blocks/section-block),
// and bytes never outnumber characters.
const sectionLen = 3000

// fence opens and closes a preformatted block in Slack mrkdwn.
const fence = "```"

// escape makes text safe for mrkdwn: Slack reads &, < and > as the start of
// entities, links and mentions (<!channel>, <@U…>), so they must be sent as
// the HTML entities, inside code blocks too.
func escape(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	return strings.ReplaceAll(s, ">", "&gt;")
}

// code wraps escaped text in inline code. A backtick would end it and a
// newline breaks it, so they are replaced by look-alikes.
func code(s string) string {
	s = strings.ReplaceAll(s, "`", "ˋ")
	s = strings.ReplaceAll(s, "\n", " ")
	return "`" + s + "`"
}

// pre wraps raw text in a preformatted block. Three backticks in a row
// would close the block early, so a zero-width space is put inside each run
// until none is left (one pass is not enough for runs of six or more).
func pre(s string) string {
	s = escape(strings.TrimRight(s, "\n"))
	for strings.Contains(s, fence) {
		s = strings.ReplaceAll(s, fence, "``​`")
	}
	return fence + "\n" + s + "\n" + fence
}

// markup is the Markup of the Slack channel.
func markup() agentapi.Markup {
	return agentapi.Markup{
		Escape: escape,
		Bold:   func(s string) string { return "*" + s + "*" },
		Code:   code,
		Pre:    pre,
		MaxLen: maxLen,
	}
}

// split cuts text into parts of at most max bytes, on line boundaries, and
// never leaves a preformatted block open across parts: a block that does
// not fit in what is left of a part starts the next one, and a block longer
// than a whole part is closed at the end of each part and reopened at the
// start of the next. A single line longer than a part is cut at a rune
// boundary. Fences are recognized by counting ``` on each line, so both the
// blocks pre makes and inline ```…``` spans keep balanced.
func split(text string, max int) []string {
	if len(text) <= max {
		return []string{text}
	}
	// Leave room on every line for closing and reopening a fence.
	limit := max - 2*(len(fence)+1)
	var lines []string
	for _, l := range strings.Split(text, "\n") {
		for len(l) > limit {
			cut := limit
			for cut > 0 && !utf8.RuneStart(l[cut]) {
				cut--
			}
			lines = append(lines, l[:cut])
			l = l[cut:]
		}
		lines = append(lines, l)
	}

	var parts []string
	flush := func(ls []string) {
		if s := strings.Join(ls, "\n"); strings.TrimSpace(s) != "" {
			parts = append(parts, s)
		}
	}
	joined := func(ls []string) int {
		n := 0
		for _, l := range ls {
			n += len(l) + 1
		}
		return n - 1
	}

	var cur []string
	inPre := false // whether cur ends inside a preformatted block
	preStart := 0  // index in cur of the line that opened that block
	for _, l := range lines {
		toggles := strings.Count(l, fence)%2 == 1
		for {
			open := inPre != toggles // still inside a block after l
			need := joined(append(cur[:len(cur):len(cur)], l))
			if open {
				need += 1 + len(fence) // the fence closing the part
			}
			if len(cur) == 0 || need <= max {
				break
			}
			switch {
			case inPre && preStart > 0:
				// Move the whole block to the next part.
				flush(cur[:preStart])
				cur = append([]string(nil), cur[preStart:]...)
				preStart = 0
			case inPre:
				// The block alone fills a part: close and reopen it.
				flush(append(cur, fence))
				cur = []string{fence}
			default:
				flush(cur)
				cur = nil
			}
		}
		cur = append(cur, l)
		if toggles {
			inPre = !inPre
			if inPre {
				preStart = len(cur) - 1
			}
		}
	}
	flush(cur)
	if len(parts) == 0 {
		return []string{text}
	}
	return parts
}

// truncate cuts s to at most max bytes at a rune boundary, marking the cut.
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max - len("…")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
