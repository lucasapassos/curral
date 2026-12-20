//go:build agent

package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/agentapi"
)

const docBody = `{"header":{"title":"Monthly revenue","description":"Revenue per month","used_for":["finance reports"]},
"context":{"tables":["analytics.main.monthly_revenue"],"body":"amount is in cents; one row per customer and month",
"sqls":[{"sql":"SELECT month, sum(amount)/100 FROM monthly_revenue GROUP BY 1","description":"revenue per month"}]}}`

const docCurrent = `{"id":"d1","header":{"title":"Monthly revenue (old)"},"context":{"body":"amount in dollars"}}`

// proposalSetup starts Ana's conversation in a shared thread and returns
// its session id.
func proposalSetup(t *testing.T) (*Manager, *fakeBackend, *fakeChannel, agentapi.Target, *Config, string) {
	t.Helper()
	cfg := testConfig(t)
	b := newFakeBackend("ana@example.com", "bruno@example.com")
	m := newTestManager(t, cfg, b)
	ch := newFakeChannel(agentapi.ChannelSlack)
	to := agentapi.Target{Chat: "C-analytics", Thread: "t1"}
	m.OnMessage(bg, ch, inThread(slackAna, to.Chat, to.Thread, "hello"))
	eventually(t, "answer", func() bool { return ch.has("send", to, "echo: hello") })
	return m, b, ch, to, cfg, b.live()[0].ID
}

func lastProposal(t *testing.T, ch *fakeChannel) sent {
	t.Helper()
	var p sent
	for _, s := range ch.all() {
		if s.Kind == "proposal" {
			p = s
		}
	}
	if p.Proposal == "" {
		t.Fatal("no proposal posted")
	}
	return p
}

func TestProposalApprovedByAnotherMappedPerson(t *testing.T) {
	m, b, ch, to, cfg, sid := proposalSetup(t)
	p := agentapi.DocProposal{Action: "update", ID: "d1", Body: json.RawMessage(docBody), Current: json.RawMessage(docCurrent)}
	if _, err := m.ProposeDoc(bg, sid, p); err != nil {
		t.Fatal(err)
	}
	posted := lastProposal(t, ch)
	if posted.Target != to {
		t.Fatalf("proposal posted to %+v", posted.Target)
	}
	for _, want := range []string{"change a semantic document", "Monthly revenue", "d1", "+ context.body: amount is in cents", "- context.body: amount in dollars", "+ context.sqls[1].sql: SELECT month", "Every change"} {
		if !strings.Contains(posted.Text, want) {
			t.Fatalf("proposal text lacks %q:\n%s", want, posted.Text)
		}
	}

	// Bruno approves: the write runs as Bruno, not as Ana.
	got, settled := m.OnDecision(bg, ch, slackBruno, posted.Proposal, true)
	if got != "Approved: saved document d1 (Monthly revenue)" || !settled {
		t.Fatalf("decision = %q, settled %v", got, settled)
	}
	if len(b.applied) != 1 || b.applied[0].Approver.Subject != "bruno@example.com" || b.applied[0].P.ID != "d1" {
		t.Fatalf("applied = %+v", b.applied)
	}
	// A late press of the same buttons applies nothing and gets the same
	// outcome back, so the channel re-showing it changes nothing on screen.
	if again, settled := m.OnDecision(bg, ch, slackAna, posted.Proposal, false); again != got || !settled {
		t.Fatalf("second decision = %q, settled %v", again, settled)
	}
	if len(b.applied) != 1 {
		t.Fatal("applied twice")
	}

	// The model learns the outcome with the next prompt, without a turn of its own.
	if n := countKind(fakeLogs(t, cfg), "prompt"); n != 1 {
		t.Fatalf("a decision must not start a turn; prompts = %d", n)
	}
	m.OnMessage(bg, ch, inThread(slackAna, to.Chat, to.Thread, "thanks"))
	eventually(t, "answer", func() bool { return ch.has("send", to, "echo: ") && countKind(fakeLogs(t, cfg), "prompt") == 2 })
	var last string
	for _, rs := range fakeLogs(t, cfg) {
		for _, r := range rs {
			if r.Kind == "prompt" {
				last = r.Prompt
			}
		}
	}
	if !strings.HasPrefix(last, "[Note from curral") || !strings.Contains(last, "approved") || !strings.HasSuffix(last, "thanks") {
		t.Fatalf("next prompt = %q", last)
	}
}

