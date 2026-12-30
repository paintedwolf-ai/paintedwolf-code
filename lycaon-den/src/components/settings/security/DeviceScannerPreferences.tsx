import type { Accessor } from "solid-js";
import type {
  SecurityScannersSettingsResponse,
  UpdateSecurityScannersSettingsRequest,
} from "../../../api/types.ts";
import { SCANNERS_SETTINGS_COPY as C } from "../../../settings/extensions/scanners-settings-copy.ts";
import { settingAnchor, settingLabel } from "../../../settings/settings-registry.ts";
import { BrowseSegmented } from "../../browse/BrowseSegmented.tsx";
import { DenCheckbox } from "../../primitives/DenCheckbox.tsx";
import { SettingsGovernedGroup } from "../SettingsGovernedGroup.tsx";

export function renderDeviceScannerPreferences(
  cfg: Accessor<SecurityScannersSettingsResponse>,
  saving: Accessor<boolean>,
  persistProduct: (next: UpdateSecurityScannersSettingsRequest) => Promise<void>,
) {
  return (
    <>
      <div
        class="den-settings-pref-row"
        data-testid="scanners-main-row"
        {...settingAnchor("security-scanners")}
      >
        <div class="den-settings-pref-copy">
          <span class="den-settings-pref-label">{settingLabel("security-scanners")}</span>
          <p class="den-settings-hint">{C.mainHint}</p>
        </div>
        <DenCheckbox
          checked={cfg().enabled}
          disabled={saving()}
          data-testid="scanners-main"
          onChange={(e) => {
            const next = e.currentTarget.checked;
            e.currentTarget.checked = cfg().enabled;
            void persistProduct({
              enabled: next,
              landed_change_scope: cfg().landed_change_scope,
              source_verify: cfg().source_verify,
            });
          }}
        >
          <span class="sr-only">{settingLabel("security-scanners")}</span>
        </DenCheckbox>
      </div>
      <SettingsGovernedGroup
        label="Scanner options"
        active={cfg().enabled}
      >
        <div
          class="den-settings-pref-row"
          data-testid="scanners-landed-change-row"
          {...settingAnchor("scan-after-changes")}
        >
          <div class="den-settings-pref-copy">
            <span class="den-settings-pref-label">
              {settingLabel("scan-after-changes")}
            </span>
            <p class="den-settings-hint">{C.landedChangeHint}</p>
          </div>
          <BrowseSegmented
            class="den-settings-segmented"
            ariaLabel={settingLabel("scan-after-changes")}
            testId="scanners-landed-change-scope"
            value={cfg().landed_change_scope}
            disabled={saving()}
            onChange={(id) => {
              if (id === "path_scoped" || id === "full_root") {
                void persistProduct({
                  enabled: cfg().enabled,
                  landed_change_scope: id,
                  source_verify: cfg().source_verify,
                });
              }
            }}
            options={[
              { id: "path_scoped", label: C.landedChangePathScoped },
              { id: "full_root", label: C.landedChangeFullRoot },
            ]}
          />
        </div>
        <div
          class="den-settings-pref-row"
          data-testid="scanners-source-verify-row"
          {...settingAnchor("scan-source-reading")}
        >
          <div class="den-settings-pref-copy">
            <span class="den-settings-pref-label">
              {settingLabel("scan-source-reading")}
            </span>
            <p class="den-settings-hint">{C.sourceVerifyHint}</p>
          </div>
          <BrowseSegmented
            class="den-settings-segmented"
            ariaLabel={settingLabel("scan-source-reading")}
            testId="scanners-source-verify"
            value={cfg().source_verify}
            disabled={saving()}
            onChange={(id) => {
              if (id === "stat" || id === "content") {
                void persistProduct({
                  enabled: cfg().enabled,
                  landed_change_scope: cfg().landed_change_scope,
                  source_verify: id,
                });
              }
            }}
            options={[
              { id: "stat", label: C.sourceVerifyStat },
              { id: "content", label: C.sourceVerifyContent },
            ]}
          />
        </div>
      </SettingsGovernedGroup>
    </>
  );
}
