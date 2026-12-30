package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"strconv"
	"strings"
	"testing"
)

// renderedGoChatItems reads the chatItems map from the generated Go.
func renderedGoChatItems(t *testing.T, cfg Config, retirements map[string]toolRetirement) map[string]ChatItem {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "visibility.generated.go", renderGo(cfg, retirements), 0)
	if err != nil {
		t.Fatalf("rendered Go does not parse: %v", err)
	}
	out := map[string]ChatItem{}
	ast.Inspect(file, func(node ast.Node) bool {
		spec, ok := node.(*ast.ValueSpec)
		if !ok || len(spec.Names) != 1 || spec.Names[0].Name != "chatItems" {
			return true
		}
		for _, element := range spec.Values[0].(*ast.CompositeLit).Elts {
			pair := element.(*ast.KeyValueExpr)
			key, _ := strconv.Unquote(pair.Key.(*ast.BasicLit).Value)
			value, _ := strconv.Unquote(pair.Value.(*ast.BasicLit).Value)
			out[key] = ChatItem(value)
		}
		return false
	})
	return out
}

// A catalog entry alone puts a coordination tool's chat item in both outputs.
func TestRenderedOutputsCarryEveryChatItem(t *testing.T) {
	bundled, _, retirements := loadBundled(t)
	withAdded := bundled
	withAdded.Tools = maps.Clone(bundled.Tools)
	withAdded.Tools["added_check_in"] = Entry{
		Label: "Added", ChatItem: ChatItemNote,
		Activity: ActivityPresentation{Headline: "coordinating", Salience: ActivityIncidental, Role: RoleCoordination},
	}
	for _, cfg := range []Config{bundled, withAdded} {
		want := cfg.ChatItems()
		reached := map[ChatItem]bool{}
		for _, item := range want {
			reached[item] = true
		}
		for _, item := range ChatItemValues() {
			if !reached[item] {
				t.Fatalf("catalog reaches chat items %v; %q must be declared by some tool", reached, item)
			}
		}
		if got := renderedGoChatItems(t, cfg, retirements); !maps.Equal(got, want) {
			t.Fatalf("rendered Go chat items %v, catalog %v", got, want)
		}
		ts := string(renderTS(cfg, retirements, []string{"task"}))
		for name, item := range want {
			if entry := tsKey(name) + ": " + strconv.Quote(string(item)) + ","; !strings.Contains(ts, entry) {
				t.Fatalf("rendered TS missing chat item entry %q", entry)
			}
		}
	}
}

func TestValidateRejectsUnknownChatItem(t *testing.T) {
	cfg, schemas, retirements := loadBundled(t)
	entry := cfg.Tools["message_coordinator"]
	entry.ChatItem = "aside"
	cfg.Tools["message_coordinator"] = entry
	if err := cfg.Validate(schemas, retirements); err == nil || !strings.Contains(err.Error(), "aside") {
		t.Fatalf("expected an unknown chat_item to fail validation naming it, got: %v", err)
	}
}

func TestValidateRejectsChatItemOutsideCoordination(t *testing.T) {
	cfg, schemas, retirements := loadBundled(t)
	entry := cfg.Tools["read"]
	entry.ChatItem = ChatItemNote
	cfg.Tools["read"] = entry
	if err := cfg.Validate(schemas, retirements); err == nil || !strings.Contains(err.Error(), `tool "read": chat_item`) {
		t.Fatalf("expected chat_item on a non-coordination tool to fail validation, got: %v", err)
	}
}
