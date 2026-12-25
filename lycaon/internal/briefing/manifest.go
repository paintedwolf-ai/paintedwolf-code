// Package briefing generates and records explanations of files, actions,
// activities and workers from bounded host evidence.
package briefing

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
	"golang.org/x/text/unicode/norm"
)

// Inclusion states how an evidence item reached the model.
type Inclusion string

const (
	IncludedWhole     Inclusion = "included"
	IncludedTruncated Inclusion = "truncated"
	// Omitted items are listed for coverage but never sent.
	Omitted Inclusion = "omitted"
	// Unavailable items had no readable or immutable form.
	Unavailable Inclusion = "unavailable"
)

// Role names what an item contributes to the question.
type Role string

const (
	RoleGoal         Role = "goal"
	RoleAction       Role = "action"
	RoleObservation  Role = "observation"
	RoleStructure    Role = "structure"
	RoleVerification Role = "verification"
	RoleContext      Role = "context"
)

// Item is one bounded, redacted piece of evidence. Text is the exact excerpt
// submitted; Digest identifies it for hashing and is derived from Text.
type Item struct {
	Key        string    `json:"key"`
	Role       Role      `json:"role"`
	SourceKind string    `json:"source_kind"`
	Ref        string    `json:"ref,omitempty"`
	Revision   string    `json:"revision,omitempty"`
	Inclusion  Inclusion `json:"inclusion"`
	Reason     string    `json:"reason,omitempty"`
	Text       string    `json:"-"`
	// TextForm is how Text reads; it never enters the hash.
	TextForm api.BriefingTextForm `json:"-"`
	Digest   string               `json:"digest,omitempty"`
	// Audience is the session whose readers may see the item; empty means
	// anyone who can read the project. It never enters the hash.
	Audience string `json:"-"`
}

// Template identifies the prompt contract a section was asked under.
type Template struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	// AdmitsReasoning marks a template whose question is about intent. Only
	// such a template may carry a reasoning item; Canonical refuses it
	// anywhere else.
	AdmitsReasoning bool `json:"-"`
}

// Manifest is everything a section result depends on. Its hash is the
// result's identity, so equal material shares one result across targets.
type Manifest struct {
	ProfileID      string   `json:"profile_id"`
	ProfileVersion string   `json:"profile_version"`
	SectionID      string   `json:"section_id"`
	Template       Template `json:"template"`
	Contract       Contract `json:"contract"`
	Items          []Item   `json:"items"`
}

// Sealed fills each item's digest from its normalized text. Callers seal a
// manifest once its items are final.
func (m Manifest) Sealed() Manifest {
	items := make([]Item, len(m.Items))
	for i, item := range m.Items {
		item.Text = norm.NFC.String(item.Text)
		if item.Inclusion == IncludedWhole || item.Inclusion == IncludedTruncated {
			sum := sha256.Sum256([]byte(item.Text))
			item.Digest = hex.EncodeToString(sum[:])
		} else {
			item.Text, item.Digest = "", ""
		}
		items[i] = item
	}
	m.Items = items
	return m
}

// Canonical serializes the sealed manifest in a fixed field order with no
// insignificant whitespace.
func (m Manifest) Canonical() ([]byte, error) {
	sealed := m.Sealed()
	for _, item := range sealed.Items {
		if strings.TrimSpace(item.Key) == "" || item.Role == "" || item.SourceKind == "" || item.Inclusion == "" {
			return nil, fmt.Errorf("briefing manifest item %q is incomplete", item.Key)
		}
		if item.SourceKind == SourceReasoning && !sealed.Template.AdmitsReasoning {
			return nil, fmt.Errorf("briefing template %q does not admit reasoning", sealed.Template.ID)
		}
	}
	return json.Marshal(sealed)
}

// Hash is the lowercase hex SHA-256 of the canonical manifest.
func (m Manifest) Hash() (string, error) {
	canonical, err := m.Canonical()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// SectionHash pairs a section with the manifest hash that produced it.
type SectionHash struct {
	SectionID    string `json:"section_id"`
	ManifestHash string `json:"manifest_hash"`
}

// RecordID identifies an evidence record by its profile and ordered sections.
func RecordID(profileID, profileVersion string, sections []SectionHash) string {
	canonical, err := json.Marshal(struct {
		ProfileID      string        `json:"profile_id"`
		ProfileVersion string        `json:"profile_version"`
		Sections       []SectionHash `json:"sections"`
	}{profileID, profileVersion, sections})
	if err != nil {
		panic(fmt.Errorf("encode briefing record identity: %w", err))
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

// Coverage is one item's selection fact, kept for display and never hashed
// beyond what the manifest already holds.
type Coverage struct {
	Key       string    `json:"key"`
	Role      Role      `json:"role"`
	Inclusion Inclusion `json:"inclusion"`
	Reason    string    `json:"reason,omitempty"`
}

// Coverage lists every item's inclusion, in manifest order.
func (m Manifest) Coverage() []Coverage {
	out := make([]Coverage, len(m.Items))
	for i, item := range m.Items {
		out[i] = Coverage{Key: item.Key, Role: item.Role, Inclusion: item.Inclusion, Reason: item.Reason}
	}
	return out
}

// Unavailable counts items that had no readable or immutable form.
func (m Manifest) Unavailable() int {
	n := 0
	for _, item := range m.Items {
		if item.Inclusion == Unavailable {
			n++
		}
	}
	return n
}

// displayItem is an item with the excerpt it submitted.
type displayItem struct {
	Item
	Text     string               `json:"text,omitempty"`
	TextForm api.BriefingTextForm `json:"text_form"`
	Audience string               `json:"audience,omitempty"`
}

// Display serializes the sealed manifest with each item's submitted excerpt,
// which is what an evidence view shows. An item without a declared text form
// is refused.
func (m Manifest) Display() ([]byte, error) {
	sealed := m.Sealed()
	items := make([]displayItem, len(sealed.Items))
	for i, item := range sealed.Items {
		if !slices.Contains(api.AllBriefingTextFormValues(), item.TextForm) {
			return nil, fmt.Errorf("briefing item %s declares no text form", item.Key)
		}
		items[i] = displayItem{Item: item, Text: item.Text, TextForm: item.TextForm, Audience: item.Audience}
	}
	return json.Marshal(struct {
		Manifest
		Items []displayItem `json:"items"`
	}{sealed, items})
}
