import noComputationInJsxCallback from "./rules/no-computation-in-jsx-callback.js";
import noErrorTextBranching from "./rules/no-error-text-branching.js";
import noHttpErrorStatusBranching from "./rules/no-http-error-status-branching.js";
import noKeyedSettingsDraft from "./rules/no-keyed-settings-draft.js";
import noNativeSmoothScroll from "./rules/no-native-smooth-scroll.js";
import noNavigatorPlatformSniffing from "./rules/no-navigator-platform-sniffing.js";
import noShowAccessorPropLeak from "./rules/no-show-accessor-prop-leak.js";
import noRedeclaredVocabGroups from "./rules/no-redeclared-vocab-groups.js";
import noVocabLiteralComparisons from "./rules/no-vocab-literal-comparisons.js";
import requireExhaustiveVocabDefaults from "./rules/require-exhaustive-vocab-defaults.js";
import noUnscopedRealTimeInTests from "./rules/no-unscoped-real-time-in-tests.js";
import invariants from "./rules/invariants.js";

export default {
  rules: {
    "no-computation-in-jsx-callback": noComputationInJsxCallback,
    "no-error-text-branching": noErrorTextBranching,
    "no-http-error-status-branching": noHttpErrorStatusBranching,
    "no-keyed-settings-draft": noKeyedSettingsDraft,
    "no-native-smooth-scroll": noNativeSmoothScroll,
    "no-navigator-platform-sniffing": noNavigatorPlatformSniffing,
    "no-show-accessor-prop-leak": noShowAccessorPropLeak,
    "no-redeclared-vocab-groups": noRedeclaredVocabGroups,
    "no-vocab-literal-comparisons": noVocabLiteralComparisons,
    "require-exhaustive-vocab-defaults": requireExhaustiveVocabDefaults,
    "no-unscoped-real-time-in-tests": noUnscopedRealTimeInTests,
    invariants,
  },
};
