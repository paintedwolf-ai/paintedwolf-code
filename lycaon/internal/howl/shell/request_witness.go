package shell

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/recordsql"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

const recordCommitWitnessPrefix = "rcw:"

type witnessMutationEnvelope struct {
	ID       string                           `json:"id"`
	Relation string                           `json:"relation"`
	Op       StagedOp                         `json:"op"`
	RowID    int64                            `json:"row_id"`
	MintedID *outboxScalarValue               `json:"minted_id,omitempty"`
	Columns  []string                         `json:"columns,omitempty"`
	Values   map[string]outboxScalarValue     `json:"values,omitempty"`
	Before   map[string]outboxScalarValue     `json:"before,omitempty"`
	Settles  recordrelations.SettlementTiming `json:"settles"`
	Effect   recordrelations.EffectClass      `json:"effect,omitempty"`
}

type recordCommitWitnessEnvelope struct {
	Receipt   CommitReceipt             `json:"receipt"`
	Mutations []witnessMutationEnvelope `json:"mutations,omitempty"`
	Deferred  []witnessMutationEnvelope `json:"deferred,omitempty"`
}

func encodeWitnessMutations(in []StagedMutation) ([]witnessMutationEnvelope, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]witnessMutationEnvelope, len(in))
	for i, m := range in {
		var minted *outboxScalarValue
		if m.MintedID != nil {
			sv, err := encodeOutboxScalar(m.MintedID)
			if err != nil {
				return nil, err
			}
			minted = &sv
		}
		vals, err := encodeIntentScalarMap(m.Values, "", nil)
		if err != nil {
			return nil, err
		}
		before, err := encodeIntentScalarMap(m.Before, "", nil)
		if err != nil {
			return nil, err
		}
		out[i] = witnessMutationEnvelope{
			ID:       m.ID,
			Relation: m.Relation,
			Op:       m.Op,
			RowID:    m.RowID,
			MintedID: minted,
			Columns:  slices.Clone(m.Columns),
			Values:   vals,
			Before:   before,
			Settles:  m.Settles,
			Effect:   m.Effect,
		}
	}
	return out, nil
}

func decodeWitnessScalarMap(in map[string]outboxScalarValue) (map[string]any, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make(map[string]any, len(in))
	for k, sv := range in {
		v, err := decodeOutboxScalar(sv)
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

func decodeWitnessMutations(in []witnessMutationEnvelope) ([]StagedMutation, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]StagedMutation, len(in))
	for i, m := range in {
		var minted any
		if m.MintedID != nil {
			v, err := decodeOutboxScalar(*m.MintedID)
			if err != nil {
				return nil, err
			}
			minted = v
		}
		vals, err := decodeWitnessScalarMap(m.Values)
		if err != nil {
			return nil, err
		}
		before, err := decodeWitnessScalarMap(m.Before)
		if err != nil {
			return nil, err
		}
		out[i] = StagedMutation{
			ID:       m.ID,
			Relation: m.Relation,
			Op:       m.Op,
			RowID:    m.RowID,
			MintedID: minted,
			Columns:  slices.Clone(m.Columns),
			Values:   vals,
			Before:   before,
			Settles:  m.Settles,
			Effect:   m.Effect,
		}
	}
	return out, nil
}

func encodeRecordCommitWitness(res Reservation) (string, []byte, error) {
	muts, err := encodeWitnessMutations(res.Mutations)
	if err != nil {
		return "", nil, err
	}
	def, err := encodeWitnessMutations(res.Deferred)
	if err != nil {
		return "", nil, err
	}
	payload, err := json.Marshal(recordCommitWitnessEnvelope{
		Receipt:   res.Receipt,
		Mutations: muts,
		Deferred:  def,
	})
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(payload)
	return recordCommitWitnessPrefix + hex.EncodeToString(sum[:16]), payload, nil
}

