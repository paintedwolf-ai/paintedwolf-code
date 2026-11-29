{% if session_scratch_dir %}`@scratch` is this session’s private working folder. Files kept there appear in Files and Review. Programs receive `@scratch/.tmp` in `TMPDIR`, `TMP` and `TEMP` for untracked temporary files.
{% endif %}{% if profile_command_mutation != false %}Machine temporary paths such as `/tmp` follow the same access rules as other host paths outside your workspace.
{% endif %}