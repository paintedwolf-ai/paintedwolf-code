package main

import (
	"fmt"
	"mime"
	"slices"
	"strings"
)

// Only image endpoints opt in. Binary downloads and error responses confer
// no image capability. Reject wildcards, parameters and alternate spellings
// so each entry names a single canonical media type.
func (o operationSpec) imageMediaTypes() ([]string, error) {
	if !o.ImageResponse {
		return nil, nil
	}
	content := o.Responses["200"].Content
	if len(content) == 0 {
		return nil, fmt.Errorf("x-image-response requires 200 content")
	}
	media := make([]string, 0, len(content))
	for key, item := range content {
		name, _, err := mime.ParseMediaType(key)
		if err != nil || name != key || !strings.HasPrefix(name, "image/") || strings.Contains(name, "*") {
			return nil, fmt.Errorf("invalid image response media type %q", key)
		}
		schema := mappingValue(&item, "schema")
		if scalarValue(schema, "type") != "string" || scalarValue(schema, "format") != "binary" {
			return nil, fmt.Errorf("image response %q requires a binary string schema", key)
		}
		media = append(media, key)
	}
	slices.Sort(media)
	return media, nil
}
