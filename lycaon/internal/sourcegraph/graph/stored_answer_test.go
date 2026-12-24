package graph

import (
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// A question is answered exactly when its calls are within the limit, and the
// directory that a refusal names is within it.
func TestRefusedQuestionsNameADirectoryThatFits(t *testing.T) {
	t.Parallel()
	stored := &Stored{}
	for i, dir := range []string{"", "app/", "app/core/", "app/core/deep/", "App/core/", "app/core_x/", "web/", "web/ui/"} {
		stored.files = append(stored.files, &storedFile{File: File{Path: fmt.Sprintf("%sf%d.go", dir, i)}, calls: 1 << i})
	}
	const total = 1<<8 - 1
	for limit := range total + 1 {
		q, err := stored.question(relation.Question{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		err = q.admit(limit)
		if limit == total {
			if err != nil {
				t.Fatalf("a question of %d calls is refused at %d: %v", total, limit, err)
			}
			break
		}
		var refused *relation.TooLarge
		if !errors.As(err, &refused) || refused.Calls != total || refused.Limit != limit {
			t.Fatalf("limit %d: refusal is %+v", limit, err)
		}
		if refused.Within == "" {
			// app/core/ holds the least of all directories LIKE can name.
			if limit >= 1<<2+1<<3+1<<4 {
				t.Errorf("limit %d: no directory is named", limit)
			}
			continue
		}
		narrow, err := stored.question(relation.Question{Prefix: refused.Within}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := narrow.admit(limit); err != nil || narrow.total() == 0 {
			t.Errorf("limit %d: %s has %d calls: %v", limit, refused.Within, narrow.total(), err)
		}
	}
}
