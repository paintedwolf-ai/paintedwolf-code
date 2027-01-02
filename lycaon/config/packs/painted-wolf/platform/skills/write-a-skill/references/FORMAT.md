# SKILL.md field table

| Field | Required | Notes |
|---|---|---|
| `name` | Yes | 1–64 characters; `a-z`, `0-9`, hyphens; no leading, trailing, or consecutive hyphens; matches the folder name |
| `description` | Yes | Up to 1024 characters; bundled skills use one sentence of at most 180 characters, what and when only. It is the text the host ranks |
| `license` | No | License name or bundled file reference |
| `compatibility` | No | Up to 500 characters of environment needs |
| `metadata` | No | String keys to string values. `host_resources` is a comma-separated list of required host-resource entries; a `\|` inside one entry lists interchangeable alternatives (`docker\|podman`), and each entry needs one available id and the reader a tool that can ask for host resources. `paintedwolf.any_of_tools` is a comma-separated list of tools of which the reader needs only one. `paintedwolf.any_of_relations` is a comma-separated list of tables, in the session records or in a folder's database, of which the reader must be able to query one. `paintedwolf.any_of_operations` is a comma-separated list of changes to the session records, such as `plan.insert`, of which the reader must be able to ask for one. Every skill, a project skill too, is offered only to a reader who has what these four declare. `authoring_reference: "true"` marks extension/skill authoring meta-documentation whose worked examples illustrate template and rule syntax |
| `allowed-tools` | No | Read and shown, never honored |

## Size limits

| Part | Limit |
|---|---|
| `SKILL.md` body | 4 KiB for bundled skills; keep project skills there too, since a preloaded body rides every call of its turn |
| One reference or asset | 8 KiB for bundled skills |
| Whole `SKILL.md` | 64 KiB host limit; larger files are not loaded |
| Listed resources | 32 per skill |

## Resources

Optional directories: `references/`, `assets/`. The host reads `SKILL.md` at load time and lists the other files without reading them.{% if profile_has_skills_read %} The agent opens a file with `skills_read`, passing the skill name as `need` and the relative path as `resource`.{% endif %} Bundled skills ship no `scripts/`.

## Pack templates

Pack skill bodies use the isolated pongo profile, so includes are unavailable. The host renders the body and every `references/*.md` file with the caller's vars; invalid templates reject with `SKILL_TEMPLATE_INVALID`. Project skills are not templated.

The vars describe the caller:

- Sizing: `max_in_flight`, `max_read_workers`, `max_write_workers`, `hunt_wave_workers`.
- Reach: `profile_has_<tool>` is true when the caller's surface offers that tool; `profile_command_mutation`, `profile_command_external_exec`, `profile_command_network_egress`, `profile_has_write_tools`, and `profile_can_request.<tool>` describe its command effects, write scope, and tool requests.
- Posture: `is_coordinator`, `session_mode`, `worker_leg`, `on_worker_branch`, `has_git`, `has_any_git_root`, `has_workspace_roots`, `has_file_tools`, `multi_root`, `root_count`.
- Configuration: `configuration.<property>` resolves the caller pack's effective configuration values.
- Declared reader vocabulary (`platform/host/reader-facts.yaml`, at `lycaon/config/packs/painted-wolf/platform/host/reader-facts.yaml` in a source checkout): <!-- generated:reader-facts -->`can_{any_git_read,command_external_selector,command_file_search,command_verify,git_bisect,git_commit,git_read,name_secret_variable,orient,request_command_verify,request_git_bisect,request_git_commit,request_git_read,spawn_implementer,spawn_workers}`, `caps.vision`, `card_may_dispatch`, `closed_personal_places`, `command_{external_hidden,external_shown,on_floor,runs_programs}`, `coordination_records`, `execution_mode`, `finding_{body_bytes,summary_characters}`, `folder_databases`, `has_{any_git_root,file_tools,git,workspace_roots}`, `is_coordinator`, `multi_root`, `on_worker_branch`, `plan_{research_depths,stub_headings}`, `private_tmp_programs`, `profile_{can_park_command,command_external_exec,command_mutation,command_network_egress,has_managed_secrets,has_page_controls,has_retrieval,has_terminal_capture,has_write_tools,mutation_capable,produces_visual}`, `program_{local_listen,loopback_connect}`, `progress_gated_tools`, `python_resolves_secrets`, `read_{globs,scope_set}`, `requestable_capabilities`, `reviews_confined_writes`, `root_count`, `runner_{capability_request_tools,direct_ip_tools,host_resources_tools,inline_wait_seconds,local_listen_tools,loopback_connect_tools,park_seconds,secret_use_tools,secret_variable_tools,socket_tools,socks_proxy_tools,write_root_tools}`, `secret_process_env_admitted`, `session_{mode,records,scratch_dir}`, `step_writes`, `surface_{card_label,card_rule,id,publishes_text}`, `token_{await_host_condition,session_owned_process_control}`, `tool_profile`, `visual_{review_cadence,show_available,show_needs_request,show_page,show_terminal,show_terminal_needs_request}`, `web_search_enabled`, `worker_{leg,start_limits}`, `write_globs`<!-- /generated:reader-facts -->, and the families <!-- generated:reader-fact-families -->`profile_has_<tool>`, `profile_can_request.<tool>`, `mints.<kind>`, `receipt_kind.<tool>`, `agent_has_skill_<skill>`, `can_run.<program>`, `can_read.<table>`, `can_write.<operation>`, `row_form.<column>`, `taught_example.<id>`<!-- /generated:reader-fact-families -->.

A skill body is rendered for the reader at the moment it is read and then stays in the transcript. Gate a passage on a reader fact only when the passage would be wrong without it, and state procedure conditionally rather than asserting a capability. A template that reads an undeclared reader name still renders, with that name false. For a skill in an extension pack, `pw extensions validate` names the skill and the variable when the name starts with `profile_`, `mints`, `receipt_kind`, `runner_`, `agent_has_skill_`, `visual_show_`, `caps`, `can_git_`, `can_spawn_`, or `can_run`; compare every other name with the list above yourself. Occurrence data from a template binding cannot redefine a reader fact. For standing prompt units, `attaches` in front matter names tools or the reach marks `command_mutation`, `command_external_exec`, and `command_network_egress`; the unit renders while the reader holds any one, and attaching a unit to the reach it needs is preferred over wrapping its body in a guard.

Guard an optional tool mention with {% verbatim %}{% if profile_has_<tool> %}…{% endif %}{% endverbatim %}, so a reader whose surface lacks the tool never sees an unreachable call. Preview a render with `pw prompts render --skill <name> [--resource <path>] [--agent ID] [--surface ID] --check`.

The renderer has no whitespace-trim markers, so guard discipline is structural: a fully guarded line renders empty when its guard is false, and a standalone {% verbatim %}{% if %}{% endverbatim %} / {% verbatim %}{% else %}{% endverbatim %} / {% verbatim %}{% endif %}{% endverbatim %} line always renders one blank line. Put the guard inline on the line it guards, keep every branch's lines non-empty, and never place a blank source line next to a standalone tag line. The rendered-prose checks flag numbering gaps, runs of blank lines, and blank lines after table separators, so `--check` catches a broken branch.

Escape literal {% verbatim %}{{{% endverbatim %} / {% verbatim %}{%{% endverbatim %} sequences with a `verbatim` … `endverbatim` block. Other references are returned as written.
