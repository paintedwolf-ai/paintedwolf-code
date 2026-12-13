package modelcall

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func modelInputSegmentsForDialect(body []byte, dialect WireDialect) []ModelInputSegment {
	var wire map[string]json.RawMessage
	if json.Unmarshal(body, &wire) != nil {
		return nil
	}
	return modelInputSegments(wire, dialect)
}

func TestWireNormalizePreservesNestedMarkerNamedProperties(t *testing.T) {
	t.Run("anthropic strips transport cache_control but preserves input_schema and tool_use.input", func(t *testing.T) {
		bodyA := []byte(`{
			"cache_control": {"type": "ephemeral"},
			"tools": [{
				"name": "configure",
				"cache_control": {"type": "ephemeral"},
				"input_schema": {
					"type": "object",
					"properties": {
						"cache_control": {"type": "string", "description": "v1"}
					}
				}
			}],
			"system": [{"type": "text", "text": "sys", "cache_control": {"type": "ephemeral"}}],
			"messages": [{
				"role": "assistant",
				"content": [{
					"type": "tool_use",
					"id": "t1",
					"name": "configure",
					"input": {"cache_control": "alpha"},
					"cache_control": {"type": "ephemeral"}
				}]
			}]
		}`)
		// Same content without transport markers -> identical normalized segments.
		bodySame := []byte(`{
			"tools": [{
				"name": "configure",
				"input_schema": {
					"type": "object",
					"properties": {
						"cache_control": {"type": "string", "description": "v1"}
					}
				}
			}],
			"system": [{"type": "text", "text": "sys"}],
			"messages": [{
				"role": "assistant",
				"content": [{
					"type": "tool_use",
					"id": "t1",
					"name": "configure",
					"input": {"cache_control": "alpha"}
				}]
			}]
		}`)
		// Nested schema property named cache_control changes -> digest MUST change.
		bodySchemaChanged := bytes.ReplaceAll(bodySame, []byte(`"v1"`), []byte(`"v2"`))
		// Nested tool_use.input key named cache_control changes -> digest MUST change.
		bodyInputChanged := bytes.ReplaceAll(bodySame, []byte(`"alpha"`), []byte(`"beta"`))

		segA := modelInputSegmentsForDialect(bodyA, WireDialectAnthropic)
		segSame := modelInputSegmentsForDialect(bodySame, WireDialectAnthropic)
		segSchema := modelInputSegmentsForDialect(bodySchemaChanged, WireDialectAnthropic)
		segInput := modelInputSegmentsForDialect(bodyInputChanged, WireDialectAnthropic)

		if len(segA) != 3 || len(segSame) != 3 {
			t.Fatalf("unexpected segment counts: %d vs %d", len(segA), len(segSame))
		}
		for i := range segA {
			if segA[i].Digest != segSame[i].Digest {
				t.Fatalf("transport cache_control changed segment %d digest", i)
			}
		}
		if segA[0].Digest == segSchema[0].Digest {
			t.Fatal("nested tools[*].input_schema.properties.cache_control was stripped")
		}
		if segA[2].Digest == segInput[2].Digest {
			t.Fatal("nested tool_use.input.cache_control was stripped")
		}
	})

	t.Run("openaicompat strips content cache markers but preserves function.parameters", func(t *testing.T) {
		bodyA := []byte(`{
			"tools": [{
				"type": "function",
				"function": {
					"name": "configure",
					"parameters": {
						"type": "object",
						"properties": {"cache_control": {"type": "string", "enum": ["a"]}}
					}
				}
			}],
			"messages": [{
				"role": "user",
				"content": [{"type": "text", "text": "hi", "cache_control": {"type": "ephemeral"}, "prompt_cache_breakpoint": "history"}]
			}]
		}`)
		bodyNoMarkers := []byte(`{
			"tools": [{
				"type": "function",
				"function": {
					"name": "configure",
					"parameters": {
						"type": "object",
						"properties": {"cache_control": {"type": "string", "enum": ["a"]}}
					}
				}
			}],
			"messages": [{
				"role": "user",
				"content": [{"type": "text", "text": "hi"}]
			}]
		}`)
		bodyChanged := bytes.ReplaceAll(bodyNoMarkers, []byte(`["a"]`), []byte(`["b"]`))

		segA := modelInputSegmentsForDialect(bodyA, WireDialectOpenAICompat)
		segNoMarkers := modelInputSegmentsForDialect(bodyNoMarkers, WireDialectOpenAICompat)
		segChanged := modelInputSegmentsForDialect(bodyChanged, WireDialectOpenAICompat)

		if len(segA) != 2 || segA[0].Digest != segNoMarkers[0].Digest || segA[1].Digest != segNoMarkers[1].Digest {
			t.Fatalf("openaicompat transport marker stripping failed: %+v vs %+v", segA, segNoMarkers)
		}
		if segA[0].Digest == segChanged[0].Digest {
			t.Fatal("nested tools[*].function.parameters.properties.cache_control was stripped")
		}
	})
}

