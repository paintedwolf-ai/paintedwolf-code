package filefacts

// Schema creates the tables. A file's rows are replaced together with the
// record of its content in the same database, so they need no digest of their own.
//
// want is the name a call can bind to and word the one it is written with; the
// two differ only under an alias, which keeps the second index small. fact_groups
// says what the sites refer to without naming each one.
const Schema = `
CREATE TABLE IF NOT EXISTS fact_names(id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE);
CREATE TABLE IF NOT EXISTS fact_files(
	id INTEGER PRIMARY KEY, path TEXT NOT NULL UNIQUE, lang TEXT NOT NULL, size INTEGER NOT NULL, problem TEXT NOT NULL,
	nodes INTEGER NOT NULL, sites INTEGER NOT NULL, python INTEGER NOT NULL, flags INTEGER NOT NULL, header TEXT NOT NULL, lost TEXT, gaps TEXT, open TEXT);
CREATE TABLE IF NOT EXISTS fact_decls(
	file INTEGER NOT NULL, slot INTEGER NOT NULL, idx INTEGER NOT NULL, parent INTEGER NOT NULL, start INTEGER NOT NULL, stop INTEGER NOT NULL,
	line INTEGER NOT NULL, col INTEGER NOT NULL, node INTEGER NOT NULL, scope INTEGER NOT NULL, name INTEGER NOT NULL, qualified INTEGER NOT NULL,
	kind INTEGER NOT NULL, flags INTEGER NOT NULL, shape TEXT, PRIMARY KEY(file, slot)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS fact_decls_name ON fact_decls(name);
CREATE INDEX IF NOT EXISTS fact_decls_qualified ON fact_decls(qualified);
CREATE TABLE IF NOT EXISTS fact_sites(
	file INTEGER NOT NULL, ord INTEGER NOT NULL, idx INTEGER NOT NULL, parent INTEGER NOT NULL, start INTEGER NOT NULL, stop INTEGER NOT NULL,
	line INTEGER NOT NULL, col INTEGER NOT NULL, node INTEGER NOT NULL, owner INTEGER NOT NULL, word INTEGER NOT NULL, word_line INTEGER NOT NULL,
	want INTEGER NOT NULL, spelling INTEGER NOT NULL, use INTEGER NOT NULL, target INTEGER NOT NULL, flags INTEGER NOT NULL, reason INTEGER NOT NULL,
	options TEXT, runs INTEGER NOT NULL, module INTEGER NOT NULL, own INTEGER NOT NULL, name INTEGER NOT NULL, package INTEGER NOT NULL, arguments TEXT,
	PRIMARY KEY(file, ord)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS fact_sites_want ON fact_sites(want);
CREATE INDEX IF NOT EXISTS fact_sites_word ON fact_sites(word) WHERE word<>want;
CREATE TABLE IF NOT EXISTS fact_groups(
	file INTEGER NOT NULL, ord INTEGER NOT NULL, count INTEGER NOT NULL, word INTEGER NOT NULL, flags INTEGER NOT NULL, runs INTEGER NOT NULL,
	module INTEGER NOT NULL, own INTEGER NOT NULL, name INTEGER NOT NULL, package INTEGER NOT NULL, arguments TEXT, PRIMARY KEY(file, ord)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS fact_imports(
	file INTEGER NOT NULL, ord INTEGER NOT NULL, idx INTEGER NOT NULL, parent INTEGER NOT NULL, start INTEGER NOT NULL, stop INTEGER NOT NULL,
	line INTEGER NOT NULL, col INTEGER NOT NULL, node INTEGER NOT NULL, module INTEGER NOT NULL, anchor INTEGER NOT NULL, own INTEGER NOT NULL,
	name INTEGER NOT NULL, alias INTEGER NOT NULL, flags INTEGER NOT NULL, problem INTEGER NOT NULL, PRIMARY KEY(file, ord)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS fact_imports_module ON fact_imports(module);
CREATE TABLE IF NOT EXISTS fact_forwards(
	file INTEGER NOT NULL, ord INTEGER NOT NULL, scope INTEGER NOT NULL, alias INTEGER NOT NULL, module INTEGER NOT NULL, name INTEGER NOT NULL,
	invalid INTEGER NOT NULL, PRIMARY KEY(file, ord)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS fact_forwards_name ON fact_forwards(name);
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
var parts = []string{"fact_decls", "fact_sites", "fact_groups", "fact_imports", "fact_forwards", "fact_packages", "fact_go_functions", "fact_changed_modules"}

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
	declExported = 1 << iota
	declStatic
	declDirect
)

// The low bits of a site's flags hold the kind of its reference and the anchor
// of its module.
const (
	siteKindBits = 4
	siteAnchor   = 1 << siteKindBits
	siteRelative = 1 << (siteKindBits + 3 + iota)
	siteReturned
	siteUnknownUse
	siteRefers
)
