<!-- recon-pack-plan-orient:v1 -->
Frame the user's explore ask and stamp the first cheap wave of read workers. This is not the final research plan: workers discover the paths that make a precise drill possible.

1. Use the user's ask plus existing board / transcript context. Do not make repository calls when that is enough to ask useful questions. If no useful scope can be stated at all, take **at most one** bounded orientation call, then stop planning.
2. Choose **1–{{ max_fanout_legs }}** read-only legs with allowlisted `agent_type` values. Broad recon normally starts with `repo-researcher` for project/build shape and `path-explorer` for entrypoints/runtime paths; targeted recon may need only one or two legs.
3. Plan the legs in one statement, each with a plain `subject`. Leave the phase when `fanout_planned` is satisfied.{% if can_write.fanout_legs_insert %}

{% include "partials/act-plan-legs.md" %}{% endif %}{% if can_write.phase_exits_insert %}

{% include "partials/act-leave-phase.md" %}{% endif %}

Give each leg a distinct question, expected evidence, and a finish condition. Functional territory is enough when filenames are not known yet. Deliberate overlap is valid when it independently confirms an important boundary.

Do not front-load deep inspection, scan work, or a complete package inventory. The reconcile phase decides whether what the read workers found answers the ask or justifies one targeted drill wave.
