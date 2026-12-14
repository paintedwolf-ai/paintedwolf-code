package promptrender

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

var overlaySkillsMemo sync.Map

// overlaySkills loads the skills overlay's effective catalog admits, so a
// removed pack or disabled skill unit leaves the recipient's skill list.
func overlaySkills(s *Stock, overlay hoststate.PackOverlay) ([]skills.Skill, error) {
	if overlay.Catalog == nil {
		return StockSkills(s)
	}
	if cached, ok := overlaySkillsMemo.Load(overlay.Catalog.Revision); ok {
		return cached.([]skills.Skill), nil
	}
	loaded, diags := extpacks.LoadEffectiveSkills(overlay.Catalog)
	if len(diags) > 0 {
		messages := make([]string, 0, len(diags))
		for _, diag := range diags {
			messages = append(messages, diag.UnitID+": "+diag.Message)
		}
		return nil, fmt.Errorf("overlay %s skills carry diagnostics:\n%s", overlay.ID, strings.Join(messages, "\n"))
	}
	overlaySkillsMemo.Store(overlay.Catalog.Revision, loaded)
	return loaded, nil
}

// skillsKey identifies a skill roster for memo keys, covering every field
// consumed by admission filtering and persona/vars projection.
func skillsKey(list []skills.Skill) string {
	h := sha256.New()
	for _, sk := range list {
		h.Write([]byte(sk.Name))
		h.Write([]byte{0})
		h.Write([]byte(sk.Description))
		h.Write([]byte{0})
		h.Write([]byte(sk.PackID))
		h.Write([]byte{0})
		h.Write([]byte(sk.UnitID))
		h.Write([]byte{0})
		if sk.UserProvided {
			h.Write([]byte("U"))
		}
		if sk.Project {
			h.Write([]byte("P"))
		}
		h.Write([]byte{0})
		h.Write([]byte(sk.Metadata["host_resources"]))
		h.Write([]byte{0})
		h.Write([]byte(sk.Metadata["paintedwolf.any_of_tools"]))
		h.Write([]byte{0})
		h.Write([]byte(sk.Metadata["any_of_tools"]))
		h.Write([]byte{0})
		for _, res := range sk.Resources {
			h.Write([]byte(res))
			h.Write([]byte{0})
		}
		h.Write([]byte{0})
		h.Write([]byte(sk.Body))
		h.Write([]byte{1})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func skillNamesKey(list []skills.Skill) string {
	names := make([]string, len(list))
	for i, sk := range list {
		names[i] = sk.Name
	}
	return strings.Join(names, ",")
}

func boundarySkillsRevision(baseRev string, list []skills.Skill) string {
	h := sha256.New()
	h.Write([]byte(baseRev))
	h.Write([]byte{0})
	h.Write([]byte(skillsKey(list)))
	for _, sk := range list {
		h.Write([]byte{0})
		h.Write([]byte(sk.Body))
	}
	return baseRev + ":subset:" + hex.EncodeToString(h.Sum(nil)[:12])
}
