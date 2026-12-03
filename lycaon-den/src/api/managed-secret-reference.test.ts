import { describe, expect, it } from "vitest";
import { previewDerivedSecretVariableName } from "./managed-secret-reference.ts";

describe("previewDerivedSecretVariableName", () => {
  it("matches backend deterministic derivation and collision suffixing", () => {
    expect(previewDerivedSecretVariableName("Grafana admin password")).toBe("GRAFANA_ADMIN_PASSWORD");
    expect(previewDerivedSecretVariableName("  api-key / prod!!  ")).toBe("API_KEY_PROD");
    expect(previewDerivedSecretVariableName("2fa token")).toBe("_2FA_TOKEN");
    expect(previewDerivedSecretVariableName("!!!---***")).toBe("SECRET");
    expect(previewDerivedSecretVariableName("日本語パスワード")).toBe("SECRET");
    expect(previewDerivedSecretVariableName("café key")).toBe("CAF_KEY");
    expect(previewDerivedSecretVariableName("a".repeat(80))).toBe("A".repeat(64));
    expect(previewDerivedSecretVariableName("9" + "a".repeat(70))).toBe("_9" + "A".repeat(62));
    expect(previewDerivedSecretVariableName("PATH")).toBe("PATH_2");
    expect(previewDerivedSecretVariableName("Grafana admin password", ["GRAFANA_ADMIN_PASSWORD"])).toBe(
      "GRAFANA_ADMIN_PASSWORD_2",
    );
  });
});