func decodeRecordCommitWitness(id, payload string) (Reservation, error) {
	var env recordCommitWitnessEnvelope
	if err := json.Unmarshal([]byte(payload), &env); err != nil {
		return Reservation{}, fail(Recovery, "invalid record commit witness")
	}
	muts, err := decodeWitnessMutations(env.Mutations)
	if err != nil {
		return Reservation{}, fail(Recovery, "invalid record commit witness mutations")
	}
	def, err := decodeWitnessMutations(env.Deferred)
	if err != nil {
		return Reservation{}, fail(Recovery, "invalid record commit witness deferred")
	}
	res := Reservation{
		Receipt:      env.Receipt,
		Phase:        ReservationCommitted,
		Mutations:    muts,
		Deferred:     def,
		CommitDone:   len(muts) == 0,
		DeferredDone: len(def) == 0,
	}
	expectedID, _, err := encodeRecordCommitWitness(res)
	if err != nil || expectedID != id {
		return Reservation{}, fail(Recovery, "record commit witness mismatch")
	}
	return res, nil
}

func validateReceiptMatch(want, got CommitReceipt) error {
	if got.SessionIncarnation != want.SessionIncarnation ||
		got.Principal != want.Principal ||
		got.Binding != want.Binding ||
		got.PayloadDigest != want.PayloadDigest {
		return classify(Stale, ErrOperationConflict)
	}
	return nil
}

// typedIntentRecord captures the stable agent-authored intent of one staged
// mutation, excluding newly minted host IDs and synthetic rowids so exact
// retries match even under a strictly monotonic ID minter.
type typedIntentRecord struct {
	Relation string                           `json:"relation"`
	Op       StagedOp                         `json:"op"`
	Columns  []string                         `json:"columns,omitempty"`
	Values   map[string]outboxScalarValue     `json:"values,omitempty"`
	Before   map[string]outboxScalarValue     `json:"before,omitempty"`
	Settles  recordrelations.SettlementTiming `json:"settles"`
	Effect   recordrelations.EffectClass      `json:"effect,omitempty"`
}

func encodeIntentScalarMap(in map[string]any, excludeCol string, mintedPlaceholders map[string]string) (map[string]outboxScalarValue, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make(map[string]outboxScalarValue, len(in))
	for k, v := range in {
		if excludeCol != "" && admit.Fold(k) == admit.Fold(excludeCol) {
			continue
		}
		sv, err := encodeOutboxScalar(v)
		if err != nil {
			return nil, err
		}
		if len(mintedPlaceholders) > 0 && strings.HasSuffix(admit.Fold(k), "_id") {
			if ph, ok := mintedPlaceholders[scalarPlaceholderKey(sv)]; ok {
				sv = outboxScalarValue{Kind: "minted_ref", Text: ph}
			}
		}
		out[k] = sv
	}
	return out, nil
}

func scalarPlaceholderKey(sv outboxScalarValue) string {
	var b strings.Builder
	b.WriteString(sv.Kind)
	b.WriteByte(':')
	switch sv.Kind {
	case "text", "minted_ref":
		b.WriteString(strconv.Itoa(len(sv.Text)))
		b.WriteByte(':')
		b.WriteString(sv.Text)
	case "int":
		b.WriteString(strconv.FormatInt(sv.Int, 10))
	case "float":
		b.WriteString(strconv.FormatUint(math.Float64bits(sv.Float), 16))
	case "bool":
		b.WriteString(strconv.FormatBool(sv.Bool))
	case "bytes":
		if sv.Bytes != nil {
			b.WriteString(strconv.Itoa(len(*sv.Bytes)))
			b.WriteByte(':')
			b.Write(*sv.Bytes)
		}
	}
	return b.String()
}

