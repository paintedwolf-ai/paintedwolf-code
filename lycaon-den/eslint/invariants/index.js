import browserTests from "./browser-tests.js";
import hostAuthority from "./host-authority.js";
import nativeChrome from "./native-chrome.js";
import platformBoundaries from "./platform-boundaries.js";
import projectState from "./project-state.js";
import providerBoundary from "./provider-boundary.js";
import reactivity from "./reactivity.js";
import shellLayout from "./shell-layout.js";

/**
 * Source invariants: bans the compiler cannot express, each scoped to the files it
 * governs. An invariant names the globs it governs (`files`, less `ignores`), the
 * selectors (`syntax`) and modules (`imports`) it bans there, and a `seed`
 * that violates it. Test files are governed only when `tests` is true.
 */
export default [...hostAuthority, ...platformBoundaries, ...projectState, ...providerBoundary, ...shellLayout, ...nativeChrome, ...reactivity, ...browserTests];
