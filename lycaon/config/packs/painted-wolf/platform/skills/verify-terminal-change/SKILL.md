---
name: verify-terminal-change
description: Verify changed CLI/TUI output, including non-interactive reports, TTY behavior, and requested terminal images.
---

# Verify a terminal change

1. A built or changed CLI report needs a screen capture even without interaction or an explicit screenshot request. Make the capture a step of its own rather than a part of another check. Routine test/build output or exit-status checks alone use ordinary `command` without capture.
2. Choose the runner from the behavior:
   {% if profile_has_terminal_capture %}- For a sealed one-shot screen, including a non-interactive CLI/TUI or an action needing one-action authority such as direct network access, call `command` with `terminal_capture: {}`. Put the exact program argv, working directory, capability request, terminal size, and caption on that one invocation.
   {% endif %}- For {% if not profile_has_terminal_capture %}one-shot or interactive CLI/TUI screens, {% endif %}prompts, keyboard interaction, or multiple material states, call `terminal_open`, inspect its returned screen, drive it with `terminal_send`, and take `terminal_snapshot` at each material state. A held terminal cannot carry one-action direct network authority.
3. Never mock or script the program's input, add a shell wrapper, replay saved output, or print a prior result to manufacture a terminal picture. The PTY must run the program and path whose behavior the receipt supports.
4. Let the PTY settle through the tool's output-quiescence boundary, and check `output_settled` (`false` means output was still arriving when the call cap hit; read or snapshot again rather than resending input). Do not replace settlement with a fixed sleep. Flat or piped `command` output is not screen evidence; {% if profile_has_terminal_capture %}a sealed `terminal_capture` produces `tui#` and {% endif %}a held terminal screen produces `terminal_session#` terminal screen evidence.
5. After final edits and checks, actively exercise a representative run of the finished interface as the last validation before reporting. Inspect the screen, output, and exit status; fix any issues or formatting defects you encounter, and recapture the clean terminal screen. Report what the screen showed with its evidence handle{% if worker_leg %} in your result{% else %}, and present the `artifact_id` with `[artifact:<uuid>]` in your final answer so the user sees it; never embed the id as a Markdown image URL{% endif %}. After a failed capture, say that the screen is unverified and why.
6. Branch on structured reject `Code:` and correct the action. Never work around `TUI_NOT_DRIVEN`, `SURFACE_CLAIM_UNGROUNDED`, approval, confinement, or secret-input rejection by switching to a less-grounded path.
7. Close a held PTY with `terminal_close` when it is no longer needed.{% if profile_has_terminal_capture %} A sealed capture creates no terminal handle.{% endif %} Report unsupported keys, native dialogs, or platform behavior as untested rather than inferring them from the virtual screen.

See [terminal evidence](references/terminal-evidence.md) for binding, interaction, evidence, and limitation guidance.
