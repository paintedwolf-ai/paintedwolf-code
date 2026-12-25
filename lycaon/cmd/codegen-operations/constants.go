package main

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/wireschema"
)

func renderGoConstants(out *bytes.Buffer, constants []wireschema.Constant) {
	for _, constant := range constants {
		if constant.Description != "" {
			fmt.Fprintf(out, "\n// %s is %s\n", constant.GoName, lowerFirst(constant.Description))
		}
		fmt.Fprintf(out, "const %s = %s\n", constant.GoName, constant.Literal)
	}
}

func renderTSConstants(out *bytes.Buffer, constants []wireschema.Constant) {
	if len(constants) == 0 {
		return
	}
	out.WriteString("\n/** Wire values declared by the schemas marked x-wire-constant, by schema. */\n")
	out.WriteString("export const SCHEMA_CONSTANTS = {\n")
	for _, constant := range constants {
		fmt.Fprintf(out, "  %s: %s,\n", constant.Schema, constant.Literal)
	}
	out.WriteString("} as const;\n")
}

func lowerFirst(text string) string {
	if text == "" {
		return text
	}
	return strings.ToLower(text[:1]) + text[1:]
}
