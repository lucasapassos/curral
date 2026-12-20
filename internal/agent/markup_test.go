//go:build agent

package agent

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/lucasapassos/curral/internal/agent/slack"
	"github.com/lucasapassos/curral/internal/agent/telegram"
	"github.com/lucasapassos/curral/internal/agentapi"
)

// Everything the manager hands a channel is written in the channel's
// Markup, with whatever came from the model, a stored document or a person
// escaped. These tests drive every path (answer, status narration,
// proposal, chart caption, decision texts, refusals of one approver, final
// errors) with hostile text, through the real Slack and Telegram Markups,
// and check that nothing could notify anyone on Slack or break Telegram's
// HTML.

// hostile is text meant to ping a Slack channel or user, open or close
// Telegram tags, and fake entities, in prose, inline code, bold, links and
// code blocks.
const hostile = "<!channel> <@U0ANA0001> <!subteam^S1|team> <#C1> <b>bold</b> </pre><i>x & &amp; &lt; \"q\" `<!here>` **<@W1>** [<!everyone>](https://example.com/<x>)"

func hostileMarkups(t *testing.T) map[string]agentapi.Markup {
	t.Helper()
	sl, err := slack.New(slack.Config{AppToken: "xapp-1", BotToken: "xoxb-1"})
	if err != nil {
		t.Fatal(err)
	}
	tg, err := telegram.New(telegram.Config{Token: "123:abc"})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]agentapi.Markup{"slack": sl.Markup(), "telegram": tg.Markup()}
}

var telegramTagRe = regexp.MustCompile(`</?(b|code|pre)>`)
var telegramEntityRe = regexp.MustCompile(`&(amp|lt|gt|quot);`)

// checkSafe fails when text, as the named channel would post it, could
// notify, format or break markup beyond what the manager itself wrote.
func checkSafe(t *testing.T, channel, where, text string) {
	t.Helper()
	switch channel {
	case "slack":
		// The Slack Markup never writes '<' itself: any '<' came through
		// unescaped and can open a mention, a channel ping or a link.
		if strings.ContainsAny(text, "<>") {
			t.Errorf("slack %s carries a raw < or >:\n%s", where, text)
		}
	case "telegram":
		rest := telegramTagRe.ReplaceAllString(text, "")
		if strings.ContainsAny(rest, "<>") {
			t.Errorf("telegram %s carries a tag the manager did not write:\n%s", where, text)
		}
		if strings.Count(rest, "&") != len(telegramEntityRe.FindAllString(rest, -1)) {
			t.Errorf("telegram %s carries a bare &:\n%s", where, text)
		}
		// Tags balance, or Telegram rejects the message.
		for _, tag := range []string{"b", "code", "pre"} {
			if strings.Count(text, "<"+tag+">") != strings.Count(text, "</"+tag+">") {
				t.Errorf("telegram %s leaves <%s> unbalanced:\n%s", where, tag, text)
			}
		}
	}
}

func TestEverythingSentIsEscaped(t *testing.T) {
	for name, mk := range hostileMarkups(t) {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig(t)
			b := newFakeBackend("ana@example.com", "bruno@example.com")
			b.summary = "saved document d1 (" + hostile + ")"
			b.deny = map[string]error{"bruno@example.com": errors.New("not allowed: " + hostile)}
			m := newTestManager(t, cfg, b)
			ch := newFakeChannel(agentapi.ChannelSlack) // mapped as Slack, written in mk
			ch.mk = &mk
			to := agentapi.Target{Chat: "C-analytics", Thread: "t1"}

			// An answer and a status narration that repeat the prompt.
			m.OnMessage(bg, ch, inThread(slackAna, to.Chat, to.Thread, "hostile tool "+hostile+"\n```\n<!everyone> </pre>\n```"))
			eventually(t, "answer", func() bool {
				return ch.has("send", to, "echo") && ch.has("edit", to, "Done")
			})
			if !ch.has("send", to, "Plan: count the rows. hostile") {
				t.Fatal("the status message never showed the narration")
			}
			sid := b.live()[0].ID

			// A proposal whose title, body, SQL and current version are hostile.
			doc, _ := json.Marshal(map[string]any{
				"header": map[string]any{"title": hostile, "description": hostile, "used_for": []string{hostile}},
				"context": map[string]any{"tables": []string{"<!channel>"}, "body": hostile,
					"sqls": []map[string]string{{"sql": "SELECT '<!here>' -- ```", "description": hostile}}},
			})
			// The stored version differs in every field, so the diff shows
			// every hostile value.
			cur, _ := json.Marshal(map[string]any{"id": "d1", "header": map[string]any{"title": "old"}, "context": map[string]any{"body": "old"}})
			p := agentapi.DocProposal{Action: "update", ID: "d1", Body: doc, Current: cur}
			if _, err := m.ProposeDoc(bg, sid, p); err != nil {
				t.Fatal(err)
			}
			id := lastProposal(t, ch).Proposal
			// A chart caption.
			if err := m.SendChart(bg, sid, []byte("\x89PNG\r\n\x1a\n"), hostile); err != nil {
				t.Fatal(err)
			}

			var decisions []string
			// Refused for Bruno (hostile error), applied for Ana (hostile
			// summary), a late press, then a final hostile error.
			for _, user := range []string{slackBruno, slackAna, slackAna, slackEve} {
				text, _ := m.OnDecision(bg, ch, user, id, true)
				decisions = append(decisions, text)
			}
			b.applyErr = agentapi.Final("changed: " + hostile)
			if _, err := m.ProposeDoc(bg, sid, p); err != nil {
				t.Fatal(err)
			}
			text, settled := m.OnDecision(bg, ch, slackAna, lastProposal(t, ch).Proposal, true)
			if !settled {
				t.Fatal("a final error must settle the proposal")
			}
			decisions = append(decisions, text)
			if r, _ := m.OnDecision(bg, ch, slackAna, lastProposal(t, ch).Proposal, false); r != text {
				t.Fatalf("late press = %q, want the outcome again", r)
			}

			all := ch.all()
			for _, s := range all {
				checkSafe(t, name, s.Kind, s.Text)
			}
			for i, d := range decisions {
				checkSafe(t, name, "decision "+string(rune('0'+i)), d)
			}
			// The hostile text was shown, escaped, not dropped.
			joined := strings.Join(decisions, "\n")
			for _, s := range all {
				joined += "\n" + s.Text
			}
			if want := mk.Escape("<!channel>"); strings.Count(joined, want) < 6 {
				t.Errorf("expected the escaped text %q throughout, got:\n%s", want, joined)
			}
		})
	}
}
