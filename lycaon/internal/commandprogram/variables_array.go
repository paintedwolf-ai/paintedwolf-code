package commandprogram

import (
	"context"
	"math"
	"sort"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// assignScalar sets or appends a scalar variable in this frame.
func (v *Variables) assignScalar(ctx context.Context, name string, item scalarAssignment, appendMode bool) error {
	current := v.values[name]
	if current.array {
		return v.assignIndex(ctx, name, 0, item, appendMode)
	}
	if !appendMode || !current.set {
		if err := assignable(v.bounds, name, item.value); err != nil {
			return err
		}
		return v.store(ctx, name, variable{value: item.value, missingFolder: item.missingFolder, set: true, own: true, exported: current.exported, origins: v.taken})
	}
	if err := v.appendable(name, current.value, item.value); err != nil {
		return err
	}
	size := int64(len(name) + len(current.value) + len(item.value) + variableBytes)
	return v.replace(ctx, name, size, func() variable {
		if item.missingFolder == "" {
			item.missingFolder = current.missingFolder
		}
		return variable{value: current.value + item.value, missingFolder: item.missingFolder, set: true, own: true, exported: current.exported, origins: current.origins.and(v.taken)}
	})
}

func (v *Variables) appendable(name, before, addition string) error {
	if err := assignable(v.bounds, name, addition); err != nil {
		return err
	}
	size := int64(len(before)) + int64(len(addition))
	if size > v.bounds.maximum["variable_value_bytes"] {
		return v.bounds.exceeded("variable_value_bytes", size, toolcontract.SourceSpan{})
	}
	return nil
}

// assignIndex sets or appends element index of an indexed array variable.
func (v *Variables) assignIndex(ctx context.Context, name string, index int64, item scalarAssignment, appendMode bool) error {
	if index < 0 {
		return invalidValue(toolcontract.SourceSpan{}, "a non-negative array subscript")
	}
	if err := assignable(v.bounds, name, item.value); err != nil {
		return err
	}
	current := v.values[name]
	before, exists := current.elements[index]
	if !current.array && current.set && index == 0 {
		before, exists = scalarAssignment{value: current.value, missingFolder: current.missingFolder}, true
	}
	if appendMode {
		if err := v.appendable(name, before.value, item.value); err != nil {
			return err
		}
	}
	size := arraySize(name, current)
	if exists {
		size -= int64(len(before.value) + arrayElementBytes)
	}
	size += int64(len(item.value) + arrayElementBytes)
	if appendMode {
		size += int64(len(before.value))
	}
	return v.replace(ctx, name, size, func() variable {
		elements := copyElements(current)
		if appendMode {
			item.value = before.value + item.value
			if item.missingFolder == "" {
				item.missingFolder = before.missingFolder
			}
		}
		elements[index] = item
		return indexedVariable(elements, current.exported, current.origins.and(v.taken))
	})
}

// assignArray sets or appends an indexed array variable from items.
func (v *Variables) assignArray(ctx context.Context, name string, items []scalarAssignment, appendMode bool) error {
	if err := assignable(v.bounds, name, ""); err != nil {
		return err
	}
	current := v.values[name]
	start, size := int64(0), int64(len(name)+variableBytes)
	if appendMode {
		size = arraySize(name, current)
		if current.array {
			for k := range current.elements {
				if k >= start {
					if k == math.MaxInt64 {
						if len(items) > 0 {
							return v.arrayIndexOverflow(uint64(k) + uint64(len(items)))
						}
						continue
					}
					start = k + 1
				}
			}
		} else if current.set {
			start = 1
		}
	}
	if len(items) > 0 && int64(len(items)-1) > math.MaxInt64-start {
		return v.arrayIndexOverflow(uint64(start) + uint64(len(items)) - 1)
	}
	for _, item := range items {
		if err := assignable(v.bounds, name, item.value); err != nil {
			return err
		}
		size += int64(len(item.value) + arrayElementBytes)
	}
	return v.replace(ctx, name, size, func() variable {
		var elements map[int64]scalarAssignment
		origins := v.taken
		if appendMode {
			elements, origins = copyElements(current), current.origins.and(v.taken)
		} else {
			elements = make(map[int64]scalarAssignment, len(items))
		}
		for i, item := range items {
			elements[start+int64(i)] = item
		}
		return indexedVariable(elements, current.exported, origins)
	})
}

func arraySize(name string, current variable) int64 {
	size := int64(len(name) + variableBytes)
	if current.array {
		for _, item := range current.elements {
			size += int64(len(item.value) + arrayElementBytes)
		}
	} else if current.set {
		size += int64(len(current.value) + arrayElementBytes)
	}
	return size
}

func copyElements(current variable) map[int64]scalarAssignment {
	if current.array {
		out := make(map[int64]scalarAssignment, len(current.elements))
		for k, value := range current.elements {
			out[k] = value
		}
		return out
	}
	if current.set {
		return map[int64]scalarAssignment{0: {value: current.value, missingFolder: current.missingFolder}}
	}
	return map[int64]scalarAssignment{}
}

// The entry charge covers the map key and scalar, ordered value and
// folder projections, temporary sorting key, and map overhead. Expansion
// borrows the immutable projections without copying them.
const arrayElementBytes = 96

func indexedVariable(elements map[int64]scalarAssignment, exported bool, origins ContentOrigins) variable {
	keys := make([]int64, 0, len(elements))
	for key := range elements {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	ordered := make([]string, len(keys))
	var folders []string
	for i, key := range keys {
		element := elements[key]
		ordered[i] = element.value
		if element.missingFolder != "" {
			if folders == nil {
				folders = make([]string, len(keys))
			}
			folders[i] = element.missingFolder
		}
	}
	return variable{elements: elements, ordered: ordered, orderedKeys: keys, orderedFolders: folders, array: true, set: true, exported: exported, origins: origins}
}

func (v *Variables) arrayIndexOverflow(observed uint64) *ExpansionError {
	return &ExpansionError{Code: policycode.CommandOperandInvalid, Expected: v.bounds.arrayIndexRule, Limit: "array_index", Unit: "index", Maximum: math.MaxInt64, UnsignedObserved: observed}
}
