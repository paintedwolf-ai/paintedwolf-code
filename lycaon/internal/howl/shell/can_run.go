package shell

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/recordsql"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// TurnWrites says which record writes one turn may make. The zero value makes none.
type TurnWrites struct {
	Mode recordrelations.WriteMode
	// Serves reports whether the host has bound the service of a write.
	Serves func(service string) bool
}

// canRunAnswers holds CanRun's answers by everything they depend on. Their
// keys are digests, because the words can be an agent's whole script.
var canRunAnswers = scopedstore.New[bool](4096)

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
	reach = reach.ForPreparing()
	var writable map[string]recordrelations.Relation
	if main == recordrelations.RecordsName && !opts.ReadOnly {
		writable = writableRecords(reach, writes)
	}
	key := canRunKey(words[1:], reach, writes.Mode, writable)
	if answer, known := canRunAnswers.Load(key); known {
		return answer
	}
	answer := checkCanRunParsed(ctx, main, opts.Statements, reach, writes, writable) == nil
	if ctx.Err() == nil {
		canRunAnswers.Store(key, answer)
	}
	return answer
}

// CheckCanRun runs the same preparation and admission check as CanRun and
// returns the refusal or compile error when a statement is not admitted.
func CheckCanRun(ctx context.Context, words []string, reach recordrelations.Reach, writes TurnWrites) error {
	if len(words) == 0 {
		return errCannotPrepare
	}
	opts, err := Parse(words[1:])
	if err != nil {
		return err
	}
	main := path.Base(strings.Trim(opts.Operand, `"`))
	reach = reach.ForPreparing()
	var writable map[string]recordrelations.Relation
	if main == recordrelations.RecordsName && !opts.ReadOnly {
		writable = writableRecords(reach, writes)
	}
	return checkCanRunParsed(ctx, main, opts.Statements, reach, writes, writable)
}

func checkCanRunParsed(ctx context.Context, main string, statements []string, reach recordrelations.Reach, writes TurnWrites, writable map[string]recordrelations.Relation) error {
	reader, err := OpenReader(ctx, Invocation{
		Args: []string{main}, Broker: schemaBroker{reach: reach}, Budget: schemaBudget{},
	})
	if err != nil {
		return err
	}
	defer func() { _ = reader.Close() }()
	if writable != nil {
		reader.s.records.BindWritable("main", writable, recordsql.WriteHost{Mode: writes.Mode})
		reader.s.store.policy.WritableRecords = writable
	}
	return reader.s.checkPreparesAll(ctx, statements)
}

func canRunKey(args []string, reach recordrelations.Reach, mode recordrelations.WriteMode, writable map[string]recordrelations.Relation) string {
	digest := sha256.New()
	_, _ = fmt.Fprintf(digest, "%#v %#v %q %q", args, reach, mode, slices.Sorted(maps.Keys(writable)))
	return string(digest.Sum(nil))
}

// writableRecords are the record relations that a statement may name as its target.
func writableRecords(reach recordrelations.Reach, writes TurnWrites) map[string]recordrelations.Relation {
	if writes.Serves == nil {
		return nil
	}
	writable := map[string]recordrelations.Relation{}
	for _, rel := range recordrelations.All() {
		if reach.MayWrite(rel, writes.Mode, writes.Serves) {
			writable[admit.Fold(string(rel.Name))] = rel
		}
	}
	return writable
}

var errCannotPrepare = errors.New("statement cannot prepare")

func (s *session) checkPreparesAll(ctx context.Context, statements []string) error {
	for _, script := range statements {
		b := batch{
			src: bufio.NewReaderSize(strings.NewReader(script), 4096),
			bol: true,
			onDot: func(string) error {
				// Dot commands describe the schema and read no relation.
				return nil
			},
			onStmt: func(text string, toks []string) error {
				if len(toks) == 0 || (len(toks) == 1 && toks[0] == ";") {
					return nil
				}
				return s.checkPreparesTokens(ctx, text, toks)
			},
		}
		if err := b.run(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

// checkPreparesTokens compiles one statement under the session's policy without a step.
func (s *session) checkPreparesTokens(ctx context.Context, text string, toks []string) error {
	text = strings.TrimRight(text, " \t\n\f\r")
	if len(toks) == 0 {
		return errCannotPrepare
	}
	switch admit.Fold(toks[0]) {
	case ".", ";", "attach", "detach":
		return errCannotPrepare
	}
	_, err := s.store.policy.Compile(ctx, s.store.c, text, toks)
	return err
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
