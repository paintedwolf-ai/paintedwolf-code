package filefacts

// Schema creates the tables. A file's rows are replaced together with the
// record of its content in the same database, so they need no digest of their own.
const Schema = `
CREATE TABLE IF NOT EXISTS fact_names(id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE);
CREATE TABLE IF NOT EXISTS fact_files(
	id INTEGER PRIMARY KEY, path TEXT NOT NULL UNIQUE, lang TEXT NOT NULL, size INTEGER NOT NULL, problem TEXT NOT NULL,
	nodes INTEGER NOT NULL, sites INTEGER NOT NULL, python INTEGER NOT NULL, flags INTEGER NOT NULL, header TEXT NOT NULL, lost TEXT, gaps TEXT, open TEXT, stars TEXT);
CREATE TABLE IF NOT EXISTS fact_decls(
	file INTEGER NOT NULL, slot INTEGER NOT NULL, idx INTEGER NOT NULL, parent INTEGER NOT NULL, start INTEGER NOT NULL, stop INTEGER NOT NULL,
	line INTEGER NOT NULL, col INTEGER NOT NULL, node INTEGER NOT NULL, scope INTEGER NOT NULL, name INTEGER NOT NULL, qualified INTEGER NOT NULL,
	kind INTEGER NOT NULL, reach TEXT NOT NULL, flags INTEGER NOT NULL, shape TEXT, PRIMARY KEY(file, slot)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS fact_decls_name ON fact_decls(name);
CREATE INDEX IF NOT EXISTS fact_decls_qualified ON fact_decls(qualified);
CREATE TABLE IF NOT EXISTS fact_sites(
	file INTEGER NOT NULL, ord INTEGER NOT NULL, idx INTEGER NOT NULL, parent INTEGER NOT NULL, start INTEGER NOT NULL, stop INTEGER NOT NULL,
	line INTEGER NOT NULL, col INTEGER NOT NULL, node INTEGER NOT NULL, owner INTEGER NOT NULL, spelling INTEGER NOT NULL, use INTEGER NOT NULL,
	target INTEGER NOT NULL, ref INTEGER NOT NULL, flags INTEGER NOT NULL, reason INTEGER NOT NULL, options TEXT, via TEXT, PRIMARY KEY(file, ord)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS fact_refs(
	file INTEGER NOT NULL, ord INTEGER NOT NULL, calls INTEGER NOT NULL, flags INTEGER NOT NULL, runs INTEGER NOT NULL, module INTEGER NOT NULL,
	own INTEGER NOT NULL, name INTEGER NOT NULL, package INTEGER NOT NULL, arguments TEXT, PRIMARY KEY(file, ord)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS fact_imports(
	file INTEGER NOT NULL, ord INTEGER NOT NULL, idx INTEGER NOT NULL, parent INTEGER NOT NULL, start INTEGER NOT NULL, stop INTEGER NOT NULL,
	line INTEGER NOT NULL, col INTEGER NOT NULL, node INTEGER NOT NULL, module INTEGER NOT NULL, anchor INTEGER NOT NULL, own INTEGER NOT NULL,
	name INTEGER NOT NULL, alias INTEGER NOT NULL, flags INTEGER NOT NULL, problem INTEGER NOT NULL, PRIMARY KEY(file, ord)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS fact_imports_module ON fact_imports(module);
CREATE TABLE IF NOT EXISTS fact_forwards(
	file INTEGER NOT NULL, ord INTEGER NOT NULL, scope INTEGER NOT NULL, alias INTEGER NOT NULL, module INTEGER NOT NULL, name INTEGER NOT NULL,
	invalid INTEGER NOT NULL, reach TEXT NOT NULL, PRIMARY KEY(file, ord)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS fact_packages(
	file INTEGER NOT NULL, ord INTEGER NOT NULL, name INTEGER NOT NULL, slot INTEGER NOT NULL, PRIMARY KEY(file, ord)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS fact_packages_name ON fact_packages(name);
CREATE TABLE IF NOT EXISTS fact_go_functions(
	file INTEGER NOT NULL, ord INTEGER NOT NULL, name INTEGER NOT NULL, package INTEGER NOT NULL, slot INTEGER NOT NULL, PRIMARY KEY(file, ord)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS fact_go_functions_name ON fact_go_functions(name);
CREATE TABLE IF NOT EXISTS fact_changed_modules(
	file INTEGER NOT NULL, ord INTEGER NOT NULL, module INTEGER NOT NULL, anchor INTEGER NOT NULL, own INTEGER NOT NULL, PRIMARY KEY(file, ord)) WITHOUT ROWID;
`

// parts are the tables that hold rows of a file.
var parts = []string{"fact_decls", "fact_sites", "fact_refs", "fact_imports", "fact_forwards", "fact_packages", "fact_go_functions", "fact_changed_modules"}

const (
	fileBroken = 1 << iota
	fileText
	fileDirect
	fileLostImports
	fileDirectImports
)

const (
	importInvalid = 1 << iota
	importLocal
)

const (
	declStatic = 1 << iota
	declDirect
)

const (
	siteReturned = 1 << iota
	siteUnknownUse
)

// The low bits of a reference's flags hold its kind and the anchor of its module.
const (
	refKindBits = 4
	refAnchor   = 1 << refKindBits
	refRelative = 1 << (refKindBits + 3)
	refWritten  = 1 << (refKindBits + 4)
)
