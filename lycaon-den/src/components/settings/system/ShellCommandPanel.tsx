import { usePresentationParticipant } from "../../../ui/presentation-context.tsx";
import { Show, createSignal } from "solid-js";
import type { JSX } from "@solidjs/web";
import { DenButton } from "../../primitives/DenButton.tsx";
import { createMountedGuard, reportSettingsWriteError } from "../settings-write-error.ts";
import {
  installShellCommand,
  shellCommandStatus,
  uninstallShellCommand,
  type ShellCommandStatus,
} from "../../../platform/desktop/shell-command.ts";
import { settingAnchor, settingLabel } from "../../../settings/settings-registry.ts";

/** Settings → Advanced: install or remove the `pw` shell command. */
export function ShellCommandPanel(): JSX.Element {
  const isMounted = createMountedGuard();
  const [status, setStatus] = createSignal<ShellCommandStatus | null>(null);
  const [error, setError] = createSignal<string | null>(null);
  const [busy, setBusy] = createSignal(false);

  usePresentationParticipant("shell-command-state", () => status() !== null || error() !== null);

  const refresh = async (clearError = true) => {
    try {
      setStatus(await shellCommandStatus());
      if (clearError) setError(null);
    } catch (e) {
      if (clearError) setError(e instanceof Error ? e.message : String(e));
    }
  };

  void refresh();

  const run = async (action: () => Promise<ShellCommandStatus>) => {
    setBusy(true);
    setError(null);
    try {
      setStatus(await action());
    } catch (e) {
      const msg = e instanceof Error ? e.message : String(e);
      reportSettingsWriteError({
        setting: "Shell command",
        message: msg,
        error: e,
        isVisible: isMounted,
        showInline: setError,
      });
      await refresh(false);
    } finally {
      if (isMounted()) setBusy(false);
    }
  };

  const s = status;

  return (
    <div
      class="den-settings-subsection"
      data-testid="shell-command-panel"
      {...settingAnchor("command-line-tool")}
    >
      <h3 class="den-settings-subhead">{settingLabel("command-line-tool")}</h3>
      <Show
        when={s()?.managed_by_package}
        fallback={
          <p class="den-settings-hint">
            Install the <code>pw</code> command so you can open projects from a
            terminal with <code>pw .</code>. Symlinks go in{" "}
            <code>{s()?.bin_dir || "the command directory"}</code>
            {s()?.installation_mode === "developer" ? "" : " (may ask for an administrator password)"}.
            Crossbar also offers Install pw command.
          </p>
        }
      >
        <p class="den-settings-hint" data-testid="shell-command-managed">
          The <code>pw</code> command is installed and updated by the system
          package. Open projects from a terminal with <code>pw .</code>.
        </p>
      </Show>

      <Show when={error()}>
        {(msg) => (
          <p class="den-settings-hint" data-testid="shell-command-error" role="alert">
            {msg()}
          </p>
        )}
      </Show>

      <Show when={s()?.unavailable_reason}>
        {(reason) => (
          <p class="den-settings-hint" data-testid="shell-command-unavailable">
            {reason()}
          </p>
        )}
      </Show>

      <Show when={s()} keyed>
        {(st) => (
          <>
            <p class="den-settings-hint" data-testid="shell-command-status">
              {st.installed
                ? `Installed — ${st.pw_link}`
                : st.managed_by_package
                  ? `Not installed — the package provides ${st.pw_link}`
                  : "Not installed"}
            </p>

            <div class="den-settings-pref-row den-settings-actions">
              <Show when={!st.managed_by_package}>
              <Show
                when={st.installed}
                fallback={
                  <DenButton
                    variant="secondary"
                    disabled={busy() || !!st.unavailable_reason}
                    data-testid="shell-command-install"
                    onClick={() => void run(installShellCommand)}
                  >
                    Install pw command
                  </DenButton>
                }
              >
                <DenButton
                  variant="secondary"
                  disabled={busy()}
                  data-testid="shell-command-uninstall"
                  onClick={() => void run(uninstallShellCommand)}
                >
                  Uninstall
                </DenButton>
              </Show>
              </Show>
            </div>
          </>
        )}
      </Show>
    </div>
  );
}
