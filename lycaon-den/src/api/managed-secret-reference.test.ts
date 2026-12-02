import { describe, expect, it } from "vitest";
import { deriveSecretVariableName } from "./managed-secret-reference.ts";

describe("deriveSecretVariableName", () => {
  it("matches backend secretmatch.DeriveSecretVariableName rules", () => {
    expect(deriveSecretVariableName("Grafana admin password")).toBe("GRAFANA_ADMIN_PASSWORD");
    expect(deriveSecretVariableName("  api-key / prod!!  ")).toBe("API_KEY_PROD");
    expect(deriveSecretVariableName("2fa token")).toBe("_2FA_TOKEN");
    expect(deriveSecretVariableName("!!!---***")).toBe("SECRET");
    expect(deriveSecretVariableName("日本語パスワード")).toBe("SECRET");
    expect(deriveSecretVariableName("café key")).toBe("CAF_KEY");
    expect(deriveSecretVariableName("a".repeat(80))).toBe("A".repeat(64));
    expect(deriveSecretVariableName("9" + "a".repeat(70))).toBe("_9" + "A".repeat(62));
  });
});
