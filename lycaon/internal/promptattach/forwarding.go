package promptattach

import (
	"path"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// ForwardedKind identifies an openable attachment or path reference.
type ForwardedKind string

const (
	ForwardedPayload        ForwardedKind = "payload"
	ForwardedPathFile       ForwardedKind = "path_file"
	ForwardedPathFolder     ForwardedKind = "path_folder"
	ForwardedExternalFile   ForwardedKind = "external_file"
	ForwardedExternalFolder ForwardedKind = "external_folder"
)

// ForwardedAttachment identifies content available to a worker.
type ForwardedAttachment struct {
	Filename  string
	MIME      string
	Path      string
	SizeBytes int64
	Kind      ForwardedKind
	StartLine int
	EndLine   int
}

// Hint returns the worker's access instruction.
func (h ForwardedAttachment) Hint() string {
	if h.Kind == ForwardedPathFolder || h.Kind == ForwardedExternalFolder {
		return PathFolderHintPrefix + h.Path + "]"
	}
	if h.Kind == ForwardedPathFile || h.Kind == ForwardedExternalFile {
		display := h.Path
		if h.StartLine >= 1 {
			if h.EndLine > h.StartLine {
				display = h.Path + ":" + strconv.Itoa(h.StartLine) + "-" + strconv.Itoa(h.EndLine)
			} else {
				display = h.Path + ":" + strconv.Itoa(h.StartLine)
			}
		}
		if strings.HasPrefix(h.MIME, "image/") {
			return PathImageHintPrefix + display + "]"
		}
		return PathFileHintPrefix + display + "]"
	}
	if strings.HasPrefix(h.MIME, "image/") {
		return PathImageHintPrefix + h.Path + "]"
	}
	return BodyHint(h.MIME, h.Path)
}

// ForwardedAttachmentsFromMessage reads stamped attachment metadata.
func ForwardedAttachmentsFromMessage(msg api.Message) []ForwardedAttachment {
	return ForwardedAttachmentsFromParts(msg.ContentParts)
}

// ForwardedAttachmentsFromParts reads stamped attachment metadata.
func ForwardedAttachmentsFromParts(parts []api.MessageContentPart) []ForwardedAttachment {
	if len(parts) == 0 {
		return nil
	}
	out := make([]ForwardedAttachment, 0, len(parts))
	for _, part := range parts {
		if h, ok := ForwardedAttachmentFromPart(part); ok {
			out = append(out, h)
		}
	}
	return out
}

// ForwardedAttachmentFromPart reads one openable content part.
func ForwardedAttachmentFromPart(part api.MessageContentPart) (ForwardedAttachment, bool) {
	switch part.Origin {
	case api.MessageOriginAttachment:
		if strings.TrimSpace(part.Source) == "" || strings.TrimSpace(part.Path) == "" {
			return ForwardedAttachment{}, false
		}
		h := ForwardedAttachment{
			Filename:  part.Source,
			MIME:      strings.TrimSpace(part.MediaType),
			Path:      part.Path,
			SizeBytes: part.SizeBytes,
			Kind:      ForwardedPayload,
		}
		return h, h.MIME != "" && h.SizeBytes > 0
	case api.MessageOriginRetrieval:
		switch part.ReferenceKind {
		case api.MessageReferenceKindPathFile, api.MessageReferenceKindPathFolder,
			api.MessageReferenceKindExternalFile, api.MessageReferenceKindExternalFolder:
			if strings.TrimSpace(part.Path) == "" {
				return ForwardedAttachment{}, false
			}
			loc := part.Path
			kind := ForwardedPathFile
			switch part.ReferenceKind {
			case api.MessageReferenceKindPathFolder:
				kind = ForwardedPathFolder
			case api.MessageReferenceKindExternalFile:
				kind = ForwardedExternalFile
			case api.MessageReferenceKindExternalFolder:
				kind = ForwardedExternalFolder
			case api.MessageReferenceKindPathFile, api.MessageReferenceKindSearchHit:
			}
			name := path.Base(loc)
			if name == "." || name == "/" || name == "" {
				name = loc
			}
			return ForwardedAttachment{
				Filename:  name,
				MIME:      strings.TrimSpace(part.MediaType),
				Path:      loc,
				SizeBytes: part.SizeBytes,
				Kind:      kind,
				StartLine: part.StartLine,
				EndLine:   part.EndLine,
			}, true
		case api.MessageReferenceKindSearchHit:
		}
	case api.MessageOriginHost, api.MessageOriginUser, api.MessageOriginModel, api.MessageOriginTool,
		api.MessageOriginPeerAgent, api.MessageOriginProject, api.MessageOriginUnknown:
	}
	return ForwardedAttachment{}, false
}
