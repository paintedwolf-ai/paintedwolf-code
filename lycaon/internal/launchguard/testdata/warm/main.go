// Command warm populates the Go cache without installing any launch images.
package main

import (
	"log"
	"os"

	"github.com/lycaon/lycaon/internal/launchguard/testdata/fixturebuild"
)

func main() {
	if err := warm(); err != nil {
		log.Fatal(err)
	}
}

func warm() error {
	dir, err := os.MkdirTemp("", "launch-cache-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	return fixturebuild.Build(dir)
}