func convertStagedMutations(receipt CommitReceipt, raw []recordsql.StagedMutation) ([]StagedMutation, string, error) {
	out := make([]StagedMutation, len(raw))
	encoded := make([]typedIntentRecord, len(raw))
	mintedPlaceholders := map[string]string{}
	mintedCount := 0
	for i, m := range raw {
		vals, err := cloneScalarMap(m.Values)
		if err != nil {
			return nil, "", err
		}
		before, err := cloneScalarMap(m.Before)
		if err != nil {
			return nil, "", err
		}
		var minted any
		var encMinted *outboxScalarValue
		if m.MintedID != nil {
			v, ok := cloneScalarValue(m.MintedID)
			if !ok {
				return nil, "", fail(Admission, "invalid minted ID scalar")
			}
			minted = v
			sv, err := encodeOutboxScalar(v)
			if err != nil {
				return nil, "", err
			}
			encMinted = &sv
		}
		excludeCol := ""
		if m.Op == recordsql.StagedInsert && m.MintedID != nil {
			excludeCol = m.IDColumn
		}
		encVals, err := encodeIntentScalarMap(vals, excludeCol, mintedPlaceholders)
		if err != nil {
			return nil, "", err
		}
		encBefore, err := encodeIntentScalarMap(before, "", mintedPlaceholders)
		if err != nil {
			return nil, "", err
		}
		if m.Op == recordsql.StagedInsert && encMinted != nil {
			mintedPlaceholders[scalarPlaceholderKey(*encMinted)] = fmt.Sprintf("$minted:%d", mintedCount)
			mintedCount++
		}
		settles := m.Settles
		if settles == "" {
			settles = recordrelations.SettleCommit
		}
		rec := typedIntentRecord{
			Relation: m.Relation,
			Op:       StagedOp(m.Op),
			Columns:  slices.Clone(m.Columns),
			Values:   encVals,
			Before:   encBefore,
			Settles:  settles,
			Effect:   m.Effect,
		}
		encoded[i] = rec
		item := StagedMutation{
			Relation: m.Relation,
			Op:       StagedOp(m.Op),
			RowID:    m.RowID,
			MintedID: minted,
			Columns:  slices.Clone(m.Columns),
			Values:   vals,
			Before:   before,
			Settles:  settles,
			Effect:   m.Effect,
		}
		idBytes, err := json.Marshal(struct {
			SessionID          string            `json:"s"`
			SessionIncarnation string            `json:"i"`
			Principal          string            `json:"p"`
			OperationID        string            `json:"o"`
			Ordinal            int               `json:"n"`
			Index              int               `json:"x"`
			Mutation           typedIntentRecord `json:"m"`
		}{receipt.SessionID, receipt.SessionIncarnation, receipt.Principal, receipt.OperationID, receipt.Ordinal, i, rec})
		if err != nil {
			return nil, "", err
		}
		sum := sha256.Sum256(idBytes)
		item.ID = fmt.Sprintf("rec:%s#%d", hex.EncodeToString(sum[:16]), i)
		out[i] = item
	}
	payloadBytes, err := json.Marshal(encoded)
	if err != nil {
		return nil, "", err
	}
	payloadSum := sha256.Sum256(payloadBytes)
	return out, hex.EncodeToString(payloadSum[:]), nil
}

func cloneScalarMap(in map[string]any) (map[string]any, error) {
	if in == nil {
		return nil, nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		cloned, ok := cloneScalarValue(v)
		if !ok {
			return nil, fail(Admission, "invalid staged scalar value")
		}
		out[k] = cloned
	}
	return out, nil
}

func cloneStagedMutations(in []StagedMutation) []StagedMutation {
	if len(in) == 0 {
		return nil
	}
	out := make([]StagedMutation, len(in))
	for i, m := range in {
		vals, _ := cloneScalarMap(m.Values)
		before, _ := cloneScalarMap(m.Before)
		minted, _ := cloneScalarValue(m.MintedID)
		out[i] = StagedMutation{
			ID:       m.ID,
			Relation: m.Relation,
			Op:       m.Op,
			RowID:    m.RowID,
			MintedID: minted,
			Columns:  slices.Clone(m.Columns),
			Values:   vals,
			Before:   before,
			Settles:  m.Settles,
			Effect:   m.Effect,
		}
	}
	return out
}

func cloneReservation(in Reservation) Reservation {
	return Reservation{
		Receipt:      in.Receipt,
		Phase:        in.Phase,
		ClaimOwner:   in.ClaimOwner,
		ClaimFence:   in.ClaimFence,
		Mutations:    cloneStagedMutations(in.Mutations),
		Deferred:     cloneStagedMutations(in.Deferred),
		CommitDone:   in.CommitDone,
		DeferredDone: in.DeferredDone,
	}
}
