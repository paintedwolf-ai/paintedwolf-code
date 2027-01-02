package secretmatch

import "context"

// StreamChangedError refuses publication under a changed evidence revision.
type StreamChangedError struct{ Resource string }

func (e *StreamChangedError) Error() string { return e.Resource + " changed during stream screening" }

// HoldClassifications reads the exceptions once for several streams that are
// released together. The streams under the returned context do not read them
// again, so the caller must call check before it releases any of their output.
func (m *Matcher) HoldClassifications(ctx context.Context, maximum int64, admission StreamMemoryAdmission) (held context.Context, check func() error, release func(), err error) {
	memory := &streamMemory{maximum: maximum, ctx: ctx, admission: admission}
	release = func() { memory.release(memory.used) }
	held, _, check, err = m.streamClassifications(ctx, memory)
	if err != nil {
		release()
		return nil, nil, nil, err
	}
	snapshot := held.Value(classificationContextKey{}).(classificationContext)
	snapshot.held = true
	return context.WithValue(ctx, classificationContextKey{}, snapshot), check, release, nil
}

func (m *Matcher) streamClassifications(ctx context.Context, memory *streamMemory) (context.Context, string, func() error, error) {
	if snapshot, ok := ctx.Value(classificationContextKey{}).(classificationContext); ok && snapshot.matcher == m && snapshot.held {
		return ctx, snapshot.revision, func() error { return nil }, nil
	}
	source := m.classifications(ctx)
	bytes := int64(len(source))*256 + 128
	for fp := range source {
		if err := ctx.Err(); err != nil {
			return nil, "", nil, err
		}
		bytes += int64(len(fp)) * 3
	}
	if err := memory.take(bytes); err != nil {
		return nil, "", nil, err
	}
	snapshot := make(map[SecretFingerprint]bool, len(source))
	active := make([]SecretFingerprint, 0, len(source))
	for fp, v := range source {
		snapshot[fp] = v
		if v {
			active = append(active, fp)
		}
	}
	revision := ""
	if m.ignoredSource != nil {
		revision = FingerprintDigest(active)
	}
	check := func() error {
		var current map[SecretFingerprint]bool
		if m.ignoredSource != nil {
			current = m.ignoredSource(ctx)
		}
		if len(current) != len(snapshot) {
			return &StreamChangedError{"classifications"}
		}
		for fp, v := range snapshot {
			if got, ok := current[fp]; !ok || got != v {
				return &StreamChangedError{"classifications"}
			}
		}
		return nil
	}
	frozen := classificationContext{matcher: m, values: snapshot, revision: revision}
	return context.WithValue(ctx, classificationContextKey{}, frozen), revision, check, nil
}
