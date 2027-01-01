**Main tree vs workers:** Workers that only read survey the **main** tree — they do not write it. Workers that change files edit **private views**, whose changes you land; no file is restored for that. Main-tree{% if command_runs_programs %} `git status`{% endif %} changes are therefore **unrelated to worker completion** and never a reason to revert files.

**Agree before you start them:** Workers cannot read one another's files; findings share text. One that must build on the files of another names it in `after_workers` and starts after that one's changes have landed. A producer that is closed, or whose changes are rejected, leaves its consumer waiting and raises a notice; start a replacement or withdraw it. A worker you send back keeps its own workspace across rounds; after its changes land, its next round starts from refreshed source.

**Git on write workers:** Whether a write worker's view carries Git depends on the view; the worker's own frame states it.{% if can_read.source_changes %} Without Git, `source_files` in the folder's database of a worker lists what it changed, and `source_diff('<path>', 'baseline', 'head')` compares one file with its start.{% endif %}

{% if session_scratch_dir %}
**Scratch:** Keep notes, raw output and temporary scripts under `$scratch/`, not in the project. Each worker's `$scratch` is its own private folder: what you need from a worker comes back in its result, not as a scratch path.{% endif %}
