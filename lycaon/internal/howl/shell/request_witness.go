package shell

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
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
	ID               string                           `json:"id"`
	Relation         string                           `json:"relation"`
	Op               StagedOp                         `json:"op"`
	RowID            int64                            `json:"row_id"`
	IDColumn         string                           `json:"id_column,omitempty"`
	ReferenceColumns map[string]recordrelations.Name  `json:"reference_columns,omitempty"`
	MintedID         *outboxScalarValue               `json:"minted_id,omitempty"`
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
		vals, err := encodeIntentScalarMap(m.Values, "", nil, nil)
		if err != nil {
			return nil, err
		}
		before, err := encodeIntentScalarMap(m.Before, "", nil, nil)
		if err != nil {
			return nil, err
		}
		out[i] = witnessMutationEnvelope{
			ID:               m.ID,
			Relation:         m.Relation,
			Op:               m.Op,
			RowID:            m.RowID,
			IDColumn:         m.IDColumn,
			ReferenceColumns: maps.Clone(m.ReferenceColumns),
			MintedID:         minted,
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
			ID:               m.ID,
			Relation:         m.Relation,
			Op:               m.Op,
			RowID:            m.RowID,
			IDColumn:         m.IDColumn,
			ReferenceColumns: maps.Clone(m.ReferenceColumns),
			MintedID:         minted,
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
	if got.SessionID != want.SessionID ||
		got.SessionIncarnation != want.SessionIncarnation ||
		got.Principal != want.Principal ||
		got.OperationID != want.OperationID ||
		got.Ordinal != want.Ordinal ||
		got.Binding != want.Binding ||
		got.PayloadDigest != want.PayloadDigest {
		return classify(Stale, ErrOperationConflict)
	}
	return nil
}

// computeIntentAndIDs computes the canonical per-mutation IDs and overall
// typed PayloadDigest for an ordered slice of normalized StagedMutations.
// Both live prepare() and outbox witness recovery call this single owner.
func computeIntentAndIDs(receipt CommitReceipt, items []StagedMutation) ([]string, string, error) {
	encoded := make([]typedIntentRecord, len(items))
	ids := make([]string, len(items))
	mintedByRelation := map[string]map[string]string{}
	mintedCount := 0
	for i, m := range items {
		var encMinted *outboxScalarValue
		if m.MintedID != nil {
			sv, err := encodeOutboxScalar(m.MintedID)
			if err != nil {
				return nil, "", err
			}
			encMinted = &sv
		}
		excludeCol := ""
		if m.Op == StagedInsert && m.MintedID != nil {
			excludeCol = m.IDColumn
		}
		encVals, err := encodeIntentScalarMap(m.Values, excludeCol, m.ReferenceColumns, mintedByRelation)
		if err != nil {
			return nil, "", err
		}
		encBefore, err := encodeIntentScalarMap(m.Before, "", m.ReferenceColumns, mintedByRelation)
		if err != nil {
			return nil, "", err
		}
		if m.Op == StagedInsert && encMinted != nil {
			relKey := admit.Fold(m.Relation)
			if mintedByRelation[relKey] == nil {
				mintedByRelation[relKey] = map[string]string{}
			}
			mintedByRelation[relKey][scalarPlaceholderKey(*encMinted)] = fmt.Sprintf("$minted:%s:%d", relKey, mintedCount)
			mintedCount++
		}
		settles := m.Settles
		if settles == "" {
			settles = recordrelations.SettleCommit
		}
		rec := typedIntentRecord{
			Relation: m.Relation,
			Op:       m.Op,
			Columns:  slices.Clone(m.Columns),
			Values:   encVals,
			Before:   encBefore,
			Settles:  settles,
			Effect:   m.Effect,
		}
		encoded[i] = rec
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
		ids[i] = fmt.Sprintf("rec:%s#%d", hex.EncodeToString(sum[:16]), i)
	}
	payloadBytes, err := json.Marshal(encoded)
	if err != nil {
		return nil, "", err
	}
	payloadSum := sha256.Sum256(payloadBytes)
	return ids, hex.EncodeToString(payloadSum[:]), nil
}

