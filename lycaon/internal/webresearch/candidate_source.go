package webresearch

// candidateSource names where a crawl candidate came from.
type candidateSource string

const (
	sourceModelSeed    candidateSource = "llm_seed"
	sourceDeclaredPage candidateSource = "declared_page"
	sourceProviderSeed candidateSource = "provider_seed"
	sourceSitemap      candidateSource = "sitemap"
	sourceLLMsTxt      candidateSource = "llms.txt"
	sourceFeed         candidateSource = "rss"
	sourceHub          candidateSource = "hub"
	sourceLinkExpand   candidateSource = "link_expand"
	sourceIndexMemory  candidateSource = "index_memory"
)

// candidateSourceTraits declares how ranking and verification treat a source.
type candidateSourceTraits struct {
	// seeded sources were chosen before crawling and earn the seed rank bonus.
	seeded bool
	// modelProposed sources were named by the model, so their own title and
	// notes are not evidence: they match on fetched content only.
	modelProposed bool
	// remembered sources come from the persistent index, not a live crawl:
	// verification holds them to a higher relevance bar with no pass for an
	// inconclusive fetch, and they never count as fresh frontier work.
	remembered bool
}

var candidateSources = map[candidateSource]candidateSourceTraits{
	sourceModelSeed:    {seeded: true, modelProposed: true},
	sourceDeclaredPage: {seeded: true},
	sourceProviderSeed: {seeded: true},
	sourceSitemap:      {},
	sourceLLMsTxt:      {},
	sourceFeed:         {},
	sourceHub:          {},
	sourceLinkExpand:   {},
	sourceIndexMemory:  {remembered: true},
}

// traits returns the declared traits; an undeclared source earns neither.
func (s candidateSource) traits() candidateSourceTraits {
	return candidateSources[s]
}
