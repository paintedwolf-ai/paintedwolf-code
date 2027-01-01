package toolvocab

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/skills"
)

func TestSkillAdmissionKeyCoversExactlyAdmissionInputs(t *testing.T) {
	var zero SkillAdmission
	typ := reflect.TypeOf(zero)
	for i := range typ.NumField() {
		changed := zero
		field := reflect.ValueOf(&changed).Elem().Field(i)
		switch field.Kind() {
		case reflect.String:
			field.SetString("x")
		case reflect.Bool:
			field.SetBool(true)
		case reflect.Slice:
			field.Set(reflect.ValueOf([]string{"x"}))
		default:
			t.Fatalf("admission input %s has unhandled kind %s", typ.Field(i).Name, field.Kind())
		}
		if changed.Key() == zero.Key() {
			t.Errorf("changing admission input %s left the key unchanged", typ.Field(i).Name)
		}
	}

	base := skills.Skill{
		Name: "deploy", Description: "Ship it", Body: "Run the check.", PackID: "pack", UnitID: "unit",
		Resources: []string{"a.md"},
		Metadata:  map[string]string{"host_resources": "", "paintedwolf.any_of_tools": "read", "authoring_reference": "false"},
	}
	mutate := func(f func(*skills.Skill)) skills.Skill {
		sk := base
		sk.Metadata = map[string]string{}
		for k, v := range base.Metadata {
			sk.Metadata[k] = v
		}
		f(&sk)
		return sk
	}
	inputs := map[string]skills.Skill{
		"description":         mutate(func(sk *skills.Skill) { sk.Description = "Ship it now" }),
		"body":                mutate(func(sk *skills.Skill) { sk.Body = "Run the other check." }),
		"host resources":      mutate(func(sk *skills.Skill) { sk.Metadata["host_resources"] = "gpu" }),
		"any-of tools":        mutate(func(sk *skills.Skill) { sk.Metadata["paintedwolf.any_of_tools"] = "read, write" }),
		"any-of relations":    mutate(func(sk *skills.Skill) { sk.Metadata["paintedwolf.any_of_relations"] = "messages" }),
		"any-of operations":   mutate(func(sk *skills.Skill) { sk.Metadata["paintedwolf.any_of_operations"] = "plan.insert" }),
		"authoring reference": mutate(func(sk *skills.Skill) { sk.Metadata["authoring_reference"] = "true" }),
	}
	nonInputs := map[string]skills.Skill{
		"name":              mutate(func(sk *skills.Skill) { sk.Name = "release" }),
		"pack":              mutate(func(sk *skills.Skill) { sk.PackID = "other" }),
		"unit":              mutate(func(sk *skills.Skill) { sk.UnitID = "other" }),
		"project":           mutate(func(sk *skills.Skill) { sk.Project = true }),
		"resources":         mutate(func(sk *skills.Skill) { sk.Resources = nil }),
		"unread metadata":   mutate(func(sk *skills.Skill) { sk.Metadata["any_of_tools"] = "write" }),
		"any-of formatting": mutate(func(sk *skills.Skill) { sk.Metadata["paintedwolf.any_of_tools"] = " read ," }),
	}
	want := SkillAdmissionOf(base).Key()
	for name, sk := range inputs {
		if SkillAdmissionOf(sk).Key() == want {
			t.Errorf("changing admission input %s left the key unchanged", name)
		}
	}
	for name, sk := range nonInputs {
		if SkillAdmissionOf(sk).Key() != want {
			t.Errorf("changing %s, which admission does not read, changed the key", name)
		}
	}
}
