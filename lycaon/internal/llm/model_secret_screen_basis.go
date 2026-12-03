package llm

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// screenBasis captures the private one-attempt evidence and policy state of one Screen pass.
type screenBasis struct {
	valid             bool
	destination       ScreenDestination
	projectID         string
	rootSessionID     string
	payloadDigest     [32]byte
	policyRevision    string
	evidenceDigest    [32]byte
	harvestDigest     [32]byte
	classification    map[secretmatch.SecretFingerprint]bool
	classificationRev string
}

// BasisFreshness is the typed result of rechecking a screening basis at the
// head of a contended inference lane.
type BasisFreshness uint8

const (
	// BasisChanged means at least one screening input changed (or could not be
	// validated) and the request must leave the queue and screen again.
	BasisChanged BasisFreshness = iota
	// BasisUnchanged means every screening input still matches the basis.
	BasisUnchanged
	// BasisWouldWait means freshness cannot be answered without waiting on the
	// credential index.
	BasisWouldWait
)

type revalidatingSecretScreen interface {
	OutboundSecretScreen
	ScreenWithBasis(ctx context.Context, destination ScreenDestination, policyRev string, req modelcall.CompletionRequest) (modelcall.CompletionRequest, screenBasis, error)
	FreshBasis(ctx context.Context, destination ScreenDestination, policyRev string, req modelcall.CompletionRequest, basis screenBasis, allowWait bool) BasisFreshness
}

// FreshBasis reports whether destination, policy, request payload, classifications,
// capability grants, and harvested evidence remain identical after a contention wait.
// When allowWait is false, it never calls the waiting evidence reader: if a
// non-waiting reader is installed it returns BasisWouldWait when not current, and
// if only the waiting reader is installed it returns BasisWouldWait immediately.
func (s *ModelSecretScreen) FreshBasis(
	ctx context.Context,
	destination ScreenDestination,
	policyRev string,
	req modelcall.CompletionRequest,
	basis screenBasis,
	allowWait bool,
) BasisFreshness {
	if !basis.valid || destination != basis.destination || policyRev != basis.policyRevision {
		return BasisChanged
	}
	payloadDigest, err := requestScreenDigest(req)
	if err != nil || payloadDigest != basis.payloadDigest {
		return BasisChanged
	}
	if s == nil {
		return BasisUnchanged
	}
	attr := curationctx.SessionFrom(ctx)
	sessionID := firstNonEmpty(req.Debug.SessionID, attr.SessionID)
	projectID := firstNonEmpty(req.Debug.ProjectID, attr.ProjectID)
	projectDir := firstNonEmpty(req.Debug.ProjectDir, attr.ProjectDir)
	rootSessionID := firstNonEmpty(req.Debug.RootSessionID, req.Debug.ParentSessionID, attr.ParentSessionID, sessionID)
	if projectID != basis.projectID || rootSessionID != basis.rootSessionID {
		return BasisChanged
	}
	ctx = secretmatch.WithAskAttribution(ctx, secretmatch.AskAttribution{
		SessionID: sessionID, RootSessionID: rootSessionID,
		ProjectID: projectID, ProjectDir: projectDir,
	})
	var values []secretmatch.Remembered
	if projectID != "" {
		if !allowWait {
			if s.evidenceIfCurrent != nil {
				var current bool
				var err error
				values, current, err = s.evidenceIfCurrent(ctx, projectID, rootSessionID)
				if err != nil {
					return BasisChanged
				}
				if !current {
					return BasisWouldWait
				}
			} else if s.evidence != nil {
				return BasisWouldWait
			}
		} else if s.evidence != nil {
			var err error
			values, err = s.evidence(ctx, projectID, rootSessionID)
			if err != nil {
				return BasisChanged
			}
		}
	}
	if rememberedDigest(values) != basis.evidenceDigest {
		return BasisChanged
	}
	if s.matcher.Inert() {
		return BasisUnchanged
	}
	if err := s.matcher.CheckClassification(ctx, basis.classification); err != nil {
		return BasisChanged
	}
	if s.matcher.ClassificationRevision(ctx) != basis.classificationRev {
		return BasisChanged
	}
	if s.matcher.HarvestDigest(ctx) != basis.harvestDigest {
		return BasisChanged
	}
	return BasisUnchanged
}

func snapshotScreenBasis(
	ctx context.Context,
	s *ModelSecretScreen,
	destination ScreenDestination,
	policyRev string,
	originalReq modelcall.CompletionRequest,
	projectID, rootSessionID string,
	classification map[secretmatch.SecretFingerprint]bool,
	classificationRev string,
	values []secretmatch.Remembered,
) screenBasis {
	payloadDigest, err := requestScreenDigest(originalReq)
	if err != nil {
		return screenBasis{}
	}
	basis := screenBasis{
		valid:             true,
		destination:       destination,
		projectID:         projectID,
		rootSessionID:     rootSessionID,
		payloadDigest:     payloadDigest,
		policyRevision:    policyRev,
		evidenceDigest:    rememberedDigest(values),
		classification:    classification,
		classificationRev: classificationRev,
	}
	if s != nil && !s.matcher.Inert() {
		basis.harvestDigest = s.matcher.HarvestDigest(ctx)
	}
	return basis
}

func requestScreenDigest(req modelcall.CompletionRequest) ([32]byte, error) {
	encoded, err := json.Marshal(struct {
		Model                 string
		Think                 modelcall.ThinkLevel
		Composition           modelcall.RequestComposition
		ThinkingOverride      *modelcall.ThinkingOverride
		ThinkingOverrideStyle modelinfo.ThinkStyle
		ResponseFormat        *modelcall.ResponseFormat
		Messages              []api.Message
		Tools                 []tools.ToolMeta
	}{
		Model:                 req.Model,
		Think:                 req.Think,
		Composition:           req.Composition,
		ThinkingOverride:      req.ThinkingOverride,
		ThinkingOverrideStyle: req.ThinkingOverrideStyle,
		ResponseFormat:        req.ResponseFormat,
		Messages:              req.Messages,
		Tools:                 req.Tools,
	})
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(encoded), nil
}

func rememberedDigest(values []secretmatch.Remembered) [32]byte {
	if len(values) == 0 {
		return [32]byte{}
	}
	items := slices.Clone(values)
	slices.SortFunc(items, func(a, b secretmatch.Remembered) int {
		if c := strings.Compare(a.Secret, b.Secret); c != 0 {
			return c
		}
		if c := strings.Compare(a.Reference, b.Reference); c != 0 {
			return c
		}
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.RuleID, b.RuleID)
	})
	h := sha256.New()
	writeStr := func(s string) {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(len(s))) // #nosec G115 -- secret sizes are bounded by MaxSecretBytes.
		_, _ = h.Write(b[:])
		_, _ = h.Write([]byte(s))
	}
	for _, v := range items {
		writeStr(v.Secret)
		writeStr(v.Name)
		writeStr(v.Origin)
		writeStr(v.RuleID)
		writeStr(v.Title)
		writeStr(string(v.Source))
		writeStr(v.Reference)
		var flags [2]byte
		if v.Retired {
			flags[0] = 1
		}
		if v.NonDisclosable {
			flags[1] = 1
		}
		_, _ = h.Write(flags[:])
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}
