{% if count == 1 %}1 analysis limitation{% else %}{{ count }} analysis limitations{% endif %}{% if can_read_root_records and coverage_query %}; inspect with `{{ coverage_query }}`{% endif %}
