package shell

import (
	"context"
	"errors"
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/recordsql"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// TurnWrites says which record writes one turn may make. The zero value makes none.
type TurnWrites struct {
	Mode recordrelations.WriteMode
	// Serves reports whether the host has bound the service of a write.
	Serves func(service string) bool
}

// CanRun reports whether sqlite3 words prepare on an empty copy of the schema
// their database serves, under reach and writes. It opens no session database
// and calls no reader. A statement over tables an agent saved does not prepare
// here.
func CanRun(ctx context.Context, words []string, reach recordrelations.Reach, writes TurnWrites) bool {
	if len(words) == 0 {
		return false
	}
	opts, err := Parse(words[1:])
	if err != nil {
		return false
	}
	main := path.Base(strings.Trim(opts.Operand, `"`))
	reader, err := OpenReader(ctx, Invocation{
		Args: []string{main}, Broker: schemaBroker{reach: reach}, Budget: schemaBudget{},
	})
	if err != nil {
		return false
	}
	defer func() { _ = reader.Close() }()
	if main == recordrelations.RecordsName && !opts.ReadOnly {
		reader.s.allowWrites(reach, writes)
	}
	for _, statement := range opts.Statements {
		// Dot commands describe the schema and read no relation.
		if strings.HasPrefix(statement, ".") {
			continue
		}
		if !reader.s.prepares(ctx, statement) {
			return false
		}
	}
	return true
}

// allowWrites opens the record relations that a statement may name as its target.
func (s *session) allowWrites(reach recordrelations.Reach, writes TurnWrites) {
	if writes.Serves == nil {
		return
	}
	writable := map[string]recordrelations.Relation{}
	for _, rel := range recordrelations.All() {
		if reach.MayWrite(rel, writes.Mode, writes.Serves) {
			writable[admit.Fold(string(rel.Name))] = rel
		}
	}
	s.records.BindWritable("main", writable, recordsql.WriteHost{Mode: writes.Mode})
	s.store.policy.WritableRecords = writable
}

// prepares compiles one statement under the session's policy without a step.
func (s *session) prepares(ctx context.Context, text string) bool {
	text = strings.TrimRight(text, " \t\n\f\r")
	toks, _, err := sqlconn.Lex(s.store.c, text)
	if err != nil || len(toks) == 0 {
		return false
	}
	switch admit.Fold(toks[0]) {
	case ".", ";", "attach", "detach":
		return false
	}
	_, err = s.store.policy.Compile(ctx, s.store.c, text, toks)
	return err == nil
}

// schemaBroker leases the shipped layouts in memory, without a host behind them.
type schemaBroker struct{ reach recordrelations.Reach }

func (b schemaBroker) Open(_ context.Context, name string, _ bool) (*Lease, error) {
	lease := &Lease{
		RootID: "schema", New: true, Memory: true, ReadOnly: true,
		Records: name == recordrelations.RecordsName, Reach: &b.reach,
		Validate: func(context.Context) error { return nil },
		Close:    func() error { return nil },
	}
	if !lease.Records {
		lease.Source = noRows{}
	}
	return lease, nil
}

func (schemaBroker) Guard(_ context.Context, _ []string, publish func() error) error {
	return publish()
}

type schemaBudget struct{}

func (schemaBudget) Reserve(context.Context, string, int64) (func(), error) {
	return func() {}, nil
}

type noRows struct{}

func (noRows) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{}, errors.New("a prepared statement reads nothing")
}
