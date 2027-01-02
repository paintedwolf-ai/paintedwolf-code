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

// AfterCommandText is what a result says of an act that runs after the command
// has ended, and of files read in the same command before a landing ran.
type AfterCommandText struct {
	Outcome           string `yaml:"outcome"`
	ReadBeforeLanding string `yaml:"read_before_landing"`
}

// AfterCommand is populated by relations.generated.go from record-relations.yaml.
var AfterCommand AfterCommandText
