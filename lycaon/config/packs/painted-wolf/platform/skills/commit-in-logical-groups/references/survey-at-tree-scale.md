# Survey at the scale of the tree

{% if can_git_commit %}Read repository state with native Git commands in `command`, and stage with `git add` and `git commit` for reviewed, path-scoped commits.{% else %}Without trunk commit access: survey the change record and prepare the groups for the coordinator to commit.{% endif %}

{% if can_git_read %}The inventory is `git status --short`, `git diff --stat`, and a bounded `git log`, never every hunk.{% else %}The inventory is this worker's own change record — the files it wrote or edited — never every hunk.{% endif %} Narrow large trees by explicit paths. Paths, insertion and deletion counts, and recent messages establish the initial commit groups without reading every changed line.

Groups are decided from paths, stat counts, and what recent commits were about. Record the commit groups first, one pending row each{% if profile_has_update_progress %} in `update_progress`{% endif %}, before any hunk is read.{% if session_scratch_dir %} (If intermediate working notes are needed, store them under `$scratch/`, never in the repository.){% endif %} Then read hunks{% if can_git_read %} (`git diff -- paths` in `command`){% endif %} only for a file whose group is still ambiguous from its path and size: a new file in an unfamiliar package, a change that could belong to two features, a large diff in a file several groups touch. A hunk read may move a file between the declared groups; it never opens a second survey pass. Budget one batch of hunk reads for the whole tree, and none when the user has said the tree is finished work. On a tree of hundreds of files, reading every diff is not diligence; it is the survey never ending. {% if can_git_commit %}Survey once, then commit.{% else %}Survey once, then prepare the groups.{% endif %}

A file that carries changes for two groups goes whole into the group that needs it first, and the message says so. Do not split a file by hunk; a commit is a set of whole files that leaves the project building.

When the user states that the tree holds no live work of anyone else's, that settles ownership for every path. Do not re-derive it file by file.
