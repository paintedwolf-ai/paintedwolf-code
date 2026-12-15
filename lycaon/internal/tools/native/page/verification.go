package page

import (
	"context"
	"fmt"
	"github.com/go-rod/rod/lib/proto"
	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/tools"
	"strings"
	"time"
)

// A loader ID identifies the actual loaded document. Reload or navigation
// changes it even for the same URL or held-page handle.
func documentVersion(ctx context.Context, entry *pagesession.Entry) string {
	if entry == nil || entry.Held == nil || entry.Held.Page == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	tree, err := (proto.PageGetFrameTree{}).Call(entry.Held.Page.Context(ctx))
	if err != nil || tree.FrameTree == nil || tree.FrameTree.Frame == nil {
		return ""
	}
	return string(tree.FrameTree.Frame.LoaderID)
}

type pageTransition struct {
	registry         *pagesession.Registry
	tc               tools.ToolContext
	store            progress.Store
	objective        progress.VerificationObjective
	observed         progress.VerificationObservation
	entry            *pagesession.Entry
	initiallyMatched bool
}

func prepareTransition(ctx context.Context, stores []progress.Store, registry *pagesession.Registry, tc tools.ToolContext, entry *pagesession.Entry, id string, actions []browser.CaptureAction) (*pageTransition, error) {
	if len(stores) != 1 || stores[0] == nil || tc.Identity.ToolCallID == "" {
		return nil, fmt.Errorf("progress verification unavailable")
	}
	snap, err := stores[0].Snapshot(ctx, tc.Identity.SessionID)
	if err != nil {
		return nil, err
	}
	var o progress.VerificationObjective
	for _, r := range snap.Rows {
		if r.ID == id && r.Verification != nil {
			o = r.Verification.Objective
			break
		}
	}
	if o.Predicate.Kind != progress.VerificationPredicateTransition || o.TurnID != tc.Turn.UserIntentID || o.SessionID != tc.Identity.SessionID {
		return nil, fmt.Errorf("transition does not address this session and page")
	}
	if o.Predicate.ActionSelector == "" || len(actions) != 1 || actions[0].Type != browser.ActionClick || actions[0].Selector != o.Predicate.ActionSelector || actions[0].Testid != "" {
		return nil, fmt.Errorf("transition requires its declared click selector")
	}
	check := &pageTransition{store: stores[0], registry: registry, tc: tc, entry: entry, objective: o, observed: progress.VerificationObservation{ReceiptID: tc.Identity.ToolCallID, Objective: o, Method: progress.VerificationMethodBrowserTransition, Selector: o.Predicate.Selector}}
	if check.currentArtifact(ctx) != o.Artifact {
		return nil, fmt.Errorf("transition requires the declared document version")
	}
	check.initiallyMatched, err = check.matches(ctx)
	return check, err
}

func (p *pageTransition) matches(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	exists, element, err := p.entry.Held.Page.Context(ctx).Has(p.objective.Predicate.Selector)
	if err != nil || !exists {
		return false, err
	}
	text, err := element.Text()
	return strings.TrimSpace(text) == p.objective.Predicate.Expected, err
}
func (p *pageTransition) finish(ctx context.Context) (*progress.VerificationDecision, error) {
	actual := p.currentArtifact(ctx)
	if actual == p.objective.Artifact && !p.initiallyMatched {
		matches, err := p.matches(ctx)
		if err != nil {
			return nil, err
		}
		p.observed.Executed = true
		p.observed.Mismatch = !matches
		if matches {
			p.observed.Observed = p.objective.Predicate.Expected
		}
	}
	res, err := p.store.Apply(ctx, p.objective.SessionID, progress.Mutation{}, progress.ApplyOptions{Observation: &p.observed, CurrentArtifact: actual})
	if err != nil {
		return nil, err
	}
	for _, r := range res.Snapshot.Rows {
		if r.ID == p.objective.ItemID {
			return &r.Verification.Decision, nil
		}
	}
	return nil, fmt.Errorf("transition objective disappeared")
}

func (p *pageTransition) currentArtifact(ctx context.Context) progress.VerificationArtifact {
	loader := documentVersion(ctx, p.entry)
	switch p.objective.Artifact.Kind {
	case progress.VerificationArtifactDeployment:
		return progress.VerificationArtifact{Kind: progress.VerificationArtifactDeployment, Identity: p.entry.ID, Version: loader}
	case progress.VerificationArtifactSourceTree:
		rev, root, path := p.registry.DocumentSource(p.tc.Identity.SessionID, p.entry.ID, loader)
		if rev != "" && root != "" {
			current, identity := sourceledger.VerificationState(ctx, p.tc.Source.Observations, path)
			if rev == current && root == identity {
				return progress.VerificationArtifact{Kind: progress.VerificationArtifactSourceTree, Identity: root, Version: rev}
			}
		}
	case progress.VerificationArtifactFile:
		// A page carries no file version, so a file objective matches nothing.
	}
	return progress.VerificationArtifact{}
}
