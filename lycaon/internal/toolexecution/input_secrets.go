package toolexecution

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// inputSecrets puts secrets into the standard input of one started program,
// under the approval that its arguments would need. The program waits at the
// secret's place meanwhile.
func (e *Secrets) inputSecrets(tool string) tools.InputSecretResolver {
	var mu sync.Mutex
	var releases []secretcap.Release
	return func(ctx context.Context, tc tools.ToolContext, text string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if e.secretResolver == nil {
			return "", secretReferenceReject(errSecretReferenceUnavailable)
		}
		args := map[string]any{"standard_input": text}
		resolution, err := e.secretResolver(ctx, args, secretcap.ResolveContext{
			ProjectID: strings.TrimSpace(tc.Identity.ProjectID), ChatSessionID: tc.ChatSessionID(),
			SessionID: strings.TrimSpace(tc.Identity.SessionID), ToolName: tool, ToolCallID: tc.Identity.ToolCallID,
			Derived: tc.Effects.DerivedTexts,
		})
		if err != nil {
			return "", secretReferenceReject(err)
		}
		defer resolution.Finish(ctx)
		for _, release := range releases {
			resolution.ApproveRelease(release)
		}
		tc.Effects.Secrets = resolution
		ctx = secretcap.WithResolution(ctx, resolution)
		if err := e.screenArgvSecrets(ctx, tool, args, tc); err != nil {
			resolution.Withhold(ctx)
			return "", err
		}
		delivery, err := resolution.PrepareDelivery(ctx, nil)
		if err != nil {
			resolution.Withhold(ctx)
			return "", toolrejection.HeldHandOffReject(string(secretmatch.SurfaceCommand), err)
		}
		value, ok := resolution.Arguments["standard_input"].(string)
		if !ok {
			return "", errors.New("the resolved input is not text")
		}
		delivery.Commit(ctx)
		releases = resolution.Releases()
		return value, nil
	}
}