// The person who asked for the change rejects it: no policy check, and the
// rejection is recorded, tied to the proposal and its proposer.
func TestProposalRejected(t *testing.T) {
	m, b, ch, _, _, sid := proposalSetup(t)
	if _, err := m.ProposeDoc(bg, sid, agentapi.DocProposal{Action: "create", Body: json.RawMessage(docBody)}); err != nil {
		t.Fatal(err)
	}
	b.may = map[string]bool{} // the policy lets no one write: the proposer may reject all the same
	id := lastProposal(t, ch).Proposal
	got, settled := m.OnDecision(bg, ch, slackAna, id, false)
	if got != "Rejected: nothing was changed." || !settled || len(b.applied) != 0 {
		t.Fatalf("decision = %q, settled %v, applied = %d", got, settled, len(b.applied))
	}
	if b.checks != 0 {
		t.Fatalf("the proposer's rejection asked the policy %d times", b.checks)
	}
	if len(b.rejected) != 1 || b.rejected[0].Approver.Subject != "ana@example.com" || b.rejected[0].Approver.UserID != slackAna ||
		b.rejected[0].P.ProposalID != id || b.rejected[0].P.Proposer.UserID != slackAna {
		t.Fatalf("rejected = %+v", b.rejected)
	}
	m.mu.Lock()
	n := len(m.notes)
	m.mu.Unlock()
	if n != 1 {
		t.Fatal("rejection must be noted for the model")
	}
}

// Someone else may reject only if the docs policy would let them make the
// change; anyone else leaves the buttons for those who may decide.
func TestProposalRejectedByOthers(t *testing.T) {
	propose := func(t *testing.T) (*Manager, *fakeBackend, *fakeChannel, string) {
		t.Helper()
		m, b, ch, _, _, sid := proposalSetup(t)
		if _, err := m.ProposeDoc(bg, sid, agentapi.DocProposal{Action: "create", Body: json.RawMessage(docBody)}); err != nil {
			t.Fatal(err)
		}
		return m, b, ch, lastProposal(t, ch).Proposal
	}

	t.Run("a curator allowed by the policy", func(t *testing.T) {
		m, b, ch, id := propose(t)
		b.may = map[string]bool{"bruno@example.com": true}
		if got, settled := m.OnDecision(bg, ch, slackBruno, id, false); got != msgRejected || !settled {
			t.Fatalf("decision = %q, settled %v", got, settled)
		}
		if b.checks != 1 || len(b.rejected) != 1 || b.rejected[0].Approver.Subject != "bruno@example.com" || b.rejected[0].P.ProposalID != id {
			t.Fatalf("checks %d, rejected %+v", b.checks, b.rejected)
		}
	})

	t.Run("a mapped person the policy refuses", func(t *testing.T) {
		m, b, ch, id := propose(t)
		b.may = map[string]bool{"ana@example.com": true}
		got, settled := m.OnDecision(bg, ch, slackBruno, id, false)
		if got != msgMayNotReject || settled || len(b.rejected) != 0 {
			t.Fatalf("decision = %q, settled %v, rejected %d", got, settled, len(b.rejected))
		}
		m.mu.Lock()
		n := len(m.notes)
		m.mu.Unlock()
		if n != 0 {
			t.Fatal("a refused rejection is not an outcome for the model")
		}
		// Still open for someone who may decide.
		if got, settled := m.OnDecision(bg, ch, slackAna, id, true); !strings.HasPrefix(got, "Approved") || !settled {
			t.Fatalf("approval after the refused rejection = %q, settled %v", got, settled)
		}
	})

	t.Run("the check fails", func(t *testing.T) {
		m, b, ch, id := propose(t)
		b.checkErr = errors.New("policy evaluation failed")
		if got, settled := m.OnDecision(bg, ch, slackBruno, id, false); got != msgCannotCheck || settled || len(b.rejected) != 0 {
			t.Fatalf("decision = %q, settled %v", got, settled)
		}
		b.checkErr = nil
		if got, settled := m.OnDecision(bg, ch, slackBruno, id, false); got != msgRejected || !settled {
			t.Fatalf("second try = %q, settled %v", got, settled)
		}
	})

	t.Run("no one could apply it any more", func(t *testing.T) {
		m, b, ch, id := propose(t)
		b.checkErr = agentapi.Final("the document no longer exists")
		got, settled := m.OnDecision(bg, ch, slackBruno, id, false)
		if !strings.Contains(got, "can no longer be applied: the document no longer exists") || !settled || len(b.rejected) != 0 {
			t.Fatalf("decision = %q, settled %v", got, settled)
		}
	})

	t.Run("the audit log cannot record it", func(t *testing.T) {
		m, b, ch, id := propose(t)
		b.rejectErr = errors.New("the audit log cannot record the rejection right now")
		if got, settled := m.OnDecision(bg, ch, slackAna, id, false); got != msgNotRecorded || settled {
			t.Fatalf("decision = %q, settled %v", got, settled)
		}
		b.rejectErr = nil
		if got, settled := m.OnDecision(bg, ch, slackAna, id, false); got != msgRejected || !settled {
			t.Fatalf("second try = %q, settled %v", got, settled)
		}
	})
}

