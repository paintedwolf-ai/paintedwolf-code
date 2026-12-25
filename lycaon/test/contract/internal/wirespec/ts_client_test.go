package wirespec

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestClientMethodsFollowCapabilityImports(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"client.ts": `import type { First as Primary, Second } from "./families.ts";
export interface LycaonClient extends
  Primary,
  Second {
  own(options: { nested(): void; text: "}" }): Promise<void>;
}`,
		"families.ts": `interface Shared { shared(): void; }
export interface First extends Shared { first(): void; }
export interface Second extends Shared { second(): void; }`,
	}
	for name, body := range files {
		testutil.FailErr(t, "write client contract fixture", os.WriteFile(filepath.Join(root, name), []byte(body), 0o600))
	}
	methods, err := ParseTSClientMethods(os.ReadFile, filepath.Join(root, "client.ts"))
	testutil.FailErr(t, "parse composed client", err)
	file := filepath.ToSlash(filepath.Join(root, "families.ts"))
	want := map[string]ClientMethod{
		"own":    {filepath.ToSlash(filepath.Join(root, "client.ts")), 5},
		"first":  {file, 2},
		"second": {file, 3},
		"shared": {file, 1},
	}
	if !reflect.DeepEqual(methods, want) {
		t.Fatalf("client methods = %v, want %v", methods, want)
	}
}

func TestClientMethodsMergeDeclarations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.ts")
	const body = `interface First { first(): void; }
interface Second { second(): void; }
export interface LycaonClient extends First { own(): void; }
export interface LycaonClient extends Second { added: () => void; readonly baseUrl: string; optional?: (() => void) | undefined; listeners: { changed: () => void }; named: Handler; generic: Reader<string> | null; loop: Loop }
type Handler = Bare;
type Bare = () => void;
export type Reader<T> = (value: T) => void;
type Loop = Loop | string;
`
	testutil.FailErr(t, "write client fixture", os.WriteFile(path, []byte(body), 0o600))
	methods, err := ParseTSClientMethods(os.ReadFile, path)
	testutil.FailErr(t, "parse merged client", err)
	file := filepath.ToSlash(path)
	want := map[string]ClientMethod{"first": {file, 1}, "second": {file, 2}, "own": {file, 3}, "added": {file, 4}, "optional": {file, 4}, "named": {file, 4}, "generic": {file, 4}}
	if !reflect.DeepEqual(methods, want) {
		t.Fatalf("client methods = %v, want %v", methods, want)
	}
}

func TestClientMethodsRejectMissingOrCyclicBases(t *testing.T) {
	for name, body := range map[string]string{
		"missing": `export interface LycaonClient extends Missing {}`,
		"cycle":   `export interface LycaonClient extends Parent {} interface Parent extends LycaonClient {}`,
		"syntax":  `export interface LycaonClient { broken(: void; }`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "client.ts")
			testutil.FailErr(t, "write invalid client fixture", os.WriteFile(path, []byte(body), 0o600))
			if methods, err := ParseTSClientMethods(os.ReadFile, path); err == nil {
				t.Fatalf("accepted invalid interface with methods %v", methods)
			}
		})
	}
}