func TestWireNormalizePreservesNestedMarkerNamedPropertiesBedrock(t *testing.T) {
	t.Run("bedrock strips cachePoint blocks but preserves inputSchema and toolUse.input cachePoint", func(t *testing.T) {
		bodyA := []byte(`{
			"toolConfig": {
				"tools": [
					{
						"toolSpec": {
							"name": "configure",
							"inputSchema": {
								"json": {
									"type": "object",
									"properties": {"cachePoint": {"type": "string", "default": "one"}}
								}
							}
						}
					},
					{"cachePoint": {"type": "default"}}
				]
			},
			"system": [
				{"text": "standing"},
				{"cachePoint": {"type": "default"}}
			],
			"messages": [{
				"role": "assistant",
				"content": [
					{"toolUse": {"toolUseId": "t1", "name": "configure", "input": {"cachePoint": "x"}}},
					{"cachePoint": {"type": "default"}}
				]
			}]
		}`)
		bodyNoCP := []byte(`{
			"toolConfig": {
				"tools": [{
					"toolSpec": {
						"name": "configure",
						"inputSchema": {
							"json": {
								"type": "object",
								"properties": {"cachePoint": {"type": "string", "default": "one"}}
							}
						}
					}
				}]
			},
			"system": [{"text": "standing"}],
			"messages": [{
				"role": "assistant",
				"content": [
					{"toolUse": {"toolUseId": "t1", "name": "configure", "input": {"cachePoint": "x"}}}
				]
			}]
		}`)
		bodySchemaChanged := bytes.ReplaceAll(bodyNoCP, []byte(`"one"`), []byte(`"two"`))
		bodyInputChanged := bytes.ReplaceAll(bodyNoCP, []byte(`"x"`), []byte(`"y"`))

		segA := modelInputSegmentsForDialect(bodyA, WireDialectBedrock)
		segNoCP := modelInputSegmentsForDialect(bodyNoCP, WireDialectBedrock)
		segSchema := modelInputSegmentsForDialect(bodySchemaChanged, WireDialectBedrock)
		segInput := modelInputSegmentsForDialect(bodyInputChanged, WireDialectBedrock)

		if len(segA) != 3 || len(segNoCP) != 3 {
			t.Fatalf("bedrock segment counts: %d vs %d", len(segA), len(segNoCP))
		}
		for i := range segA {
			if segA[i].Digest != segNoCP[i].Digest {
				t.Fatalf("bedrock cachePoint block affected segment %d", i)
			}
		}
		if segA[0].Digest == segSchema[0].Digest {
			t.Fatal("nested toolConfig inputSchema cachePoint property was stripped")
		}
		if segA[2].Digest == segInput[2].Digest {
			t.Fatal("nested toolUse.input.cachePoint was stripped")
		}
	})

	t.Run("raw wire capture retains original markers intact", func(t *testing.T) {
		raw := []byte(`{"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral"}}],"messages":[]}`)
		wire := &WireCapture{}
		cap := &RequestControlCapture{Wire: wire}
		cap.RecordDispatchWithDialect(CompletionRequest{Model: "claude"}, WireDialectAnthropic, raw)
		gotRaw, _, count := wire.Snapshot()
		if count != 1 || !strings.Contains(string(gotRaw), `"cache_control"`) {
			t.Fatalf("raw wire lost transport markers: count=%d body=%s", count, gotRaw)
		}
	})
}
