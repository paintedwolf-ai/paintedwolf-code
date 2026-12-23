package hoststate

import (
	"reflect"

	"github.com/lycaon/lycaon/internal/tools"
)

type schemaKey struct {
	name   string
	digest string
}

// freezeSchemas takes the completed projection. Each turn keeps its own
// membership and metadata, but equal schema trees are read-only across turns.
func (store *authorityMemoStore) freezeSchemas(metas []tools.ToolMeta, deferred map[string]map[string]any) map[string]map[string]any {
	offered := make(map[string]map[string]any, len(metas))
	for i := range metas {
		meta := &metas[i]
		meta.ArgsSchema = store.shareSchema(meta.Name, meta.ArgsSchema)
		offered[meta.Name] = meta.ArgsSchema
	}
	for name, schema := range deferred {
		deferred[name] = store.shareSchema(name, schema)
	}
	return offered
}

func (store *authorityMemoStore) shareSchema(name string, schema map[string]any) map[string]any {
	digest, err := digestAdmittedValue(schema)
	if err != nil {
		return schema
	}
	value, loaded := store.schemas.LoadOrStore(schemaKey{name, digest}, schema)
	if loaded && reflect.DeepEqual(value, schema) {
		return value.(map[string]any)
	}
	return schema
}
