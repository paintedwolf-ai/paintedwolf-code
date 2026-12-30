package scaffoldvars

import "testing"

func TestHasPendingUserInputRecognizesFeedbackAndDecision(t *testing.T) {
	for _, bucket := range []string{"user_feedback", "user_decision"} {
		t.Run(bucket, func(t *testing.T) {
			vars := map[string]any{
				bucket: map[string]any{"review": map[string]any{"pending": true}},
			}
			if !HasPendingUserInput(vars) {
				t.Fatalf("%s was not recognized as pending", bucket)
			}
		})
	}
}
