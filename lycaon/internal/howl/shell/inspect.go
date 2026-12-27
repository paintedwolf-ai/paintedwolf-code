package shell

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
)

// Metadata is safe to display only after every aggregate input was authorized.
// It never contains user object names, statements, values or private paths.
type Metadata struct {
	Size      int64
	UpdatedAt time.Time
}

func Inspect(ctx context.Context, in Invocation) (out Metadata, err error) {
	if len(in.Args) != 1 || in.Broker == nil {
		return out, fail(Admission, "missing metadata authority")
	}
	defer report(ctx, &err)
	l, err := in.Broker.Open(ctx, in.Args[0], true)
	if err != nil {
		return out, err
	}
	if l == nil || l.Close == nil {
		return out, fail(Admission, "missing metadata lease")
	}
	settle := func(close func() error) {
		if e := close(); e != nil {
			out = Metadata{}
			err = errors.Join(err, e)
		}
	}
	defer settle(l.Close)
	if l.Validate == nil || l.RootID == "" {
		return out, fail(Admission, "invalid lease")
	}
	if err := l.Validate(ctx); err != nil {
		return out, err
	}
	if l.New {
		return out, nil
	}
	if in.Budget == nil {
		return out, fail(Admission, "missing budget")
	}
	s, err := openBound(ctx, in, l, true)
	if err != nil {
		return out, err
	}
	defer settle(func() error { return s.closeConnection(ctx) })
	err = s.store.inspect(ctx, &out)
	if err != nil {
		return Metadata{}, err
	}
	return out, nil
}
func (s *workspaceStore) inspect(ctx context.Context, out *Metadata) error {
	if err := sqlconn.Change(ctx, s.c, "BEGIN"); err != nil {
		return err
	}
	if err := s.pin(ctx); err != nil {
		return err
	}
	rows, err := s.c.QueryContext(ctx, "SELECT name FROM main.howl_objects ORDER BY name")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	deps := proof{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		src, err := s.objects(ctx, "main", name)
		if err != nil {
			return err
		}
		deps.merge(src)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if err := s.addHistory(ctx, deps); err != nil {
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
		*out = Metadata{Size: st.Size(), UpdatedAt: st.ModTime()}
		return nil
	})
}
