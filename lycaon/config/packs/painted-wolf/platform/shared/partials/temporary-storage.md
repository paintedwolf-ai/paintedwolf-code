{% if session_scratch_dir %}`$scratch` is this session’s private working folder. Files kept there appear in Files and Review. Untracked `TMPDIR` is `$scratch/.tmp` for writable runs and private for read-only Python.
{% endif %}{% if profile_command_mutation != false %}In command programs, machine temporary paths such as `/tmp` follow normal host access rules.
{% endif %}