// validateWitnessPayload verifies that a decoded witness's typed mutations and
// deferred entries reproduce every mutation ID and the receipt's PayloadDigest
// through the same canonical owner used during prepare().
func validateWitnessPayload(witness Reservation) error {
	total := len(witness.Mutations) + len(witness.Deferred)
	if total == 0 {
		return fail(Recovery, "empty record commit witness payload")
	}
	ordered := make([]StagedMutation, total)
	seen := make([]bool, total)
	place := func(m StagedMutation, expectDeferred bool) error {
		if m.Relation == "" || (m.Op != StagedInsert && m.Op != StagedUpdate && m.Op != StagedDelete) {
			return classify(Stale, ErrOperationConflict)
		}
		if expectDeferred {
			if m.Settles != recordrelations.SettleInvocationEnd {
				return classify(Stale, ErrOperationConflict)
			}
		} else if m.Settles != "" && m.Settles != recordrelations.SettleCommit {
			return classify(Stale, ErrOperationConflict)
		}
		hashPos := strings.LastIndexByte(m.ID, '#')
		if hashPos < 0 {
			return classify(Stale, ErrOperationConflict)
		}
		idx, err := strconv.Atoi(m.ID[hashPos+1:])
		if err != nil || idx < 0 || idx >= total || seen[idx] {
			return classify(Stale, ErrOperationConflict)
		}
		seen[idx] = true
		ordered[idx] = m
		return nil
	}
	for _, m := range witness.Mutations {
		if err := place(m, false); err != nil {
			return err
		}
	}
	for _, m := range witness.Deferred {
		if err := place(m, true); err != nil {
			return err
		}
	}
	ids, digest, err := computeIntentAndIDs(witness.Receipt, ordered)
	if err != nil {
		return classify(Stale, ErrOperationConflict)
	}
	if digest != witness.Receipt.PayloadDigest {
		return classify(Stale, ErrOperationConflict)
	}
	for i, m := range ordered {
		if m.ID != ids[i] {
			return classify(Stale, ErrOperationConflict)
		}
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

func encodeIntentScalarMap(
	in map[string]any,
	excludeCol string,
	refCols map[string]recordrelations.Name,
	mintedByRelation map[string]map[string]string,
) (map[string]outboxScalarValue, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make(map[string]outboxScalarValue, len(in))
	for k, v := range in {
		folded := admit.Fold(k)
		if excludeCol != "" && folded == admit.Fold(excludeCol) {
			continue
		}
		sv, err := encodeOutboxScalar(v)
		if err != nil {
			return nil, err
		}
		if len(refCols) > 0 && len(mintedByRelation) > 0 {
			if targetRel, ok := refCols[folded]; ok {
				if byKey := mintedByRelation[admit.Fold(string(targetRel))]; len(byKey) > 0 {
					if ph, matched := byKey[scalarPlaceholderKey(sv)]; matched {
						sv = outboxScalarValue{Kind: "minted_ref", Text: ph}
					}
				}
			}
		}
		out[k] = sv
	}
	return out, nil
}

func validateOrderedMutationsMatch(want, got []StagedMutation) error {
	if len(want) != len(got) {
		return classify(Stale, ErrOperationConflict)
	}
	for i := range want {
		if !stagedMutationEqual(want[i], got[i]) {
			return classify(Stale, ErrOperationConflict)
		}
	}
	return nil
}

func stagedMutationEqual(a, b StagedMutation) bool {
	return a.ID == b.ID &&
		a.Relation == b.Relation &&
		a.Op == b.Op &&
		a.RowID == b.RowID &&
		a.IDColumn == b.IDColumn &&
		a.Settles == b.Settles &&
		a.Effect == b.Effect &&
		slices.Equal(a.Columns, b.Columns) &&
		maps.Equal(a.ReferenceColumns, b.ReferenceColumns) &&
		scalarValueEqual(a.MintedID, b.MintedID) &&
		scalarMapEqual(a.Values, b.Values) &&
		scalarMapEqual(a.Before, b.Before)
}

func scalarMapEqual(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || !scalarValueEqual(va, vb) {
			return false
		}
	}
	return true
}

func scalarValueEqual(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	ab, aok := a.([]byte)
	bb, bok := b.([]byte)
	if aok && bok {
		return bytes.Equal(ab, bb)
	}
	if aok || bok {
		return false
	}
	return a == b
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
		if m.MintedID != nil {
			v, ok := cloneScalarValue(m.MintedID)
			if !ok {
				return nil, "", fail(Admission, "invalid minted ID scalar")
			}
			minted = v
		}
		settles := m.Settles
		if settles == "" {
			settles = recordrelations.SettleCommit
		}
		out[i] = StagedMutation{
			Relation:         m.Relation,
			Op:               StagedOp(m.Op),
			RowID:            m.RowID,
			IDColumn:         m.IDColumn,
			ReferenceColumns: maps.Clone(m.ReferenceColumns),
			MintedID:         minted,
			Columns:  slices.Clone(m.Columns),
			Values:   vals,
			Before:   before,
			Settles:  settles,
			Effect:   m.Effect,
		}
	}
	ids, digest, err := computeIntentAndIDs(receipt, out)
	if err != nil {
		return nil, "", err
	}
	for i := range out {
		out[i].ID = ids[i]
	}
	return out, digest, nil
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
			ID:               m.ID,
			Relation:         m.Relation,
			Op:               m.Op,
			RowID:            m.RowID,
			IDColumn:         m.IDColumn,
			ReferenceColumns: maps.Clone(m.ReferenceColumns),
			MintedID:         minted,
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
