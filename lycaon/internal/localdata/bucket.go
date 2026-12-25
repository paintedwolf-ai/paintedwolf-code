// Package localdata catalogs host data a person can measure and clear.
package localdata

import "github.com/lycaon/lycaon/pkg/api"

// Bucket IDs form a closed wire vocabulary.
const (
	BucketWebIndex           = string(api.LocalDataBucketWebIndex)
	BucketSourceObservations = string(api.LocalDataBucketSourceObservations)
	BucketSourceCatalog      = string(api.LocalDataBucketSourceCatalog)
	BucketFetchCache         = string(api.LocalDataBucketFetchCache)
	BucketOSVCache           = string(api.LocalDataBucketOSVCache)
	BucketModelfeed          = string(api.LocalDataBucketModelfeed)
	BucketPricingCache       = string(api.LocalDataBucketPricingCache)
	BucketBrowserCache       = string(api.LocalDataBucketBrowserCache)
	BucketExtensionCache     = string(api.LocalDataBucketExtensionCache)
	BucketDebugLogs          = string(api.LocalDataBucketDebugLogs)
	BucketScanScratch        = string(api.LocalDataBucketScanScratch)
	BucketWorkerBranches     = string(api.LocalDataBucketWorkerBranches)
	BucketSessionScratch     = string(api.LocalDataBucketSessionScratch)
	BucketInvestigations     = string(api.LocalDataBucketInvestigations)
)

// catalogOrder is the stable status and clear order.
var catalogOrder = func() []string {
	values := api.AllLocalDataBucketIdValues()
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = string(value)
	}
	return out
}()

// Catalog returns a copy of the closed bucket id list.
func Catalog() []string {
	out := make([]string, len(catalogOrder))
	copy(out, catalogOrder)
	return out
}

// Known reports whether id is in the closed catalog.
func Known(id string) bool {
	for _, b := range catalogOrder {
		if b == id {
			return true
		}
	}
	return false
}
