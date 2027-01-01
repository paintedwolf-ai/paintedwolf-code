package tools

import (
	"context"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// FileSecretWriteRequest describes a validated managed-secret file write
// deferred from a restricted native command sink (sed or yq) to the single
// host resolution and file-screen boundary after admission succeeds. Text is
// a staged file whose references are resolved in place of ReferenceIDs.
type FileSecretWriteRequest struct {
	Command           string
	TargetDisplayPath string
	TargetAbsPath     string
	ReferenceIDs      []string
	LineOriented      bool
	Text              *CommandOutputText
}

// FileSecretWriteResolver resolves approved opaque managed references privately
// and screens their release against the file-write surface after admission.
type FileSecretWriteResolver func(ctx context.Context, tc ToolContext, req FileSecretWriteRequest) (*secretcap.Resolution, error)

// InputSecretResolver returns text with the values of the secrets it names,
// once their use by the program that reads the text is approved.
type InputSecretResolver func(ctx context.Context, tc ToolContext, text string) (string, error)

func (tc ToolContext) PrepareFileDelivery(ctx context.Context) (*secretcap.PreparedDelivery, error) {
	if !tc.Invocation.Contract.SecretReferenceSurface.IsFile() {
		return nil, nil
	}
	delivery, err := tc.Effects.Secrets.PrepareDelivery(ctx, nil)
	if err != nil {
		return nil, toolrejection.HeldHandOffReject(string(secretmatch.SurfaceFile), err)
	}
	return delivery, nil
}

func (tc ToolContext) WithholdFileDelivery(ctx context.Context) {
	if tc.Invocation.Contract.SecretReferenceSurface.IsFile() {
		tc.Effects.Secrets.Withhold(ctx)
	}
}
