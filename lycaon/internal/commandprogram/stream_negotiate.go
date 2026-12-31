package commandprogram

import (
	"context"
	"io"
	"sync"
)

// TypedPipePlan records which pipeline execution plan ran for a stage link and why.
type TypedPipePlan struct {
	Mode                string
	Reason              string
	LogicalBytes        int64
	MaterializedBytes   int64
	TotalLogicalRecords int64
	CandidateRecords    int64
}

// TypedPipeRecord carries one ordered producer record and its logical 0-based ordinal.
type TypedPipeRecord struct {
	Raw   []byte
	Index int32
}

// TypedPipeConsumerSpec is offered by an admitted native consumer (such as fzf)
// during private-pipe negotiation to request selective pushdown.
type TypedPipeConsumerSpec struct {
	Consumer              string
	Delimiter             byte
	RequiredSubseq        string
	Field1Required        string
	CaseInsensitive       bool
	ExactField1Prefix     string
	PrefixCaseInsensitive bool
	ExactField1Substr     string
	SubstrCaseInsensitive bool
	Tail                  int
	Ansi                  bool
	RequiresOriginalIndex bool
	RecordMaxBytes        int64
	PlanSink              func(TypedPipePlan)
}

// TypedPipeProducerSpec is offered by an admitted native producer (such as
// rg --files or readtags --project-tags) during private-pipe negotiation.
type TypedPipeProducerSpec struct {
	Producer  string
	Delimiter byte
}

// TypedPipeProducer is implemented by a private BytePipe connecting two
// redirect-free adjacent simple-command stages.
type TypedPipeProducer interface {
	NegotiateTypedProducer(ctx context.Context, spec TypedPipeProducerSpec) (*TypedPipeSender, bool)
}

// TypedPipeConsumer is implemented by the consumer end of a private BytePipe.
type TypedPipeConsumer interface {
	NegotiateTypedConsumer(ctx context.Context, spec TypedPipeConsumerSpec) (*TypedPipeReceiver, bool)
}

// stageNegotiation coordinates deadlock-free typed rendezvous between one
// producer and one consumer sharing a private BytePipe.
type stageNegotiation struct {
	pipe *BytePipe

	mu          sync.Mutex
	enabled     bool
	decided     bool
	accepted    bool
	declineWhy  string
	prodArrived bool
	consArrived bool
	prodSpec    TypedPipeProducerSpec
	consSpec    TypedPipeConsumerSpec
	plan        TypedPipePlan

	// Signals:
	bothArrived chan struct{}
	decisionCh  chan struct{}
	records     chan TypedPipeRecord

	closeProdOnce sync.Once
	prodErrMu     sync.Mutex
	prodErr       error
}

func newStageNegotiation(pipe *BytePipe) *stageNegotiation {
	return &stageNegotiation{
		pipe:        pipe,
		enabled:     true,
		bothArrived: make(chan struct{}),
		decisionCh:  make(chan struct{}),
		records:     make(chan TypedPipeRecord, 256),
	}
}

// decline resolves the negotiation to generic byte streaming if not yet decided.
func (n *stageNegotiation) decline(reason string) {
	if n == nil {
		return
	}
	n.mu.Lock()
	if n.decided {
		n.mu.Unlock()
		return
	}
	n.decided = true
	n.accepted = false
	n.declineWhy = reason
	planSink := n.consSpec.PlanSink
	close(n.decisionCh)
	if !n.prodArrived || !n.consArrived {
		select {
		case <-n.bothArrived:
		default:
			close(n.bothArrived)
		}
	}
	n.mu.Unlock()
	if planSink != nil {
		planSink(TypedPipePlan{Mode: "generic", Reason: reason})
	}
}

// EnableStageNegotiation activates typed native-stage rendezvous on this private BytePipe.
func (p *BytePipe) EnableStageNegotiation() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.negotiation == nil {
		p.negotiation = newStageNegotiation(p)
	}
}

// NegotiateTypedProducer offers a typed record stream to the downstream stage.
// Returns (sender, true) when a compatible consumer arrived; the caller must
// then call either sender.Accept(plan) or sender.Decline(reason).
func (p *BytePipe) NegotiateTypedProducer(ctx context.Context, spec TypedPipeProducerSpec) (*TypedPipeSender, bool) {
	p.mu.Lock()
	neg := p.negotiation
	p.mu.Unlock()
	if neg == nil {
		return nil, false
	}

	neg.mu.Lock()
	if neg.decided || neg.prodArrived {
		neg.mu.Unlock()
		return nil, false
	}
	neg.prodArrived = true
	neg.prodSpec = spec
	if neg.consArrived {
		select {
		case <-neg.bothArrived:
		default:
			close(neg.bothArrived)
		}
	}
	neg.mu.Unlock()

	select {
	case <-neg.bothArrived:
	case <-ctx.Done():
		neg.decline("producer_canceled")
		return nil, false
	case <-p.done:
		neg.decline("pipe_closed")
		return nil, false
	}

	neg.mu.Lock()
	if neg.decided || !neg.consArrived {
		neg.mu.Unlock()
		return nil, false
	}
	consSpec := neg.consSpec
	neg.mu.Unlock()

	return &TypedPipeSender{neg: neg, Consumer: consSpec}, true
}

