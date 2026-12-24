package sourceview

import "context"

// InventoryCapture holds one authorized source file captured for a graph view.
// When Oversized is true, Text is empty, Size and Digest cover the full file,
// and Header holds up to the header window from the same open file.
type InventoryCapture struct {
	Text      string
	Header    []byte
	Digest    string
	Size      int64
	Oversized bool
	// Work is the working memory the read needed.
	Work  int64
	Close func()
}

// InventoryReads reads the files of one root under the caller's authority.
type InventoryReads struct {
	Capture func(ctx context.Context, path string) (InventoryCapture, error)
	// Head reads at most limit bytes from the start of a file.
	Head  func(ctx context.Context, path string, limit int) ([]byte, error)
	Close func()
}