func TestProposalExpired(t *testing.T) {
	m, b, ch, _, _, sid := proposalSetup(t)
	if _, err := m.ProposeDoc(bg, sid, agentapi.DocProposal{Action: "delete", ID: "d1", Current: json.RawMessage(docCurrent)}); err != nil {
		t.Fatal(err)
	}
	posted := lastProposal(t, ch)
	if !strings.Contains(posted.Text, "Document to delete:") {
		t.Fatalf("delete proposal:\n%s", posted.Text)
	}
	m.mu.Lock()
	m.proposals[posted.Proposal].created = time.Now().Add(-2 * proposalTTL)
	m.mu.Unlock()
	if got, settled := m.OnDecision(bg, ch, slackAna, posted.Proposal, true); !strings.Contains(got, "expired") || !settled || len(b.applied) != 0 {
		t.Fatalf("decision = %q, settled %v, applied = %d", got, settled, len(b.applied))
	}
	// Unknown proposals (a restart, a forged id) are settled too: the
	// buttons have nothing behind them.
	if got, settled := m.OnDecision(bg, ch, slackAna, "no-such-id", true); !strings.Contains(got, "no longer available") || !settled {
		t.Fatalf("unknown proposal = %q, settled %v", got, settled)
	}
}

func TestProposalDecidedByUnmappedUser(t *testing.T) {
	m, b, ch, _, _, sid := proposalSetup(t)
	if _, err := m.ProposeDoc(bg, sid, agentapi.DocProposal{Action: "create", Body: json.RawMessage(docBody)}); err != nil {
		t.Fatal(err)
	}
	id := lastProposal(t, ch).Proposal
	for _, user := range []string{slackEve, slackGhost} {
		for _, approve := range []bool{true, false} {
			got, settled := m.OnDecision(bg, ch, user, id, approve)
			if !strings.Contains(got, "Only people who can use the agent") || settled {
				t.Fatalf("%s: decision = %q, settled %v: a bystander must leave the buttons alone", user, got, settled)
			}
		}
	}
	if b.callCount() != 0 {
		t.Fatal("an unmapped user's press reached the backend")
	}
	// The proposal is still there for someone allowed.
	if got, settled := m.OnDecision(bg, ch, slackAna, id, true); !strings.HasPrefix(got, "Approved") || !settled {
		t.Fatalf("decision = %q, settled %v", got, settled)
	}
	// And a press from another channel cannot reach it.
	if _, err := m.ProposeDoc(bg, sid, agentapi.DocProposal{Action: "create", Body: json.RawMessage(docBody)}); err != nil {
		t.Fatal(err)
	}
	other := newFakeChannel(agentapi.ChannelTelegram)
	if got, settled := m.OnDecision(bg, other, "12345", lastProposal(t, ch).Proposal, true); !strings.Contains(got, "Only people") || settled {
		t.Fatalf("cross-channel decision = %q, settled %v", got, settled)
	}
}

// An approval the docs policy refuses for this person does not burn the
// proposal: it stays open, and someone allowed can still approve it.
func TestProposalRefusedForThisApproverStaysOpen(t *testing.T) {
	m, b, ch, _, _, sid := proposalSetup(t)
	b.deny = map[string]error{"bruno@example.com": errors.New("not allowed to write semantic documents")}
	if _, err := m.ProposeDoc(bg, sid, agentapi.DocProposal{Action: "create", Body: json.RawMessage(docBody)}); err != nil {
		t.Fatal(err)
	}
	id := lastProposal(t, ch).Proposal
	got, settled := m.OnDecision(bg, ch, slackBruno, id, true)
	if settled || !strings.Contains(got, "not allowed to write semantic documents") || !strings.Contains(got, "stays open") {
		t.Fatalf("refused approval = %q, settled %v", got, settled)
	}
	m.mu.Lock()
	n := len(m.notes)
	m.mu.Unlock()
	if n != 0 {
		t.Fatal("a refusal for one approver is not an outcome for the model")
	}
	if got, settled := m.OnDecision(bg, ch, slackAna, id, true); !strings.HasPrefix(got, "Approved") || !settled {
		t.Fatalf("allowed approval = %q, settled %v", got, settled)
	}
	if b.appliedCount() != 1 || b.applied[0].Approver.Subject != "ana@example.com" {
		t.Fatalf("applied = %+v", b.applied)
	}
}

