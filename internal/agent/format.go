//go:build agent

package agent

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lucasapassos/curral/internal/agentapi"
)

// The model answers in Markdown. Chat services understand only a little of
// it, each in its own syntax, so the answer is parsed into blocks (prose,
// fenced code, tables) and written again with the channel's Markup: bold,
// inline code and monospaced blocks. Tables become aligned monospaced text.
// The result is split into messages no longer than Markup.MaxLen, between
// blocks when possible and never in the middle of a code block (a block too
// long for one message is cut into several complete blocks).

const (
	maxTableRows  = 30 // rows shown of a table; the rest are counted
	maxCellWidth  = 32 // characters shown per table cell
	defaultMaxLen = 4000
)

type blockKind int

const (
	blockText blockKind = iota
	blockPre
)

type block struct {
	kind blockKind
	text string // raw (unescaped) content
}

var (
	fenceRe     = regexp.MustCompile("^\\s*(```|~~~)")
	tableSepRe  = regexp.MustCompile(`^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)*\|?\s*$`)
	headingRe   = regexp.MustCompile(`^\s{0,3}#{1,6}\s+(.*?)\s*#*\s*$`)
	bulletRe    = regexp.MustCompile(`^(\s*)[-*+]\s+(.*)$`)
	inlineRe    = regexp.MustCompile("`([^`\n]+)`|\\*\\*([^*\n]+)\\*\\*|__([^_\n]+)__|\\[([^\\]\n]+)\\]\\((https?://[^)\\s]+)\\)")
	hrRe        = regexp.MustCompile(`^\s*([-*_])(\s*[-*_]){2,}\s*$`)
	blankRunsRe = regexp.MustCompile(`\n{3,}`)
)

// Format renders a Markdown answer with mk and splits it into messages.
func Format(md string, mk agentapi.Markup) []string {
	mk = withDefaults(mk)
	blocks := parseBlocks(md)
	var rendered []string
	note := mk.Escape(answerTooLong)
	left := maxAnswerBytes - len(note) - 2
	for _, b := range blocks {
		for _, piece := range renderBlock(b, mk) {
			if len(piece)+2 > left {
				return pack(append(rendered, note), mk.MaxLen)
			}
			left -= len(piece) + 2
			rendered = append(rendered, piece)
		}
	}
	return pack(rendered, mk.MaxLen)
}

// withDefaults fills a Markup with plain-text functions where it has none.
func withDefaults(mk agentapi.Markup) agentapi.Markup {
	id := func(s string) string { return s }
	if mk.Escape == nil {
		mk.Escape = id
	}
	if mk.Bold == nil {
		mk.Bold = id
	}
	if mk.Code == nil {
		mk.Code = id
	}
	if mk.Pre == nil {
		mk.Pre = id
	}
	if mk.MaxLen <= 0 {
		mk.MaxLen = defaultMaxLen
	}
	return mk
}

// parseBlocks splits Markdown into prose, fenced code and tables (the
// latter rendered as preformatted text).
func parseBlocks(md string) []block {
	md = strings.ReplaceAll(md, "\r\n", "\n")
	lines := strings.Split(md, "\n")
	var out []block
	var text []string
	flush := func() {
		t := strings.Trim(strings.Join(text, "\n"), "\n")
		if strings.TrimSpace(t) != "" {
			out = append(out, block{blockText, blankRunsRe.ReplaceAllString(t, "\n\n")})
		}
		text = nil
	}
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if m := fenceRe.FindStringSubmatch(line); m != nil {
			flush()
			fence := m[1]
			var code []string
			for i++; i < len(lines); i++ {
				if strings.HasPrefix(strings.TrimSpace(lines[i]), fence) {
					break
				}
				code = append(code, lines[i])
			}
			out = append(out, block{blockPre, strings.Join(code, "\n")})
			continue
		}
		if strings.Contains(line, "|") && i+1 < len(lines) && tableSepRe.MatchString(lines[i+1]) && strings.Contains(lines[i+1], "-") {
			flush()
			rows := [][]string{splitRow(line)}
			for i += 2; i < len(lines) && strings.Contains(lines[i], "|") && strings.TrimSpace(lines[i]) != ""; i++ {
				rows = append(rows, splitRow(lines[i]))
			}
			i--
			out = append(out, block{blockPre, renderTable(rows)})
			continue
		}
		text = append(text, line)
	}
	flush()
	return out
}

func splitRow(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "|")
	line = strings.TrimSuffix(line, "|")
	cells := strings.Split(line, "|")
	for i := range cells {
		c := strings.TrimSpace(cells[i])
		c = strings.ReplaceAll(c, "`", "")
		c = strings.ReplaceAll(c, "**", "")
		cells[i] = c
	}
	return cells
}

