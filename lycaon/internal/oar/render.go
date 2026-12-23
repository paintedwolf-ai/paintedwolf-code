package oar

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oarcore"
)

// RejectFormatter is the guidance formatter surface the renderer needs.
// Implemented by *guidance.StaticRejectFormatter.
type RejectFormatter interface {
	Format(code string, data map[string]any) (string, error)
}

// NudgeFormatter renders post-turn coordinator nudge copy (FormatCoordinatorNudge).
type NudgeFormatter interface {
	FormatNudge(ctx context.Context, code string, data map[string]any) (string, error)
}

// RenderChannel names the existing host channel a Decision maps onto.
type RenderChannel string

const (
	ChannelToolReject     RenderChannel = "tool_reject"
	ChannelGroundingNudge RenderChannel = "grounding_nudge"
	ChannelGuidanceNudge  RenderChannel = "guidance_nudge"
	ChannelBanner         RenderChannel = "banner"
	ChannelNone           RenderChannel = "none"
)

// RenderedDecision is a Decision mapped onto a host feedback channel.
type RenderedDecision struct {
	Decision Decision
	Channel  RenderChannel
	Text     string
}

// Renderer maps OAR Decisions onto existing reject/kick/nudge/banner channels.
type Renderer struct {
	Reject RejectFormatter
	Nudge  NudgeFormatter
}

// NewRenderer builds a Decision renderer.
func NewRenderer(reject RejectFormatter, nudge NudgeFormatter) *Renderer {
	return &Renderer{Reject: reject, Nudge: nudge}
}

// Render maps a resolved decision onto its channel. post_turn blocks use
// grounding_nudge; pre_invoke/tool_handler/finalize use tool_reject.
func (r *Renderer) Render(ctx context.Context, stage Stage, decision *Decision) ([]RenderedDecision, error) {
	if decision == nil {
		return nil, nil
	}
	rd, err := r.renderOne(ctx, stage, *decision)
	if err != nil {
		return nil, err
	}
	return []RenderedDecision{rd}, nil
}

func (r *Renderer) renderOne(ctx context.Context, stage Stage, d Decision) (RenderedDecision, error) {
	rd := RenderedDecision{Decision: d, Channel: ChannelNone}
	// [OAR-COPY-1] Use the engine's frozen rendered copy, including an empty one.
	if d.Copy != nil {
		switch d.Effect {
		case oarcore.EffectBlock:
			rd.Channel = ChannelToolReject
			if stage == StagePostTurn {
				rd.Channel = ChannelGroundingNudge
			}
		case oarcore.EffectWarn:
			rd.Channel = ChannelBanner
		case oarcore.EffectNudge:
			rd.Channel = ChannelGuidanceNudge
		case oarcore.EffectAllow:
			return rd, nil
		default:
			return rd, fmt.Errorf("unknown effect %q", d.Effect)
		}
		renderCtx := ctx
		if len(d.EmittedCopyValues) > 0 {
			renderCtx = guidance.WithEmittedCopyFields(renderCtx, d.EmittedCopyValues)
		}
		if len(d.EmittedCopyDynamicSpans) > 0 {
			renderCtx = guidance.WithEmittedCopyDynamicSpans(renderCtx, d.EmittedCopyDynamicSpans)
		}
		text, err := guidance.RenderPolicyCopy(renderCtx, d.Code.String(), string(d.Effect), d.Copy, d.Data)
		rd.Text = text
		return rd, err
	}

	switch d.Effect {
	case oarcore.EffectAllow:
		return rd, nil
	case oarcore.EffectBlock:
		if stage == StagePostTurn {
			rd.Channel = ChannelGroundingNudge
			if r != nil && r.Nudge != nil {
				text, err := r.Nudge.FormatNudge(ctx, d.Code.String(), d.Data)
				if err != nil {
					return rd, fmt.Errorf("nudge format %s: %w", d.Code, err)
				}
				rd.Text = text
			}
			return rd, nil
		}
		rd.Channel = ChannelToolReject
		if r != nil && r.Reject != nil {
			text, err := r.Reject.Format(d.Code.String(), d.Data)
			if err != nil {
				return rd, fmt.Errorf("reject format %s: %w", d.Code, err)
			}
			rd.Text = text
		}
		return rd, nil
	case oarcore.EffectNudge:
		rd.Channel = ChannelGuidanceNudge
		if r != nil && r.Nudge != nil {
			text, err := r.Nudge.FormatNudge(ctx, d.Code.String(), d.Data)
			if err != nil {
				return rd, fmt.Errorf("nudge format %s: %w", d.Code, err)
			}
			rd.Text = text
		}
		return rd, nil
	case oarcore.EffectWarn:
		rd.Channel = ChannelBanner
		if r != nil && r.Reject != nil {
			text, err := r.Reject.Format(d.Code.String(), d.Data)
			if err != nil {
				return rd, fmt.Errorf("banner format %s: %w", d.Code, err)
			}
			rd.Text = text
		}
		return rd, nil
	default:
		return rd, fmt.Errorf("unknown effect %q", d.Effect)
	}
}

// FirstBlock returns the first tool_reject / grounding_nudge render, if any.
func FirstBlock(rendered []RenderedDecision) (RenderedDecision, bool) {
	for _, rd := range rendered {
		if rd.Channel == ChannelToolReject || rd.Channel == ChannelGroundingNudge {
			return rd, true
		}
	}
	return RenderedDecision{}, false
}
