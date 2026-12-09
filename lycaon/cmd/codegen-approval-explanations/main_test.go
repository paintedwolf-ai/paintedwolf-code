package main

import (
	"maps"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/approvals"
)

func TestEveryGateableKeyUsesItsDeclaredExplanation(t *testing.T) {
	stock, err := approvals.LoadConfigStock()
	if err != nil {
		t.Fatal(err)
	}
	got, err := declaredExplanations(stock)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range approvals.GateableKeys() {
		if !reflect.DeepEqual(got.Explanations[key], stock.Explanations[key]) {
			t.Fatalf("%s: generated entry differs from its declaration", key)
		}
		missing := &approvals.Config{Explanations: maps.Clone(stock.Explanations)}
		delete(missing.Explanations, key)
		if _, err := declaredExplanations(missing); err == nil {
			t.Fatalf("%s: undeclared key accepted", key)
		}
		wrongTool := &approvals.Config{Explanations: maps.Clone(stock.Explanations)}
		entry := wrongTool.Explanations[key]
		entry.Tool = key + "_other"
		wrongTool.Explanations[key] = entry
		if _, err := declaredExplanations(wrongTool); err == nil {
			t.Fatalf("%s: entry declaring another tool accepted", key)
		}
	}
}
