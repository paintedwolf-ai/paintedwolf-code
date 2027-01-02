// Package transcript projects typed message authority and host feedback into provider-ready content.
package transcript

import (
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

// ContentAudience selects what a notice says about text accompanying tool calls,
// which differs by who wrote it and whether the surface publishes it.
type ContentAudience string

const (
	// AudienceUtility is a host utility prompt with no tool steps, such as a summary.
	AudienceUtility ContentAudience = "utility"
	// AudiencePublisher writes on a surface that publishes valid tool-step text.
	AudiencePublisher ContentAudience = "publisher"
	// AudiencePrivate writes tool-step text only it reads: a worker, or a root
	// session on a surface that does not publish.
	AudiencePrivate ContentAudience = "private"
)

// audienceToolTextNotices defines every ContentAudience by the tool-text
// notice it appends to the authority notice; nil appends none.
var audienceToolTextNotices = map[ContentAudience]*string{
	AudienceUtility:   nil,
	AudiencePublisher: &publisherToolTextNotice,
	AudiencePrivate:   &privateToolTextNotice,
}

// ContentAuthorityNotice loads the instruction/data notice for an audience,
// panicking if unavailable.
func ContentAuthorityNotice(audience ContentAudience) string {
	loadContentAuthority()
	toolText, ok := audienceToolTextNotices[audience]
	if !ok {
		panic(fmt.Errorf("unknown content audience %q", audience))
	}
	if toolText == nil {
		return contentAuthorityNotice
	}
	return contentAuthorityNotice + " " + *toolText
}

// CheckpointRejectionNotice frames a human denial even without free-text guidance.
func CheckpointRejectionNotice() string {
	loadContentAuthority()
	return checkpointRejectionNotice
}

// CheckpointApprovalNotice scopes continuation to the original task and actual result.
func CheckpointApprovalNotice() string {
	loadContentAuthority()
	return checkpointApprovalNotice
}

// CheckpointGuidanceNotice loads the denial-guidance frame, panicking if unavailable.
func CheckpointGuidanceNotice() string {
	loadContentAuthority()
	return checkpointGuidanceNotice
}

func loadContentAuthority() {
	contentAuthorityOnce.Do(func() {
		data, err := config.Read(config.ContentAuthority)
		if err != nil {
			contentAuthorityErr = fmt.Errorf("read content-authority.yaml: %w", err)
			return
		}
		var doc struct {
			Notice              string `yaml:"notice"`
			PublisherToolText   string `yaml:"publisher_tool_text"`
			PrivateToolText     string `yaml:"private_tool_text"`
			CheckpointGuidance  string `yaml:"checkpoint_guidance"`
			CheckpointApproval  string `yaml:"checkpoint_approval"`
			CheckpointRejection string `yaml:"checkpoint_rejection"`
		}
		if err := config.DecodeYAML(data, &doc); err != nil {
			contentAuthorityErr = fmt.Errorf("parse content-authority.yaml: %w", err)
			return
		}
		if contentAuthorityNotice = strings.TrimSpace(doc.Notice); contentAuthorityNotice == "" {
			contentAuthorityErr = fmt.Errorf("content-authority.yaml declares no notice")
			return
		}
		if publisherToolTextNotice = strings.TrimSpace(doc.PublisherToolText); publisherToolTextNotice == "" {
			contentAuthorityErr = fmt.Errorf("content-authority.yaml declares no publisher_tool_text")
			return
		}
		if privateToolTextNotice = strings.TrimSpace(doc.PrivateToolText); privateToolTextNotice == "" {
			contentAuthorityErr = fmt.Errorf("content-authority.yaml declares no private_tool_text")
			return
		}
		if checkpointRejectionNotice = strings.TrimSpace(doc.CheckpointRejection); checkpointRejectionNotice == "" {
			contentAuthorityErr = fmt.Errorf("content-authority.yaml declares no checkpoint_rejection")
			return
		}
		if checkpointApprovalNotice = strings.TrimSpace(doc.CheckpointApproval); checkpointApprovalNotice == "" {
			contentAuthorityErr = fmt.Errorf("content-authority.yaml declares no checkpoint_approval")
			return
		}
		if checkpointGuidanceNotice = strings.TrimSpace(doc.CheckpointGuidance); checkpointGuidanceNotice == "" {
			contentAuthorityErr = fmt.Errorf("content-authority.yaml declares no checkpoint_guidance")
		}
	})
	if contentAuthorityErr != nil {
		panic(contentAuthorityErr)
	}
}

var (
	contentAuthorityOnce      sync.Once
	contentAuthorityNotice    string
	publisherToolTextNotice   string
	privateToolTextNotice     string
	checkpointGuidanceNotice  string
	checkpointApprovalNotice  string
	checkpointRejectionNotice string
	contentAuthorityErr       error
)

const (
	checkpointGuidanceSource = "checkpoint_guidance"
)

// Project returns detached, model-ready messages with one utility authority
// notice. A request that already carries a notice keeps it.
func Project(messages []api.Message) []api.Message {
	return ProjectFor(AudienceUtility, messages)
}

// ProjectFor projects for an audience. ModelProjected prevents repeated
// projection from duplicating data headers.
func ProjectFor(audience ContentAudience, messages []api.Message) []api.Message {
	out := make([]api.Message, 0, len(messages)+1)
	hasNotice := false
	for _, raw := range messages {
		msg := api.NormalizeMessageProvenance(raw)
		if HasAuthorityNotice(msg) {
			hasNotice = true
		}
		out = append(out, projectMessage(msg))
	}
	if !hasNotice {
		for i := range out {
			if out[i].Role == api.MessageRoleSystem && out[i].Origin == api.MessageOriginHost &&
				out[i].Authority.Effective() == api.ContentAuthoritySystem {
				out[i] = mergeContentAuthorityNotice(audience, out[i])
				return out
			}
		}
		out = append([]api.Message{contentAuthorityNoticeMessage(audience)}, out...)
	}
	return out
}

// projectMessage renders one normalized message as the text a model reads.
func projectMessage(msg api.Message) api.Message {
	if msg.RequestAssembly.ModelProjected {
		return msg
	}
	if msg.Origin == api.MessageOriginHost && msg.Authority.Effective() == api.ContentAuthoritySystem &&
		msg.Role == api.MessageRoleUser && msg.Visibility == api.MessageVisibilityInternal {
		msg.Role = api.MessageRoleSystem
	}
	msg = stripAssistantTransportMarkers(msg)
	parts := msg.ContentParts
	if len(parts) == 0 && !msg.Authority.Effective().IsInstruction() {
		parts = api.MessageTextParts(msg)
	}
	msg.RequestAssembly.MessageStdoutDigest = messageStdoutDigest(msg, parts)
	parts = projectSourceText(msg, parts)
	parts = projectCommandResult(msg, parts)
	if decision := resultDecisionParts(msg); len(decision) > 0 {
		parts = append(append([]api.MessageContentPart(nil), parts...), decision...)
	}
	if feedback := toolFeedbackParts(msg); len(feedback) > 0 {
		parts = append(append([]api.MessageContentPart(nil), parts...), feedback...)
	}
	if len(parts) > 0 {
		msg.Content = ProjectContentParts(msg.Role, parts)
	}
	msg.RequestAssembly.ModelProjected = true
	return msg
}

func contentAuthorityNoticeMessage(audience ContentAudience) api.Message {
	notice := contentAuthorityNoticePart(audience)
	return api.Message{
		Role:            api.MessageRoleSystem,
		Content:         notice.Content,
		ContentParts:    []api.MessageContentPart{notice},
		Origin:          api.MessageOriginHost,
		Authority:       api.ContentAuthoritySystem,
		TrustTier:       api.ContentTrustTierTrusted,
		RequestAssembly: requestframe.State{ModelProjected: true},
	}
}

func contentAuthorityNoticePart(audience ContentAudience) api.MessageContentPart {
	return api.MessageContentPart{
		Content: ContentAuthorityNotice(audience), Origin: api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted, Source: api.ContentSourceAuthorityNotice,
	}
}

// HasAuthorityNotice reports whether msg carries the host's authority notice part.
func HasAuthorityNotice(msg api.Message) bool {
	for _, part := range msg.ContentParts {
		if part.Source == api.ContentSourceAuthorityNotice && part.Origin == api.MessageOriginHost &&
			part.Authority.Effective() == api.ContentAuthoritySystem {
			return true
		}
	}
	return false
}

func mergeContentAuthorityNotice(audience ContentAudience, msg api.Message) api.Message {
	parts := []api.MessageContentPart{contentAuthorityNoticePart(audience)}
	parts = append(parts, api.MessageTextParts(msg)...)
	msg.ContentParts = parts
	msg.Content = ProjectContentParts(msg.Role, parts)
	msg.RequestAssembly.ModelProjected = true
	return msg
}

// Only explicit human guidance from a checkpoint becomes user instruction.
func resultDecisionParts(msg api.Message) []api.MessageContentPart {
	if msg.Role != api.MessageRoleTool || msg.ToolResult == nil {
		return nil
	}
	decision := msg.ToolResult.AsModelReads().CheckpointDecision
	if decision == nil {
		return nil
	}
	return CheckpointDecisionParts(*decision)
}

// CheckpointDecisionParts tells the model what a person decided on an approval.
func CheckpointDecisionParts(decision api.CheckpointDecisionMeta) []api.MessageContentPart {
	if decision.Status == api.CheckpointStatusApproved {
		parts := checkpointReceiptParts(decision)
		if decision.Kind == api.CheckpointKindToolApproval {
			parts = append(parts, api.MessageContentPart{
				Content: CheckpointApprovalNotice(), Origin: api.MessageOriginHost,
				Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
				Source: api.ContentSourceCheckpointApproval,
			})
		}
		return parts
	}
	if decision.Status != api.CheckpointStatusRejected {
		return nil
	}
	parts := checkpointReceiptParts(decision)
	parts = append(parts, api.MessageContentPart{
		Content: CheckpointRejectionNotice(), Origin: api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
		Source: api.ContentSourceCheckpointDenial,
	})
	direction := strings.TrimSpace(decision.Guidance)
	if direction == "" {
		return parts
	}
	return append(parts, api.MessageContentPart{
		Content: CheckpointGuidanceNotice(), Origin: api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
		Source: api.ContentSourceCheckpointDenial,
	}, api.MessageContentPart{
		Content: direction, Origin: api.MessageOriginUser,
		Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted,
		Source: checkpointGuidanceSource,
	})
}

func checkpointReceiptParts(decision api.CheckpointDecisionMeta) []api.MessageContentPart {
	decision.Guidance = ""
	body, err := literaljson.Marshal(struct {
		Decision api.CheckpointDecisionMeta `json:"human_checkpoint"`
	}{Decision: decision})
	if err != nil {
		return nil
	}
	return []api.MessageContentPart{{
		Content: string(body), Origin: api.MessageOriginHost,
		Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
		Source: api.ContentSourceCheckpointDecision,
	}}
}

// ProjectContentParts renders parts as model text. Named host-origin parts fail
// closed unless their source is declared model-visible in pkg/api.
func ProjectContentParts(role api.MessageRole, parts []api.MessageContentPart) string {
	var out []string
	for _, raw := range parts {
		part := raw
		content := strings.TrimSpace(part.Content)
		if content == "" || !contentPartModelVisible(part) {
			continue
		}
		if part.Authority.Effective().IsInstruction() {
			out = append(out, content)
			continue
		}
		if contentPartUsesNativeRole(role, part) {
			out = append(out, content)
			continue
		}
		out = append(out, dataHeader(part.Origin, part.Source)+"\n"+content)
	}
	return strings.Join(out, "\n\n")
}

// contentPartModelVisible fails closed on named host, empty, or unknown-origin
// parts: only host sources declared model-visible in pkg/api reach model text.
// Empty-source parts (legitimate plain messages synthesized by MessageTextParts)
// and open dynamic sources on known non-host origins stay visible.
func contentPartModelVisible(part api.MessageContentPart) bool {
	source := strings.TrimSpace(part.Source)
	if source == "" {
		return true
	}
	switch part.Origin {
	case api.MessageOriginUser, api.MessageOriginModel, api.MessageOriginTool,
		api.MessageOriginPeerAgent, api.MessageOriginProject,
		api.MessageOriginAttachment, api.MessageOriginRetrieval:
		return source != api.ContentSourcePolicyFeedback
	case api.MessageOriginHost, api.MessageOriginUnknown:
		return api.HostContentSourceModelVisible(source)
	}
	// Undeclared origins receive the same source restrictions as unknown.
	return api.HostContentSourceModelVisible(source)
}

// Assistant roles structurally identify model output without a transport label.
func contentPartUsesNativeRole(role api.MessageRole, part api.MessageContentPart) bool {
	return role == api.MessageRoleAssistant &&
		part.Origin == api.MessageOriginModel && part.Authority.Effective() == api.ContentAuthorityNone
}

// dataHeader is the one host-authored line above an authority-none part. It names
// where the part came from; authority itself comes from structured provenance.
func dataHeader(origin api.MessageOrigin, source string) string {
	// A source can be a file name, which must not break the single line.
	source = strings.Join(strings.Fields(source), " ")
	if source == "" {
		return fmt.Sprintf("Data from %s:", origin)
	}
	return fmt.Sprintf("Data from %s (%s):", origin, source)
}

// LabelToolMetadata heads externally authored tool metadata with its data header.
func LabelToolMetadata(content string) string {
	content = strings.TrimSpace(content)
	if content == "" {
		return ""
	}
	return dataHeader(api.MessageOriginTool, "tool_metadata") + "\n" + content
}

// stripAssistantTransportMarkers removes markers the model parroted from older
// transcripts. Notes were stripped when published.
func stripAssistantTransportMarkers(msg api.Message) api.Message {
	if msg.Role != api.MessageRoleAssistant || api.IsAgentNoteMessage(msg) {
		return msg
	}
	msg.Content = hostmarker.StripParrotedTransportMarkers(msg.Content)
	if len(msg.ContentParts) == 0 {
		return msg
	}
	parts := make([]api.MessageContentPart, 0, len(msg.ContentParts))
	for _, part := range msg.ContentParts {
		if part.Origin == api.MessageOriginModel {
			part.Content = hostmarker.StripParrotedTransportMarkers(part.Content)
		}
		parts = append(parts, part)
	}
	msg.ContentParts = parts
	return msg
}
