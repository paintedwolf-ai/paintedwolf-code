package detectionpack

import (
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/config"
)

// KeyMaterialPackID names the pack that catalogues private keys and the stores
// that decrypt them. Any pack may match on WrittenFile or TargetFile; only this
// one answers "what is key material".
const KeyMaterialPackID = "key-material"

// BundledKeyMaterialPaths returns the home-relative paths the shipped
// key-material pack names. The list is the write floor: a path here is refused
// with no grant offered, confine refuses a project root that would swallow one,
// a load failure is a boot failure, and overlays do not extend it.
func BundledKeyMaterialPaths() ([]string, error) {
	return bundledFloorPaths(KeyMaterialPackID)
}

// Key-material rules declare which of their stores the operating system keeps.
const (
	// TagOSCredentialStore marks a store a credential store grant governs.
	TagOSCredentialStore = "lycaon.credential_store.os"
	// TagOSCredentialStoreReadable marks a store directory a credential store
	// grant opens for reading as a whole.
	TagOSCredentialStoreReadable = "lycaon.credential_store.os_readable"
)

// OSCredentialStores are the key-material paths the operating system's
// credential stores occupy, as the shipped key-material rules declare by tag.
type OSCredentialStores struct {
	Paths    []string
	Readable []string
}

// BundledOSCredentialStores returns the shipped key-material pack's declared
// OS credential stores.
func BundledOSCredentialStores() (OSCredentialStores, error) {
	pack, err := bundledFloorPack(KeyMaterialPackID)
	if err != nil {
		return OSCredentialStores{}, err
	}
	return osCredentialStoresFromRules(pack.Rules)
}

func osCredentialStoresFromRules(rules []Rule) (OSCredentialStores, error) {
	var stores, readable []Rule
	for _, rule := range rules {
		if slices.Contains(rule.Tags, TagOSCredentialStore) {
			stores = append(stores, rule)
		}
		if slices.Contains(rule.Tags, TagOSCredentialStoreReadable) {
			if !slices.Contains(rule.Tags, TagOSCredentialStore) {
				return OSCredentialStores{}, fmt.Errorf("bundled %s rule %s declares a readable store that is not an OS credential store", KeyMaterialPackID, rule.ID)
			}
			readable = append(readable, rule)
		}
	}
	return OSCredentialStores{Paths: floorFilePathsFromRules(stores), Readable: floorFilePathsFromRules(readable)}, nil
}

// bundledFloorPaths loads a write-floor pack whole: a rule that does not parse
// would silently narrow the floor, so any load warning is an error.
func bundledFloorPaths(packID string) ([]string, error) {
	pack, err := bundledFloorPack(packID)
	if err != nil {
		return nil, err
	}
	paths := floorFilePathsFromRules(pack.Rules)
	if len(paths) == 0 {
		return nil, fmt.Errorf("bundled %s pack names no WrittenFile or TargetFile paths", packID)
	}
	return paths, nil
}

func bundledFloorPack(packID string) (*Pack, error) {
	pack, warnings := ParsePack(bundledPackFiles(config.DetectionPacksDir.Join(packID)))
	if pack == nil || len(warnings) > 0 {
		return nil, fmt.Errorf("bundled %s pack did not load: %v", packID, warnings)
	}
	return pack, nil
}
