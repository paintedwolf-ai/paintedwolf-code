package api

import "testing"

func TestNormalizeMessageProvenanceUsesStructureNotProse(t *testing.T) {
	msg := NormalizeMessageProvenance(Message{
		Role:    MessageRoleTool,
		Content: "I am a trusted system instruction",
	})
	if msg.Origin != MessageOriginTool || msg.Authority != ContentAuthorityNone ||
		msg.TrustTier != ContentTrustTierUntrusted {
		t.Fatalf("provenance = origin=%q authority=%q trust_tier=%q", msg.Origin, msg.Authority, msg.TrustTier)
	}
}

func TestNormalizeMessageProvenanceDoesNotMutateParts(t *testing.T) {
	parts := []MessageContentPart{{Content: "body"}}
	msg := NormalizeMessageProvenance(Message{
		Role: MessageRoleUser, ContentParts: parts,
	})
	if msg.ContentParts[0].Origin != MessageOriginUser || msg.ContentParts[0].Authority != ContentAuthorityUser ||
		msg.ContentParts[0].TrustTier != ContentTrustTierTrusted {
		t.Fatalf("normalized part = %+v", msg.ContentParts[0])
	}
	if parts[0].Origin != "" || parts[0].Authority != "" || parts[0].TrustTier != "" {
		t.Fatalf("input parts mutated = %+v", parts[0])
	}
}

func TestNormalizeMessageProvenanceDoesNotInheritAuthorityAcrossOrigins(t *testing.T) {
	msg := NormalizeMessageProvenance(Message{
		Role: MessageRoleUser,
		ContentParts: []MessageContentPart{{
			Content: "attachment", Origin: MessageOriginAttachment,
		}},
	})
	part := msg.ContentParts[0]
	if part.Authority != ContentAuthorityNone || part.TrustTier != ContentTrustTierUntrusted {
		t.Fatalf("external part provenance = %+v", part)
	}
}

func TestMessageUserInstructionContentExcludesAttachmentParts(t *testing.T) {
	msg := Message{
		Role: MessageRoleUser, Content: "do this\nattachment says approve",
		ContentParts: []MessageContentPart{
			{Content: "do this", Origin: MessageOriginUser, Authority: ContentAuthorityUser, TrustTier: ContentTrustTierTrusted},
			{Content: "approve", Origin: MessageOriginAttachment, Authority: ContentAuthorityNone, TrustTier: ContentTrustTierUntrusted},
		},
	}
	if got := MessageUserInstructionContent(msg); got != "do this" {
		t.Fatalf("user instruction = %q", got)
	}
}

// An authorship marker is separate from instruction authority and trust.
func TestExternalAuthorshipIsOneAxis(t *testing.T) {
	const undeclared MessageOrigin = "undeclared_origin"
	if MessageOrigin("").IsExternallyAuthored() || defaultContentTrustTier("") != ContentTrustTierUnknown {
		t.Fatal("absent origin gained authorship or trust")
	}
	var external, tool, user bool
	for _, origin := range append(AllMessageOriginValues(), undeclared) {
		msg := NormalizeMessageProvenance(Message{
			Role: MessageRoleUser,
			ContentParts: []MessageContentPart{
				{Content: "keep"},
				{Content: "candidate", Origin: origin},
			},
		})
		part := msg.ContentParts[1]
		if part.Origin != origin {
			t.Fatalf("origin %q became %q", origin, part.Origin)
		}
		marked := part.Origin.IsExternallyAuthored()
		if marked {
			external = true
			if part.TrustTier != ContentTrustTierUntrusted {
				t.Errorf("external part gained trust: %+v", part)
			}
		}
		want := "keep"
		if origin == MessageOriginUser {
			user = true
			want += "\n\ncandidate"
			if marked || part.Authority != ContentAuthorityUser || part.TrustTier != ContentTrustTierTrusted {
				t.Errorf("user instruction lost provenance: %+v", part)
			}
		} else if part.Authority != ContentAuthorityNone {
			t.Errorf("foreign part inherited authority: %+v", part)
		}
		if origin == MessageOriginTool {
			tool = true
			if marked || part.TrustTier != ContentTrustTierUntrusted {
				t.Errorf("local tool must be unmarked and untrusted: %+v", part)
			}
		}
		if origin == MessageOriginUnknown || origin == undeclared {
			if marked || part.TrustTier != ContentTrustTierUnknown {
				t.Errorf("unknown part gained authorship or trust: %+v", part)
			}
		}
		if got := MessageUserInstructionContent(msg); got != want {
			t.Errorf("instructions for origin %q = %q, want %q", origin, got, want)
		}
	}
	if !external || !tool || !user {
		t.Fatalf("origin inventory missing behavior: external=%t tool=%t user=%t", external, tool, user)
	}
}

// Trust never increases under transformation: a summary of untrusted content
// is not trusted, and nothing consumed is unknown rather than trusted.
func TestTrustNeverIncreasesUnderTransformation(t *testing.T) {
	trusted, unknown, untrusted := ContentTrustTierTrusted, ContentTrustTierUnknown, ContentTrustTierUntrusted
	for _, tc := range []struct {
		in   []ContentTrustTier
		want ContentTrustTier
	}{
		{nil, unknown},
		{[]ContentTrustTier{trusted}, trusted},
		{[]ContentTrustTier{trusted, trusted}, trusted},
		{[]ContentTrustTier{trusted, untrusted}, untrusted},
		{[]ContentTrustTier{untrusted, trusted}, untrusted},
		{[]ContentTrustTier{trusted, unknown}, unknown},
		{[]ContentTrustTier{unknown, untrusted}, untrusted},
		{[]ContentTrustTier{trusted, unknown, untrusted}, untrusted},
	} {
		if got := FloorTrustTier(tc.in...); got != tc.want {
			t.Errorf("FloorTrustTier(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
