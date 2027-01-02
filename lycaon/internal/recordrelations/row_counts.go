package recordrelations

// RowCountText is what a result says of the rows that a call wrote.
type RowCountText struct {
	Changed string `yaml:"changed"`
	Same    string `yaml:"same"`
}

// ResultWorkerText is what a result says of the worker that a row started, or
// whose result it took, reviewed or noted as read.
type ResultWorkerText struct {
	Stopped string `yaml:"stopped"`
	Unread  string `yaml:"unread"`
	Scratch string `yaml:"scratch"`
}

// UnmatchedText is what a result says of a statement that wrote no row.
type UnmatchedText struct {
	Change string `yaml:"change"`
	Add    string `yaml:"add"`
	// Rows follows Change where the rows there are can be named.
	Rows string `yaml:"rows"`
}
