//go:build ignore

// Run from the repository root with go -C lycaon run ./internal/howl/schema/generate.go.
package main

import (
	"fmt"
	"log"

	"github.com/lycaon/lycaon/internal/howl/schema"
)

func main() {
	content, err := schema.Markdown()
	if err != nil {
		log.Fatal(err)
	}
	if _, err := fmt.Print(content); err != nil {
		log.Fatal(err)
	}
}
