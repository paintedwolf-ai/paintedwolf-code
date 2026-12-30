package sourceparse

import "maps"

// crateLayouts are Rust and Cairo projects in which a manifest, or the place of
// a file, decides which crate a path begins with. A crate that is not meant has
// a function of the same name.
func crateLayouts() map[string]identityFixture {
	const app = "app/src/main.rs"
	const price = "pub fn price() -> i32 { 1 }\n"
	const run = "fn run() -> i32 { price() }\n"
	project := func(main string, more workspace) workspace {
		w := workspace{
			"Cargo.toml":             "[workspace]\nmembers = [\"app\", \"libs/*\"]\n\n[workspace.dependencies]\nshared-till = { path = \"libs/till\", package = \"till\" }\n",
			"app/Cargo.toml":         "[package]\nname = \"app\"\nversion = \"0.1.0\"\nedition = \"2021\"\n\n[dependencies]\ncoin-till = { path = \"../libs/till\", package = \"till\" }\nshared-till.workspace = true\nserde = \"1\"\n",
			app:                      main,
			"libs/till/Cargo.toml":   "[package]\nname = \"till\"\nversion = \"0.2.0\"\nedition = \"2021\"\n",
			"libs/till/src/lib.rs":   "pub mod coins;\n" + price,
			"libs/till/src/coins.rs": price,
			"till.rs":                price,
			"coin_till.rs":           price,
			"serde.rs":               price,
			"app/src/coins.rs":       price,
		}
		maps.Copy(w, more)
		return w
	}
	none := []string{}
	till := []string{"libs/till/src/lib.rs"}
	coins := []string{"libs/till/src/coins.rs"}
	passing := func(lib string) workspace {
		return project("use coin_till::price;\n"+run, workspace{"libs/till/src/lib.rs": lib})
	}
	return map[string]identityFixture{
		"cargo dependency":                {project("use coin_till::price;\n"+run, nil), app, till},
		"cargo workspace dependency":      {project("use shared_till::price;\n"+run, nil), app, till},
		"cargo module of a dependency":    {project("use coin_till::coins;\nfn run() -> i32 { coins::price() }\n", nil), app, coins},
		"cargo path in a call":            {project("fn run() -> i32 { coin_till::coins::price() }\n", nil), app, coins},
		"cargo registry dependency":       {project("use serde::price;\n"+run, nil), app, none},
		"cargo crate nothing asks for":    {project("use till::price;\n"+run, nil), app, none},
		"cargo own library":               {project("use app::price;\n"+run, workspace{"app/src/lib.rs": price}), app, []string{"app/src/lib.rs"}},
		"cargo use list":                  {project("use coin_till::{coins::{self, price}};\nfn run() -> i32 { price() + coins::price() }\n", nil), app, []string{coins[0], coins[0]}},
		"cargo pub use":                   {passing("mod coins;\npub use coins::price;\n"), app, coins},
		"cargo pub use of a glob":         {passing("mod coins;\npub use coins::*;\n"), app, coins},
		"cargo use that is not passed on": {passing("mod coins;\nuse coins::price;\n"), app, none},
		"cargo library at another path": {project("use coin_till::price;\n"+run, workspace{
			"libs/till/Cargo.toml": "[package]\nname = \"till\"\nedition = \"2021\"\n\n[lib]\npath = \"code/start.rs\"\n", "libs/till/code/start.rs": price,
		}), app, []string{"libs/till/code/start.rs"}},
		"cargo module beside a module": {project("mod counter;\nmod till;\n", workspace{
			"app/src/counter.rs": "mod coins;\nuse coins::price;\n" + run, "app/src/counter/coins.rs": price,
		}), "app/src/counter.rs", []string{"app/src/counter/coins.rs"}},
		"cargo 2015 edition": {project("mod counter;\nmod coins;\n", workspace{
			"app/Cargo.toml": "[package]\nname = \"app\"\nversion = \"0.1.0\"\n", "app/src/counter.rs": "use coins::price;\n" + run, "app/src/counter/coins.rs": price,
		}), "app/src/counter.rs", []string{"app/src/coins.rs"}},
		"cargo integration test": {project("", workspace{
			"app/src/lib.rs": price, "app/tests/prices.rs": "use app::price;\nfn run() -> i32 { price() + crate::own() }\npub fn own() -> i32 { 1 }\n",
		}), "app/tests/prices.rs", []string{"app/src/lib.rs", "app/tests/prices.rs"}},
		"cargo malformed": {project("use coin_till::price;\n"+run, workspace{"app/Cargo.toml": "[package\n"}), app, none},
		"scarb dependency": {workspace{
			"app/Scarb.toml":     "[package]\nname = \"app\"\nversion = \"0.1.0\"\nedition = \"2024_07\"\n\n[dependencies]\ntill = { path = \"../till\" }\n",
			"app/src/lib.cairo":  "use till::price;\nfn run() -> felt252 { price() }\n",
			"till/Scarb.toml":    "[package]\nname = \"till\"\nversion = \"0.1.0\"\n",
			"till/src/lib.cairo": "pub fn price() -> felt252 { 1 }\n",
			"till.cairo":         "pub fn price() -> felt252 { 2 }\n",
			"app/src/till.cairo": "pub fn price() -> felt252 { 3 }\n",
		}, "app/src/lib.cairo", []string{"till/src/lib.cairo"}},
	}
}
