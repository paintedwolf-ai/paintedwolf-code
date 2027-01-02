package recordrelations

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// StepLabel is what a step on a database is called, and the headline of its
// activities.
type StepLabel struct {
	Label string `yaml:"label"`
	Group string `yaml:"group"`
}

// DatabaseLabels name the steps on a database: Use while nothing is known of
// their statements, Read and Change for the headline of every step and for the
// label of one that no single relation can name.
type DatabaseLabels struct {
	Use    StepLabel `yaml:"use"`
	Read   StepLabel `yaml:"read"`
	Change StepLabel `yaml:"change"`
}

// ChatItem is what shows an applied row in the chat: the step that wrote it
// alone, or also a field of the call's result or a kind of message.
type ChatItem struct {
	Step    bool   `yaml:"step,omitempty"`
	Result  string `yaml:"result,omitempty"`
	Message string `yaml:"message,omitempty"`
}

func validateDatabaseLabels(all map[Database]DatabaseLabels) (errs []error) {
	for _, database := range []Database{RootDatabase, RecordsDatabase} {
		labels := all[database]
		for _, step := range []StepLabel{labels.Use, labels.Read, labels.Change} {
			if strings.TrimSpace(step.Label) == "" || strings.TrimSpace(step.Group) == "" {
				errs = append(errs, fmt.Errorf("record relations: database_labels of %s lack a label or a group", database))
				break
			}
		}
	}
	return errs
}

func (op WriteOperation) validateLabels() error {
	if (op.Label == "") == (op.Approval.Title == "") {
		return fmt.Errorf("write operation %q requires an approval title or a label, and not both", op.ID)
	}
	// A row that decides the turn is the only one of its call.
	if (op.Several == "") != (op.Turn != TurnContinues) {
		return fmt.Errorf("write operation %q requires several unless its row decides the turn", op.ID)
	}
	set := 0
	for _, is := range []bool{op.Chat.Step, op.Chat.Result != "", op.Chat.Message != ""} {
		if is {
			set++
		}
	}
	if set != 1 {
		return fmt.Errorf("write operation %q requires one of step, result and message as its chat", op.ID)
	}
	return nil
}

func (op WriteOperation) labelFor(rows int) string {
	if rows > 1 && op.Several != "" {
		return op.Several
	}
	if op.Label != "" {
		return op.Label
	}
	return op.Approval.Title
}

// UseLabel names a step on database whose statements are not known.
func UseLabel(database Database) StepLabel { return databaseLabels[database].Use }

// ReadLabel names a step that read relations of database and nothing else.
func ReadLabel(database Database, relations []string) StepLabel {
	step, one := databaseLabels[database].Read, ""
	for _, name := range relations {
		relation, ok := Lookup(name)
		if !ok || one != "" && one != relation.Label {
			return step
		}
		one = relation.Label
	}
	if one != "" {
		step.Label = one
	}
	return step
}

// ChangeLabel names a step on database by the operations it asked for. Without
// one it changed tables that are not relations.
func ChangeLabel(database Database, asked []api.CommandDatabaseWrite) StepLabel {
	step := databaseLabels[database].Change
	var first *Relation
	var operation WriteOperation
	rows, mixed := 0, false
	for _, a := range asked {
		relation, op, ok := relationOfOperation(a.Operation)
		if !ok || first != nil && first.Name != relation.Name {
			return step
		}
		mixed = mixed || first != nil && operation.ID != op.ID
		first, operation = &relation, op
		rows += a.Rows
	}
	switch {
	case first == nil:
	case mixed:
		step.Label = first.Write.Label
	default:
		step.Label = operation.labelFor(rows)
	}
	return step
}

func relationOfOperation(id string) (Relation, WriteOperation, bool) {
	for _, relation := range compiled {
		if op, ok := relation.Write.OperationByID(id); ok {
			return relation, op, true
		}
	}
	return Relation{}, WriteOperation{}, false
}
