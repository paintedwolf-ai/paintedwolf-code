package providerkind

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func shippedCatalog(t *testing.T) *Catalog {
	t.Helper()
	c, err := Load()
	if err != nil {
		t.Fatalf("load provider kinds: %v", err)
	}
	return c
}

func shippedRecords(t *testing.T) map[string]Kind {
	t.Helper()
	c := shippedCatalog(t)
	records := make(map[string]Kind, len(c.names))
	for _, name := range c.names {
		k, _ := c.Lookup(name)
		k.FeedIDPrefixes = slices.Clone(k.FeedIDPrefixes)
		k.PricingDialects = slices.Clone(k.PricingDialects)
		k.RateIDPrefixes = slices.Clone(k.RateIDPrefixes)
		records[name] = k
	}
	return records
}

// Each mutation breaks one declared rule on a copy of the shipped catalog;
// Parse must refuse every one, whichever kind it is applied to.
func TestParseRefusesEveryBrokenDeclaration(t *testing.T) {
	mutations := map[string]func(name string, records map[string]Kind){
		"unknown protocol": func(name string, r map[string]Kind) {
			k := r[name]
			k.Protocol = "unknown"
			r[name] = k
		},
		"unknown chat base url": func(name string, r map[string]Kind) {
			k := r[name]
			k.ChatBaseURL = "unknown"
			r[name] = k
		},
		"unknown model listing": func(name string, r map[string]Kind) {
			k := r[name]
			k.ModelListing = "unknown"
			r[name] = k
		},
		"unknown quota source": func(name string, r map[string]Kind) {
			k := r[name]
			k.QuotaSource = "unknown"
			r[name] = k
		},
		"missing picker group": func(name string, r map[string]Kind) {
			k := r[name]
			k.PickerGroup = ""
			r[name] = k
		},
		"feed-priced listing without a feed key": func(name string, r map[string]Kind) {
			k := r[name]
			k.ModelListing = ListingDeployments
			k.FeedKey = ""
			k.RateKind = ""
			r[name] = k
		},
		"empty rate prefix": func(name string, r map[string]Kind) {
			k := r[name]
			k.RateIDPrefixes = append(k.RateIDPrefixes, " ")
			r[name] = k
		},
		"empty feed id prefix": func(name string, r map[string]Kind) {
			k := r[name]
			k.FeedIDPrefixes = append(k.FeedIDPrefixes, "")
			r[name] = k
		},
		"rate kind names itself": func(name string, r map[string]Kind) {
			k := r[name]
			k.RateKind = name
			r[name] = k
		},
		"rate kind is undeclared": func(name string, r map[string]Kind) {
			k := r[name]
			k.RateKind = name + "-undeclared"
			r[name] = k
		},
		"name with surrounding space": func(name string, r map[string]Kind) {
			r[" "+name] = r[name]
			delete(r, name)
		},
		"second kind billing under the same feed key": func(name string, r map[string]Kind) {
			k := r[name]
			k.FeedKey = name + "-feed"
			k.RateKind = ""
			r[name] = k
			twin := k
			twin.PricingDialects = nil
			r[name+"-twin"] = twin
		},
		"second kind billing under a case-variant feed key": func(name string, r map[string]Kind) {
			k := r[name]
			k.FeedKey = name + "-feed"
			k.RateKind = ""
			r[name] = k
			twin := k
			twin.FeedKey = strings.ToUpper(k.FeedKey)
			twin.PricingDialects = nil
			r[name+"-twin-case"] = twin
		},
		"pricing dialect naming two kinds": func(name string, r map[string]Kind) {
			k := r[name]
			k.PricingDialects = append(k.PricingDialects, "shared-dialect")
			r[name] = k
			for other, o := range r {
				if other != name {
					o.PricingDialects = append(slices.Clone(o.PricingDialects), "shared-dialect")
					r[other] = o
					return
				}
			}
		},
	}
	names := shippedCatalog(t).Names()
	for label, mutate := range mutations {
		for _, name := range names {
			records := shippedRecords(t)
			mutate(name, records)
			if _, err := Parse(records); err == nil {
				t.Errorf("%s on %s: Parse accepted the catalog", label, name)
			}
		}
	}
	if _, err := Parse(nil); err == nil {
		t.Error("Parse accepted an empty catalog")
	}
}

