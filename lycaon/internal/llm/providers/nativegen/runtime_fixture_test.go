package nativegen

import (
	"encoding/json"
	"hash/fnv"
	"os"
	"strconv"
)

func fixtureContentTokens(render renderRequest) ([]uint32, int) {
	tokens := make([]uint32, 0, len(render.Messages)*2)
	for _, m := range render.Messages {
		h := fnv.New32a()
		raw, _ := json.Marshal(m)
		_, _ = h.Write(raw)
		roleTok := uint32(10)
		switch m.Role {
		case "system":
			roleTok = 11
		case "user":
			roleTok = 12
		case "assistant":
			roleTok = 13
		case "tool":
			roleTok = 14
		}
		tokens = append(tokens, roleTok, (h.Sum32()%100000)+1000)
	}
	tokens = append(tokens, 99)
	return tokens, render.CheckpointMessages * 2
}

func fixtureCommonPrefix(a, b []uint32) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

func runtimeFixture() {
	if len(os.Args) > 1 && os.Args[1] == "--measure-only" {
		runtimeFixtureMeasure()
		return
	}
	artifact := ""
	for i, argument := range os.Args {
		if argument == "--artifact-id" && i+1 < len(os.Args) {
			artifact = os.Args[i+1]
		}
	}
	var prefix prefixRequest
	prefixProcessed, chunk := 0, 1
	var active beginRequest
	generated := 0
	activeProcessed := 0
	measured := 0
	begun := 0
	reused, _ := strconv.Atoi(os.Getenv("PW_NATIVEGEN_REUSED_TOKENS"))
	for {
		payload, err := readProtocolFrame(os.Stdin)
		if err != nil {
			return
		}
		var request struct {
			Version uint32  `json:"version"`
			ID      uint64  `json:"id"`
			Command command `json:"command"`
		}
		if json.Unmarshal(payload, &request) != nil || request.Version != protocolVersion {
			os.Exit(2)
		}
		if stalled := os.Getenv("PW_NATIVEGEN_STALL_COMMAND"); stalled != "" && stalled == request.Command.Method {
			_, _ = readProtocolFrame(os.Stdin)
			return
		}
		var result map[string]any
		switch request.Command.Method {
		case "shutdown":
			result = map[string]any{"kind": "shutdown"}
		case "hello":
			result = map[string]any{"kind": "hello", "protocol": protocolVersion, "artifact_id": artifact, "backend": "vulkan", "physical_device": map[string]string{"kind": "pci", "address": "0000:03:00.0"}}
			if os.Getenv("PW_NATIVEGEN_TEST_BACKEND") == "mlx" {
				result["backend"] = "mlx"
				result["physical_device"] = map[string]string{"kind": "apple_silicon"}
			}
			if os.Getenv("PW_NATIVEGEN_OLD_PROTOCOL") == "1" {
				result["protocol"] = protocolVersion - 1
			}
		case "inspect":
			plan := resourcePlan{ResidentWeightsBytes: 128 << 20, MappedPLEBytes: 2 << 30, KVCapacityBytes: 64 << 20, WorkspaceBytes: 64 << 20, DeviceReservationBytes: 256 << 20, HostReservationBytes: 768 << 20}
			if os.Getenv("PW_NATIVEGEN_SMALL_HOST_PLAN") == "1" {
				plan.HostReservationBytes = 512 << 20
			}
			if os.Getenv("PW_NATIVEGEN_CONTEXT_PLAN") == "1" {
				plan.KVCapacityBytes = uint64(request.Command.ContextTokens) * (16 << 10)
				plan.DeviceReservationBytes = plan.ResidentWeightsBytes + plan.WorkspaceBytes + plan.KVCapacityBytes
			}
			result = map[string]any{"kind": "resources", "plan": plan}
		case "load":
			if os.Getenv("PW_NATIVEGEN_FORBID_LOAD") == "1" {
				os.Exit(8)
			}
			chunk = request.Command.PrefillChunk
			result = map[string]any{"kind": "loaded", "context_tokens": request.Command.ContextTokens, "prefill_chunk": request.Command.PrefillChunk, "sampling": samplingDefaults{Temperature: 0, TopP: 1}}
		case "measure":
			measured++
			if measured > 1 && os.Getenv("PW_NATIVEGEN_MEASURE_ONCE") == "1" {
				return
			}
			result = map[string]any{"kind": "measured", "input_tokens": 3, "prompt_tokens": []uint32{2, 7, 8}, "checkpoint_tokens": 1}
			if os.Getenv("PW_NATIVEGEN_CONTENT_TOKENS") == "1" {
				var render renderRequest
				raw, _ := json.Marshal(request.Command.Request)
				if json.Unmarshal(raw, &render) != nil {
					os.Exit(6)
				}
				toks, cp := fixtureContentTokens(render)
				result = map[string]any{"kind": "measured", "input_tokens": len(toks), "prompt_tokens": toks, "checkpoint_tokens": cp}
			} else if os.Getenv("PW_NATIVEGEN_PREPARATION_BOUNDARIES") == "1" {
				var render renderRequest
				raw, _ := json.Marshal(request.Command.Request)
				if json.Unmarshal(raw, &render) != nil {
					os.Exit(6)
				}
				result["checkpoint_tokens"] = render.CheckpointMessages
			}
		case "render":
			result = map[string]any{"kind": "rendered", "prompt_tokens": []uint32{2, 7, 8}, "checkpoint_tokens": 1}
			if os.Getenv("PW_NATIVEGEN_CONTENT_TOKENS") == "1" {
				var render renderRequest
				raw, _ := json.Marshal(request.Command.Request)
				if json.Unmarshal(raw, &render) != nil {
					os.Exit(6)
				}
				toks, cp := fixtureContentTokens(render)
				result = map[string]any{"kind": "rendered", "prompt_tokens": toks, "checkpoint_tokens": cp}
			}
		case "prepare":
			raw, err := json.Marshal(request.Command.Request)
			if err != nil || json.Unmarshal(raw, &prefix) != nil {
				os.Exit(6)
			}
			expectedKnown := 2
			if os.Getenv("PW_NATIVEGEN_PREPARATION_STANDING_ONLY") == "1" {
				expectedKnown = 1
			}
			if os.Getenv("PW_NATIVEGEN_PREPARATION_BOUNDARIES") == "1" && (prefix.CheckpointTokens != 1 || len(prefix.PromptTokens) != expectedKnown) {
				os.Exit(7)
			}
			prefixProcessed = 0
			result = map[string]any{"kind": "begun", "request_id": prefix.RequestID, "reused_prefix_tokens": 0}
		case "advance_preparation", "cancel_preparation":
			canceled := request.Command.Method == "cancel_preparation"
			if !canceled {
				end := min(prefixProcessed+chunk, len(prefix.PromptTokens))
				if prefixProcessed < prefix.CheckpointTokens {
					end = min(end, prefix.CheckpointTokens)
				}
				prefixProcessed = end
			}
			result = map[string]any{"kind": "preparation_progress", "progress": map[string]any{
				"request_id": prefix.RequestID, "processed_prompt_tokens": prefixProcessed,
				"reused_prefix_tokens": 0, "complete": !canceled && prefixProcessed == len(prefix.PromptTokens), "canceled": canceled,
			}}
		case "begin":
			raw, err := json.Marshal(request.Command.Request)
			if err != nil || json.Unmarshal(raw, &active) != nil || active.OutputContract.AllowedTools == nil {
				os.Exit(3)
			}
			if os.Getenv("PW_NATIVEGEN_CONVERSATION_CACHE") == "1" {
				want := []int{1, 0, 1}
				if begun >= len(want) || active.CheckpointTokens != want[begun] {
					os.Exit(5)
				}
				begun++
			}
			generated = 0
			if os.Getenv("PW_NATIVEGEN_CONTENT_TOKENS") == "1" {
				reused = fixtureCommonPrefix(prefix.PromptTokens[:prefixProcessed], active.PromptTokens)
				if reused >= len(active.PromptTokens) && len(active.PromptTokens) > 0 {
					reused = len(active.PromptTokens) - 1
				}
			}
			activeProcessed = reused
			result = map[string]any{"kind": "begun", "request_id": active.RequestID, "reused_prefix_tokens": reused}
		case "advance", "cancel":
			var ok bool
			result, generated, activeProcessed, ok = runtimeFixtureProgress(active, request.Command.Method, generated, reused, activeProcessed, chunk)
			if !ok {
				return
			}

		default:
			os.Exit(4)
		}
		payload, err = json.Marshal(map[string]any{"status": "ok", "id": request.ID, "result": result})
		if err != nil || writeProtocolFrame(os.Stdout, payload) != nil || request.Command.Method == "shutdown" {
			return
		}
	}
}

