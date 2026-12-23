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
	return fixtures
}
