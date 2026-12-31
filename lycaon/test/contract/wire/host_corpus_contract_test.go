package contract

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	wire "github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	openapi "github.com/lycaon/lycaon/test/openapi"
)

type nonCorpusEventTopic struct {
	reason  string
	payload any
}

const sampleContractUUID = "11111111-1111-4111-8111-111111111111"

// nonCorpusEventTopics accounts for declared EventTopic values that the
// conformance sweep in host-corpus.json does not currently emit. Each entry
// carries a typed pkg/api payload validated against docs/schemas/events/<topic>.json,
// and fails the test once the topic is recorded in host-corpus.json.
var nonCorpusEventTopics = map[wire.EventTopic]nonCorpusEventTopic{
	wire.EventTopicBriefing: {
		reason:  "emitted by live briefing generation/reset flows not exercised by TestAPIConformance",
		payload: wire.BriefingEvent{Kind: "reset", ProfileIds: []string{"source_step"}, CacheEpoch: "1"},
	},
	wire.EventTopicChatVault: {
		reason:  "emitted by interactive chat vault unlock/lock flows not exercised by TestAPIConformance",
		payload: wire.ChatVault{ChatSessionID: sampleContractUUID, Unlocked: false},
	},
	wire.EventTopicCLIOpen: {
		reason:  "emitted by `lycaon open` CLI handoff not exercised by TestAPIConformance",
		payload: wire.CLIOpenEvent{Action: wire.CLIOpenActionCreate, Path: "/tmp/example-project"},
	},
	wire.EventTopicFindings: {
		reason:  "emitted by worklog/findings streams (covered in test/wiring/findings_worklog_wiring_test.go)",
		payload: wire.FindingsEvent{Revision: 1},
	},
	wire.EventTopicGrounding: {
		reason:  "emitted by grounding gate escalations not triggered by TestAPIConformance",
		payload: wire.GroundingEvent{SessionID: sampleContractUUID, Code: "GROUNDING_REQUIRED"},
	},
	wire.EventTopicOAR: {
		reason:  "emitted by OAR publish_event telemetry not triggered by TestAPIConformance",
		payload: wire.OAROnFireEvent{SessionID: sampleContractUUID, Rule: "painted-wolf.example", Anchor: "turn.start", Effect: "nudge"},
	},
	wire.EventTopicPreflight: {
		reason:  "emitted by device readiness probe changes (covered in test/security/api_bootstrap_events_converge_test.go)",
		payload: wire.PreflightEvent{ProbeID: "provider_configured"},
	},
	wire.EventTopicPreview: {
		reason: "emitted by live CDP browser screencast sessions not started by TestAPIConformance",
		payload: wire.PreviewEvent{
			Op:                 wire.PreviewEventOpAttach,
			SessionID:          sampleContractUUID,
			PageID:             "page-1",
			AssistantMessageID: sampleContractUUID,
			ToolCallID:         "call-1",
			Seq:                1,
		},
	},
}

// TestHostCorpusMatchesTheContract keeps the corpus Den replays true to the
// current contract: every recorded answer validates against the operation it
// answered, every recorded event against its topic's schema, and every
// declared EventTopic is either recorded in the corpus or accounted for with a
// schema-checked wire payload. A contract change that the recording predates
// fails here, before the slower sweep that rewrites it runs.
func TestHostCorpusMatchesTheContract(t *testing.T) {
	t.Parallel()
	corpus, err := openapi.ReadHostCorpus()
	contractcheck.FailErr(t, "read "+openapi.HostCorpusPath+"; refresh with "+openapi.HostCorpusRefresh, err)
	validator, err := openapi.Bundled()
	contractcheck.FailErr(t, "load the bundled OpenAPI document", err)
	schemas, err := openapi.BundledEventSchemas()
	contractcheck.FailErr(t, "load the event schemas", err)

	for _, ex := range corpus.Exchanges {
		header := http.Header{"Content-Type": []string{ex.ContentType}}
		if err := validator.ValidateResponse(t.Context(), ex.Method, ex.Path, ex.Params, ex.Status, header, ex.Body); err != nil {
			line, _, _ := strings.Cut(err.Error(), "\n")
			t.Errorf("%s %d no longer matches the contract: %s", ex.Operation, ex.Status, line)
		}
	}
	seenTopics := map[wire.EventTopic]bool{}
	for i, env := range corpus.Events {
		seenTopics[env.Topic] = true
		if err := schemas.Validate(env.Topic, env.Data); err != nil {
			t.Errorf("event %d (%s) no longer matches its schema: %s", i, env.Topic, openapi.SchemaErrorLine(err))
		}
	}

	declared := map[wire.EventTopic]bool{}
	for _, topic := range wire.AllEventTopicValues() {
		declared[topic] = true
		if seenTopics[topic] {
			if _, listed := nonCorpusEventTopics[topic]; listed {
				t.Errorf("event topic %s is now recorded in %s; remove it from nonCorpusEventTopics", topic, openapi.HostCorpusPath)
			}
			continue
		}
		entry, ok := nonCorpusEventTopics[topic]
		if !ok {
			t.Errorf("declared event topic %s is absent from %s and has no non-corpus contract entry", topic, openapi.HostCorpusPath)
			continue
		}
		if strings.TrimSpace(entry.reason) == "" || entry.payload == nil {
			t.Errorf("nonCorpusEventTopics[%s] must declare both a reason and a typed payload", topic)
			continue
		}
		raw, err := json.Marshal(entry.payload)
		if err != nil {
			t.Errorf("marshal non-corpus payload for %s: %v", topic, err)
			continue
		}
		if err := schemas.Validate(topic, raw); err != nil {
			t.Errorf("non-corpus payload for %s does not match its schema: %s", topic, openapi.SchemaErrorLine(err))
		}
	}
	for topic := range seenTopics {
		if !declared[topic] {
			t.Errorf("event topic %s in %s is not in wire.AllEventTopicValues()", topic, openapi.HostCorpusPath)
		}
	}
	for topic := range nonCorpusEventTopics {
		if !declared[topic] {
			t.Errorf("nonCorpusEventTopics[%s] is not in wire.AllEventTopicValues()", topic)
		}
	}
	if t.Failed() {
		t.Logf("refresh the corpus with %s, then make Den's replay pass", openapi.HostCorpusRefresh)
	}
}
