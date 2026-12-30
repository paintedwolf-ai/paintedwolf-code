package transcript

import "github.com/lycaon/lycaon/pkg/api"

// maxProjectionShrink is the multiple of a limit past which a text counts as too
// long without projecting it. Projection saves most by unescaping JSON, which
// turns at most six bytes into one.
const maxProjectionShrink = 6

// ProjectedBytes is the length of the text a model reads for msg: the projected
// message, without the authority notice its request carries once.
func ProjectedBytes(msg api.Message) int {
	return len(projectMessage(api.NormalizeMessageProvenance(msg)).Content)
}

// ProjectsWithin reports whether a model reads msg in at most maxBytes.
func ProjectsWithin(msg api.Message, maxBytes int) bool {
	return len(msg.Content) <= maxProjectionShrink*maxBytes && ProjectedBytes(msg) <= maxBytes
}
