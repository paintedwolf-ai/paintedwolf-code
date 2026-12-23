package sourceparse

import "maps"

// webLayouts are JavaScript, TypeScript and Vue projects. Each caller calls
// functions of modules it imports, and a module it does not import exports
// functions of the same names.
func webLayouts() map[string]identityFixture {
	const caller = "src/main.ts"
	project := func(main string, more workspace) workspace {
		w := workspace{
			caller:         main,
			"src/other.ts": "export default function open() {}\nexport function close() {}\nexport const print = () => 1;\n",
		}
		maps.Copy(w, more)
		return w
	}
	none := []string{}
	fixtures := map[string]identityFixture{}
	store := []string{"src/store.ts"}
	// Every way in which a module exports the function it is imported for.
	for name, text := range map[string]string{
		"declaration":        "export default function open() {}\n",
		"unnamed function":   "export default function () {}\n",
		"unnamed arrow":      "export default () => 1;\n",
		"name":               "function open() {}\nexport default open;\n",
		"const":              "const open = () => 1;\nexport default open;\n",
		"specifier":          "function open() {}\nexport { open as default };\n",
		"name used in calls": "const open = async () => 1;\nfunction twice() { open(); open(); }\nexport { twice, open as default };\n",
	} {
		fixtures["web default "+name] = identityFixture{project("import start from './store';\nexport function run() { start(); }\n", workspace{"src/store.ts": text}), caller, store}
	}
	for name, text := range map[string]string{
		"declaration": "export function close() {}\n",
		"const":       "export const close = (door: string): number => 1;\n",
		"function":    "export const close = function () {};\n",
		"specifier":   "const close = () => 1;\nexport { close };\n",
		"renamed":     "function shut() {}\nexport { shut as close };\n",
	} {
		fixtures["web named "+name] = identityFixture{project("import { close } from './store';\nexport function run() { close(); }\n", workspace{"src/store.ts": text}), caller, store}
		fixtures["web namespace "+name] = identityFixture{project("import * as store from './store';\nexport function run() { store.close(); }\n", workspace{"src/store.ts": text}), caller, store}
	}
	const named = "import { close } from './index';\nexport function run() { close(); }\n"
	doors := workspace{"src/store.ts": "export function close() {}\n", "src/door.ts": "export default function shut() {}\n"}
	through := func(index string) workspace {
		w := project(named, doors)
		w["src/index.ts"] = index
		return w
	}
	maps.Copy(fixtures, map[string]identityFixture{
		"web default beside names": {project("import start, { close } from './store';\nexport function run() { start(); close(); }\n",
			workspace{"src/store.ts": "export default function open() {}\nexport function close() {}\n"}), caller, []string{"src/store.ts", "src/store.ts"}},
		"web through a star":                {through("export * from './door';\nexport * from './store';\n"), caller, store},
		"web through a specifier":           {through("export { close } from './store';\n"), caller, store},
		"web through an import":             {through("import { close } from './store';\nexport { close };\n"), caller, store},
		"web through a default":             {through("export { default as close } from './door';\n"), caller, []string{"src/door.ts"}},
		"web star leaves out the default":   {project("import close from './index';\nexport function run() { close(); }\n", workspace{"src/index.ts": "export * from './door';\n", "src/door.ts": doors["src/door.ts"]}), caller, none},
		"web stars in a circle":             {through("export * from './index';\nexport * from './store';\n"), caller, store},
		"web function that is not exported": {project(named, workspace{"src/index.ts": "function close() {}\n"}), caller, none},
		"web function that is replaced":     {project(named, workspace{"src/index.ts": "function close() {}\nclose = wrap(close);\nexport { close };\n"}), caller, none},
		"web const in another block": {project("import { close } from './store';\nexport function run() {\n  { const close = () => 1; }\n  close();\n}\n",
			doors), caller, store},
		"web method of the same name": {project("import { close } from './store';\nexport class Door {\n  close() { close(); }\n}\nexport const door = { close() { return 1; } };\n",
			doors), caller, store},
		"web vue scripts": {workspace{
			"src/store.ts": "export default function open() {}\nexport const close = () => 1;\n", "src/other.ts": "export const close = () => 1;\n",
			"src/Door.vue": "<template><b>x</b></template>\n<script setup lang=\"ts\">\nimport start, { close } from './store'\nfunction run() { start(); close() }\n</script>\n",
		}, "src/Door.vue", []string{"src/store.ts", "src/store.ts"}},
	})
	maps.Copy(fixtures, npmLayouts())
	return fixtures
}

