package shell

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/graphsql"
	"github.com/lycaon/lycaon/internal/howl/internal/recordsql"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"modernc.org/sqlite"
)

// workspaceStore owns the SQLite connection, lease identities, generation
// fences, and durable object provenance. Catalog and checkpoint operations
// cannot reach the shell parser, cursor, output queue or command results.
type workspaceStore struct {
	tracing     *viewTrace
	evaluated   map[string]proof
	catalog     int
	writer      func()
	tx          transaction
	in          Invocation
	c           *sql.Conn
	db          *sql.DB
	driver      *sqlite.Driver
	leases      map[string]*Lease
	policy      admit.Policy
	generations map[string]int64
}

// session adds the ephemeral execution and presentation state for one invocation.
type session struct {
	store                        workspaceStore
	prefix                       string
	pending                      []pendingOutput
	changes, rowID               int64
	reader                       *Cursor
	params                       Parameters
	arguments                    []any
	opts                         Options
	bindings                     map[string]any
	delivered, bytes, statements int
	// unresolved counts call sites in the current statement's scope that
	// are listed in unresolved_calls instead of calls.
	unresolved      int64
	retired         map[string]bool
	result          Result
	module          *graphsql.Module
	records         *recordsql.Module
	copyState       *CopyState
	reqState        *RequestInvocationState
	settlement      *requestSettlement
	unregister      func()
	inStep          bool
	pendingRollback bool
	rollbackFailure error
	deadlineAfter   sqlconn.After
	release         func()
}

func privatePath(path string, readonly, create bool) (string, error) {
	uri, err := sqlconn.FileURI(path)
	if err != nil {
		return "", err
	}
	mode := "rw"
	if create {
		mode = "rwc"
	}
	if readonly {
		// Never use an immutable URI for a live database. Do not bypass
		// SQLite locking by opening and closing a second fd on the image.
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return "", fail(Missing, "missing read-only workspace")
		}
		for _, suffix := range []string{"-journal", "-wal", "-shm"} {
			if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
				return "", fail(Recovery, "workspace busy or recovery required")
			}
		}
		mode = "ro"
	}
	uri.RawQuery = "mode=" + mode + "&cache=private&_dqs=0&_defensive=1&_pragma=busy_timeout(0)"
	return uri.String(), nil
}
func openWorkspace(ctx context.Context, in Invocation, operand string, readonly bool) (*session, error) {
	if in.Broker == nil || in.Budget == nil {
		return nil, fail(Admission, "missing host authority or memory budget")
	}
	main, err := in.Broker.Open(ctx, operand, readonly)
	if err != nil {
		return nil, err
	}
	if main == nil || main.Close == nil {
		return nil, fail(Admission, "unowned database lease")
	}
	s, err := openBound(ctx, in, main, readonly)
	if err != nil {
		_ = main.Close()
	}
	return s, err
}

// A session holds its temp store ceiling and one output batch for the whole
// invocation, so whether rows reach the caller never depends on what this or
// an earlier statement loaded. The batch comes out of the temp ceiling: a
// handoff or export holds two sessions or a session and its image buffers
// within one evaluation memory account.
const (
	sessionBytes = 32 << 20
	tempBytes    = sessionBytes - deliveryBytes
)

