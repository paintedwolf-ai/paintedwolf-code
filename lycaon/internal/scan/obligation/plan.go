// Package obligation defines the landed-change scan handoff.
package obligation

import (
	"reflect"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

// Plan is the scan policy decision recorded with a landed change.
type Plan struct {
	ID                   string
	ScanID               string
	AssessmentID         string
	WorkerJobID          string
	CanonicalPath        string
	SessionID            string
	DelegationID         string
	WorkflowRunID        string
	ScannerID            string
	ChangedPaths         []string
	DeletedPaths         []string
	ExecutionManifest    api.ScanExecutionManifest
	ExecutionFingerprint string
	FingerprintScheme    string
	PathScoped           bool
	Required             bool
	InitialFailure       string
	InitialFailureCode   string
	CreatedAt            time.Time
}

// Empty reports whether no durable landed-change record should be written:
// every field, including any added later, is unset.
func (p Plan) Empty() bool {
	v := reflect.ValueOf(p)
	for i := range v.NumField() {
		field := v.Field(i)
		if field.Kind() == reflect.Slice {
			if field.Len() != 0 {
				return false
			}
			continue
		}
		if !field.IsZero() {
			return false
		}
	}
	return true
}
