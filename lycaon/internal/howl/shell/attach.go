package shell

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/schema"
)

var aliasPattern = regexp.MustCompile("^[a-z_][a-z_0-9]{0,63}$")

func (s *session) attach(ctx context.Context, tokens []string) (err error) {
	if !s.store.autocommit() {
		return fail(Admission, "attachment requires autocommit")
	}
	if tokens[len(tokens)-1] == ";" {
		tokens = tokens[:len(tokens)-1]
	}
	add := strings.EqualFold(tokens[0], "attach")
	tokens = tokens[1:]
	if len(tokens) > 0 && strings.EqualFold(tokens[0], "database") {
		tokens = tokens[1:]
	}
	if len(tokens) == 0 {
		return fail(Admission, "missing attachment")
	}
	alias := admit.Identifier(tokens[len(tokens)-1])
	if !aliasPattern.MatchString(alias) || alias == "main" || alias == "temp" || alias == schema.CatalogSchema || s.store.policy.Reserved(alias) {
		return fail(Admission, "invalid attachment alias")
	}
	if !add {
		if s.reader != nil && (len(s.params.Positional)+len(s.params.Named) != 0) {
			return fail(Syntax, "unexpected detach parameters")
		}
		if len(tokens) != 1 || s.store.leases[alias] == nil {
			return fail(Missing, "unknown peer")
		}
		if _, err := s.store.c.ExecContext(ctx, "DETACH DATABASE \""+alias+"\""); err != nil {
			return err
		}
		s.module.Unbind(alias)
		l := s.store.leases[alias]
		s.retired[alias] = true
		delete(s.store.leases, alias)
		delete(s.store.generations, alias)
		delete(s.store.policy.Schemas, alias)
		return l.Close()
	}
	if len(tokens) != 3 || !strings.EqualFold(tokens[1], "as") || len(s.store.leases) >= 5 || s.store.leases[alias] != nil || s.retired[alias] {
		return fail(Admission, "invalid attachment request")
	}
	value := tokens[0]
	var operand string
	quoted := len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\''
	literal := func() string { return strings.ReplaceAll(value[1:len(value)-1], "''", "'") }
	if s.reader != nil {
		// A guest's broker resolves every operand, literal or bound, against
		// the original invocation frame and never as a host path.
		switch {
		case quoted && len(s.params.Positional)+len(s.params.Named) == 0:
			operand = literal()
		case value == "?" && len(s.params.Positional) == 1 && len(s.params.Named) == 0:
			operand, _ = s.params.Positional[0].(string)
		case len(value) > 1 && strings.ContainsAny(value[:1], ":@$") && len(s.params.Named) == 1 && len(s.params.Positional) == 0:
			operand, _ = s.params.Named[value[1:]].(string)
		}
	} else if quoted {
		operand = literal()
	} else if strings.ContainsAny(value[:1], ":@$") {
		operand, _ = s.bindings[value].(string)
	}
	if operand == "" {
		return fail(AttachRefused, "expected managed attachment path")
	}
	l, err := s.store.in.Broker.Open(ctx, operand, true)
	if errors.Is(err, ErrUnmanagedOperand) {
		return fail(AttachRefused, "expected managed attachment path")
	}
	if err != nil {
		return err
	}
	if l == nil || l.Close == nil {
		return fail(Admission, "invalid peer lease")
	}
	s.store.leases[alias] = l
	attached := false
	defer func() {
		if err == nil {
			return
		}
		if attached {
			// A failed schema check must never leave a queryable peer in a long-lived reader.
			if _, drop := s.store.c.ExecContext(context.WithoutCancel(ctx), "DETACH DATABASE \""+alias+"\""); drop != nil {
				err = errors.Join(err, drop)
				// Keep the lease until teardown and poison the reader. Even a
				// subsequent query of main must not run with an untrusted peer.
				if s.reader != nil {
					s.reader.owner.cancel()
				}
				delete(s.store.policy.Schemas, alias)
				s.module.Unbind(alias)
				return
			}
		}
		delete(s.store.policy.Schemas, alias)
		delete(s.store.generations, alias)
		delete(s.store.leases, alias)
		s.module.Unbind(alias)
		err = errors.Join(err, l.Close())
	}()
	if err := validLease(ctx, l); err != nil {
		return err
	}
	for name, prior := range s.store.leases {
		if name != alias && prior.RootID == l.RootID {
			return fail(AttachRefused, "duplicate root")
		}
	}
	uri := ":memory:"
	if !l.New {
		if l.Memory {
			return fail(Admission, "invalid peer storage")
		}
		uri, err = privatePath(l.Path, true, false)
		if err != nil {
			return err
		}
	}
	if err := s.module.Bind(alias, l.RootID, l.Source, s.store.in.Budget); err != nil {
		return err
	}
	if _, err := s.store.c.ExecContext(ctx, "ATTACH DATABASE ? AS \""+alias+"\"", uri); err != nil {
		return fail(Admission, "cannot open authorized peer")
	}
	attached = true
	if l.New {
		objects, err := schema.Objects()
		if err != nil {
			return err
		}
		if err := s.store.createLayout(ctx, alias, objects); err != nil {
			return err
		}
	}
	s.store.policy.Schemas[alias] = true
	if err := s.store.identity(ctx, alias); err != nil {
		return err
	}
	return s.store.validateSchema(ctx, alias)
}