// renderTable aligns rows in columns, cutting long cells and long tables.
func renderTable(rows [][]string) string {
	more := 0
	if len(rows) > maxTableRows+1 {
		more = len(rows) - (maxTableRows + 1)
		rows = rows[:maxTableRows+1]
	}
	ncol := 0
	for _, r := range rows {
		ncol = max(ncol, len(r))
	}
	width := make([]int, ncol)
	for _, r := range rows {
		for j := range r {
			r[j] = cutRunes(r[j], maxCellWidth)
			width[j] = max(width[j], utf8.RuneCountInString(r[j]))
		}
	}
	numeric := make([]bool, ncol)
	for j := range numeric {
		numeric[j] = len(rows) > 1
		for _, r := range rows[1:] {
			if j < len(r) && r[j] != "" && !looksNumeric(r[j]) {
				numeric[j] = false
			}
		}
	}
	var b strings.Builder
	for i, r := range rows {
		for j, c := range r {
			pad := strings.Repeat(" ", width[j]-utf8.RuneCountInString(c))
			if j > 0 {
				b.WriteString("  ")
			}
			if numeric[j] && i > 0 {
				b.WriteString(pad + c)
			} else if j == len(r)-1 {
				b.WriteString(c)
			} else {
				b.WriteString(c + pad)
			}
		}
		b.WriteString("\n")
		if i == 0 {
			for j := range r {
				if j > 0 {
					b.WriteString("  ")
				}
				b.WriteString(strings.Repeat("-", width[j]))
			}
			b.WriteString("\n")
		}
	}
	if more > 0 {
		b.WriteString("… " + strconv.Itoa(more) + " more rows\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func looksNumeric(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	digits := 0
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case strings.ContainsRune("+-.,%$€£ R", r):
		default:
			return false
		}
	}
	return digits > 0
}

func cutRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

// renderBlock writes a block with the markup; a block longer than maxLen
// comes back as several pieces, each complete on its own.
func renderBlock(b block, mk agentapi.Markup) []string {
	if b.kind == blockPre {
		if r := mk.Pre(b.text); len(r) <= mk.MaxLen {
			return []string{r}
		}
		var out []string
		for _, chunk := range chunkLines(b.text, func(s string) bool { return len(mk.Pre(s)) <= mk.MaxLen }) {
			out = append(out, mk.Pre(chunk))
		}
		return out
	}
	if r := renderText(b.text, mk); len(r) <= mk.MaxLen {
		return []string{r}
	}
	var out []string
	for _, chunk := range chunkLines(b.text, func(s string) bool { return len(renderText(s, mk)) <= mk.MaxLen }) {
		out = append(out, renderText(chunk, mk))
	}
	return out
}

// chunkLines groups lines into the longest runs fits accepts; a single line
// that does not fit is cut by words, then by runes.
func chunkLines(s string, fits func(string) bool) []string {
	var out []string
	cur := ""
	for _, line := range strings.Split(s, "\n") {
		cand := line
		if cur != "" {
			cand = cur + "\n" + line
		}
		if fits(cand) {
			cur = cand
			continue
		}
		if cur != "" {
			out = append(out, cur)
			cur = ""
		}
		if fits(line) {
			cur = line
			continue
		}
		pieces := cutToFit(line, fits)
		out = append(out, pieces[:len(pieces)-1]...)
		cur = pieces[len(pieces)-1]
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

func cutToFit(line string, fits func(string) bool) []string {
	var out []string
	cur := ""
	for _, w := range strings.SplitAfter(line, " ") {
		if fits(cur + w) {
			cur += w
			continue
		}
		if cur != "" {
			out = append(out, cur)
			cur = ""
		}
		for !fits(w) {
			r := []rune(w)
			n := len(r)
			for n > 1 && !fits(string(r[:n])) {
				n = n * 3 / 4
			}
			out = append(out, string(r[:n]))
			w = string(r[n:])
		}
		cur = w
	}
	return append(out, cur)
}

// renderText writes prose: headings bold, bullets as "•", inline code,
// bold and links, everything else escaped.
func renderText(s string, mk agentapi.Markup) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		switch {
		case hrRe.MatchString(line):
			lines[i] = ""
		case headingRe.MatchString(line):
			h := headingRe.FindStringSubmatch(line)[1]
			lines[i] = mk.Bold(mk.Escape(stripInline(h)))
		case bulletRe.MatchString(line):
			m := bulletRe.FindStringSubmatch(line)
			lines[i] = m[1] + "• " + renderInline(m[2], mk)
		default:
			lines[i] = renderInline(line, mk)
		}
	}
	return strings.Join(lines, "\n")
}

func renderInline(s string, mk agentapi.Markup) string {
	var b strings.Builder
	last := 0
	for _, m := range inlineRe.FindAllStringSubmatchIndex(s, -1) {
		b.WriteString(mk.Escape(s[last:m[0]]))
		switch {
		case m[2] >= 0:
			b.WriteString(mk.Code(mk.Escape(s[m[2]:m[3]])))
		case m[4] >= 0:
			b.WriteString(mk.Bold(mk.Escape(s[m[4]:m[5]])))
		case m[6] >= 0:
			b.WriteString(mk.Bold(mk.Escape(s[m[6]:m[7]])))
		case m[8] >= 0:
			b.WriteString(mk.Escape(s[m[8]:m[9]] + " (" + s[m[10]:m[11]] + ")"))
		}
		last = m[1]
	}
	b.WriteString(mk.Escape(s[last:]))
	return b.String()
}

func stripInline(s string) string {
	return strings.NewReplacer("**", "", "__", "", "`", "").Replace(s)
}

// pack joins rendered pieces into messages of at most maxLen bytes.
func pack(pieces []string, maxLen int) []string {
	var out []string
	cur := ""
	for _, p := range pieces {
		switch {
		case cur == "":
			cur = p
		case len(cur)+2+len(p) <= maxLen:
			cur += "\n\n" + p
		default:
			out = append(out, cur)
			cur = p
		}
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}
