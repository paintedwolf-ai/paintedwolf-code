package shell

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
)

// Metadata is safe to display only after every aggregate input was authorized.
// It never contains user object names, statements, values or private paths.
type Metadata struct {
	Generation, Size int64
	UpdatedAt        time.Time
	Partial          bool
}

func Inspect(ctx context.Context, in Invocation) (Metadata, error) { return inspect(ctx, in, nil) }

// Tables returns only user table names, after validating the complete
// dependency set of the same generation used for metadata.
func Tables(ctx context.Context, in Invocation) (Metadata, []string, error) {
	var names []string
	m, err := inspect(ctx, in, &names)
	if err != nil {
		return Metadata{}, nil, err
	}
	return m, names, nil
}
func inspect(ctx context.Context, in Invocation, names *[]string) (out Metadata, err error) {
	if len(in.Args) != 1 || in.Broker == nil {
		return out, fail(Admission, "missing metadata authority")
	}
	l, err := in.Broker.Open(ctx, in.Args[0], true)
	if err != nil {
		return out, &diagnostic{err}
	}
	if l == nil || l.Close == nil {
		return out, fail(Admission, "missing metadata lease")
	}
	settle := func(close func() error) {
		if e := close(); e != nil {
			out = Metadata{}
			err = &diagnostic{errors.Join(err, e)}
		}
	}
	defer settle(l.Close)
	if l.Validate == nil || l.RootID == "" {
		return out, fail(Admission, "invalid lease")
	}
	if err = l.Validate(ctx); err != nil {
		return out, &diagnostic{err}
	}
	if l.New {
		return out, nil
	}
	if in.Budget == nil {
		return out, fail(Admission, "missing budget")
	}
	s, err := openBound(ctx, in, l, true)
	if err != nil {
		return out, &diagnostic{err}
	}
	defer settle(func() error { return s.closeConnection(ctx) })
	err = s.store.inspect(ctx, &out, names)
	if err != nil {
		return Metadata{}, &diagnostic{err}
	}
	return out, nil
}
func (s *workspaceStore) inspect(ctx context.Context, out *Metadata, names *[]string) error {
	if err := sqlconn.Change(ctx, s.c, "BEGIN"); err != nil {
		return err
	}
	if err := s.pin(ctx); err != nil {
		return err
	}
	rows, err := s.c.QueryContext(ctx, "SELECT name,kind FROM main.howl_objects ORDER BY name")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	deps := proof{}
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return err
		}
		src, err := s.objects(ctx, "main", name)
		if err != nil {
			return err
		}
		deps.merge(src)
		if names != nil && kind == "table" {
			if len(*names) >= 256 || len(name) > 1024 {
				return fail(BudgetExceeded, "table inventory")
			}
			*names = append(*names, name)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	saved, err := s.c.QueryContext(ctx, "SELECT descriptor FROM main.howl_checkpoint")
	if err != nil {
		return err
	}
	defer func() { _ = saved.Close() }()
	for saved.Next() {
		var text string
		var image preimage
		if err := saved.Scan(&text); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(text), &image); err != nil {
			return err
		}
		for _, src := range image.Sources {
			deps.add(src)
		}
	}
	if err := errors.Join(saved.Err(), saved.Close()); err != nil {
		return err
	}
	st, err := os.Lstat(s.leases["main"].Path)
	if err != nil {
		return classify(Unreadable, err)
	}
	if !st.Mode().IsRegular() {
		return fail(Recovery, "invalid metadata owner")
	}
	return s.in.Broker.Guard(ctx, deps.roots(s.leases["main"].RootID), func() error {
		*out = Metadata{Generation: s.generations["main"], Size: st.Size(), UpdatedAt: st.ModTime(), Partial: deps.incomplete()}
		return nil
	})
}
