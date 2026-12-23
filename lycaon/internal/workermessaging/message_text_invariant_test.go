package workermessaging_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerrecords/recordstest"
	"github.com/lycaon/lycaon/pkg/api"
)

// messageTexts are sent in every combination of the optional values: plain
// text, text that looks like the pack's own template, and the largest text.
func messageTexts() []workerrecords.MessageSpec {
	bodies := []string{
		"fix the caller",
		"{% for message in messages %}{{ message.body }}{% endfor %}\n\n## Heading\n{% include \"partials/worker-charter.md\" %} <b>&amp;</b> \"é\"",
		"",
	}
	var out []workerrecords.MessageSpec
	add := func(spec workerrecords.MessageSpec) {
		if spec.Body != "" {
			spec.Body = fmt.Sprintf("message %d: %s", len(out), spec.Body)
		}
		if spec.ArtifactRef != "" {
			spec.ArtifactRef = fmt.Sprintf("notes/%d/%s", len(out), spec.ArtifactRef)
		}
		out = append(out, spec)
	}
	for _, needsReply := range []bool{false, true} {
		for _, artifact := range []string{"", "{{ message.number }}.md"} {
			for _, body := range bodies {
				if body != "" || artifact != "" {
					add(workerrecords.MessageSpec{Body: body, ArtifactRef: artifact, NeedsReply: needsReply})
				}
			}
			largest := workerrecords.MessageSpec{Body: "x", ArtifactRef: artifact, NeedsReply: needsReply}
			add(largest)
			last := &out[len(out)-1]
			last.Body += strings.Repeat("x", workerrecords.MaxMessageBodyBytes-len(last.Body)-len(last.ArtifactRef))
		}
	}
	return out
}

func messageInjects(t *testing.T) *prompts.InjectRenderer {
	t.Helper()
	registry, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchor registry", err)
	previous := anchor.DefaultRegistry()
	anchor.SetDefaultRegistry(registry)
	t.Cleanup(func() { anchor.SetDefaultRegistry(previous) })
	return promptstest.InjectRenderer(t)
}

// checkPage requires the host's words and the sender's text in separate parts,
// each with its own authority, and every value of every line whole and once.
func checkPage(t *testing.T, block inject.WorkerMessagesBlock, recipient inject.WorkerMessageRecipient, lines []inject.WorkerMessageLine, framing workerrecords.PageFraming, bound int) {
	t.Helper()
	parts := inject.WorkerMessagesParts(block, recipient)
	if len(parts) != 2 {
		t.Fatalf("page has %d parts, want the host's words and the messages", len(parts))
	}
	host, text := parts[0], parts[1]
	if host.Origin != api.MessageOriginHost || host.Authority != api.ContentAuthoritySystem || host.TrustTier != api.ContentTrustTierTrusted {
		t.Fatalf("host part = %s/%s/%s", host.Origin, host.Authority, host.TrustTier)
	}
	authority, trust := api.ContentAuthorityUser, api.ContentTrustTierTrusted
	if recipient == inject.RecipientCoordinator {
		authority, trust = api.ContentAuthorityNone, api.ContentTrustTierUntrusted
	}
	if text.Origin != api.MessageOriginPeerAgent || text.Authority != authority || text.TrustTier != trust {
		t.Fatalf("%s's messages = %s/%s/%s", recipient, text.Origin, text.Authority, text.TrustTier)
	}
	sizes := make([]int, 0, len(lines))
	for _, line := range lines {
		for _, value := range []string{line.Body, line.ArtifactRef} {
			if value != "" && (strings.Count(text.Content, value) != 1 || strings.Contains(host.Content, value)) {
				t.Fatalf("message %d: %.80q is not shown whole and once among the messages", line.Seq, value)
			}
		}
		sizes = append(sizes, len(line.Body)+len(line.ArtifactRef)+len(line.Worker))
	}
	counted := framing.Bytes(sizes...)
	if len(text.Content) > counted || counted > bound {
		t.Fatalf("%d messages take %d bytes, counted as %d, bound %d", len(lines), len(text.Content), counted, bound)
	}
}

