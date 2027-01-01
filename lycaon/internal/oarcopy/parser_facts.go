package oarcopy

func publishParserFacts(out map[string]any) {
	kind, present := out["paintedwolf.parser_kind"].(string)
	if !present {
		return
	}
	out["paintedwolf.parser_unclosed_quote"] = kind == "unclosed_quote"
	out["paintedwolf.parser_unclosed_heredoc"] = kind == "unclosed_heredoc"
	out["paintedwolf.parser_expected_closer"] = kind == "expected_closer"
	out["paintedwolf.parser_expected_following"] = kind == "expected_following"
	out["paintedwolf.parser_utf8_bom"] = kind == "utf8_bom"
	out["paintedwolf.parser_nul_byte"] = kind == "nul_byte"
	out["paintedwolf.parser_invalid_utf8"] = kind == "invalid_utf8"
	out["paintedwolf.parser_creation_mask"] = kind == "creation_mask"
	expected, _ := out["paintedwolf.parser_expected"].(string)
	out["paintedwolf.parser_single_quote"] = expected == "'"
}
