package enginepaths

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
