package toolvocab

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/skills"
)

// SkillAdmission contains the skill fields used by reader admission.
type SkillAdmission struct {
	Description        string
	Body               string
	HostResources      bool
	AnyOfTools         []string
	AnyOfRelations     []string
	AnyOfOperations    []string
	AuthoringReference bool
}

// SkillAdmissionOf projects the inputs used for reader admission.
func SkillAdmissionOf(sk skills.Skill) SkillAdmission {
	return SkillAdmission{
		Description:        sk.Description,
		Body:               sk.Body,
		HostResources:      strings.TrimSpace(sk.Metadata["host_resources"]) != "",
		AnyOfTools:         sk.AnyOfTools(),
		AnyOfRelations:     sk.AnyOfRelations(),
		AnyOfOperations:    sk.AnyOfOperations(),
		AuthoringReference: strings.TrimSpace(sk.Metadata["authoring_reference"]) == "true",
	}
}

// Key hashes the complete admission input for memoization.
func (in SkillAdmission) Key() string {
	h := sha256.New()
	fmt.Fprintf(h, "%#v", in) // Go syntax quotes every field, so distinct projections never collide.
	return hex.EncodeToString(h.Sum(nil))
}
