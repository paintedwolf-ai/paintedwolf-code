package sourceview

// InventoryCapture holds one authorized source file captured for a graph view.
// When Oversized is true, Text is empty, Size and Digest cover the full file,
// and Header holds up to the header window from the same open file.
type InventoryCapture struct {
	Text      string
	Header    []byte
	Digest    string
	Size      int64
	Oversized bool
	Close     func()
}
