package toolpresentation

// PresentedName is the tool whose presentation a call uses: a retired tool that
// saved transcripts still carry is presented as its recorded successor unless it
// keeps an entry of its own.
func PresentedName(tool string) string {
	if successor, ok := retiredPresentedAs[tool]; ok {
		return successor
	}
	return tool
}
