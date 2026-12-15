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
	if !s.autocommit() {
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
	if !aliasPattern.MatchString(alias) || alias == "main" || alias == "temp" || alias == "howl" || s.policy.Reserved(alias) {
		return fail(Admission, "invalid attachment alias")
	}
	if !add {
		if len(tokens) != 1 || s.leases[alias] == nil {
			return fail(Missing, "unknown peer")
		}
		if _, err := s.c.ExecContext(ctx, "DETACH DATABASE \""+alias+"\""); err != nil {
			return err
		}
		s.module.Unbind(alias)
		l := s.leases[alias]
		s.retired[alias] = true
		delete(s.leases, alias)
		delete(s.generations, alias)
		delete(s.policy.Schemas, alias)
		return l.Close()
	}
	if len(tokens) != 3 || !strings.EqualFold(tokens[1], "as") || len(s.leases) >= 5 || s.leases[alias] != nil || s.retired[alias] {
		return fail(Admission, "invalid attachment request")
	}
	value := tokens[0]
	var operand string
	if len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'' {
		operand = strings.ReplaceAll(value[1:len(value)-1], "''", "'")
	} else if strings.ContainsAny(value[:1], ":@$") {
		operand, _ = s.bindings[value].(string)
	}
	if operand == "" {
		return fail(Admission, "expected managed attachment path")
	}
	l, err := s.in.Broker.Open(ctx, operand, true)
	if err != nil {
		return err
	}
	if l == nil || l.Close == nil {
		return fail(Admission, "invalid peer lease")
	}
	s.leases[alias] = l
	attached := false
	defer func() {
		if err == nil {
			return
		}
		if attached {
			// A failed schema check must never leave a queryable peer in a long-lived reader.
			if _, drop := s.c.ExecContext(context.WithoutCancel(ctx), "DETACH DATABASE \""+alias+"\""); drop != nil {
				err = errors.Join(err, drop)
				// Leave the failed alias under lease but unreachable until connection teardown.
				delete(s.policy.Schemas, alias)
				s.module.Unbind(alias)
				return
			}
		}
		delete(s.policy.Schemas, alias)
		delete(s.generations, alias)
		delete(s.leases, alias)
		s.module.Unbind(alias)
		err = errors.Join(err, l.Close())
	}()
	if err := validLease(ctx, l); err != nil {
		return err
	}
	for name, prior := range s.leases {
		if name != alias && prior.RootID == l.RootID {
			return errors.New("duplicate root")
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
	if err := s.module.Bind(alias, l.RootID, l.Source, s.in.Budget); err != nil {
		return err
	}
	if _, err := s.c.ExecContext(ctx, "ATTACH DATABASE ? AS \""+alias+"\"", uri); err != nil {
		return fail(Admission, "cannot open authorized peer")
	}
	attached = true
	if l.New {
		objects, err := schema.Objects()
		if err != nil {
			return err
		}
		if err := s.createLayout(ctx, alias, objects); err != nil {
			return err
		}
	}
	s.policy.Schemas[alias] = true
	if err := s.identity(ctx, alias); err != nil {
		return err
	}
	return s.validateSchema(ctx, alias)
}
