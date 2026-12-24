package toolschema

import (
	"errors"
	"fmt"
	"sync"

	"github.com/lycaon/lycaon/config"
)

var saveAsProperty = sync.OnceValues(func() (map[string]any, error) {
	data, err := config.ReadEmbedded(config.SaveAsField)
	if err != nil {
		return nil, fmt.Errorf("read save_as field: %w", err)
	}
	var property map[string]any
	if err := config.DecodeYAML(data, &property); err != nil {
		return nil, fmt.Errorf("parse save_as field: %w", err)
	}
	if len(property) == 0 {
		return nil, errors.New("save_as field is not defined")
	}
	return property, nil
})

// SaveAsProperty returns a fresh copy of the schema of the save_as argument.
func SaveAsProperty() (map[string]any, error) {
	property, err := saveAsProperty()
	if err != nil {
		return nil, err
	}
	return deepCopy(property), nil
}
