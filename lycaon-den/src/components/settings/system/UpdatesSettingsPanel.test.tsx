import { assertNamedControl } from "../../../test/controls.ts";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { afterEach, describe, expect, it, vi } from "vitest";
import { UpdatesSettingsPanel } from "./UpdatesSettingsPanel.tsx";
import { packageFixture, updateFixture, updateServiceFixture, stagedFixture } from "../../../settings/system/update-test-fixture.ts";
import { setConfirmDestructivePresenter } from "../../../platform/interaction/confirm-dialog.ts";

afterEach(() => { cleanup(); setConfirmDestructivePresenter(null); });
describe("update settings", () => {
  it("explains development availability and disables update controls", async () => {
    const capabilities = { can_check: false, can_download: false, can_restart_to_update: false, can_install_automatically: false, blocked_reason: "development_build" };
    render(() => <UpdatesSettingsPanel updateService={updateServiceFixture({ getState: async () => updateFixture({ candidate: null, automatic_updates_enabled: false, capabilities }) })} />);
    await screen.findByTestId("updates-development-build");
    expect(screen.getByTestId("updates-check-now")).toHaveProperty("disabled", true);
    expect(assertNamedControl(screen.getByTestId("updates-check-enabled"), "checkbox")).toHaveProperty("disabled", true);
    expect(screen.getByTestId("updates-channel")).toHaveProperty("disabled", true);
    expect(screen.queryByTestId("updates-install")).toBeNull();
  });
  it("shows the rejected feed cause without claiming an installation failure", async () => {
    render(() => <UpdatesSettingsPanel updateService={updateServiceFixture({ getState: async () => updateFixture({ last_error: { code: "feed_rejected", detail: "latest.json.sig returned HTTP 404" } }) })} />);
    await screen.findByRole("alert");
    expect(screen.getByText("latest.json.sig returned HTTP 404")).toBeTruthy();
  });
  it("does not invoke native updates in a web app", () => {
    render(() => <UpdatesSettingsPanel />); expect(screen.getByTestId("updates-unavailable").textContent).toContain("desktop app");
  });
  it("downloads only the retained release identity", async () => {
    const download = vi.fn(async () => stagedFixture()); const service = updateServiceFixture({ download });
    render(() => <UpdatesSettingsPanel updateService={service} />);
    const installButton = assertNamedControl(await screen.findByTestId("updates-install"), "button");
    expect(installButton.textContent).toContain("Download update");
    fireEvent.click(installButton);
    await waitFor(() => expect(download).toHaveBeenCalledWith("release-1"));
    await waitFor(() => {
      expect(assertNamedControl(screen.getByTestId("updates-install"), "button").textContent).toContain("Restart to update");
      expect(screen.getByTestId("updates-installation-status")).toBeTruthy();
    });
  });
  it("requires confirmation only for an immediate restart", async () => {
    const restart = vi.fn(async () => {}); const confirm = vi.fn(async () => false); setConfirmDestructivePresenter(confirm);
    render(() => <UpdatesSettingsPanel updateService={updateServiceFixture({ restart, getState: async () => stagedFixture() })} />);
    fireEvent.click(assertNamedControl(await screen.findByTestId("updates-install"), "button"));
    await waitFor(() => expect(confirm).toHaveBeenCalledOnce()); expect(restart).not.toHaveBeenCalled();
    // The declined confirmation releases the controls before a second attempt.
    await waitFor(() => expect(assertNamedControl(screen.getByTestId("updates-install"), "button")).toHaveProperty("disabled", false));
    confirm.mockResolvedValue(true); fireEvent.click(assertNamedControl(screen.getByTestId("updates-install"), "button"));
    await waitFor(() => expect(restart).toHaveBeenCalledWith("release-1"));
  });
  it("uses native capabilities for package-managed installs", async () => {
    const state = updateFixture({ install_source: "homebrew_cask", capabilities: { can_check: true, can_download: false, can_restart_to_update: false, can_install_automatically: false, blocked_reason: "package_managed" } });
    render(() => <UpdatesSettingsPanel updateService={updateServiceFixture({ getState: async () => state })} />);
    expect((await screen.findByTestId("updates-brew-upgrade")).textContent).toContain("brew upgrade --cask painted-wolf-code");
    expect(screen.queryByTestId("updates-install")).toBeNull();
    expect(screen.queryByTestId("updates-package-identity")).toBeNull();
  });
  it("separates the upstream release from unknown package-source availability", async () => {
    render(() => <UpdatesSettingsPanel updateService={updateServiceFixture({ getState: async () => packageFixture() })} />);
    expect((await screen.findByTestId("updates-package-identity")).textContent).toBe("Installed from the painted-wolf-code 1.0.2 package (deb). Your package manager owns this installation.");
    const upgrade = screen.getByTestId("updates-package-upgrade");
    expect(upgrade.textContent).toContain("Upstream version 1.1.0 is available");
    expect(upgrade.querySelector("code")).toBeNull();
    expect(screen.queryByTestId("updates-install")).toBeNull();
    expect(screen.queryByTestId("updates-brew-upgrade")).toBeNull();
    expect(screen.getByTestId("updates-channel")).toHaveProperty("disabled", false);
    expect(screen.getByTestId("updates-check-now")).toHaveProperty("disabled", false);
  });
  it("shows only the package identity when the package is current", async () => {
    const state = packageFixture({ candidate: null, discovery: "up_to_date" });
    state.package = { ...state.package!, family: "rpm", update_command: "sudo dnf upgrade painted-wolf-code" };
    render(() => <UpdatesSettingsPanel updateService={updateServiceFixture({ getState: async () => state })} />);
    expect((await screen.findByTestId("updates-package-identity")).textContent).toContain("package (rpm)");
    expect(screen.queryByTestId("updates-package-upgrade")).toBeNull();
    expect(screen.queryByTestId("updates-unpackaged")).toBeNull();
    expect(screen.getByTestId("updates-up-to-date")).toBeTruthy();
  });
  it("shows pacman package identity and package-manager ownership", async () => {
    const state = packageFixture();
    state.package = { ...state.package!, family: "pacman", update_command: "sudo pacman -Syu" };
    render(() => <UpdatesSettingsPanel updateService={updateServiceFixture({ getState: async () => state })} />);
    expect((await screen.findByTestId("updates-package-identity")).textContent).toContain("package (pacman)");
    const upgrade = await screen.findByTestId("updates-package-upgrade");
    expect(upgrade.querySelector("code")).toBeNull();
    expect(screen.queryByTestId("updates-install")).toBeNull();
  });
  it("explains an unpackaged Linux copy and its package-manager error", async () => {
    const capabilities = { can_check: true, can_download: false, can_restart_to_update: false, can_install_automatically: false, blocked_reason: "unpackaged_installation" };
    const state = updateFixture({ install_source: "unpackaged", candidate: null, discovery: "idle", capabilities, last_error: { code: "unpackaged_installation" } });
    render(() => <UpdatesSettingsPanel updateService={updateServiceFixture({ getState: async () => state })} />);
    await screen.findByTestId("updates-unpackaged");
    expect(screen.queryByTestId("updates-package-identity")).toBeNull();
    expect(screen.queryByTestId("updates-install")).toBeNull();
  });
  it("reports unknown package ownership without claiming an unpackaged copy", async () => {
    const capabilities = { can_check: true, can_download: false, can_restart_to_update: false, can_install_automatically: false, blocked_reason: "package_ownership_unknown" };
    const state = updateFixture({ install_source: "package_ownership_unknown", candidate: null, discovery: "idle", capabilities });
    render(() => <UpdatesSettingsPanel updateService={updateServiceFixture({ getState: async () => state })} />);
    await screen.findByTestId("updates-ownership-unknown");
    expect(screen.queryByTestId("updates-unpackaged")).toBeNull();
    expect(screen.queryByTestId("updates-package-identity")).toBeNull();
    expect(screen.queryByTestId("updates-package-upgrade")).toBeNull();
    expect(screen.queryByTestId("updates-install")).toBeNull();
  });
  it.each(["accepts", "rejects"] as const)("holds the selected preference until the native service %s it", async (outcome) => {
    let complete!: () => void;
    const setAutomaticUpdatesEnabled = vi.fn((enabled: boolean) => new Promise<ReturnType<typeof updateFixture>>((resolve, reject) => {
      complete = () => {
        if (outcome === "accepts") resolve(updateFixture({ automatic_updates_enabled: enabled }));
        else reject(new Error("Preference could not be saved"));
      };
    }));
    render(() => <UpdatesSettingsPanel updateService={updateServiceFixture({ setAutomaticUpdatesEnabled })} />);
    const toggle = assertNamedControl(await screen.findByTestId("updates-check-enabled"), "checkbox");
    await waitFor(() => expect(toggle).toHaveProperty("disabled", false));
    fireEvent.click(toggle);
    await waitFor(() => expect(toggle).toHaveProperty("disabled", true));
    expect(toggle).toHaveProperty("checked", false);
    expect(setAutomaticUpdatesEnabled).toHaveBeenCalledExactlyOnceWith(false);

    complete();
    await waitFor(() => expect(toggle).toHaveProperty("disabled", false));
    expect(toggle).toHaveProperty("checked", outcome === "rejects");
  });
  it("keeps a committed recovery failure distinct from an installed update", async () => {
    const state = updateFixture({ installation: "recovery_required", last_error: { code: "recovery_required" }, capabilities: { can_check: false, can_download: false, can_restart_to_update: false, can_install_automatically: false, blocked_reason: "recovery_required" } });
    render(() => <UpdatesSettingsPanel updateService={updateServiceFixture({ getState: async () => state })} />);
    await screen.findByRole("alert");
    expect(screen.queryByTestId("updates-install")).toBeNull();
    expect(assertNamedControl(screen.getByTestId("updates-check-enabled"), "checkbox")).toHaveProperty("disabled", true);
    expect(screen.getByTestId("updates-check-now")).toHaveProperty("disabled", true);
  });
  it("offers restart for a committed handoff and explains when it installs", async () => {
    const restart = vi.fn(async () => {}); setConfirmDestructivePresenter(async () => true);
    const state = stagedFixture(); state.installation = "committed"; state.capabilities = { ...state.capabilities, can_check: false };
    render(() => <UpdatesSettingsPanel updateService={updateServiceFixture({ restart, getState: async () => state })} />);
    await screen.findByTestId("updates-installation-status");
    expect(screen.getByTestId("updates-check-now")).toHaveProperty("disabled", true);
    fireEvent.click(assertNamedControl(screen.getByTestId("updates-install"), "button"));
    await waitFor(() => expect(restart).toHaveBeenCalledWith("release-1"));
  });
  it("requires renewed host confirmation after a rejected feed", async () => {
    const confirmed = stagedFixture();
    const check = vi.fn(async () => confirmed);
    const rejected = stagedFixture({ offer_confirmed_at: null, last_error: { code: "feed_rejected" }, capabilities: { ...confirmed.capabilities, can_install_automatically: false } });
    render(() => <UpdatesSettingsPanel updateService={updateServiceFixture({ check, getState: async () => rejected })} />);
    await screen.findByRole("alert");
    fireEvent.click(assertNamedControl(screen.getByTestId("updates-check-now"), "button"));
    await waitFor(() => expect(check).toHaveBeenCalledOnce());
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
    await screen.findByTestId("updates-installation-status");
  });
  it("holds every control while the restart confirmation is open", async () => {
    let decide!: (value: boolean) => void; const restart = vi.fn(async () => {});
    setConfirmDestructivePresenter(() => new Promise<boolean>((resolve) => { decide = resolve; }));
    render(() => <UpdatesSettingsPanel updateService={updateServiceFixture({ restart, getState: async () => stagedFixture() })} />);
    fireEvent.click(assertNamedControl(await screen.findByTestId("updates-install"), "button"));
    await waitFor(() => expect(screen.getByTestId("updates-check-now")).toHaveProperty("disabled", true));
    expect(assertNamedControl(screen.getByTestId("updates-check-enabled"), "checkbox")).toHaveProperty("disabled", true);
    decide(false);
    await waitFor(() => expect(screen.getByTestId("updates-check-now")).toHaveProperty("disabled", false));
    expect(restart).not.toHaveBeenCalled();
  });
  it("shows typed recovery guidance and keeps diagnostic detail separate", async () => {
    render(() => <UpdatesSettingsPanel updateService={updateServiceFixture({ getState: async () => updateFixture({ last_error: { code: "disk_space", detail: "test detail" } }) })} />);
    expect((await screen.findByRole("alert")).textContent).toContain("free space"); expect(screen.getByTestId("updates-technical-details")).toBeTruthy();
  });
});
