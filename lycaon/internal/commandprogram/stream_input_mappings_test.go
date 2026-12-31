package commandprogram

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

type settledInput struct {
	io.Reader
	mappings []toolcontract.StreamSourceMapping
	settled  int
}

func (s *settledInput) SettledSourceMappings(context.Context) ([]toolcontract.StreamSourceMapping, error) {
	s.settled++
	return s.mappings, nil
}

type recordedMappings []toolcontract.StreamSourceMapping

func (r *recordedMappings) RecordSourceMapping(m toolcontract.StreamSourceMapping) error {
	*r = append(*r, m)
	return nil
}

func TestInputProjectionRebasesCopiedSpansOntoProducerMappings(t *testing.T) {
	memory := mappingMemory(t, 1<<20)
	upstream := candidateMappingFixture()
	input := &settledInput{Reader: strings.NewReader(""), mappings: []toolcontract.StreamSourceMapping{upstream}}
	projection := NewInputProjection(t.Context(), input, memory)
	// Input bytes [12,14) and [14,16) are adjacent in both streams, so they coalesce.
	projection.Copied(12, 0, 2)
	projection.Copied(14, 2, 2)
	projection.Copied(18, 7, 4)
	var got recordedMappings
	testutil.FailErr(t, "record projection", projection.Record(&got))
	if input.settled != 1 || len(got) != 2 {
		t.Fatalf("settled=%d mappings=%+v", input.settled, got)
	}
	if got[0].SourceStartByte != 32 || got[0].SourceEndByte != 36 || got[0].OutputStartByte != 0 || got[0].OutputEndByte != 4 {
		t.Fatalf("first span = %+v", got[0])
	}
	if got[1].SourceStartByte != 38 || got[1].SourceEndByte != 40 || got[1].OutputStartByte != 7 || got[1].OutputEndByte != 9 {
		t.Fatalf("clipped span = %+v", got[1])
	}
	if memory.InUse().State != 0 {
		t.Fatal("projection spans leaked memory")
	}
}

func TestInputProjectionNeedsMappedInputAndCopies(t *testing.T) {
	memory := mappingMemory(t, 1<<20)
	if NewInputProjection(t.Context(), strings.NewReader("x"), memory) != nil {
		t.Fatal("unmapped input produced a projection")
	}
	var none *InputProjection
	none.Copied(0, 0, 1)
	testutil.FailErr(t, "nil projection", none.Record(&recordedMappings{}))
	input := &settledInput{Reader: strings.NewReader("")}
	projection := NewInputProjection(t.Context(), input, memory)
	testutil.FailErr(t, "empty projection", projection.Record(&recordedMappings{}))
	if input.settled != 0 {
		t.Fatal("a stage that copied nothing waited for its producer")
	}
}

func TestInputProjectionDropsSpansPastItsMemory(t *testing.T) {
	memory := mappingMemory(t, 1)
	input := &settledInput{Reader: strings.NewReader(""), mappings: []toolcontract.StreamSourceMapping{candidateMappingFixture()}}
	projection := NewInputProjection(t.Context(), input, memory)
	projection.Copied(12, 0, 2)
	var got recordedMappings
	testutil.FailErr(t, "refused projection", projection.Record(&got))
	if len(got) != 0 || input.settled != 0 {
		t.Fatalf("refused projection recorded %+v", got)
	}
}

func TestInputProjectionCompletesWhenPipeFinishesWithoutProducerClose(t *testing.T) {
	pipe := fixturePipe(t, t.Context(), 64)
	projection := NewInputProjection(t.Context(), pipe.ConsumerEnd(), mappingMemory(t, 1<<20))
	projection.Copied(0, 0, 1)
	pipe.finish(StreamIncomplete, io.ErrUnexpectedEOF)
	select {
	case <-pipe.mapping.settled:
	default:
		t.Fatal("a finished pipe still has unsettled source mappings")
	}
	testutil.FailErr(t, "project closed pipe", projection.Record(&recordedMappings{}))
}

func TestInputProjectionWaitsForProducerMappingsAfterConsumerCloses(t *testing.T) {
	ctx := t.Context()
	memory := mappingMemory(t, 1<<20)
	budget, err := NewByteBudget("test stream", 64)
	testutil.FailErr(t, "set pipe budget", err)
	pipe, err := NewBytePipe(ctx, budget, memory)
	testutil.FailErr(t, "connect mapped pipe", err)
	defer pipe.ReleaseMappings()

	const content = "head\ntail\n"
	written := make(chan error, 1)
	go func() {
		_, err := io.WriteString(pipe, content)
		written <- err
	}()
	consumer := pipe.ConsumerEnd()
	received := make([]byte, len(content))
	_, err = io.ReadFull(consumer, received)
	testutil.FailErr(t, "read producer bytes", err)
	testutil.FailErr(t, "producer finishes writing", testutil.Receive(t, "producer write result", written))
	testutil.FailErr(t, "stop consuming", consumer.Close())
	select {
	case <-pipe.mapping.settled:
		t.Fatal("consumer close settled mappings before the producer recorded them")
	default:
	}

	upstream := candidateMappingFixture()
	upstream.OutputStartByte, upstream.OutputEndByte = 0, int64(len(content))
	testutil.FailErr(t, "record source after consumer closes", pipe.RecordSourceMapping(upstream))
	testutil.FailErr(t, "settle producer", pipe.CloseProducer(nil))

	projection := NewInputProjection(ctx, consumer, memory)
	projection.Copied(0, 0, int64(len("head\n")))
	var delivered recordedMappings
	testutil.FailErr(t, "project copied lines", projection.Record(&delivered))
	if len(delivered) != 1 || delivered[0].SourceStartByte != 30 || delivered[0].SourceEndByte != 35 ||
		delivered[0].OutputStartByte != 0 || delivered[0].OutputEndByte != 5 {
		t.Fatalf("first delivered line mappings = %+v", delivered)
	}
}

func TestInputProjectionCopiedLinePreservesPrintedLineNumbers(t *testing.T) {
	memory := mappingMemory(t, 1<<20)
	base := candidateMappingFixture()
	base.OutputStartByte, base.OutputEndByte = 0, 10
	base.SourceStartByte, base.SourceEndByte = 0, 10
	input := &settledInput{Reader: strings.NewReader(""), mappings: []toolcontract.StreamSourceMapping{base}}

	projection := NewInputProjection(t.Context(), input, memory)
	// Numbered line body followed by its unnumbered newline coalesces into one numbered line mapping.
	projection.CopiedLine(0, 7, 4, 1)
	projection.CopiedLine(4, 11, 1, 0)
	projection.CopiedLine(5, 19, 4, 2)
	projection.CopiedLine(9, 23, 1, 0)
	var delivered recordedMappings
	testutil.FailErr(t, "record numbered projection", projection.Record(&delivered))
	if len(delivered) != 2 {
		t.Fatalf("numbered projection = %+v, want 2 separate line mappings", delivered)
	}
	if delivered[0].PrintedLine != 1 || delivered[0].OutputStartByte != 7 || delivered[0].OutputEndByte != 12 || delivered[0].SourceStartByte != 0 || delivered[0].SourceEndByte != 5 {
		t.Fatalf("line 1 mapping = %+v", delivered[0])
	}
	if delivered[1].PrintedLine != 2 || delivered[1].OutputStartByte != 19 || delivered[1].OutputEndByte != 24 || delivered[1].SourceStartByte != 5 || delivered[1].SourceEndByte != 10 {
		t.Fatalf("line 2 mapping = %+v", delivered[1])
	}
}
