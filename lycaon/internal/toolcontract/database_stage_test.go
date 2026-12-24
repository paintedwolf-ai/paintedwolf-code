package toolcontract

import "testing"

// Only the command that declares session_databases can prove a session
// database, whatever batch another command's stage carries.
func TestOnlyTheDeclaredCommandProvesASessionDatabase(t *testing.T) {
	language, err := LanguageV1()
	if err != nil {
		t.Fatalf("load the command language: %v", err)
	}
	proved := 0
	for _, spec := range language.Commands {
		stage := ExecutionStage{ExecutionID: "execution", OperationID: spec.Name, Argv: []string{spec.Name, "db", "SELECT 1"}}
		stage.DatabaseBatch = BoundDatabaseBatch(stage.ExecutionID, stage.Argv)
		if got := stage.SessionDatabase(); got != spec.SessionDatabases {
			t.Errorf("%q proves a session database: %v, declared %v", spec.Name, got, spec.SessionDatabases)
		}
		if spec.SessionDatabases {
			proved++
		}
	}
	if proved != 1 {
		t.Errorf("%d commands declare session databases, want one", proved)
	}
}
