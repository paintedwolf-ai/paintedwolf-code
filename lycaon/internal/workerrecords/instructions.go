package workerrecords

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// InstructionDamage identifies stored instructions that cannot be used.
type InstructionDamage struct {
	WorkerID string
	Field    string
	Err      error
}

func (d *InstructionDamage) Error() string {
	return fmt.Sprintf("worker %s: damaged %s: %v", d.WorkerID, d.Field, d.Err)
}

func (d *InstructionDamage) Is(target error) bool { return target == db.ErrDamaged }
func (d *InstructionDamage) Unwrap() error        { return d.Err }

// CheckInstructions checks the worker bound to a job at claim time.
func CheckInstructions(ctx context.Context, q *db.Queries, workerID string) error {
	if workerID == "" {
		return nil
	}
	row, err := q.GetWorker(ctx, workerID)
	if err != nil {
		return err
	}
	_, err = workerFromRow(row)
	return err
}

func (w *Worker) readInstructions(row db.Workers) *InstructionDamage {
	charter, err := decodeCharter(row.CharterJson)
	if err != nil {
		return &InstructionDamage{row.ID, "charter", err}
	}
	files, err := StoredTextList(row.FilesJson)
	if err != nil {
		return &InstructionDamage{row.ID, "files", err}
	}
	criteria, err := StoredTextList(row.CriteriaJson)
	if err != nil {
		return &InstructionDamage{row.ID, "criteria", err}
	}
	w.Charter, w.Files, w.Criteria = charter, files, criteria
	return nil
}

// StoredTextList decodes a worker or job list without treating bad entries
// as omitted instructions.
func StoredTextList(raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	var values any
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil, err
	}
	return TextList(values)
}

func normalizeCharter(c api.WorkerTaskCharter) (api.WorkerTaskCharter, error) {
	c.Goal = strings.TrimSpace(c.Goal)
	c.SharedContext = strings.TrimSpace(c.SharedContext)
	for _, field := range []*[]string{&c.KnownFacts, &c.Constraints, &c.DoneWhen, &c.ContextRefs} {
		values, err := TextList(*field)
		if err != nil {
			return api.WorkerTaskCharter{}, err
		}
		*field = values
	}
	if c.Supplement != nil {
		if c.Supplement.Supplement != nil {
			return api.WorkerTaskCharter{}, fmt.Errorf("nested worker charter supplement")
		}
		supp, err := normalizeCharter(*c.Supplement)
		if err != nil {
			return api.WorkerTaskCharter{}, err
		}
		c.Supplement = &supp
	}
	return c, nil
}

// charterFields are the stored charter's members and the kind of each.
var charterFields = func() map[string]reflect.Kind {
	fields := make(map[string]reflect.Kind)
	t := reflect.TypeFor[api.WorkerTaskCharter]()
	for i := range t.NumField() {
		f := t.Field(i)
		key, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		fields[key] = f.Type.Kind()
	}
	return fields
}()

func decodeCharter(raw string) (api.WorkerTaskCharter, error) {
	var c api.WorkerTaskCharter
	if raw == "" || strings.TrimSpace(raw) == "null" {
		return c, nil
	}
	// A typed JSON unmarshal alone accepts null as a string and repeated
	// fields as replacements. Check the original members before using it.
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return api.WorkerTaskCharter{}, err
	}
	fields := maps.Clone(charterFields)
	dec := json.NewDecoder(strings.NewReader(raw))
	if _, err := dec.Token(); err != nil {
		return api.WorkerTaskCharter{}, err
	}
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return api.WorkerTaskCharter{}, err
		}
		key, _ := token.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return api.WorkerTaskCharter{}, err
		}
		kind, ok := fields[key]
		if !ok || kind == reflect.String && string(value) == "null" {
			return api.WorkerTaskCharter{}, fmt.Errorf("invalid charter field %q", key)
		}
		if kind == reflect.Pointer && string(value) != "null" {
			if _, err := decodeCharter(string(value)); err != nil {
				return api.WorkerTaskCharter{}, err
			}
		}
		delete(fields, key)
	}
	return normalizeCharter(c)
}

func encodeCharter(charter api.WorkerTaskCharter) (string, error) {
	raw, err := json.Marshal(charter)
	return string(raw), err
}

func (s WorkerSpec) encodeLists() (string, string, error) {
	files, err := json.Marshal(s.Files)
	if err != nil {
		return "", "", err
	}
	criteria, err := json.Marshal(s.Criteria)
	return string(files), string(criteria), err
}
