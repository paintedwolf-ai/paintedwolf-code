package invariants_test

import "testing"

func TestSecretMarkRules(t *testing.T) {
	checkBoundaries(t, []argumentCase{
		{"a-command-knows-a-secret-by-its-mark", "internal/commandprogram/expansion.go", "package commandprogram\nimport \"github.com/lycaon/lycaon/internal/secretmatch\"\nfunc probe(s string) bool { return $(s) }\nvar _ = secretmatch.ReferenceToken\n", "secretmatch.ContainsReferenceToken", "HoldsSecretMark", 3, map[string]string{
			"lycaon/internal/secretmatch/token.go":           "package secretmatch\nfunc ReferenceToken(string) string { return \"\" }\nfunc ContainsReferenceToken(string) bool { return false }\nfunc ReplaceReferenceTokens(string) string { return \"\" }\nfunc ReferenceTokenIndexes(string) [][]int { return nil }\nfunc ReferenceIDs(string) []string { return nil }\n",
			"lycaon/internal/commandprogram/secret_marks.go": "package commandprogram\nfunc HoldsSecretMark(string) bool { return false }\n",
		}},
		{"a-started-program-gets-its-secrets-at-one-place", "internal/tools/native/command/dispatch.go", "package command\nfunc probe(s ExternalStages) { $ }\n", "s.Launch()", "launchWithInput(s)", 2, map[string]string{
			"lycaon/internal/tools/native/command/launch.go": "package command\ntype ExternalStages struct{}\nfunc (ExternalStages) Launch() {}\nfunc launchWithInput(ExternalStages) {}\n",
		}},
	})
}
