package recordrelations

// RowCountText is what a result says of the rows that a call wrote.
type RowCountText struct {
	Changed string `yaml:"changed"`
	Same    string `yaml:"same"`
}

// UnmatchedText is what a result says of a statement that wrote no row.
type UnmatchedText struct {
	Change string `yaml:"change"`
	Add    string `yaml:"add"`
	// Rows follows Change where the rows there are can be named.
	Rows string `yaml:"rows"`
}
