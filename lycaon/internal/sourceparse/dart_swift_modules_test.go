package sourceparse

import "maps"

// dartLayouts are projects in which pubspec.yaml decides what a package:
// import names.
func dartLayouts() map[string]identityFixture {
	const caller = "app/lib/main.dart"
	const price = "int price() => 1;\n"
	project := func(uri string, more workspace) workspace {
		w := workspace{
			"app/pubspec.yaml":           "name: shop\ndependencies:\n  till:\n    path: ../till\n  drawer: ^1.0.0\n",
			caller:                       "import '" + uri + "' show price;\nint run() => price();\n",
			"app/lib/prices.dart":        price,
			"till/pubspec.yaml":          "name: till\n",
			"till/lib/till.dart":         "export 'src/prices.dart';\n",
			"till/lib/src/prices.dart":   price,
			"drawer/pubspec.yaml":        "name: drawer\n",
			"drawer/lib/drawer.dart":     price,
			"app/lib/drawer/drawer.dart": price,
		}
		maps.Copy(w, more)
		return w
	}
	till := []string{"till/lib/src/prices.dart"}
	none := []string{}
	return map[string]identityFixture{
		"dart own package":            {project("package:shop/prices.dart", nil), caller, []string{"app/lib/prices.dart"}},
		"dart dependency by path":     {project("package:till/till.dart", nil), caller, till},
		"dart export of a name":       {project("package:till/till.dart", workspace{"till/lib/till.dart": "export 'src/prices.dart' show price;\n"}), caller, till},
		"dart export of another name": {project("package:till/till.dart", workspace{"till/lib/till.dart": "export 'src/prices.dart' show other;\n"}), caller, none},
		"dart hosted dependency":      {project("package:drawer/drawer.dart", nil), caller, none},
		"dart workspace": {project("package:drawer/drawer.dart", workspace{"pubspec.yaml": "name: root\nworkspace:\n  - app\n  - drawer\n"}),
			caller, []string{"drawer/lib/drawer.dart"}},
		"dart package nothing asks for": {project("package:other/prices.dart", nil), caller, none},
		"dart malformed":                {project("package:till/till.dart", workspace{"app/pubspec.yaml": "name: [\n"}), caller, none},
		"dart relative file":            {project("prices.dart", nil), caller, []string{"app/lib/prices.dart"}},
		"dart absolute path":            {project("/prices.dart", nil), caller, none},
		"dart path without extension":   {project("prices", nil), caller, none},
	}
}

// swiftLayouts are packages whose files lie below the directories that Swift
// Package Manager takes targets from.
func swiftLayouts() map[string]identityFixture {
	const caller = "Sources/Shop/main.swift"
	const price = "public func price() -> Int { 1 }\n"
	project := func(more workspace) workspace {
		w := workspace{
			caller:                             "import func Till.price\nfunc run() -> Int { price() }\n",
			"Sources/Till/Coins/Prices.swift":  price,
			"Sources/Drawer/Till/Prices.swift": price,
		}
		maps.Copy(w, more)
		return w
	}
	return map[string]identityFixture{
		"swift target":            {project(workspace{"Package.swift": "import PackageDescription\n"}), caller, []string{"Sources/Till/Coins/Prices.swift"}},
		"swift without a package": {project(nil), caller, []string{}},
	}
}
