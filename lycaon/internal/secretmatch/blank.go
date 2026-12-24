package secretmatch

// BlankBytes masks bytes in place and keeps line breaks, so no line and no
// byte range beside them moves.
func BlankBytes(covered []byte) {
	for i, b := range covered {
		if b != '\n' && b != '\r' {
			covered[i] = '*'
		}
	}
}
