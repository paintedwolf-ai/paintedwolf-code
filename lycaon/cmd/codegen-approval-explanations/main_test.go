package main

import (
	"maps"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/approvals"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEveryGateableKeyUsesItsDeclaredExplanation(t *testing.T) {
	stock, err := approvals.LoadConfigStock()
	testutil.FailErr(t, "approvals.LoadConfigStock failed", err)
	got, err := declaredExplanations(stock)
	testutil.FailErr(t, "declaredExplanations failed", err)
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
