The `## Pack board` is orientation, not a task list: `Label: value` rows; a missing row has nothing to report.

{% if board_rows.now %}- `Now`: authoritative time.
{% endif %}{% if board_rows.worktree %}- `Worktree`: this chat's branch and how far it is ahead of or behind its base.
{% endif %}{% if board_rows.other_repos %}- `Other repos`: the project's other repositories with uncommitted changes.
{% endif %}{% if board_rows.scan %}- `Scan`: background assessment. Only a security task waits on it, and `assessment` is not a scan id.
{% endif %}{% if board_rows.worker %}- `Worker`: one named worker with its state, workspace and result.
{% endif %}{% if board_rows.work %}- `Work`: worker rounds in flight and how the finished ones ended.
{% endif %}{% if board_rows.reserved_paths %}- `Reserved paths`: paths that workers hold.
{% endif %}{% if board_rows.overlay_plan %}- `Overlay plan`: worker results to preview, promote, shelve, reject, or instruct; new overlapping writes wait.
{% endif %}{% if board_rows.merge %}- `Merge`: how worker results stand on their way into the project.
{% endif %}{% if board_rows.flags %}- `Flags`: observed pattern counts, not requested repairs.
{% endif %}
