package shell

import (
	"context"
	"errors"
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// RecordsName is the reserved database that holds session records.
const RecordsName = "records.db"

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
		if _, err := reader.Prepare(statement); err != nil {
			return false
		}
	}
	return true
}

// schemaBroker leases the shipped layouts in memory, without a host behind them.
type schemaBroker struct{ reach recordrelations.Reach }

func (b schemaBroker) Open(_ context.Context, name string, _ bool) (*Lease, error) {
	lease := &Lease{
		RootID: schema.Digest(), New: true, Memory: true, ReadOnly: true,
		Records: name == RecordsName, Reach: &b.reach,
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
