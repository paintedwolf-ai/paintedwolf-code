package policyindex

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// deliveredManifest lists the policy blocks that messages still carry intact.
func deliveredManifest(m *Service, messages []api.Message) agentpolicy.Manifest {
	return manifestForRecords(messages, m.policyRecords(messages))
}

func TestDeliveryGroupCannotEvictItsOwnPolicyBlocks(t *testing.T) {
	m := &Service{}
	const blocks = 300
	var messages []api.Message
	var revisions [][]agentpolicy.Revision
	manifest := agentpolicy.Manifest{}
	for i := 0; i < blocks; i++ {
		file := agentpolicy.Revision{RootID: "root", RootPath: "/workspace", Path: fmt.Sprintf("scope-%d/AGENTS.md", i), Digest: fmt.Sprintf("revision-%d", i)}
		messages = append(messages, api.Message{
			Role: api.MessageRoleSystem, Origin: api.MessageOriginProject,
			Authority: api.ContentAuthorityDeveloper, TrustTier: api.ContentTrustTierTrusted,
			Content: fmt.Sprintf("Policy %d", i),
		})
		revisions = append(revisions, []agentpolicy.Revision{file})
		manifest.Files = append(manifest.Files, file)
	}
	messages = m.recordDeliveries(messages, revisions, nil)
	if got := deliveredManifest(m, messages); len(got.Files) != blocks || !got.Covers(manifest) {
		t.Fatal("one delivery evicted its own policy identity records")
	}
	frozen := deliveredManifest(m, messages).Clone()
	for i := 0; i < 300; i++ {
		other := []api.Message{{Role: api.MessageRoleSystem, Origin: api.MessageOriginProject, Authority: api.ContentAuthorityDeveloper, TrustTier: api.ContentTrustTierTrusted, Content: fmt.Sprintf("Later delivery %d", i)}}
		m.recordDeliveries(other, revisions[:1], nil)
	}
	if !frozen.Covers(manifest) {
		t.Fatal("later delivery eviction changed an already bound manifest")
	}
}

func TestManifestContainsOnlyIntactDeliveredPolicyBlocks(t *testing.T) {
	m, sess, roots := policyFixture(t)
	root := roots.roots[0]
	writePolicy(t, root.Path, "AGENTS.md", "Root instructions")
	delivery, err := m.Resolve(t.Context(), sess, []agentpolicy.Scope{{RootID: root.ID, RootPath: root.Path, Path: "."}})
	testutil.FailErr(t, "policy delivery", err)
	message := delivery.Messages[0]
	if !deliveredManifest(m, transcript.Project(delivery.Messages)).Covers(delivery.Manifest) {
		t.Fatal("authority projection lost intact policy delivery")
	}
	for name, change := range map[string]func(*api.Message){
		"content":   func(m *api.Message) { m.Content += " changed" },
		"identity":  func(m *api.Message) { m.ID = "unregistered" },
		"origin":    func(m *api.Message) { m.Origin = api.MessageOriginModel },
		"authority": func(m *api.Message) { m.Authority = api.ContentAuthorityNone },
		"trust":     func(m *api.Message) { m.TrustTier = api.ContentTrustTierUntrusted },
		"role":      func(m *api.Message) { m.Role = api.MessageRoleUser },
		"parts":     func(m *api.Message) { m.ContentParts = []api.MessageContentPart{{Content: "other content"}} },
	} {
		t.Run(name, func(t *testing.T) {
			altered := message
			change(&altered)
			if deliveredManifest(m, []api.Message{altered}).Covers(delivery.Manifest) {
				t.Fatal("altered policy counted as delivered")
			}
		})
	}
	if deliveredManifest(m, nil).Covers(delivery.Manifest) {
		t.Fatal("omitted policy counted as delivered")
	}
	prior := deliveredManifest(m, delivery.Messages)
	writePolicy(t, root.Path, "AGENTS.md", "New root instructions")
	later, err := m.Resolve(t.Context(), sess, nil)
	testutil.FailErr(t, "later policy delivery", err)
	if prior.Covers(later.Manifest) {
		t.Fatal("earlier request borrowed a later request's policy")
	}
}

// A guidance file that joins the request leaves the sources of the others as they were.
func TestGuidanceSourceIsItsFile(t *testing.T) {
	m, sess, roots := policyFixture(t)
	root := roots.roots[0]
	writePolicy(t, root.Path, "AGENTS.md", "Root instructions")
	writePolicy(t, root.Path, "nested/AGENTS.md", "Nested instructions")
	sources := func(path string) []modelcall.PromptSourceEntry {
		delivery, err := m.Resolve(t.Context(), sess, []agentpolicy.Scope{{RootID: root.ID, RootPath: root.Path, Path: path}})
		testutil.FailErr(t, "resolve guidance", err)
		return modelcall.BuildPromptProvenance(delivery.Messages, nil, sess.ID, "", "").Sources
	}
	alone, joined := sources("."), sources("nested/file.go")
	if len(alone) != 1 || len(joined) != 2 || alone[0].SourceID != joined[0].SourceID || joined[0].SourceID == joined[1].SourceID {
		t.Fatalf("sources = %+v, then %+v", alone, joined)
	}
}
