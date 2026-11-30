// Build an isolated fixture for the sidecar's unknown-entry compatibility check.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/credentialstore"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) != 3 {
		return fmt.Errorf("expected an unused fixture directory and a version UUID")
	}
	dir := os.Args[1]
	id, err := uuid.Parse(os.Args[2])
	if err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, credentialstore.VaultBasename)
	custody, err := credentialstore.DescribeCustody(path)
	if err != nil {
		return err
	}
	if custody.Mode != credentialstore.CustodyDevelopment {
		return fmt.Errorf("fixture requires development custody")
	}
	store, err := credentialstore.Open(credentialstore.Slot{
		Path: path, Namespace: credentialstore.NamespaceManagedSecrets, Context: "future entry fixture",
	}, nil)
	if err != nil {
		return err
	}
	return store.Set(id.String(), `{"format":47,"public_fixture":"future envelope"}`)
}