// npmLayouts are projects in which package.json or tsconfig.json decides what a
// specifier names. A package of another workspace, or one that nothing asks
// for, exports the same function.
func npmLayouts() map[string]identityFixture {
	const app = "apps/shop/src/main.ts"
	const price = "export function price() {}\n"
	workspaces := func(main string, more workspace) workspace {
		w := workspace{
			"package.json":                `{"name": "root", "workspaces": ["apps/*", "packages/*"]}`,
			"apps/shop/package.json":      `{"name": "shop", "dependencies": {"@acme/till": "workspace:*"}}`,
			app:                           main,
			"packages/till/package.json":  `{"name": "@acme/till", "main": "./dist/index.js"}`,
			"packages/till/tsconfig.json": `{"compilerOptions": {"outDir": "dist", "rootDir": "src"}}`,
			"packages/till/src/index.ts":  price,
			"packages/other/package.json": `{"name": "till"}`,
			"packages/other/index.ts":     price,
			"elsewhere/till/package.json": `{"name": "@acme/till"}`,
			"elsewhere/till/index.ts":     price,
		}
		maps.Copy(w, more)
		return w
	}
	const use = "import { price } from '@acme/till';\nexport function run() { price(); }\n"
	till := []string{"packages/till/src/index.ts"}
	none := []string{}
	pnpm := workspaces(use, workspace{"package.json": `{"name": "root"}`, "pnpm-workspace.yaml": "packages:\n  - apps/*\n  - 'packages/**'\n"})
	alone := workspaces(use, workspace{"package.json": `{"name": "root"}`})
	single := func(config, specifier string, more workspace) workspace {
		w := workspace{
			"tsconfig.json": config, "src/main.ts": "import { price } from '" + specifier + "';\nexport function run() { price(); }\n",
			"src/lib/price.ts": price, "lib/price.ts": price,
		}
		maps.Copy(w, more)
		return w
	}
	const main = "src/main.ts"
	lib := []string{"src/lib/price.ts"}
	return map[string]identityFixture{
		"npm workspace":          {workspaces(use, nil), app, till},
		"npm pnpm workspace":     {pnpm, app, till},
		"npm without workspaces": {alone, app, none},
		"npm dependency by path": {workspaces(use, workspace{
			"package.json": `{"name": "root"}`, "apps/shop/package.json": `{"dependencies": {"@acme/till": "file:../../elsewhere/till"}}`,
		}), app, []string{"elsewhere/till/index.ts"}},
		"npm subpath export": {workspaces("import { price } from '@acme/till/coins';\nexport function run() { price(); }\n", workspace{
			"packages/till/package.json": `{"name": "@acme/till", "exports": {".": "./src/index.ts", "./*": {"types": "./dist/*.d.ts", "default": "./dist/*.js"}}}`,
			"packages/till/src/coins.ts": price,
		}), app, []string{"packages/till/src/coins.ts"}},
		"npm path that is not exported": {workspaces("import { price } from '@acme/till/src/index';\nexport function run() { price(); }\n", workspace{
			"packages/till/package.json": `{"name": "@acme/till", "exports": "./src/index.ts"}`,
		}), app, none},
		"npm own import": {workspaces("import { price } from '#coins';\nexport function run() { price(); }\n", workspace{
			"apps/shop/package.json": `{"imports": {"#coins": "./src/coins.ts"}}`, "apps/shop/src/coins.ts": price,
		}), app, []string{"apps/shop/src/coins.ts"}},
		"npm directory with an index": {workspace{
			main: "import { price } from './lib';\nexport function run() { price(); }\n", "src/lib/index.ts": price, "lib/index.ts": price,
		}, main, []string{"src/lib/index.ts"}},
		"npm directory whose name has a dot": {workspace{
			main: "import { price } from './a.b';\nexport function run() { price(); }\n", "src/a.b.ts": price, "src/a/b.ts": price,
		}, main, []string{"src/a.b.ts"}},
		"npm tsconfig paths": {single("{\n  // written by hand\n  \"compilerOptions\": {\"paths\": {\"@/*\": [\"./src/*\"]},},\n}\n", "@/lib/price", nil), main, lib},
		"npm tsconfig base":  {single(`{"compilerOptions": {"baseUrl": "src"}}`, "lib/price", nil), main, lib},
		"npm tsconfig extended": {single(`{"extends": "./tsconfig.base.json"}`, "@/lib/price",
			workspace{"tsconfig.base.json": `{"compilerOptions": {"baseUrl": ".", "paths": {"@/*": ["src/*"]}}}`}), main, lib},
		"npm tsconfig references": {single(`{"files": [], "references": [{"path": "./tsconfig.app.json"}]}`, "@/lib/price",
			workspace{"tsconfig.app.json": `{"compilerOptions": {"paths": {"@/*": ["./src/*"]}}}`}), main, lib},
		"npm tsconfig malformed": {single(`{"compilerOptions": {`, "@/lib/price", nil), main, none},
	}
}