func openBound(ctx context.Context, in Invocation, main *Lease, readonly bool) (*session, error) {
	var err error
	cs := in.CopyState
	if cs == nil {
		cs = NewCopyState()
	}
	reqState := in.RequestState
	if reqState == nil {
		reqState = cs.RequestState()
	}
	s := &session{
		retired:   map[string]bool{},
		copyState: cs,
		reqState:  reqState,
		store:     workspaceStore{in: in, driver: sqlite.NewPrivateDriver(), leases: map[string]*Lease{"main": main}, generations: map[string]int64{}},
	}
	s.unregister = cs.RegisterDiscard(func() {
		s.rollbackUncommitted(ctx)
	})
	ok := false
	defer func() {
		if !ok {
			_ = s.closeConnection(ctx)
		}
	}()
	if err := validLease(ctx, main); err != nil {
		return nil, err
	}
	s.release, err = in.Budget.Reserve(ctx, main.RootID, sessionBytes)
	if err != nil {
		return nil, err
	}
	s.module, err = graphsql.Register(s.store.driver)
	if err != nil {
		return nil, err
	}
	if !main.Records {
		if err := s.module.Bind("main", main.RootID, main.Source, in.Budget); err != nil {
			return nil, err
		}
	}
	s.records, err = recordsql.Register(s.store.driver)
	if err != nil {
		return nil, err
	}
	s.settlement = &requestSettlement{
		records:   s.records,
		copyState: s.copyState,
		reqState:  s.reqState,
		in:        &s.store.in,
		result:    &s.result,
		rollback:  s.rollbackUncommitted,
	}
	if err := s.records.Bind("main", main.RecordReaders); err != nil {
		return nil, err
	}
	s.records.BindReach("main", main.Reach)
	writableRecords := make(map[string]recordrelations.WriteSpec, len(in.WritableRecords))
	reservedNames := make(map[string]bool, len(in.ReservedRequestNames)+len(in.WritableRecords))
	for k, spec := range in.WritableRecords {
		folded := admit.Fold(k)
		reservedNames[folded] = true
		if readonly {
			continue
		}
		c := spec.Canonicalize()
		if c.Relation == "" {
			c.Relation = recordrelations.Name(folded)
		}
		writableRecords[folded] = c
	}
	for _, name := range in.ReservedRequestNames {
		if name != "" {
			reservedNames[admit.Fold(name)] = true
		}
	}
	if main.Records && !readonly && len(writableRecords) > 0 {
		s.records.BindWriteSpecs("main", writableRecords)
	}
	if in.IDMinter != nil {
		s.records.SetIDMinter(in.IDMinter)
	}
	ro := readonly || main.ReadOnly
	if main.Reach != nil && main.Reach.CommandScope == recordrelations.CommandScopeRecords {
		ro = true
	}
	recordsSchemas := map[string]bool{}
	if main.Records {
		recordsSchemas["main"] = true
	}
	s.store.policy = admit.Policy{
		ReadOnly:             ro,
		Records:              main.Records,
		Objects:              map[string]schema.Object{},
		Schemas:              map[string]bool{"main": true, "temp": true, "howl": true},
		Sourceless:           map[string]bool{"main": main.Records},
		Reach:                main.Reach,
		WritableRecords:      writableRecords,
		ReservedRequestNames: reservedNames,
		RecordsSchemas:       recordsSchemas,
	}
	if err := s.store.openMain(ctx, main); err != nil {
		return nil, err
	}
	ok = true
	return s, nil
}
func (s *workspaceStore) openMain(ctx context.Context, main *Lease) error {
	if main.Memory && (!main.New || !s.policy.ReadOnly) {
		return errors.New("invalid memory-only lease")
	}
	if main.New && !s.policy.ReadOnly && main.Initialized == nil {
		return errors.New("missing initialization owner")
	}
	path := ":memory:?_dqs=0&_defensive=1"
	bootstrap := main.New && s.policy.ReadOnly
	if !bootstrap {
		stat, err := os.Lstat(main.Path)
		if main.New && (errors.Is(err, os.ErrNotExist) || err == nil && stat.Mode().IsRegular() && stat.Size() == 0) {
			bootstrap = true
		} else if err != nil || !stat.Mode().IsRegular() || stat.Size() == 0 {
			return fail(Recovery, "missing or damaged workspace, recovery required")
		}
		path, err = privatePath(main.Path, s.policy.ReadOnly, bootstrap)
		if err != nil {
			return err
		}
	}
	var err error
	s.db, s.c, err = sqlconn.Open(ctx, s.driver, path)
	if err != nil {
		return errors.New("cannot open private SQLite workspace")
	}
	if err := s.initialize(ctx, bootstrap); err != nil {
		return err
	}
	if main.New && !s.policy.ReadOnly {
		return main.Initialized(ctx)
	}
	return nil
}

