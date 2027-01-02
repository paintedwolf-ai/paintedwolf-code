package recordrelations

import (
	"math"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Values that a careless encoding would confuse. Every one differs from every
// other in storage class or content.
var distinctValues = []any{
	nil, "", []byte{}, "NULL", []byte("NULL"), "a", []byte("a"), "YQ==", []byte("YQ=="),
	int64(0), float64(0), false, "0", int64(1), float64(1), true, "1", 1.5, "1.5",
	int64(math.MaxInt64), int64(math.MinInt64), float64(math.MaxInt64), math.SmallestNonzeroFloat64,
	"<&>\u2028\x00", []byte{0, 0xff, 0xfe},
}

// Stored requests read back as they were approved, in order, and no two
// different values are stored alike.
func TestStoredRequestsKeepEveryValueApart(t *testing.T) {
	seen := map[string]any{}
	var requests []WriteRequest
	for _, op := range []RequestOp{RequestInsert, RequestUpdate, RequestDelete} {
		for _, v := range distinctValues {
			requests = append(requests, WriteRequest{
				Relation: SharedFindings, Service: "findings", Op: op, Columns: []string{"body"},
				Values: map[string]any{"body": v}, Before: map[string]any{"ref": v}, ID: v,
				Settles: SettleInvocationEnd, Turn: api.TurnEffectKindParks, Effect: EffectHostState,
			})
		}
	}
	for _, r := range requests[:len(distinctValues)] {
		raw, err := EncodeRequests([]WriteRequest{r})
		testutil.FailErr(t, "encode", err)
		if prior, ok := seen[string(raw)]; ok {
			t.Fatalf("%T(%v) is stored like %T(%v)", r.ID, r.ID, prior, prior)
		}
		seen[string(raw)] = r.ID
	}
	raw, err := EncodeRequests(requests)
	testutil.FailErr(t, "encode all", err)
	got, err := DecodeRequests(raw)
	testutil.FailErr(t, "decode all", err)
	if len(got) != len(requests) {
		t.Fatalf("read %d requests, want %d", len(got), len(requests))
	}
	for i := range requests {
		if !reflect.DeepEqual(got[i], requests[i]) {
			t.Fatalf("request %d reads back as %#v, want %#v", i, got[i], requests[i])
		}
	}
}

// A value that cannot be stored exactly is refused, not altered.
func TestRequestsRefuseValuesTheyCannotKeep(t *testing.T) {
	for _, v := range []any{"\xff", math.NaN(), math.Inf(1), math.Inf(-1), int32(1)} {
		for _, r := range []WriteRequest{
			{Op: RequestInsert, Values: map[string]any{"body": v}},
			{Op: RequestInsert, Before: map[string]any{"body": v}},
			{Op: RequestInsert, ID: v},
		} {
			if raw, err := EncodeRequests([]WriteRequest{r}); err == nil {
				t.Errorf("%T(%v) was stored as %s", v, v, raw)
			}
		}
	}
}
