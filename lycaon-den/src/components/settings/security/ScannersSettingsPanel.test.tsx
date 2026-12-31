import { createSignal, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { LycaonApiError } from "../../../api/http.ts";
import { ScannersSettingsPanel } from "./ScannersSettingsPanel.tsx";
import { PROJECT_SETTINGS_OVERLAY_COPY } from "../../../settings/security/project-settings-overlay-copy.ts";
import { SCANNERS_SETTINGS_COPY } from "../../../settings/extensions/scanners-settings-copy.ts";
import { SCANNER_SLOTS } from "../../../settings/extensions/scanners-catalog-model.ts";
import { SECURITY_SCANNERS_SECTION_LABEL } from "../../../settings/settings-nav-model.ts";

const product = {
  enabled: true,
  merged_from: ["bundled"],
  landed_change_scope: "path_scoped" as const,
  source_verify: "stat" as const,
};

const catalog = {
  scanners: [
    {
      id: "lycaon-sast",
      driver: "bundled",
      categories: ["sast", "security"],
      enabled: true,
      check_ok: true,
      catalog_source: "host" as const,
      rejected: false,
      label: "OpenGrep — bundled rules",
      description: "The OpenGrep engine, shipped as a bundled binary.",
      runtime: { soft_limit_ms: 900000, hard_limit_ms: 7200000, cpu_units: 2, parallelism: 2 },
    },
    {
      id: "lycaon-sca",
      driver: "library",
      categories: ["sca", "security"],
      enabled: true,
      check_ok: true,
      catalog_source: "host" as const,
      rejected: false,
      label: "OSV-Scalibr",
      description: "Google's OSV-Scalibr, linked in as a library.",
    },
    {
      id: "trivy_sca",
      driver: "external",
      categories: ["sca", "security"],
      enabled: false,
      check_ok: false,
      catalog_source: "user" as const,
      rejected: false,
      label: "Trivy — dependencies",
      command_summary: "trivy fs --format sarif {{project_dir}}",
    },
    {
      id: "gitleaks",
      driver: "external",
      categories: ["secret", "security"],
      enabled: false,
      check_ok: false,
      catalog_source: "user" as const,
      rejected: false,
      label: "Gitleaks",
      issues: ["binary_missing"],
      requires_binary: "gitleaks",
    },
  ],
  rejected: [],
  user_scanners_path: "/tmp/scanners.yaml",
};

const knownCatalog = {
  scanners: [
    {
      id: "trivy_sca",
      label: "Trivy — dependencies",
      binary: "trivy",
      categories: ["sca"],
      install: "brew install trivy",
      docs_url: "https://trivy.dev/docs/",
      added: true,
      binary_found: false,
    },
    {
      id: "gitleaks",
      label: "Gitleaks",
      binary: "gitleaks",
      categories: ["secret"],
      install: "brew install gitleaks",
      docs_url: "https://github.com/gitleaks/gitleaks",
      added: true,
      binary_found: false,
    },
    {
      id: "semgrep_sast",
      label: "Semgrep — code",
      binary: "semgrep",
      categories: ["sast"],
      hint: "Reads your rules from .semgrep/.",
      install: "brew install semgrep",
      docs_url: "https://semgrep.dev/docs/cli-reference",
      added: false,
      binary_found: true,
    },
  ],
};

function mockClient(overrides: Record<string, unknown> = {}) {
  return {
    getSecurityScannersSettings: vi.fn().mockResolvedValue(product),
    updateSecurityScannersSettings: vi.fn().mockImplementation(async (body) => body),
    listScanners: vi.fn().mockResolvedValue(catalog),
    listProjectScanners: vi.fn().mockResolvedValue(catalog),
    listScannerCatalog: vi.fn().mockResolvedValue(knownCatalog),
    checkScanners: vi.fn().mockResolvedValue({
      rows: [
        { scanner_id: "trivy_sca", ok: false, binary_found: false, detail: "trivy is not on PATH" },
      ],
    }),
    createScanner: vi.fn().mockResolvedValue(catalog.scanners[1]),
    deleteScanner: vi.fn().mockResolvedValue(undefined),
    replaceScannerSlot: vi.fn().mockResolvedValue(catalog),
    updateProjectScanner: vi.fn().mockResolvedValue(catalog.scanners[0]),
    deleteProjectScanners: vi.fn().mockResolvedValue(undefined),
    ...overrides,
  };
}

function chooseValue(group: HTMLElement, value: string): void {
  const option = [...group.querySelectorAll("[data-value]")].find(
    (candidate) => candidate.getAttribute("data-value") === value,
  );
  if (!option) throw new Error(`Missing option: ${value}`);
  fireEvent.click(option);
}

describe("ScannersSettingsPanel", () => {
  it("shows one permanent row per job with the tool doing it", async () => {
    const client = mockClient();
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel client={client as never} />
    ));

    await waitFor(() =>
      expect(getByTestId("scanners-selected-sast")).toBeTruthy(),
    );
    expect(getByTestId("scanners-threat-banner").textContent).toContain(
      SCANNERS_SETTINGS_COPY.threatBanner.slice(0, 20),
    );
    expect(getByTestId("scanners-main")).toBeTruthy();

    // Every job remains visible, named and explained rather than shown by its id.
    for (const slot of SCANNER_SLOTS) {
      const row = getByTestId(`scanners-slot-${slot}`);
      const label = row.querySelector(".den-settings-pref-label")?.textContent?.trim() ?? "";
      expect(label).not.toBe("");
      expect(label).not.toBe(slot);
      expect(row.querySelector(".den-settings-hint")?.textContent?.trim()).toBeTruthy();
      expect(getByTestId(`scanners-change-${slot}`)).toBeTruthy();
    }

    // Rows show display labels.
    expect(getByTestId("scanners-selected-sast").textContent).toBe(
      "OpenGrep — bundled rules",
    );
    expect(getByTestId("scanners-runtime-lycaon-sast").textContent).toContain("120m max");
    expect(getByTestId("scanners-selected-sca").textContent).toBe(
      "OSV-Scalibr",
    );
    expect(getByTestId("scanners-path-hint").textContent).toContain(
      "/tmp/scanners.yaml",
    );
  });

  it("persists the landed change scope", async () => {
    const client = mockClient();
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel client={client as never} />
    ));

    await waitFor(() =>
      expect(getByTestId("scanners-landed-change-scope")).toBeTruthy(),
    );
    expect(getByTestId("scanners-landed-change-row").textContent).toContain(
      SCANNERS_SETTINGS_COPY.landedChangeLabel,
    );
    expect(getByTestId("scanners-landed-change-row").textContent).toContain(
      SCANNERS_SETTINGS_COPY.landedChangeHint.slice(0, 24),
    );
    const select = getByTestId("scanners-landed-change-scope");
    expect(select.textContent).toContain(SCANNERS_SETTINGS_COPY.landedChangePathScoped);
    chooseValue(select, "full_root");
    await waitFor(() => {
      expect(client.updateSecurityScannersSettings).toHaveBeenCalledWith(
        expect.objectContaining({ landed_change_scope: "full_root" }),
      );
    });
  });

  it("offers the source verify escape hatch and keeps the other settings", async () => {
    const client = mockClient({});
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel client={client as never} />
    ));

    await waitFor(() => expect(getByTestId("scanners-source-verify")).toBeTruthy());
    expect(getByTestId("scanners-source-verify-row").textContent).toContain(
      SCANNERS_SETTINGS_COPY.sourceVerifyLabel,
    );
    const select = getByTestId("scanners-source-verify");
    expect(select.textContent).toContain(SCANNERS_SETTINGS_COPY.sourceVerifyStat);
    chooseValue(select, "content");
    await waitFor(() => {
      expect(client.updateSecurityScannersSettings).toHaveBeenCalledWith(
        expect.objectContaining({
          source_verify: "content",
          landed_change_scope: "path_scoped",
          enabled: true,
        }),
      );
    });
  });

  it("locks the scanner options while Security scanners main is off", async () => {
    const client = mockClient({
      getSecurityScannersSettings: vi.fn().mockResolvedValue({
        ...product,
        enabled: false,
      }),
    });
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel client={client as never} />
    ));
    await waitFor(() => expect(getByTestId("scanners-main")).toBeTruthy());
    const group = getByTestId("scanners-landed-change-scope").closest("fieldset");
    expect(group?.disabled).toBe(true);
    expect(group?.contains(getByTestId("scanners-source-verify"))).toBe(true);
  });

  it("never renders a raw scanner id as the tool name", async () => {
    const client = mockClient();
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel client={client as never} />
    ));

    await waitFor(() =>
      expect(getByTestId("scanners-selected-sast")).toBeTruthy(),
    );
    for (const slot of ["sast", "sca"]) {
      expect(getByTestId(`scanners-selected-${slot}`).textContent).not.toMatch(
        /lycaon/i,
      );
    }
  });

  it("adds an external scanner then enables it, scoped to one slot", async () => {
    const client = mockClient();
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel client={client as never} />
    ));

    await waitFor(() => expect(getByTestId("scanners-change-sast")).toBeTruthy());
    fireEvent.click(getByTestId("scanners-change-sast"));

    await waitFor(() =>
      expect(screen.getByTestId("scanners-add-dialog")).toBeTruthy(),
    );
    expect(screen.queryByTestId("scanners-add-option-trivy_sca")).toBeNull();
    expect(
      (screen.getByTestId("scanners-add-option-lycaon-sast") as HTMLButtonElement)
        .disabled,
    ).toBe(true);

    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));
    await waitFor(() => {
      // Add missing tools before selecting them.
      expect(client.createScanner).toHaveBeenCalledWith({ source: "catalog", catalog_id: "semgrep_sast" });
      expect(client.replaceScannerSlot).toHaveBeenCalledWith(
        "sast",
        "semgrep_sast",
      );
    });
  });

  it("names the engine behind every option, ours included", async () => {
    const client = mockClient();
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel client={client as never} />
    ));

    await waitFor(() => expect(getByTestId("scanners-change-sast")).toBeTruthy());
    fireEvent.click(getByTestId("scanners-change-sast"));

    await waitFor(() =>
      expect(screen.getByTestId("scanners-add-option-lycaon-sast")).toBeTruthy(),
    );
    expect(screen.getByTestId("scanners-detail-lycaon-sast").textContent).toContain(
      "OpenGrep engine",
    );
    expect(screen.getByTestId("scanners-detail-semgrep_sast").textContent).toContain(
      ".semgrep/",
    );
  });

  it("swaps an already-added tool without adding it twice, and shows the saved choice", async () => {
    const swapped = {
      ...catalog,
      scanners: catalog.scanners.map((s) =>
        s.id === "trivy_sca" ? { ...s, enabled: true } : s.id === "lycaon-sca" ? { ...s, enabled: false } : s),
    };
    const client = mockClient({
      listScanners: vi.fn().mockResolvedValueOnce(catalog).mockResolvedValue(swapped),
      replaceScannerSlot: vi.fn().mockResolvedValue(swapped),
    });
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel client={client as never} />
    ));

    await waitFor(() => expect(getByTestId("scanners-change-sca")).toBeTruthy());
    fireEvent.click(getByTestId("scanners-change-sca"));
    await waitFor(() =>
      expect(screen.getByTestId("scanners-add-option-trivy_sca")).toBeTruthy(),
    );

    fireEvent.click(screen.getByTestId("scanners-add-option-trivy_sca"));
    await waitFor(() => {
      expect(client.replaceScannerSlot).toHaveBeenCalledWith("sca", "trivy_sca");
    });
    expect(client.createScanner).not.toHaveBeenCalled();
    await waitFor(() => expect(getByTestId("scanners-selected-sca").textContent).toBe("Trivy — dependencies"));
  });

  it("cannot choose a tool that is not installed, and shows how to get it", async () => {
    const client = mockClient();
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel client={client as never} />
    ));

    await waitFor(() => expect(getByTestId("scanners-change-secret")).toBeTruthy());
    fireEvent.click(getByTestId("scanners-change-secret"));

    await waitFor(() =>
      expect(screen.getByTestId("scanners-add-option-gitleaks")).toBeTruthy(),
    );
    expect(
      (screen.getByTestId("scanners-add-option-gitleaks") as HTMLButtonElement)
        .disabled,
    ).toBe(true);
    expect(screen.getByTestId("scanners-install-gitleaks").textContent).toContain(
      "brew install gitleaks",
    );
  });

  it("checks installs and reports why a scanner does not work", async () => {
    // Slot an external tool for the install check.
    const swapped = {
      ...catalog,
      scanners: catalog.scanners.map((s) =>
        s.id === "trivy_sca"
          ? { ...s, enabled: true }
          : s.id === "lycaon-sca"
            ? { ...s, enabled: false }
            : s,
      ),
    };
    const client = mockClient({
      listScanners: vi.fn().mockResolvedValue(swapped),
    });
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel client={client as never} />
    ));

    await waitFor(() => {
      expect(
        (getByTestId("scanners-check-installs") as HTMLButtonElement).disabled,
      ).toBe(false);
    });
    fireEvent.click(getByTestId("scanners-check-installs"));

    await waitFor(() => {
      expect(client.checkScanners).toHaveBeenCalled();
    });
    await waitFor(() => {
      const chip = getByTestId("scanners-install-status-trivy_sca");
      expect(chip.textContent).toBe(SCANNERS_SETTINGS_COPY.installFailed);
      expect(chip.getAttribute("data-tip")).toContain("trivy is not on PATH");
    });
  });

  it("allows a custom scanner for tools not in the catalog", async () => {
    const client = mockClient();
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel client={client as never} />
    ));

    await waitFor(() => expect(getByTestId("scanners-change-sast")).toBeTruthy());
    fireEvent.click(getByTestId("scanners-change-sast"));
    await waitFor(() =>
      expect(screen.getByTestId("scanners-add-custom")).toBeTruthy(),
    );
    fireEvent.click(screen.getByTestId("scanners-add-custom"));

    await waitFor(() =>
      expect(screen.getByTestId("scanners-custom-dialog")).toBeTruthy(),
    );
    fireEvent.input(screen.getByTestId("scanners-custom-id"), {
      target: { value: "my-ext" },
    });
    fireEvent.input(screen.getByTestId("scanners-custom-command"), {
      target: { value: "acme-scan --sarif {{scan_target}}" },
    });
    flush();
    fireEvent.click(screen.getByTestId("scanners-custom-submit"));

    await waitFor(() => {
      expect(client.createScanner).toHaveBeenCalledWith(
        expect.objectContaining({
          id: "my-ext",
          command: ["acme-scan", "--sarif", "{{scan_target}}"],
          output_parser: "sarif",
          // New tools inherit the open job.
          categories: ["sast"],
          runtime: { soft_limit_ms: 900000, hard_limit_ms: 0, cpu_units: 1, parallelism: 1 },
        }),
      );
    });
  });

  it("rejects custom commands missing {{scan_target}} including {{project_dir}}-only", async () => {
    const client = mockClient();
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel client={client as never} />
    ));

    await waitFor(() => expect(getByTestId("scanners-change-sast")).toBeTruthy());
    fireEvent.click(getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-add-custom")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-add-custom"));
    await waitFor(() => expect(screen.getByTestId("scanners-custom-dialog")).toBeTruthy());
    fireEvent.input(screen.getByTestId("scanners-custom-id"), { target: { value: "my-ext" } });

    for (const badCmd of ["acme-scan --sarif", "acme-scan --sarif {{project_dir}}"]) {
      fireEvent.input(screen.getByTestId("scanners-custom-command"), {
        target: { value: badCmd },
      });
      flush();
      fireEvent.click(screen.getByTestId("scanners-custom-submit"));
      await waitFor(() => expect(screen.getByTestId("scanners-custom-error")).toBeTruthy());
    }
    expect(client.createScanner).not.toHaveBeenCalled();
  });

  it("rejects an invalid custom runtime before calling the host and resets runtime on reopen", async () => {
    const client = mockClient();
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel client={client as never} />
    ));

    await waitFor(() => expect(getByTestId("scanners-change-sast")).toBeTruthy());
    fireEvent.click(getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-add-custom")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-add-custom"));
    await waitFor(() => expect(screen.getByTestId("scanners-custom-dialog")).toBeTruthy());
    fireEvent.input(screen.getByTestId("scanners-custom-id"), { target: { value: "my-ext" } });
    flush();
    fireEvent.input(screen.getByTestId("scanners-custom-command"), {
      target: { value: "acme-scan {{scan_target}}" },
    });
    flush();
    fireEvent.input(screen.getByTestId("scanners-custom-hard-limit"), { target: { value: "10" } });
    flush();
    fireEvent.click(screen.getByTestId("scanners-custom-submit"));

    expect(client.createScanner).not.toHaveBeenCalled();
    await waitFor(() => expect(screen.getByTestId("scanners-custom-error")).toBeTruthy());

    // Reopening the custom dialog resets draft runtime back to defaults.
    fireEvent.click(screen.getByTestId("scanners-custom-cancel"));
    fireEvent.click(screen.getByTestId("scanners-add-custom"));
    await waitFor(() => expect(screen.getByTestId("scanners-custom-dialog")).toBeTruthy());
    expect((screen.getByTestId("scanners-custom-hard-limit") as HTMLInputElement).value).toBe("0");
    expect(screen.queryByTestId("scanners-custom-error")).toBeNull();
  });

  it("follows Settings by default on the project surface", async () => {
    const client = mockClient();
    const counterpartLabel = PROJECT_SETTINGS_OVERLAY_COPY.openInSettings(
      SECURITY_SCANNERS_SECTION_LABEL,
    );
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel
        client={client as never}
        projectId="p1"
        alwaysProjectScope
        counterpartLabel={counterpartLabel}
        onOpenCounterpart={() => {}}
      />
    ));

    await waitFor(() =>
      expect(getByTestId("project-override-summary").textContent).toContain(
        "OpenGrep — bundled rules",
      ),
    );
    expect(
      getByTestId("project-settings-override").getAttribute("data-enabled"),
    ).toBe("false");
    expect(getByTestId("settings-scope-counterpart").textContent).toContain(
      counterpartLabel,
    );
    expect(() => getByTestId("scanners-main")).toThrow();
    expect(() => getByTestId("scanners-list")).toThrow();
  });

  it("reveals the jobs list once the project overrides Settings", async () => {
    const overridden = {
      ...catalog,
      scanners: catalog.scanners.map((s) => ({
        ...s,
        catalog_source: "project" as const,
      })),
    };
    const client = mockClient({
      listProjectScanners: vi.fn().mockResolvedValue(overridden),
    });
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel
        client={client as never}
        projectId="p1"
        alwaysProjectScope
      />
    ));

    await waitFor(() => expect(getByTestId("scanners-list")).toBeTruthy());
    expect(getByTestId("scanners-selected-sast")).toBeTruthy();
  });

  it("seeds the project overlay with every engine when the override is turned on", async () => {
    const seeded = new Map<string, boolean>();
    const client = mockClient({
      listProjectScanners: vi.fn(async () => ({
        ...catalog,
        scanners: catalog.scanners.map((s) =>
          seeded.has(s.id) ? { ...s, enabled: seeded.get(s.id)!, catalog_source: "project" as const } : s),
      })),
      updateProjectScanner: vi.fn(async (_projectId: string, id: string, patch: { enabled: boolean }) => {
        seeded.set(id, patch.enabled);
      }),
    });
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel
        client={client as never}
        projectId="p1"
        alwaysProjectScope
      />
    ));

    await waitFor(() =>
      expect(
        (getByTestId("project-override-toggle") as HTMLInputElement).disabled,
      ).toBe(false),
    );
    fireEvent.click(getByTestId("project-override-toggle"));

    await waitFor(() =>
      expect(
        getByTestId("project-settings-override").getAttribute("data-enabled"),
      ).toBe("true"),
    );
    // Seed the override from resolved project settings.
    expect(client.updateProjectScanner.mock.calls).toEqual([
      ["p1", "lycaon-sast", { enabled: true }],
      ["p1", "lycaon-sca", { enabled: true }],
      ["p1", "trivy_sca", { enabled: false }],
      ["p1", "gitleaks", { enabled: false }],
    ]);
    expect(getByTestId("scanners-selected-sca").textContent).toBe("OSV-Scalibr");
  });

  it("removes project overrides via one host operation when turned off and restores device settings", async () => {
    const overridden = {
      ...catalog,
      scanners: catalog.scanners.map((s) => ({
        ...s,
        enabled: false,
        catalog_source: "project" as const,
      })),
    };
    let cleared = false;
    const client = mockClient({
      listProjectScanners: vi.fn(async () => (cleared ? catalog : overridden)),
      deleteProjectScanners: vi.fn(async () => {
        cleared = true;
      }),
    });
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel
        client={client as never}
        projectId="p1"
        alwaysProjectScope
      />
    ));

    await waitFor(() =>
      expect(
        getByTestId("project-settings-override").getAttribute("data-enabled"),
      ).toBe("true"),
    );
    await waitFor(() =>
      expect(
        (getByTestId("project-override-toggle") as HTMLInputElement).disabled,
      ).toBe(false),
    );
    fireEvent.click(getByTestId("project-override-toggle"));

    await waitFor(() => {
      expect(client.deleteProjectScanners).toHaveBeenCalledTimes(1);
      expect(client.deleteProjectScanners).toHaveBeenCalledWith("p1");
    });
    expect(client.updateProjectScanner).not.toHaveBeenCalled();
    await waitFor(() =>
      expect(
        getByTestId("project-settings-override").getAttribute("data-enabled"),
      ).toBe("false"),
    );
    expect(getByTestId("project-override-summary").textContent).toContain(
      "OpenGrep — bundled rules",
    );
  });

  it("reconciles project scanner state when Follow device reset fails", async () => {
    const overridden = {
      ...catalog,
      scanners: catalog.scanners.map((s) => ({
        ...s,
        catalog_source: "project" as const,
      })),
    };
    const listProjectScanners = vi.fn().mockResolvedValue(overridden);
    const deleteProjectScanners = vi.fn().mockRejectedValueOnce(new Error("reset failed"));
    const client = mockClient({
      listProjectScanners,
      deleteProjectScanners,
    });
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel
        client={client as never}
        projectId="p1"
        alwaysProjectScope
      />
    ));

    await waitFor(() =>
      expect(
        getByTestId("project-settings-override").getAttribute("data-enabled"),
      ).toBe("true"),
    );
    const loadsBefore = listProjectScanners.mock.calls.length;
    fireEvent.click(getByTestId("project-override-toggle"));

    await waitFor(() => expect(deleteProjectScanners).toHaveBeenCalledWith("p1"));
    await waitFor(() =>
      expect(listProjectScanners.mock.calls.length).toBeGreaterThan(loadsBefore),
    );
    expect(
      getByTestId("project-settings-override").getAttribute("data-enabled"),
    ).toBe("true");
  });

  it("only selects after creation succeeds and retries slot update without duplicate create even across failed reload", async () => {
    // Device scope: failed create never calls replaceScannerSlot.
    const failCreateClient = mockClient({
      createScanner: vi.fn().mockRejectedValueOnce(new Error("create failed")),
    });
    const firstView = render(() => <ScannersSettingsPanel client={failCreateClient as never} />);
    await waitFor(() => expect(firstView.getByTestId("scanners-change-sast")).toBeTruthy());
    fireEvent.click(firstView.getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-add-option-semgrep_sast")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-save-error")).toBeTruthy());
    expect(failCreateClient.replaceScannerSlot).not.toHaveBeenCalled();
    firstView.unmount();

    // Device scope: create succeeds, slot update fails, reload fails -> first error stays visible, retry skips create.
    let listCalls = 0;
    const deviceClient = mockClient({
      listScanners: vi.fn(async () => {
        listCalls += 1;
        if (listCalls === 2) throw new Error("refresh failed");
        return catalog;
      }),
      createScanner: vi.fn().mockResolvedValue({}),
      replaceScannerSlot: vi
        .fn()
        .mockRejectedValueOnce(new LycaonApiError("slot update failed", 500, "internal_error"))
        .mockResolvedValueOnce({}),
    });
    const deviceView = render(() => <ScannersSettingsPanel client={deviceClient as never} />);
    await waitFor(() => expect(deviceView.getByTestId("scanners-change-sast")).toBeTruthy());
    fireEvent.click(deviceView.getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-add-option-semgrep_sast")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));

    await waitFor(() =>
      expect(screen.getByTestId("scanners-save-error").textContent).toContain("slot update failed"),
    );
    expect(deviceClient.createScanner).toHaveBeenCalledTimes(1);
    expect(deviceClient.replaceScannerSlot).toHaveBeenCalledTimes(1);

    // Immediate retry completes slot update without calling createScanner a second time.
    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));
    await waitFor(() => expect(deviceClient.replaceScannerSlot).toHaveBeenCalledTimes(2));
    expect(deviceClient.createScanner).toHaveBeenCalledTimes(1);
    deviceView.unmount();

    // Project scope: same safe retry without duplicate create across delayed/failed refresh.
    const overridden = {
      ...catalog,
      scanners: catalog.scanners.map((s) => ({ ...s, catalog_source: "project" as const })),
    };
    let projListCalls = 0;
    const projectClient = mockClient({
      listProjectScanners: vi.fn(async () => {
        projListCalls += 1;
        if (projListCalls === 2) throw new Error("project refresh failed");
        return overridden;
      }),
      createScanner: vi.fn().mockResolvedValue({}),
      updateProjectScanner: vi
        .fn()
        .mockRejectedValueOnce(new LycaonApiError("project slot failed", 500, "internal_error"))
        .mockResolvedValueOnce({}),
    });
    const projView = render(() => (
      <ScannersSettingsPanel client={projectClient as never} projectId="p1" alwaysProjectScope />
    ));
    await waitFor(() => expect(projView.getByTestId("scanners-change-sast")).toBeTruthy());
    fireEvent.click(projView.getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-add-option-semgrep_sast")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));

    await waitFor(() =>
      expect(screen.getByTestId("scanners-save-error").textContent).toContain("project slot failed"),
    );
    expect(projectClient.createScanner).toHaveBeenCalledTimes(1);
    expect(projectClient.updateProjectScanner).toHaveBeenCalledTimes(1);

    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));
    await waitFor(() => expect(projectClient.updateProjectScanner).toHaveBeenCalledTimes(2));
    expect(projectClient.createScanner).toHaveBeenCalledTimes(1);
    projView.unmount();
  });

  it("guards A->B, A->B->A, and disposal while awaiting creation so old work never writes to or clears new scope", async () => {
    const overridden = {
      ...catalog,
      scanners: catalog.scanners.map((s) => ({ ...s, catalog_source: "project" as const })),
    };
    let resolveCreateA!: () => void;
    let rejectCustomA!: (err: Error) => void;
    let createCall = 0;
    const client = mockClient({
      listProjectScanners: vi.fn().mockResolvedValue(overridden),
      createScanner: vi.fn(() => {
        createCall += 1;
        if (createCall === 1) {
          return new Promise<void>((res) => {
            resolveCreateA = res;
          });
        }
        return new Promise<void>((_, rej) => {
          rejectCustomA = rej;
        });
      }),
    });

    const [projectId, setProjectId] = createSignal("proj-A");
    const view = render(() => (
      <ScannersSettingsPanel
        client={client as never}
        projectId={projectId()}
        alwaysProjectScope
      />
    ));

    // Start catalog creation on proj-A, then switch A -> B before create resolves.
    await waitFor(() => expect(view.getByTestId("scanners-change-sast")).toBeTruthy());
    fireEvent.click(view.getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-add-option-semgrep_sast")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));
    await waitFor(() => expect(client.createScanner).toHaveBeenCalledTimes(1));

    setProjectId("proj-B");
    flush();
    await waitFor(() => expect(screen.queryByTestId("scanners-add-dialog")).toBeNull());

    resolveCreateA();
    await Promise.resolve();
    await Promise.resolve();
    expect(client.updateProjectScanner).not.toHaveBeenCalled();

    // Start custom creation on proj-B, then switch B -> A -> B with a fresh draft open on proj-B.
    await waitFor(() => expect(view.getByTestId("scanners-change-sast")).toBeTruthy());
    fireEvent.click(view.getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-add-custom")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-add-custom"));
    await waitFor(() => expect(screen.getByTestId("scanners-custom-dialog")).toBeTruthy());
    fireEvent.input(screen.getByTestId("scanners-custom-id"), { target: { value: "ext-b1" } });
    fireEvent.input(screen.getByTestId("scanners-custom-command"), {
      target: { value: "acme-scan {{scan_target}}" },
    });
    flush();
    fireEvent.click(screen.getByTestId("scanners-custom-submit"));
    await waitFor(() => expect(client.createScanner).toHaveBeenCalledTimes(2));

    setProjectId("proj-A");
    flush();
    setProjectId("proj-B");
    flush();

    // Open a new custom draft in the returned proj-B scope.
    await waitFor(() => expect(view.getByTestId("scanners-change-sast")).toBeTruthy());
    fireEvent.click(view.getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-add-custom")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-add-custom"));
    await waitFor(() => expect(screen.getByTestId("scanners-custom-dialog")).toBeTruthy());
    fireEvent.input(screen.getByTestId("scanners-custom-id"), { target: { value: "fresh-b2" } });
    flush();

    // Old proj-B rejection must not clobber the new scope's dialog, draft, or error.
    rejectCustomA(new Error("stale custom failure"));
    await Promise.resolve();
    await Promise.resolve();
    expect(screen.getByTestId("scanners-custom-dialog")).toBeTruthy();
    expect((screen.getByTestId("scanners-custom-id") as HTMLInputElement).value).toBe("fresh-b2");
    expect(screen.queryByTestId("scanners-custom-error")).toBeNull();

    // Disposal guard: unmounting while an operation is pending never triggers post-dispose writes.
    view.unmount();
  });

  it("recreates a deleted catalog scanner on the same mounted panel after reload shows catalog-only", async () => {
    let semgrepInstalled = false;
    let semgrepEnabled = false;
    const callOrder: string[] = [];
    const semgrepEntry = {
      id: "semgrep_sast",
      driver: "exec",
      categories: ["sast"],
      enabled: true,
      check_ok: true,
      check_detail: "/usr/local/bin/semgrep",
      label: "Semgrep",
      catalog_source: "user",
    };
    const client = mockClient({
      listScanners: vi.fn(async () => ({
        scanners: [
          { ...catalog.scanners[0], enabled: !semgrepEnabled },
          ...catalog.scanners.slice(1),
          ...(semgrepInstalled ? [{ ...semgrepEntry, enabled: semgrepEnabled }] : []),
        ],
        user_scanners_path: catalog.user_scanners_path,
      })),
      createScanner: vi.fn(async () => {
        callOrder.push("create");
        semgrepInstalled = true;
      }),
      replaceScannerSlot: vi.fn(async (_slot: string, id: string) => {
        callOrder.push(`replace:${id}`);
        semgrepEnabled = id === "semgrep_sast";
      }),
      deleteScanner: vi.fn(async (id: string) => {
        callOrder.push(`delete:${id}`);
        if (id === "semgrep_sast") {
          semgrepInstalled = false;
          semgrepEnabled = false;
        }
      }),
    });

    const { getByTestId } = render(() => <ScannersSettingsPanel client={client as never} />);
    await waitFor(() => expect(getByTestId("scanners-change-sast")).toBeTruthy());

    // Create + select semgrep_sast.
    fireEvent.click(getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-add-option-semgrep_sast")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));
    await waitFor(() => {
      expect(screen.queryByTestId("scanners-add-dialog")).toBeNull();
      expect((getByTestId("scanners-change-sast") as HTMLButtonElement).disabled).toBe(false);
    });

    // Switch back to built-in so semgrep_sast can be deleted from the picker.
    fireEvent.click(getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-add-option-lycaon-sast")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-add-option-lycaon-sast"));
    await waitFor(() => {
      expect(screen.queryByTestId("scanners-add-dialog")).toBeNull();
      expect((getByTestId("scanners-change-sast") as HTMLButtonElement).disabled).toBe(false);
    });

    // Delete semgrep_sast and wait for reload showing catalog-only (delete button disappears).
    fireEvent.click(getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-delete-semgrep_sast")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-delete-semgrep_sast"));
    await waitFor(() => {
      expect(screen.queryByTestId("scanners-delete-semgrep_sast")).toBeNull();
      expect((screen.getByTestId("scanners-add-option-semgrep_sast") as HTMLButtonElement).disabled).toBe(false);
    });

    // Choosing semgrep_sast again must recreate exactly once before slot update.
    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));
    await waitFor(() => expect(screen.queryByTestId("scanners-add-dialog")).toBeNull());

    expect(callOrder).toEqual([
      "create",
      "replace:semgrep_sast",
      "replace:lycaon-sast",
      "delete:semgrep_sast",
      "create",
      "replace:semgrep_sast",
    ]);
  });

  it("clears unresolved retry cache after authoritative catalog reload shows absence", async () => {
    let listCalls = 0;
    const client = mockClient({
      listScanners: vi.fn(async () => {
        listCalls += 1;
        return listCalls === 1
          ? catalog
          : { ...catalog, user_scanners_path: "/tmp/reloaded-scanners.yaml" };
      }),
      replaceScannerSlot: vi
        .fn()
        .mockRejectedValueOnce(new LycaonApiError("slot update failed", 500, "internal_error"))
        .mockResolvedValueOnce(undefined),
    });

    const { getByTestId } = render(() => <ScannersSettingsPanel client={client as never} />);
    await waitFor(() => expect(getByTestId("scanners-change-sast")).toBeTruthy());

    fireEvent.click(getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-add-option-semgrep_sast")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));
    await waitFor(() => expect(getByTestId("scanners-save-error")).toBeTruthy());
    // Wait for the authoritative refresh (which still omits semgrep_sast) to be accepted by the panel.
    await waitFor(() =>
      expect(getByTestId("scanners-settings-panel").textContent).toContain("/tmp/reloaded-scanners.yaml"),
    );

    // Choosing again after authoritative absence must recreate before slot update.
    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));
    await waitFor(() => expect(client.replaceScannerSlot).toHaveBeenCalledTimes(2));
    expect(client.createScanner).toHaveBeenCalledTimes(2);
  });

  it("isolates unresolved retry state when client is replaced on the same project ID", async () => {
    const overridden = {
      ...catalog,
      scanners: catalog.scanners.map((s) => ({ ...s, catalog_source: "project" as const })),
    };
    let client1Loads = 0;
    const client1 = mockClient({
      listProjectScanners: vi.fn(async () => {
        client1Loads += 1;
        if (client1Loads === 1) return overridden;
        throw new Error("stale host refresh failed");
      }),
      updateProjectScanner: vi
        .fn()
        .mockRejectedValueOnce(new LycaonApiError("project slot failed", 500, "internal_error")),
    });
    const client2 = mockClient({
      listProjectScanners: vi.fn().mockResolvedValue(overridden),
    });

    const [activeClient, setActiveClient] = createSignal(client1);
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel
        client={activeClient() as never}
        projectId="proj-A"
        alwaysProjectScope
      />
    ));

    await waitFor(() => expect(getByTestId("scanners-change-sast")).toBeTruthy());
    fireEvent.click(getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-add-option-semgrep_sast")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));
    await waitFor(() => expect(getByTestId("scanners-save-error")).toBeTruthy());
    expect(client1.createScanner).toHaveBeenCalledTimes(1);

    // Replace client while keeping projectId identical.
    setActiveClient(client2);
    flush();
    await waitFor(() => expect(screen.queryByTestId("scanners-add-dialog")).toBeNull());
    await waitFor(() => expect(getByTestId("scanners-change-sast")).toBeTruthy());

    fireEvent.click(getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-add-option-semgrep_sast")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));
    await waitFor(() => expect(client2.updateProjectScanner).toHaveBeenCalledTimes(1));
    expect(client2.createScanner).toHaveBeenCalledTimes(1);
  });

  it("does not let a stale prior-project slot completion erase newer unresolved creation on the active project", async () => {
    const overriddenA = {
      ...catalog,
      scanners: [
        ...catalog.scanners.map((s) => ({ ...s, catalog_source: "project" as const })),
        {
          id: "semgrep_sast",
          driver: "exec",
          categories: ["sast"],
          enabled: false,
          check_ok: true,
          check_detail: "/usr/local/bin/semgrep",
          label: "Semgrep",
          catalog_source: "project" as const,
        },
      ],
    };
    const overriddenB = {
      ...catalog,
      scanners: catalog.scanners.map((s) => ({ ...s, catalog_source: "project" as const })),
    };
    let resolveStaleSlotA!: () => void;
    let projBLoads = 0;
    let slotCalls = 0;
    const client = mockClient({
      listProjectScanners: vi.fn((projectId: string) => {
        if (projectId === "proj-A") return Promise.resolve(overriddenA);
        projBLoads += 1;
        if (projBLoads === 1) return Promise.resolve(overriddenB);
        return Promise.reject(new Error("proj-B refresh failed"));
      }),
      updateProjectScanner: vi.fn((projectId: string) => {
        slotCalls += 1;
        if (slotCalls === 1 && projectId === "proj-A") {
          return new Promise<void>((res) => {
            resolveStaleSlotA = res;
          });
        }
        if (slotCalls === 2 && projectId === "proj-B") {
          return Promise.reject(new LycaonApiError("proj-B slot failed", 500, "internal_error"));
        }
        return Promise.resolve();
      }),
    });

    const [projectId, setProjectId] = createSignal("proj-A");
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel
        client={client as never}
        projectId={projectId()}
        alwaysProjectScope
      />
    ));

    // 1. On proj-A, start a slot update for semgrep_sast and leave it pending.
    await waitFor(() => expect(getByTestId("scanners-change-sast")).toBeTruthy());
    fireEvent.click(getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-add-option-semgrep_sast")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));
    await waitFor(() => expect(client.updateProjectScanner).toHaveBeenCalledTimes(1));

    // 2. Switch to proj-B where semgrep_sast is catalog-only; create succeeds, slot fails, reload fails.
    setProjectId("proj-B");
    flush();
    await waitFor(() => expect(screen.queryByTestId("scanners-add-dialog")).toBeNull());
    await waitFor(() => expect(getByTestId("scanners-change-sast")).toBeTruthy());
    fireEvent.click(getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-add-option-semgrep_sast")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));
    await waitFor(() => expect(getByTestId("scanners-save-error")).toBeTruthy());
    expect(client.createScanner).toHaveBeenCalledTimes(1);

    // 3. Stale proj-A slot update now resolves; it must NOT clear proj-B's newer unresolved creation.
    resolveStaleSlotA();
    await Promise.resolve();
    await Promise.resolve();

    // 4. Retrying semgrep_sast on proj-B must skip createScanner and only retry updateProjectScanner.
    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));
    await waitFor(() => expect(client.updateProjectScanner).toHaveBeenCalledTimes(3));
    expect(client.createScanner).toHaveBeenCalledTimes(1);
  });

  it("remembers global creation across A->B when B accepted catalog-only list before A committed", async () => {
    const overridden = {
      ...catalog,
      scanners: catalog.scanners.map((s) => ({ ...s, catalog_source: "project" as const })),
    };
    let resolveCreateA!: () => void;
    let createCalls = 0;
    let projBLoads = 0;
    const client = mockClient({
      listProjectScanners: vi.fn((projectId: string) => {
        if (projectId === "proj-A") return Promise.resolve(overridden);
        projBLoads += 1;
        if (projBLoads === 1) return Promise.resolve(overridden);
        return Promise.reject(new Error("proj-B refresh failed"));
      }),
      createScanner: vi.fn(() => {
        createCalls += 1;
        if (createCalls === 1) {
          return new Promise<void>((res) => {
            resolveCreateA = res;
          });
        }
        return Promise.reject(new LycaonApiError("scanner already exists", 409, "internal_error"));
      }),
    });

    const [projectId, setProjectId] = createSignal("proj-A");
    const { getByTestId } = render(() => (
      <ScannersSettingsPanel
        client={client as never}
        projectId={projectId()}
        alwaysProjectScope
      />
    ));

    // 1. Start global catalog creation on proj-A.
    await waitFor(() => expect(getByTestId("scanners-change-sast")).toBeTruthy());
    fireEvent.click(getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-add-option-semgrep_sast")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));
    await waitFor(() => expect(client.createScanner).toHaveBeenCalledTimes(1));

    // 2. Switch to proj-B and let proj-B accept its catalog-only list BEFORE proj-A's create commits.
    setProjectId("proj-B");
    flush();
    await waitFor(() => expect(screen.queryByTestId("scanners-add-dialog")).toBeNull());
    await waitFor(() => expect(projBLoads).toBe(1));
    await waitFor(() => expect(getByTestId("scanners-change-sast")).toBeTruthy());

    // 3. proj-A's global create now resolves: must NOT write proj-A's slot.
    resolveCreateA();
    await Promise.resolve();
    await Promise.resolve();
    expect(client.updateProjectScanner).not.toHaveBeenCalled();

    // 4. Choosing the same catalog ID in proj-B must NOT retry createScanner (which would 409)
    //    and must select semgrep_sast on proj-B directly.
    fireEvent.click(getByTestId("scanners-change-sast"));
    await waitFor(() => expect(screen.getByTestId("scanners-add-option-semgrep_sast")).toBeTruthy());
    fireEvent.click(screen.getByTestId("scanners-add-option-semgrep_sast"));
    await waitFor(() =>
      expect(client.updateProjectScanner).toHaveBeenCalledWith("proj-B", "semgrep_sast", {
        enabled: true,
      }),
    );
    expect(client.createScanner).toHaveBeenCalledTimes(1);
    expect(client.updateProjectScanner).toHaveBeenCalledTimes(1);
  });

  it("resets install check state on project switch and ignores stale check completion", async () => {
    const overriddenWithTrivy = {
      ...catalog,
      scanners: [
        { ...catalog.scanners[0], catalog_source: "project" as const },
        { ...catalog.scanners[1], enabled: false, catalog_source: "project" as const },
        {
          ...catalog.scanners[1],
          id: "trivy_sca",
          driver: "external",
          label: "Trivy",
          enabled: true,
          requires_binary: "trivy",
          binary_found: false,
          catalog_source: "project" as const,
        },
      ],
    };
    let resolveFirstCheck!: (value: { rows: Array<{ scanner_id: string; ok: boolean; binary_found: boolean; detail: string }> }) => void;
    let checkCalls = 0;
    const client = mockClient({
      listProjectScanners: vi.fn().mockResolvedValue(overriddenWithTrivy),
      checkScanners: vi.fn(() => {
        checkCalls += 1;
        if (checkCalls === 1) {
          return new Promise((resolve) => {
            resolveFirstCheck = resolve;
          });
        }
        return Promise.resolve({
          rows: [{ scanner_id: "trivy_sca", ok: true, binary_found: true, detail: "" }],
        });
      }),
    });

    const [projectId, setProjectId] = createSignal("proj-A");
    const { getByTestId, queryByTestId } = render(() => (
      <ScannersSettingsPanel
        client={client as never}
        projectId={projectId()}
        alwaysProjectScope
      />
    ));

    await waitFor(() =>
      expect(
        (getByTestId("scanners-check-installs") as HTMLButtonElement).disabled,
      ).toBe(false),
    );
    fireEvent.click(getByTestId("scanners-check-installs"));
    await waitFor(() => expect(client.checkScanners).toHaveBeenCalledTimes(1));
    expect((getByTestId("scanners-check-installs") as HTMLButtonElement).disabled).toBe(true);

    // Switch project while the check is still in flight.
    setProjectId("proj-B");
    flush();

    await waitFor(() =>
      expect(
        (getByTestId("scanners-check-installs") as HTMLButtonElement).disabled,
      ).toBe(false),
    );
    expect(getByTestId("scanners-check-installs").textContent).toBe(
      SCANNERS_SETTINGS_COPY.checkInstalls,
    );

    // Let the old check finish: no stale rows may render and button remains usable.
    resolveFirstCheck({
      rows: [{ scanner_id: "trivy_sca", ok: false, binary_found: false, detail: "stale from proj-A" }],
    });
    await Promise.resolve();
    await Promise.resolve();

    expect(queryByTestId("scanners-install-status-trivy_sca")).toBeNull();
    expect((getByTestId("scanners-check-installs") as HTMLButtonElement).disabled).toBe(false);

    // Starting a fresh check on proj-B succeeds cleanly.
    fireEvent.click(getByTestId("scanners-check-installs"));
    await waitFor(() => expect(client.checkScanners).toHaveBeenCalledTimes(2));
    await waitFor(() =>
      expect(getByTestId("scanners-install-status-trivy_sca").textContent).toBe(
        SCANNERS_SETTINGS_COPY.installOK,
      ),
    );
  });
});