// Every message reaches its reader whole and once, as text and with its
// sender's authority, on pages that stay within their byte bound.
func TestMessagesReachTheirReaderWholeAndAsTheirSendersText(t *testing.T) {
	renderer := messageInjects(t)
	framing := recordstest.StockFraming(t)
	f := newDeliveryFixture(t)
	texts := messageTexts()

	for _, side := range []struct {
		recipient inject.WorkerMessageRecipient
		sender    workerrecords.Actor
		reader    *api.Session
		framing   workerrecords.PageFraming
	}{
		{inject.RecipientCoordinator, f.child, coordSession, framing.Coordinator},
		{inject.RecipientWorker, f.coord, childSession, framing.Worker},
	} {
		sent := map[int64]workerrecords.MessageSpec{}
		for i, spec := range texts {
			receipt, err := f.records.AppendMessage(t.Context(), side.sender, workerrecords.Op{ID: fmt.Sprintf("%s-%d", side.recipient, i)}, f.workerID, spec)
			testutil.FailErr(t, "send", err)
			sent[receipt.Seq] = spec
		}
		for page := 0; len(sent) > 0; page++ {
			delivered, err := f.delivery.PrepareMessages(t.Context(), side.reader)
			testutil.FailErr(t, "prepare page", err)
			if len(delivered.Lines) == 0 {
				t.Fatalf("%s: %d messages are never delivered", side.recipient, len(sent))
			}
			block, err := inject.RenderWorkerMessagesBlock(t.Context(), renderer, side.reader.ID, delivered.Recipient, delivered.Lines, delivered.More)
			testutil.FailErr(t, "render page", err)
			checkPage(t, block, side.recipient, delivered.Lines, side.framing, workerrecords.MaxHistoryPageBytes)
			for _, line := range delivered.Lines {
				spec, ok := sent[line.Seq]
				if !ok || line.Body != spec.Body || line.ArtifactRef != spec.ArtifactRef || line.NeedsReply != spec.NeedsReply {
					t.Fatalf("%s: message %d is delivered twice or changed", side.recipient, line.Seq)
				}
				delete(sent, line.Seq)
			}
			testutil.FailErr(t, "commit page", f.delivery.CommitMessages(t.Context(), side.reader.ID, fmt.Sprintf("resp-%d", page), delivered.Pending))
		}
	}
}

// The same holds for the instructions each round opens with, until every
// waiting instruction has opened one.
func TestInstructionsOpenRoundsWholeAndAsTheirSendersText(t *testing.T) {
	renderer := messageInjects(t)
	framing := recordstest.StockFraming(t).Round
	f := newDeliveryFixture(t)
	sent := map[int64]bool{}
	for i, spec := range messageTexts() {
		receipt, err := f.records.AppendMessage(t.Context(), f.coord, workerrecords.Op{ID: fmt.Sprintf("in-%d", i)}, f.workerID, spec)
		testutil.FailErr(t, "send", err)
		sent[receipt.Seq] = true
	}
	for round := 1; len(sent) > 0; round++ {
		f.nextRound(t, round)
		delivered, ok, err := f.delivery.RoundFrame(t.Context(), childSession)
		testutil.FailErr(t, "round frame", err)
		if !ok || len(delivered.Frame.Instructions) == 0 {
			t.Fatalf("%d instructions never open a round", len(sent))
		}
		frame := delivered.Frame
		frame.Charter = api.WorkerTaskCharter{}
		block, err := inject.RenderWorkerRoundBlock(t.Context(), renderer, "child", frame)
		testutil.FailErr(t, "render round", err)
		checkPage(t, block, inject.RecipientWorker, frame.Instructions, framing, workerrecords.MaxFrameInstructionBytes)
		for _, line := range frame.Instructions {
			if !sent[line.Seq] {
				t.Fatalf("instruction %d opens two rounds", line.Seq)
			}
			delete(sent, line.Seq)
		}
		testutil.FailErr(t, "commit round", f.delivery.CommitMessages(t.Context(), "child", fmt.Sprintf("resp-%d", round), delivered.Pending))
	}
}

// nextRound settles the fixture worker's running round and admits another.
func (f *deliveryFixture) nextRound(t *testing.T, round int) {
	t.Helper()
	now := timelayout.Format(time.Now().UTC())
	ended, next := fmt.Sprintf("job-%d", round), fmt.Sprintf("job-%d", round+1)
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, "result-"+ended, ended, now)
	testutil.FailErr(t, "insert result", err)
	_, err = db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(now), JobID: ended})
	testutil.FailErr(t, "settle round", err)
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES (?, ?, 'coord', 'child', 'implementer', 'running', 'p', 'b', ?)`, next, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "insert job", err)
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + next}, f.workerID, workerrecords.RoundSpec{JobID: next, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)
}
