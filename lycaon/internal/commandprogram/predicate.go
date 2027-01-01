package commandprogram

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// PredicateFragment preserves quotation after scalar expansion. In particular,
// a quoted fragment inside an otherwise unquoted RHS remains literal.
type PredicateFragment struct {
	Value  string
	Quoted bool
}
type PredicateValue []PredicateFragment

// PredicateFiles asks existing filesystem authority about one exact operand.
// A denied probe is an error, never a false predicate or a future write grant.
type PredicateFiles interface {
	TestPath(context.Context, toolcontract.OperationInvocation, string, string) (bool, error)
}

// PredicatePatterns matches glob/ERE data with preserved literal fragments and
// operation-level cancellation/resource admission. It executes no program text.
type PredicatePatterns interface {
	MatchPredicate(context.Context, string, string, PredicateValue) (bool, error)
}

// PredicateRuntime supplies only the ports needed by native boolean operations.
// Test words use Expander.ExpandPattern under Scope: no splitting, pathname
// expansion or reparsing; substitution errors stop the containing test.
type PredicateRuntime struct {
	Expansion       Expander
	Scope           ExpansionScope
	Files           PredicateFiles
	Patterns        PredicatePatterns
	Memory          PredicateMemory
	LocalBoundsOnly bool
	// Secrets compares texts that hold Marks; nil refuses them.
	Secrets SecretComparison
	Marks   *SecretMarks
	quota   *predicateQuota
}

// BooleanBuiltin evaluates the scalar true/false/: builtins. Arbitrary operands
// are data; the expansion boundary has already enforced scalar/argv ceilings.
func BooleanBuiltin(ctx context.Context, name string, args []string) (toolcontract.ProducerResult, error) {
	if err := ctx.Err(); err != nil {
		return toolcontract.ProducerResult{}, err
	}
	for _, arg := range args {
		if strings.IndexByte(arg, 0) >= 0 {
			return predicateResult(2), nil
		}
	}
	switch name {
	case "true", ":":
		return predicateResult(0), nil
	case "false":
		return predicateResult(1), nil
	default:
		return predicateResult(2), nil
	}
}

func predicateResult(status int) toolcontract.ProducerResult {
	return toolcontract.ProducerResult{Status: status, Terminal: toolcontract.ProducerCompleted, Complete: status < 2, PublicationEligible: status == 0, EffectCertainty: toolcontract.EffectNone}
}

type predicateQuota struct {
	ctx           context.Context
	port          PredicateMemory
	maximum, used int64
	releases      []func()
}

func (r PredicateRuntime) withQuota(ctx context.Context) (PredicateRuntime, error) {
	if r.Memory == nil && !r.LocalBoundsOnly {
		return r, errors.New("predicate runtime requires aggregate memory admission")
	}
	var release func()
	if r.Memory != nil {
		var err error
		release, err = r.Memory.Reserve(ctx, 512)
		if err == nil && release == nil {
			err = errors.New("predicate memory admission returned no lease")
		}
		if err != nil {
			return r, err
		}
	}
	r.quota = &predicateQuota{ctx: ctx, port: r.Memory, maximum: predicateBounds().memory, used: 512}
	if release != nil {
		r.quota.releases = []func(){release}
	}
	return r, nil
}
func (q *predicateQuota) alloc(n int64) error {
	if err := q.ctx.Err(); err != nil {
		return err
	}
	n += 32
	if n < 0 || n > q.maximum-q.used {
		return &PredicateLimitError{"evaluation_memory_bytes", q.maximum, q.used + n}
	}
	if q.port != nil {
		release, err := q.port.Reserve(q.ctx, n)
		if err == nil && release == nil {
			err = errors.New("predicate memory admission returned no lease")
		}
		if err != nil {
			return err
		}
		q.releases = append(q.releases, release)
	}
	q.used += n
	return nil
}
func (q *predicateQuota) close() {
	for i := len(q.releases) - 1; i >= 0; i-- {
		q.releases[i]()
	}
}
func (r PredicateRuntime) text(value PredicateValue) (string, error) {
	if len(value) == 0 {
		return "", nil
	}
	if len(value) == 1 {
		return value[0].Value, nil
	}
	size := 0
	for _, fragment := range value {
		size += len(fragment.Value)
	}
	if err := r.quota.alloc(int64(size)); err != nil {
		return "", err
	}
	var text strings.Builder
	text.Grow(size)
	for _, fragment := range value {
		text.WriteString(fragment.Value)
	}
	return text.String(), nil
}