func runtimeFixtureMeasure() {
	if marker := os.Getenv("PW_NATIVEGEN_MEASUREMENT_GATE"); marker != "" {
		waitForMeasurementRelease(marker)
	}
	var render renderRequest
	if json.NewDecoder(os.Stdin).Decode(&render) != nil {
		os.Exit(4)
	}
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"input_tokens": 3, "prompt_tokens": []uint32{2, 7, 8}, "checkpoint_tokens": 1})
}

func runtimeFixtureProgress(active beginRequest, method string, generated, reused, activeProcessed, chunk int) (map[string]any, int, int, bool) {
	fault := os.Getenv("PW_NATIVEGEN_RESPONSE_FAULT")
	if method == "advance" && (fault == "before_output" || fault == "after_output" && generated > 0) {
		_, _ = os.Stdout.Write([]byte{0, 0})
		return nil, generated, activeProcessed, false
	}
	if method == "advance" && generated == 0 && chunk > 0 && len(active.PromptTokens)-activeProcessed > chunk {
		nextProcessed := activeProcessed + chunk
		return map[string]any{"kind": "progress", "text": "", "progress": map[string]any{
			"request_id": active.RequestID, "processed_prompt_tokens": nextProcessed,
			"generated_tokens": 0, "reused_prefix_tokens": reused, "token": nil, "stop_reason": nil,
		}}, 0, nextProcessed, true
	}
	text := ""
	var token *uint32
	var stop *string
	if method == "cancel" {
		value := "canceled"
		stop = &value
	} else {
		generated++
		if generated == 1 && fault != "empty_eos" {
			value := uint32(236812)
			token, text = &value, "4"
			switch fault {
			case "orphan_channel":
				value, text = 101, "<channel|>"
			case "capped_channel":
				value, text = 100, "<|channel>"
			case "capped_tool":
				value, text = 48, "<|tool_call>"
			}
			if active.MaxNewTokens == 1 {
				value := "max_tokens"
				stop = &value
			}
		} else {
			value := "eos"
			stop = &value
		}
	}
	if method == "advance" && (fault == "buffered_then_orphan" || fault == "buffered_then_cap" || fault == "capped_quoted_arg") {
		ids := []uint32{48, 500, 49, 101}
		texts := []string{"<|tool_call>", "call:read{}", "<tool_call|>", "<channel|>"}
		if fault == "buffered_then_cap" {
			ids[3], texts[3] = 48, "<|tool_call>"
		}
		if fault == "capped_quoted_arg" {
			ids = []uint32{48, 500, 52, 500}
			texts = []string{"<|tool_call>", "call:read{path:", `<|"|>`, "private argument"}
		}
		index := min(generated, len(ids)) - 1
		value := ids[index]
		token, text, stop = &value, texts[index], nil
		if generated == active.MaxNewTokens {
			value := "max_tokens"
			stop = &value
		}
	}
	// The signed tokenizer encodes "count += 1\n" as these five tokens.
	if method == "advance" && fault == "long_source" && generated <= 5000 {
		ids := [...]uint32{2861, 3323, 236743, 236770, 107}
		pieces := [...]string{"count", " +=", " ", "1", "\n"}
		index := (generated - 1) % len(ids)
		id := ids[index]
		token, text, stop = &id, pieces[index], nil
	}
	processed := activeProcessed
	if generated > 0 {
		processed = len(active.PromptTokens)
	}
	return map[string]any{"kind": "progress", "text": text, "progress": map[string]any{"request_id": active.RequestID, "processed_prompt_tokens": processed, "generated_tokens": generated, "reused_prefix_tokens": reused, "token": token, "stop_reason": stop}}, generated, processed, true
}