// NegotiateTypedConsumer offers a typed consumer specification to the upstream stage.
// Returns (receiver, true) only after the producer calls Accept(plan).
func (c pipeConsumer) NegotiateTypedConsumer(ctx context.Context, spec TypedPipeConsumerSpec) (*TypedPipeReceiver, bool) {
	c.pipe.mu.Lock()
	neg := c.pipe.negotiation
	c.pipe.mu.Unlock()
	if neg == nil {
		return nil, false
	}

	neg.mu.Lock()
	if neg.decided || neg.consArrived {
		neg.mu.Unlock()
		return nil, false
	}
	neg.consArrived = true
	neg.consSpec = spec
	if neg.prodArrived {
		select {
		case <-neg.bothArrived:
		default:
			close(neg.bothArrived)
		}
	}
	neg.mu.Unlock()

	select {
	case <-neg.decisionCh:
	case <-ctx.Done():
		neg.decline("consumer_canceled")
		return nil, false
	case <-c.pipe.done:
		neg.decline("pipe_closed")
		return nil, false
	}

	neg.mu.Lock()
	accepted := neg.accepted
	plan := neg.plan
	neg.mu.Unlock()
	if !accepted {
		return nil, false
	}
	return &TypedPipeReceiver{neg: neg, Plan: plan}, true
}

// TypedPipeSender is held by an upstream producer after consumer rendezvous.
type TypedPipeSender struct {
	neg      *stageNegotiation
	Consumer TypedPipeConsumerSpec
}

// Decline rejects typed execution and wakes the consumer to use generic byte streaming.
func (s *TypedPipeSender) Decline(reason string) {
	if s == nil || s.neg == nil {
		return
	}
	s.neg.decline(reason)
}

// Accept commits to typed execution, charging the full logical producer stream
// against the pipe's byte budget. If charging exceeds the budget, Accept returns
// an error and declines so the caller falls back to ordinary byte streaming
// (reproducing the exact byte-level quota crossing).
func (s *TypedPipeSender) Accept(plan TypedPipePlan) error {
	neg := s.neg
	pipe := neg.pipe

	neg.mu.Lock()
	if neg.decided {
		neg.mu.Unlock()
		return io.ErrClosedPipe
	}

	pipe.mu.Lock()
	select {
	case <-pipe.done:
		pipe.mu.Unlock()
		neg.decided = true
		neg.accepted = false
		neg.declineWhy = "pipe_closed"
		planSink := neg.consSpec.PlanSink
		close(neg.decisionCh)
		neg.mu.Unlock()
		if planSink != nil {
			planSink(TypedPipePlan{Mode: "generic", Reason: "pipe_closed"})
		}
		return io.ErrClosedPipe
	default:
	}

	// Charge budget only after verifying the pipe and negotiation are still open.
	if plan.LogicalBytes > 0 {
		if err := pipe.budget.Charge(plan.LogicalBytes); err != nil {
			pipe.mu.Unlock()
			neg.decided = true
			neg.accepted = false
			neg.declineWhy = "logical_budget_exceeded"
			planSink := neg.consSpec.PlanSink
			close(neg.decisionCh)
			neg.mu.Unlock()
			if planSink != nil {
				planSink(TypedPipePlan{Mode: "generic", Reason: "logical_budget_exceeded"})
			}
			return err
		}
	}

	pipe.completion.InputBytes += plan.LogicalBytes
	pipe.completion.EmittedBytes += plan.LogicalBytes
	pipe.mu.Unlock()

	neg.decided = true
	neg.accepted = true
	neg.plan = plan
	planSink := neg.consSpec.PlanSink
	close(neg.decisionCh)
	neg.mu.Unlock()

	if planSink != nil {
		planSink(plan)
	}
	return nil
}

// Send delivers one candidate record to the downstream consumer. Returns the
// pipe's sealed consumerClosedError if the consumer closed early.
func (s *TypedPipeSender) Send(ctx context.Context, rec TypedPipeRecord) error {
	neg := s.neg
	pipe := neg.pipe
	select {
	case neg.records <- rec:
		return nil
	case <-pipe.done:
		pipe.mu.Lock()
		termErr := pipe.terminalError
		pipe.mu.Unlock()
		if termErr != nil {
			return termErr
		}
		return io.ErrClosedPipe
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close completes the typed record stream with an optional producer error.
func (s *TypedPipeSender) Close(err error) {
	if s == nil || s.neg == nil {
		return
	}
	s.neg.closeProdOnce.Do(func() {
		if err != nil {
			s.neg.prodErrMu.Lock()
			s.neg.prodErr = err
			s.neg.prodErrMu.Unlock()
		}
		close(s.neg.records)
	})
}

// TypedPipeReceiver is held by a downstream consumer after producer acceptance.
type TypedPipeReceiver struct {
	neg  *stageNegotiation
	Plan TypedPipePlan
}

// Next returns the next candidate record, io.EOF on clean producer completion,
// or the producer's terminal error.
func (r *TypedPipeReceiver) Next(ctx context.Context) (TypedPipeRecord, error) {
	select {
	case rec, ok := <-r.neg.records:
		if !ok {
			r.neg.prodErrMu.Lock()
			err := r.neg.prodErr
			r.neg.prodErrMu.Unlock()
			if err != nil {
				return TypedPipeRecord{}, err
			}
			return TypedPipeRecord{}, io.EOF
		}
		return rec, nil
	case <-ctx.Done():
		return TypedPipeRecord{}, ctx.Err()
	}
}

// Close signals deliberate early consumer closure on the underlying BytePipe.
func (r *TypedPipeReceiver) Close() error {
	if r == nil || r.neg == nil {
		return nil
	}
	return r.neg.pipe.CloseConsumer()
}
