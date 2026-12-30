package recordrelations

// QueryTable is one table or view a query can name on its own. A name that both
// the folder databases and the session records use is not among them, because it
// does not say which database it means.
type QueryTable struct {
	Name     string
	Database Database
}
