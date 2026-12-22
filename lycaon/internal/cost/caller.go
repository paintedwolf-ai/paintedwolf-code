package cost

// CallerCacheRefresh tags prompt-cache refresh usage events until
// docs/openapi/vocab/LLMCaller.yaml and llm_caller_ids.generated.go include it.
const CallerCacheRefresh = "cache_refresh"

// normalizeCaller defaults an untagged event to the coordinator bucket.
func normalizeCaller(caller string) string {
	if caller == "" {
		return CallerCoordinator
	}
	return caller
}
