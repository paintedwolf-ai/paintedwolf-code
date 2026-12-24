---
name: write-prompt-override
description: Create and render-test a project or extension override for an existing prompt template or persona.
metadata:
  authoring_reference: "true"
---

# Write a prompt override

1. Identify the exact template reference or agent persona and the machine-visible context that should affect it. Render the current target first; do not select a template by matching conversation prose or by editing every shell that happens to contain similar words.
2. Choose one layer. For project behavior, mirror the template reference at `{workspace}/${overlay_dir}/prompt_files/<template-ref>`. For reusable behavior, ship the replacement in an extension pack at the stock unit's path (`partials/x.md` → `shared/partials/x.md`, `agents/x.md` → `agents/prompts/x.md`) and use `own:` to settle the collision.
3. Copy only the structure the override must preserve, then make the smallest coherent template change. In a pack unit's front matter, `attaches` names tools or the reach marks `command_mutation`, `command_external_exec`, and `command_network_egress`; the unit renders while the reader holds any one. Prefer attaching a unit to the reach it needs over wrapping its body in a guard. Keep permissions, containment, approvals, workflow leaveability, and mandatory grounding outside optional prompt prose.
4. Reader facts are the names listed in `platform/host/reader-facts.yaml` (`lycaon/config/packs/painted-wolf/platform/host/reader-facts.yaml` in a source checkout; in an installed build, read the full list in [prompt layering](references/prompt-layering.md) via `pw prompts render --skill write-prompt-override --resource references/prompt-layering.md`{% if profile_has_skills_read %} or `skills_read`{% endif %}). An override that reads an undeclared reader name still renders, with that name false. The host logs a warning naming the template and the variable only when the name starts with a checked prefix, which prompt layering lists; check every other name yourself: it belongs in the list or in the stock template, whose binding supplies occurrence data of its own. A binding cannot redefine a reader fact.
5. Render a partial with `pw prompts render <template-ref> --project <workspace>`. Supply explicit `--var key=value` values for conditional branches and inspect each capability combination material to the change. `--var` values parse as JSON when valid, and `profile_has_<tool>=true` selects which unit slots render. What `command` may do is three further facts: `profile_command_mutation`, `profile_command_external_exec`, and `profile_command_network_egress`. The preview applies the project's `prompt_files` even when project trust is off; a session applies them only when both trust switches are on.
6. For an agent persona, run `pw prompts render --agent <id> --project <workspace> --check --json`. Branch on render errors or stable `violations` such as `missing_heading:` and `budget_exceeded:`; do not raise a prompt budget to hide unnecessary copy.
7. Validate and reload/link the containing extension when applicable, then start a new turn and inspect the actual rendered system prompt before claiming the override is active.
8. Stop for product design when the request needs a new template variable, host fact, activation matcher, workflow phase, tool, permission, or enforcement rule. A prompt override teaches the model; it does not enforce the host.

See [prompt layering](references/prompt-layering.md) for path mapping, rendering commands, contract checks, and held boundaries.