func validLease(ctx context.Context, l *Lease) error {
	if l == nil || l.RootID == "" || l.Close == nil || l.Validate == nil || l.Authorize == nil || (l.Source == nil) != l.Records {
		return fail(Admission, "invalid database lease")
	}
	if l.Records && (!l.New || !l.Memory || !l.ReadOnly) {
		return fail(Admission, "invalid records lease")
	}
	return l.Validate(ctx)
}
func (s *session) closeConnection(ctx context.Context) error {
	s.discard(0)
	defer s.store.releaseWriter()
	var err error
	if s.store.c != nil {
		if !s.store.autocommit() {
			_, err = s.store.c.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
		err = errors.Join(err, s.store.c.Close(), s.store.db.Close())
	}
	s.store.driver.ReleasePrivateModules()
	if s.module != nil {
		s.module.Close()
	}

	if s.release != nil {
		s.release()
	}
	return err
}
func (s *workspaceStore) autocommit() bool {
	var auto bool
	err := sqlconn.Access(s.c, func(c sqlconn.Control) error { auto = c.Autocommit(); return nil })
	return err == nil && auto
}

const privateSchema = `
CREATE TABLE howl_owner(id INTEGER PRIMARY KEY CHECK(id=1),root TEXT NOT NULL,digest TEXT NOT NULL,generation INTEGER NOT NULL);
CREATE TABLE howl_checkpoint(name TEXT COLLATE NOCASE PRIMARY KEY,generation INTEGER NOT NULL,digest TEXT NOT NULL,columns INTEGER NOT NULL,descriptor TEXT NOT NULL);
CREATE TABLE howl_outbox(id TEXT NOT NULL PRIMARY KEY,payload TEXT NOT NULL);
CREATE TABLE howl_commits(operation TEXT NOT NULL,ordinal INTEGER NOT NULL,generation INTEGER NOT NULL,partial INTEGER NOT NULL,binding TEXT NOT NULL,inputs TEXT NOT NULL,PRIMARY KEY(operation,ordinal));
CREATE TABLE howl_objects(name TEXT COLLATE NOCASE NOT NULL PRIMARY KEY,kind TEXT NOT NULL,generation INTEGER NOT NULL,evidence TEXT NOT NULL);`

func (s *workspaceStore) initialize(ctx context.Context, bootstrap bool) error {
	if err := sqlconn.Limits(s.c); err != nil {
		return err
	}
	if _, err := s.c.ExecContext(ctx, `PRAGMA trusted_schema=OFF;PRAGMA temp_store=MEMORY;PRAGMA foreign_keys=ON;
 PRAGMA synchronous=FULL;PRAGMA cache_size=-2048;
 ATTACH DATABASE ':memory:' AS howl; CREATE TEMP TABLE howl_metadata(type TEXT,name TEXT,tbl_name TEXT,rootpage INTEGER,sql TEXT); CREATE TEMP TABLE howl_objects(name TEXT COLLATE NOCASE PRIMARY KEY,kind TEXT,generation INTEGER,evidence TEXT);`); err != nil {
		return err
	}
	if !s.policy.ReadOnly {
		var journal string
		if err := s.c.QueryRowContext(ctx, "PRAGMA main.journal_mode").Scan(&journal); err != nil || journal != "delete" {
			return fail(Recovery, "unsupported workspace journal")
		}
	}
	for name, bytes := range map[string]int{"main": RootBytes, "temp": tempBytes, "howl": 4 << 20} {
		var size, limit int
		if err := s.c.QueryRowContext(ctx, "PRAGMA "+name+".page_size").Scan(&size); err != nil {
			return err
		}
		if name == "main" && size != PageBytes {
			return fail(Recovery, "unsupported workspace page size")
		}
		cmd := fmt.Sprintf("PRAGMA %s.max_page_count=%d", name, bytes/size)
		if err := s.c.QueryRowContext(ctx, cmd).Scan(&limit); err != nil {
			return err
		}
		if limit <= 0 || limit > bytes/size {
			return fail(BudgetExceeded, "workspace quota exceeded")
		}
	}
	objects, err := schema.Objects()
	if err != nil {
		return err
	}
	records, err := schema.Records()
	if err != nil {
		return err
	}
	for _, o := range objects {
		s.policy.Objects[o.Qualified()] = o
		if o.Kind == schema.Catalog {
			if _, err := s.c.ExecContext(ctx, o.PhysicalSQL()); err != nil {
				return err
			}
		}
	}
	for _, o := range records {
		s.policy.Objects[o.Name] = o
	}
	var n int
	if err := s.c.QueryRowContext(ctx, "SELECT count(*) FROM main.sqlite_schema").Scan(&n); err != nil {
		return err
	}
	if n == 0 && bootstrap {
		layout := objects
		if s.leases["main"].Records {
			layout = records
		}
		if err := s.create(ctx, layout); err != nil {
			return err
		}
	}
	if err := s.identity(ctx, "main"); err != nil {
		return err
	}
	return s.openCatalog(ctx)
}
func (s *workspaceStore) create(ctx context.Context, objects []schema.Object) (err error) {
	if !s.policy.ReadOnly {
		if err := s.acquireWriter(ctx); err != nil {
			return err
		}
		defer func() {
			if err == nil {
				s.releaseWriter()
			}
		}()
	}
	if _, err := s.c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	var n int
	if err := s.c.QueryRowContext(ctx, "SELECT count(*) FROM main.sqlite_schema").Scan(&n); err != nil {
		return err
	}
	if n != 0 {
		_, err := s.c.ExecContext(ctx, "ROLLBACK")
		return err
	}
	if err := s.createLayout(ctx, "main", objects); err != nil {
		return err
	}
	root := s.leases["main"].RootID
	return s.publish(ctx, []string{root}, func() error { _, err := s.c.ExecContext(ctx, "COMMIT"); return err })
}

// createLayout is shared between the durable owner and transient read-only
// schemas. Only host-owned DDL enters this path.
func (s *workspaceStore) createLayout(ctx context.Context, alias string, objects []schema.Object) error {
	qualify := func(ddl string) string {
		for _, prefix := range []string{"CREATE TABLE ", "CREATE VIRTUAL TABLE ", "CREATE VIEW "} {
			if rest, ok := strings.CutPrefix(ddl, prefix); ok {
				return prefix + quote(alias) + "." + rest
			}
		}
		return ""
	}
	if err := s.installCurrent(ctx, alias); err != nil {
		return err
	}
	for _, ddl := range strings.Split(privateSchema, ";") {
		if ddl = strings.TrimSpace(ddl); ddl != "" {
			if _, err := s.c.ExecContext(ctx, qualify(ddl)); err != nil {
				return err
			}
		}
	}
	for _, o := range objects {
		if o.Kind == schema.Catalog || o.Kind == schema.Index {
			continue
		}
		if s.leases[alias].Records && o.Kind != schema.Record {
			continue
		}
		if _, err := s.c.ExecContext(ctx, qualify(o.PhysicalSQL())); err != nil {
			return fmt.Errorf("create %s: %w", o.Name, err)
		}
	}
	// #nosec G202 -- quote escapes the database alias. Owner and digest use placeholders.
	_, err := s.c.ExecContext(ctx, "INSERT INTO "+quote(alias)+".howl_owner VALUES(1,?,?,0)", s.leases[alias].RootID, schema.Digest())
	return err
}

func (s *workspaceStore) identity(ctx context.Context, alias string) error {
	var root, digest string
	var gen int64
	err := s.c.QueryRowContext(ctx, "SELECT root,digest,generation FROM "+quote(alias)+".howl_owner WHERE id=1").Scan(&root, &digest, &gen)
	if err != nil || root != s.leases[alias].RootID || digest != schema.Digest() || gen < 0 {
		return fail(Recovery, "incompatible or unowned database, recovery required")
	}
	if prior, ok := s.generations[alias]; ok && prior != gen {
		return fail(Stale, "stale investigation generation")
	}
	s.generations[alias] = gen
	return nil
}

func (s *session) close(ctx context.Context) error {
	if s.unregister != nil {
		s.unregister()
		s.unregister = nil
	}
	err := s.closeConnection(ctx)
	for _, lease := range s.store.leases {
		err = errors.Join(err, lease.Close())
	}
	return err
}
