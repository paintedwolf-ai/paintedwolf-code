package enginepaths

// DatabaseVariablePattern is the unanchored grammar of the shell variable that
// names a chat's database folder. The Python guest compiles it too, so it
// stays within the syntax both share.
const DatabaseVariablePattern = "db(?:_(?:[2-9]|[1-9][0-9]{1,8}))?"

// SQLiteSidecarSuffixes lists the journal companions of one database.
func SQLiteSidecarSuffixes() []string {
	return []string{"-wal", "-shm", "-journal"}
}

// SQLiteFiles returns the database first, followed by its possible sidecars.
func SQLiteFiles(path string) []string {
	suffixes := SQLiteSidecarSuffixes()
	files := make([]string, 1, len(suffixes)+1)
	files[0] = path
	for _, suffix := range suffixes {
		files = append(files, path+suffix)
	}
	return files
}
