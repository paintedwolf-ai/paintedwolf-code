{% if can_command_file_search %}Find files with `rg --files -0 | fzf --read0 -f 'fragment'`.
{% endif %}{% if can_command_project_tags %}Find project declarations with `readtags --project-tags -p -ne - Name`.
{% endif %}