// Errors marked agentapi.Final settle the proposal; any other error leaves
// it open, whatever its text says: the manager trusts the marker alone.
func TestProposalFinalApplyErrors(t *testing.T) {
	decide := func(t *testing.T, err error) (string, bool) {
		t.Helper()
		m, b, ch, _, _, sid := proposalSetup(t)
		b.applyErr = err
		if _, err := m.ProposeDoc(bg, sid, agentapi.DocProposal{Action: "create", Body: json.RawMessage(docBody)}); err != nil {
			t.Fatal(err)
		}
		return m.OnDecision(bg, ch, slackAna, lastProposal(t, ch).Proposal, true)
	}
	for _, err := range []error{
		agentapi.Final("the document changed since it was proposed; ask the agent again"),
		agentapi.Final("the document no longer exists"),
		agentapi.Final("the document failed validation: title is required"),
		fmt.Errorf("wrapped: %w", agentapi.Final("gone")),
	} {
		t.Run("final "+err.Error(), func(t *testing.T) {
			if got, settled := decide(t, err); got != "Approved, but it could not be applied: "+err.Error() || !settled {
				t.Fatalf("decision = %q, settled %v", got, settled)
			}
		})
	}
	for _, err := range []error{
		errors.New("not allowed to write semantic documents"),
		errors.New("the approver has no valid identity"),
		errors.New("audit log unavailable: write refused"),
		errors.New("document write failed (HTTP 500)"),
		// Unmarked, so open, even with the text of a final outcome.
		errors.New("the document changed since it was proposed; ask the agent again"),
	} {
		t.Run("open "+err.Error(), func(t *testing.T) {
			if got, settled := decide(t, err); settled || !strings.Contains(got, "stays open") {
				t.Fatalf("decision = %q, settled %v", got, settled)
			}
		})
	}
}

// Two people pressing Approve at the same moment apply the write once.
func TestProposalConcurrentApprovalsApplyOnce(t *testing.T) {
	m, b, ch, _, _, sid := proposalSetup(t)
	if _, err := m.ProposeDoc(bg, sid, agentapi.DocProposal{Action: "create", Body: json.RawMessage(docBody)}); err != nil {
		t.Fatal(err)
	}
	id := lastProposal(t, ch).Proposal
	gate, entered := make(chan struct{}), make(chan struct{}, 8)
	b.mu.Lock()
	b.gate, b.entered = gate, entered
	b.mu.Unlock()

	type result struct {
		text    string
		settled bool
	}
	first := make(chan result, 1)
	go func() {
		text, settled := m.OnDecision(bg, ch, slackAna, id, true)
		first <- result{text, settled}
	}()
	<-entered // Ana's approval is being applied
	// Bruno's press meanwhile, and a whole burst of them, decide nothing.
	var wg sync.WaitGroup
	for _, user := range []string{slackBruno, slackBruno, slackAna, slackBruno} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got, settled := m.OnDecision(bg, ch, user, id, true); settled || !strings.Contains(got, "being handled") {
				t.Errorf("press during the apply = %q, settled %v", got, settled)
			}
		}()
	}
	wg.Wait()
	close(gate)
	r := <-first
	if !r.settled || !strings.HasPrefix(r.text, "Approved") {
		t.Fatalf("first press = %+v", r)
	}
	if n := b.callCount(); n != 1 {
		t.Fatalf("ApplyDoc called %d times, want 1", n)
	}
}

func TestProposalRefusals(t *testing.T) {
	m, _, ch, _, cfg, sid := proposalSetup(t)
	body := agentapi.DocProposal{Action: "create", Body: json.RawMessage(docBody)}
	if _, err := m.ProposeDoc(bg, "nope", body); err != ErrUnknownSession {
		t.Fatalf("unknown session: %v", err)
	}
	if _, err := m.ProposeDoc(bg, sid, agentapi.DocProposal{Action: "rename"}); err == nil {
		t.Fatal("bad action accepted")
	}
	if _, err := m.ProposeDoc(bg, sid, agentapi.DocProposal{Action: "update", Body: json.RawMessage(docBody)}); err == nil {
		t.Fatal("update without id accepted")
	}
	for i := range maxPendingProposal {
		if _, err := m.ProposeDoc(bg, sid, body); err != nil {
			t.Fatalf("proposal %d: %v", i, err)
		}
	}
	if _, err := m.ProposeDoc(bg, sid, body); err != ErrTooManyProposals {
		t.Fatalf("over the cap: %v", err)
	}
	next := *cfg
	next.DocsWrite = false
	m.Reload(&next)
	if _, err := m.ProposeDoc(bg, sid, body); err != ErrDocsWriteOff {
		t.Fatalf("docs_write off: %v", err)
	}
	_ = ch
}
