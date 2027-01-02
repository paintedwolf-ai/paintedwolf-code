package prompts

import (
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolschema"
)

const workerStartSchema = "workers_insert"

// workerStartLimits lists the fields of a worker's start that are bounded, from
// the schema its row is checked against.
var workerStartLimits = sync.OnceValues(func() ([]map[string]any, error) {
	schemas, err := toolschema.LoadBundled()
	if err != nil {
		return nil, err
	}
	entry, ok := schemas.Tools[workerStartSchema]
	if !ok {
		return nil, fmt.Errorf("no schema %s", workerStartSchema)
	}
	rows := boundedFields(nil, entry.Schema)
	for _, row := range rows {
		if row["field"] == "brief" {
			return nil, fmt.Errorf("schema %s bounds the whole brief too", workerStartSchema)
		}
	}
	return append([]map[string]any{{"field": "brief", "characters": spawn.MaxTaskCharterRunes}}, rows...), nil
})

func boundedFields(rows []map[string]any, schema map[string]any) []map[string]any {
	fields, _ := schema["properties"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		field, _ := fields[name].(map[string]any)
		entries, list := field["maxItems"]
		characters, text := field["maxLength"]
		if items, ok := field["items"].(map[string]any); ok && !text {
			characters, text = items["maxLength"]
		}
		if list || text {
			row := map[string]any{"field": name}
			if list {
				row["entries"] = entries
			}
			if text {
				row["characters"] = characters
			}
			rows = append(rows, row)
		}
		rows = boundedFields(rows, field)
	}
	return rows
}
