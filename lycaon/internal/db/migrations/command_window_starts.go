package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed command_window_starts.sql
var commandWindowStartsSQL []byte

//go:embed command_window_starts.go
var commandWindowStartsImplementation []byte

var commandWindowObjectsRetirement = Retirement{
	Table: "source_command_window_objects",
	Discard: "contents held only while their command ran; every start ended the commands " +
		"a stop had interrupted and deleted their rows",
}

// CommandWindowStarts keeps the file list a command began from instead of a row
// for each content in it.
func CommandWindowStarts() Part {
	return Part{
		Source: append(commandWindowStartsImplementation, commandWindowStartsSQL...),
		Writes: func(context.Context, DBTX, uint64) (uint64, error) { return 0, nil },
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			if err := DropReleased(ctx, tx, "source-manifests-and-command-records", commandWindowObjectsRetirement); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, string(commandWindowStartsSQL))
			return err
		},
	}
}
