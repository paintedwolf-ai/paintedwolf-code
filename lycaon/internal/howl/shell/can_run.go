package shell

import (
	"context"
	"errors"
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// CanRun reports whether sqlite3 words prepare on an empty copy of the schema
// their database serves, under reach. It opens no session database and calls no
// reader. A statement over tables an agent saved does not prepare here.
func CanRun(ctx context.Context, words []string, reach recordrelations.Reach) bool {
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
		RootID: schema.Digest(), New: true, Memory: true, ReadOnly: true,
		Records: name == recordrelations.RecordsName, Reach: &b.reach,
		Validate:  func(context.Context) error { return nil },
		Authorize: func(context.Context, string) error { return nil },
		Close:     func() error { return nil },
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