func TestFeedKeysAndDialectsResolveToTheBillingKind(t *testing.T) {
	c := shippedCatalog(t)
	for _, name := range c.Names() {
		k, _ := c.Lookup(name)
		billing := name
		if k.RateKind != "" {
			billing = k.RateKind
		}
		if k.FeedKey != "" {
			for _, spelled := range []string{k.FeedKey, strings.ToUpper(k.FeedKey), " " + k.FeedKey + " "} {
				got, ok := c.KindForFeedKey(spelled)
				if !ok || got != billing {
					t.Errorf("%s: KindForFeedKey(%q) = %q, %v; want %q", name, spelled, got, ok, billing)
				}
			}
		}
		for _, dialect := range k.PricingDialects {
			if got, ok := c.KindForPricingDialect(dialect); !ok || got != name {
				t.Errorf("%s: KindForPricingDialect(%q) = %q, %v", name, dialect, got, ok)
			}
		}
	}
	if _, ok := c.KindForFeedKey("undeclared-feed-key"); ok {
		t.Error("an undeclared feed key resolved to a kind")
	}
}

func TestChatBaseIsStableUnderRepeatedResolution(t *testing.T) {
	c := shippedCatalog(t)
	for _, name := range c.Names() {
		k, _ := c.Lookup(name)
		for _, configured := range []string{"https://host.example", "https://host.example/", " https://host.example/v1 "} {
			once := k.ChatBase(configured)
			if twice := k.ChatBase(once); twice != once {
				t.Errorf("%s: ChatBase(%q) = %q, then %q", name, configured, once, twice)
			}
			if strings.HasSuffix(once, "/") || strings.TrimSpace(once) != once {
				t.Errorf("%s: ChatBase(%q) = %q keeps a trailing slash or space", name, configured, once)
			}
			if k.ChatBaseURL == ChatBaseURLConfigured && once != strings.TrimRight(strings.TrimSpace(configured), "/") {
				t.Errorf("%s: configured chat base %q became %q", name, configured, once)
			}
		}
	}
}

func TestFeedIDRemovesOnlyTheFirstDeclaredPrefix(t *testing.T) {
	const modelID = "model-x"
	c := shippedCatalog(t)
	for _, name := range c.Names() {
		k, _ := c.Lookup(name)
		if got := k.FeedID(modelID); got != modelID && !slices.ContainsFunc(k.FeedIDPrefixes, func(p string) bool { return strings.HasPrefix(modelID, p) }) {
			t.Errorf("%s: FeedID changed an id with no declared prefix to %q", name, got)
		}
		for _, prefix := range k.FeedIDPrefixes {
			if got := k.FeedID(prefix + prefix + modelID); got != prefix+modelID {
				t.Errorf("%s: FeedID(%q) = %q", name, prefix+prefix+modelID, got)
			}
		}
	}
}

func TestProfileCatalogOwnsSegmentGrammar(t *testing.T) {
	var owners int
	for name, k := range shippedRecords(t) {
		if !k.ModelIDNamespace.IsBedrockProfile() {
			continue
		}
		owners++
		for label, mutate := range map[string]func(*Kind){
			"missing vendor": func(k *Kind) { k.ProfileVendorPrefixes = nil },
			"missing rates":  func(k *Kind) { k.RateIDPrefixes = nil },
			"undeclared":     func(k *Kind) { k.ModelIDNamespace = ModelIDNamespaceNone },
			"overlap":        func(k *Kind) { k.ProfileResolutionPrefixes = k.RateIDPrefixes },
			"ambiguous":      func(k *Kind) { k.ProfileVendorPrefixes = k.RateIDPrefixes },
			"multiple dots":  func(k *Kind) { k.ProfileVendorPrefixes = []string{"parent.child."} },
			"empty segment":  func(k *Kind) { k.ProfileVendorPrefixes = []string{"."} },
			"missing dot":    func(k *Kind) { k.ProfileVendorPrefixes = []string{"publisher"} },
		} {
			broken := k
			mutate(&broken)
			if _, err := Parse(map[string]Kind{name: broken}); err == nil {
				t.Errorf("%s: accepted invalid profile %s", name, label)
			}
		}
		k.ProfileVendorPrefixes = []string{"publisher."}
		k.ProfileResolutionPrefixes = []string{"region."}
		k.FeedKey, k.PricingDialects, k.ModelListing = "", nil, ListingFeedFirst
		c, err := Parse(map[string]Kind{name: k})
		testutil.FailErr(t, "Parse failed", err)
		alternate, _ := c.Lookup(name)
		if got := alternate.ModelIDNamespace.StripModelID("region.publisher.family.1"); !slices.Equal(got, []string{"publisher.family.1", "family.1"}) {
			t.Errorf("custom profile forms %v", got)
		}
		if _, err := Parse(map[string]Kind{name: k, name + "-other": k}); err == nil {
			t.Error("ambiguous namespace owner accepted")
		}
	}
	if owners == 0 {
		t.Fatal("missing inference profile namespace")
	}
}
