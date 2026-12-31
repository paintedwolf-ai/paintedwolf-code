//go:build darwin || linux

package textutil

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// pipedStdin is stdin from a producer whose bytes carry settled mappings from
// genuine source fixtures.
type pipedStdin struct {
	io.Reader
	mappings []toolcontract.StreamSourceMapping
}

func (pipedStdin) Close() error { return nil }

func (p pipedStdin) SettledSourceMappings(context.Context) ([]toolcontract.StreamSourceMapping, error) {
	return slices.Clone(p.mappings), nil
}

func fixtureSourcePin(id, revision string, rep toolcontract.SourceRepresentation, body string) toolcontract.SourcePin {
	digest := sha256.Sum256([]byte(body))
	return toolcontract.SourcePin{
		SourceID:       id,
		Revision:       revision,
		Representation: rep,
		SHA256:         hex.EncodeToString(digest[:]),
		StartByte:      0,
		EndByte:        int64(len(body)),
	}
}

// Records sed prints unchanged from mapped stdin keep their exact producer
// identity and bytes; edited records stay unmapped even at equal length.
func TestSedCarriesPipedStdinMappings(t *testing.T) {
	const (
		bodyA = "prefix-a\none\ntwo\nsuffix-a\n"
		bodyB = "head-b\nthree\ntail-b\n"
	)
	pinA := fixtureSourcePin("source-a", "rev-a", toolcontract.LogicalUTF8LF, bodyA)
	pinB := fixtureSourcePin("source-b", "rev-b", toolcontract.UTF8SourceBytes, bodyB)
	bodies := map[toolcontract.SourcePin]string{pinA: bodyA, pinB: bodyB}

	text := bodyA[9:17] + bodyB[7:13] // "one\ntwo\nthree\n"
	inputMappings := []toolcontract.StreamSourceMapping{
		{Source: pinA, SourceStartByte: 9, SourceEndByte: 17, OutputStartByte: 0, OutputEndByte: 8},
		{Source: pinB, SourceStartByte: 7, SourceEndByte: 13, OutputStartByte: 8, OutputEndByte: 14},
	}

	for _, c := range []struct {
		script       string
		wantOutput   string
		wantMappings []toolcontract.StreamSourceMapping
		unmappedGap  [2]int64
	}{
		{
			script:     "sed -n 2p",
			wantOutput: "two\n",
			wantMappings: []toolcontract.StreamSourceMapping{
				{Source: pinA, SourceStartByte: 13, SourceEndByte: 17, OutputStartByte: 0, OutputEndByte: 4},
			},
		},
		{
			script:     "sed 2d",
			wantOutput: "one\nthree\n",
			wantMappings: []toolcontract.StreamSourceMapping{
				{Source: pinA, SourceStartByte: 9, SourceEndByte: 13, OutputStartByte: 0, OutputEndByte: 4},
				{Source: pinB, SourceStartByte: 7, SourceEndByte: 13, OutputStartByte: 4, OutputEndByte: 10},
			},
		},
		{
			script:     "sed s/two/2/",
			wantOutput: "one\n2\nthree\n",
			wantMappings: []toolcontract.StreamSourceMapping{
				{Source: pinA, SourceStartByte: 9, SourceEndByte: 13, OutputStartByte: 0, OutputEndByte: 4},
				{Source: pinB, SourceStartByte: 7, SourceEndByte: 13, OutputStartByte: 6, OutputEndByte: 12},
			},
			unmappedGap: [2]int64{4, 6},
		},
		{
			script:     "sed s/two/TWO/",
			wantOutput: "one\nTWO\nthree\n",
			wantMappings: []toolcontract.StreamSourceMapping{
				{Source: pinA, SourceStartByte: 9, SourceEndByte: 13, OutputStartByte: 0, OutputEndByte: 4},
				{Source: pinB, SourceStartByte: 7, SourceEndByte: 13, OutputStartByte: 8, OutputEndByte: 14},
			},
			unmappedGap: [2]int64{4, 8},
		},
	} {
		t.Run(c.script, func(t *testing.T) {
			h := newHarness(t)
			request, release := h.bind(c.script)
			var output mappedSedOutput
			stdin := pipedStdin{Reader: strings.NewReader(text), mappings: inputMappings}
			result, err := h.owners.Builtins(h.ports())["sed"].Invoke(t.Context(), request, commandprogram.Streams{Input: stdin, Output: &output, Error: io.Discard})
			release()
			testutil.FailErr(t, c.script, err)
			if result.Status != 0 {
				t.Fatalf("%s: %+v", c.script, result)
			}
			gotOutput := output.String()
			if gotOutput != c.wantOutput {
				t.Fatalf("%s: output %q, want %q", c.script, gotOutput, c.wantOutput)
			}
			if !slices.Equal(output.mappings, c.wantMappings) {
				t.Fatalf("%s: mappings %+v, want %+v", c.script, output.mappings, c.wantMappings)
			}
			for _, m := range output.mappings {
				src, ok := bodies[m.Source]
				if !ok {
					t.Fatalf("%s: mapping carries unknown source pin %+v", c.script, m.Source)
				}
				gotSlice := gotOutput[m.OutputStartByte:m.OutputEndByte]
				wantSlice := src[m.SourceStartByte:m.SourceEndByte]
				if gotSlice != wantSlice {
					t.Fatalf("%s: mapped output %q != source slice %q for %+v", c.script, gotSlice, wantSlice, m)
				}
				if c.unmappedGap[1] > c.unmappedGap[0] && m.OutputStartByte < c.unmappedGap[1] && m.OutputEndByte > c.unmappedGap[0] {
					t.Fatalf("%s: mapping %+v overlaps edited gap %v", c.script, m, c.unmappedGap)
				}
			}
		})
	}
}
