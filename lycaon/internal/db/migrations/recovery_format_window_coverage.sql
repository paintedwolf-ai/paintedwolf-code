INSERT INTO source_command_window_coverage
    (window_id, root_id, path, coverage, reason, boundaries_json, omitted_boundaries)
SELECT window_id, root_id, path, coverage, reason, boundaries_json, omitted_boundaries
FROM rc_window_coverage;

DROP TABLE rc_window_coverage;
