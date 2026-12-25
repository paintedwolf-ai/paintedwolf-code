package shell

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
)

var aliasPattern = regexp.MustCompile("^[a-z_][a-z_0-9]{0,63}$")

type attachRequest struct {
	add     bool
	alias   string
	operand string
}

// admitAttach performs side-effect-free static admission for ATTACH and DETACH
// statements without opening any peer lease, shared between preflight and
// execution.
func (s *session) admitAttach(tokens []string) (attachRequest, error) {
	if !s.store.autocommit() {
		return attachRequest{}, fail(Admission, "attachment requires autocommit")
	}
	if len(tokens) > 0 && tokens[len(tokens)-1] == ";" {
		tokens = tokens[:len(tokens)-1]
	}
	if len(tokens) == 0 {
		return attachRequest{}, fail(Admission, "missing attachment")
	}
	add := strings.EqualFold(tokens[0], "attach")
	tokens = tokens[1:]
	if len(tokens) > 0 && strings.EqualFold(tokens[0], "database") {
		tokens = tokens[1:]
	}
	if len(tokens) == 0 {
		return attachRequest{}, fail(Admission, "missing attachment")
	}
	alias := admit.Identifier(tokens[len(tokens)-1])
	if !aliasPattern.MatchString(alias) || alias == "main" || alias == "temp" || alias == schema.CatalogSchema || s.store.policy.Reserved(alias) {
		return attachRequest{}, fail(Admission, "invalid attachment alias")
	}
	if !add {
		if s.reader != nil && (len(s.params.Positional)+len(s.params.Named) != 0) {
			return attachRequest{}, fail(Syntax, "unexpected detach parameters")
		}
		if len(tokens) != 1 || s.store.leases[alias] == nil {
			return attachRequest{}, fail(Missing, "unknown peer")
		}
		return attachRequest{add: false, alias: alias}, nil
	}
	if len(tokens) != 3 || !strings.EqualFold(tokens[1], "as") || len(s.store.leases) >= sqlconn.MaxAttached || s.store.leases[alias] != nil || s.retired[alias] {
		return attachRequest{}, fail(Admission, "invalid attachment request")
	}
	value := tokens[0]
	var operand string
	if s.reader != nil {
		// A guest can only provide a bound operand. Its broker resolves it
		// against the original invocation frame, never a host path.
		switch {
		case value == "?" && len(s.params.Positional) == 1 && len(s.params.Named) == 0:
			operand, _ = s.params.Positional[0].(string)
		case len(value) > 1 && strings.ContainsAny(value[:1], ":@$") && len(s.params.Named) == 1 && len(s.params.Positional) == 0:
			operand, _ = s.params.Named[value[1:]].(string)
		}
	} else if len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'' {
		operand = strings.ReplaceAll(value[1:len(value)-1], "''", "'")
	} else if strings.ContainsAny(value[:1], ":@$") {
		operand, _ = s.bindings[value].(string)
	}
	if operand == "" {
		return attachRequest{}, fail(AttachRefused, "expected managed attachment path")
	}
	return attachRequest{add: true, alias: alias, operand: operand}, nil
}

func (s *session) executeAttach(ctx context.Context, req attachRequest) (err error) {
	alias := req.alias
	if !req.add {
		if err := sqlconn.Change(ctx, s.store.c, "DETACH DATABASE \""+alias+"\""); err != nil {
			return err
		}
		s.module.Unbind(alias)
		s.records.Unbind(alias)
		l := s.store.leases[alias]
		s.retired[alias] = true
		delete(s.store.leases, alias)
		delete(s.store.generations, alias)
		delete(s.store.policy.Schemas, alias)
		delete(s.store.policy.Sourceless, alias)
		delete(s.store.policy.RecordsSchemas, alias)
		return l.Close()
	}
	l, err := s.store.in.Broker.Open(ctx, req.operand, true)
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
			if drop := sqlconn.Change(context.WithoutCancel(ctx), s.store.c, "DETACH DATABASE \""+alias+"\""); drop != nil {
				err = errors.Join(err, drop)
				// Keep the lease until teardown and poison the reader. Even a
				// subsequent query of main must not run with an untrusted peer.
				if s.reader != nil {
					s.reader.owner.cancel()
				}
				delete(s.store.policy.Schemas, alias)
				delete(s.store.policy.Sourceless, alias)
				delete(s.store.policy.RecordsSchemas, alias)
				s.module.Unbind(alias)
				s.records.Unbind(alias)
				return
			}
		}
		delete(s.store.policy.Schemas, alias)
		delete(s.store.policy.Sourceless, alias)
		delete(s.store.policy.RecordsSchemas, alias)
		delete(s.store.generations, alias)
		delete(s.store.leases, alias)
		s.module.Unbind(alias)
		s.records.Unbind(alias)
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
	if !l.Records {
		if err := s.module.Bind(alias, l.RootID, l.Source, s.store.in.Budget); err != nil {
			return err
		}
	}
	if err := s.records.Bind(alias, l.RecordReaders); err != nil {
		return err
	}
	s.records.BindReach(alias, l.Reach)
	if l.Records && len(s.store.policy.WritableRecords) > 0 {
		s.records.BindWritable(alias, s.store.policy.WritableRecords, s.store.in.Records.host.writeHost())
	}
	if err := sqlconn.Change(ctx, s.store.c, "ATTACH DATABASE ? AS \""+alias+"\"", uri); err != nil {
		return fail(Admission, "cannot open authorized peer")
	}
	attached = true
	if l.New {
		var objects []schema.Object
		if l.Records {
			objects, err = schema.Records()
		} else {
			objects, err = schema.Objects()
		}
		if err != nil {
			return err
		}
		if err := s.store.createLayout(ctx, alias, objects); err != nil {
			return err
		}
	}
	s.store.policy.Schemas[alias] = true
	s.store.policy.Sourceless[alias] = l.Records
	if l.Records {
		s.store.policy.RecordsSchemas[alias] = true
	}
	if err := s.store.identity(ctx, alias); err != nil {
		return err
	}
	s.records.SetOrigin(alias, l.RootID, "")
	return s.store.validateSchema(ctx, alias)
}
