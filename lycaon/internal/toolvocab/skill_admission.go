package toolvocab

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/skills"
)

// skillAdmission is every skill input that reader admission reads. Admission reads the skill
// only through this projection, and the memo key hashes all of it.
type skillAdmission struct {
	Description        string
	Body               string
	HostResources      bool
	AnyOfTools         []string
	AuthoringReference bool
}

func skillAdmissionOf(sk skills.Skill) skillAdmission {
	return skillAdmission{
		Description:        sk.Description,
		Body:               sk.Body,
		HostResources:      strings.TrimSpace(sk.Metadata["host_resources"]) != "",
		AnyOfTools:         sk.AnyOfTools(),
		AuthoringReference: strings.TrimSpace(sk.Metadata["authoring_reference"]) == "true",
	}
}

func (in skillAdmission) key() string {
	h := sha256.New()
	fmt.Fprintf(h, "%#v", in) // Go syntax quotes every field, so distinct projections never collide.
	return hex.EncodeToString(h.Sum(nil))
}

// SkillAdmissionKey identifies the inputs reader admission reads from sk, for memo keys.
func SkillAdmissionKey(sk skills.Skill) string {
	return skillAdmissionOf(sk).key()
}
