package sourceview

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/policycode"
	attachmentformat "github.com/lycaon/lycaon/internal/promptattach/format"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
)

// ReadTextDocument loads a text document with its encoding, raw identity and the
// stat facts of the open file. Retained tool output keeps the session's spill
// bound for either access. The base of a change is the host's own read.
func ReadTextDocument(ctx context.Context, tool string, access Access, tctx tools.ToolContext, resolved projectpaths.Resolved) (textfile.UntrustedDocument, FileStatFacts, error) {
	maxBytes := access.MaxBytes()
	if resolved.ToolOutput && access != AccessCommand {
		maxBytes = int64(tooloutput.EffectiveMaxSpillFileBytes(tctx.Host.MaxToolSpillBytes))
	}
	open := func() (*os.File, error) { return resolved.OpenRead(ctx, tctx, nil) }
	if access == AccessMutate {
		open = func() (*os.File, error) { return fseffect.OpenRead(resolved.EffectLocation()) }
	}
	f, err := open()
	if err != nil {
		return textfile.UntrustedDocument{}, FileStatFacts{}, err
	}
	defer func() { _ = f.Close() }()
	raw, stat, err := ReadOpened(tool, access, f, resolved.DisplayPath, resolved.Compressed, maxBytes)
	if err != nil {
		return textfile.UntrustedDocument{}, FileStatFacts{}, err
	}
	doc, err := textDocument(tool, access, resolved, raw, maxBytes)
	return doc, stat, err
}

func textDocument(tool string, access Access, resolved projectpaths.Resolved, raw []byte, maxBytes int64) (textfile.UntrustedDocument, error) {
	doc, _, err := textfile.Open(raw, textfile.LimitsForRaw(maxBytes))
	if err == nil {
		return doc, nil
	}
	if textTooLarge(err) {
		return textfile.UntrustedDocument{}, access.SizeReject(tool, resolved.DisplayPath, int64(len(raw)), maxBytes)
	}
	data := map[string]any{"path": resolved.DisplayPath, "bytes": len(raw), "reason": err.Error()}
	_, data["workspace_image_supported"] = attachmentformat.WorkspaceImageMIME(filepath.Ext(resolved.DisplayPath))
	return textfile.UntrustedDocument{}, &toolrejection.ToolReject{Code: policycode.ReadBinaryDenied, Data: data}
}

// EncodeText encodes mutation content in the opened file's representation,
// or as UTF-8 for a create. Content above the mutation budget rejects with
// EDIT_FILE_TOO_LARGE; only the UTF-8 length is a measured size, since another
// encoding's length is unknown once its encoder stops.
func EncodeText(tool, path string, doc *textfile.UntrustedDocument, content string) ([]byte, error) {
	var encoded []byte
	var err error
	measured := int64(0)
	if doc != nil {
		encoded, err = doc.Encode(content)
	} else {
		encoded, err = textfile.EncodeBounded(content, textfile.UTF8, textfile.LimitsForRaw(readcaps.MaxMutationBytes))
		measured = int64(len(content))
	}
	if textTooLarge(err) {
		return nil, MutationSizeReject(tool, path, measured)
	}
	if err != nil {
		return nil, fmt.Errorf("encode bounded text file: %w", err)
	}
	return encoded, nil
}

func textTooLarge(err error) bool {
	return errors.Is(err, textfile.ErrRawTooLarge) || errors.Is(err, textfile.ErrTextTooLarge)
}
