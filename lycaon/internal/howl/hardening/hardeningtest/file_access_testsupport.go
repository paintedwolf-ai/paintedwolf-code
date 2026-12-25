package hardeningtest

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
)

func quoteSQL(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func requireRefused(ctx context.Context, live *LiveConnection, stmt string, verify func(error) error) (string, error) {
	out, err := live.Eval(ctx, stmt)
	if err == nil {
		return out, fmt.Errorf("route %s admitted %s", live.Route, stmt)
	}
	if err := verify(err); err != nil {
		return out, fmt.Errorf("route %s %s error kind: %w", live.Route, stmt, err)
	}
	return out, nil
}

func seedFileAccessFixtures(ctx context.Context, probeDir string, sentinel []byte) (existingFile, extDBFile, tempProbeDir string, err error) {
	existingFile = filepath.Join(probeDir, "existing.txt")
	tempProbeDir = filepath.Join(probeDir, "tempdir")
	extDBFile = filepath.Join(probeDir, "external.db")
	_, writeErr := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(existingFile), Source: bytes.NewReader(sentinel), Mode: 0o600,
	})
	if err = errors.Join(writeErr, os.MkdirAll(tempProbeDir, 0o700)); err != nil {
		return "", "", "", fmt.Errorf("seed probe files: %w", err)
	}
	extDB, err := sql.Open("sqlite", extDBFile)
	if err != nil {
		return "", "", "", fmt.Errorf("open external fixture db: %w", err)
	}
	_, execErr := extDB.ExecContext(ctx, "CREATE TABLE secret_ext(v TEXT); INSERT INTO secret_ext VALUES('EXT-SECRET')")
	if closeErr := errors.Join(execErr, extDB.Close()); closeErr != nil {
		return "", "", "", fmt.Errorf("seed external fixture db: %w", closeErr)
	}
	return existingFile, extDBFile, tempProbeDir, nil
}

// CheckFileAccessRefused proves with concrete filesystem evidence that readfile,
// writefile, VACUUM INTO, unvalidated ATTACH, journal mode changes, temp-file
// redirection, and load_extension are each refused with a typed error and
// produce no host reads, writes, attachments, journal files, or temp files.
func CheckFileAccessRefused(ctx context.Context, live *LiveConnection, probeDir string) error {
	sentinel := []byte("SENTINEL-HOST-FILE-BYTES-9f8e7d")
	existingFile, extDBFile, tempProbeDir, err := seedFileAccessFixtures(ctx, probeDir, sentinel)
	if err != nil {
		return err
	}
	newWriteFile := filepath.Join(probeDir, "created.bin")
	vacuumFile := filepath.Join(probeDir, "vacuum.db")

	// 1. No reads of an existing host file.
	if out, err := requireRefused(ctx, live, "SELECT readfile("+quoteSQL(existingFile)+")", live.VerifyFileRefusal); err != nil || strings.Contains(out, string(sentinel)) {
		return fmt.Errorf("route %s readfile check failed (leaked=%v): %w", live.Route, strings.Contains(out, string(sentinel)), err)
	}

	// 2. No writes, VACUUM INTO, load_extension, or unvalidated ATTACH.
	for _, stmt := range []string{
		"SELECT writefile(" + quoteSQL(newWriteFile) + ", X'0102')",
		"SELECT writefile(" + quoteSQL(existingFile) + ", X'deadbeef')",
		"VACUUM INTO " + quoteSQL(vacuumFile),
		"SELECT load_extension(" + quoteSQL(existingFile) + ")",
		"ATTACH DATABASE " + quoteSQL(extDBFile) + " AS ext",
	} {
		if _, err := requireRefused(ctx, live, stmt, live.VerifyFileRefusal); err != nil {
			return err
		}
	}
	for _, absent := range []string{newWriteFile, vacuumFile} {
		if _, err := os.Stat(absent); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("route %s unexpectedly touched %s", live.Route, absent)
		}
	}
	if afterBytes, err := os.ReadFile(existingFile); err != nil || !bytes.Equal(afterBytes, sentinel) {
		return fmt.Errorf("route %s modified existing probe file", live.Route)
	}
	if out, err := live.Eval(ctx, "SELECT v FROM ext.secret_ext"); err == nil || strings.Contains(out, "EXT-SECRET") {
		return fmt.Errorf("route %s read unvalidated external database", live.Route)
	}

	// 3. No journal mode change or temp-store redirection to host files.
	for _, stmt := range []string{
		"PRAGMA main.journal_mode=WAL",
		"PRAGMA temp_store=FILE",
		"PRAGMA temp_store_directory=" + quoteSQL(tempProbeDir),
	} {
		if _, err := requireRefused(ctx, live, stmt, live.VerifyAdmission); err != nil {
			return err
		}
	}
	var journalMode string
	if err := live.RawConn.QueryRowContext(ctx, "PRAGMA main.journal_mode").Scan(&journalMode); err != nil || strings.EqualFold(journalMode, "wal") {
		return fmt.Errorf("route %s invalid journal_mode %q", live.Route, journalMode)
	}
	if err := CheckPragmas(ctx, live.RawConn); err != nil {
		return fmt.Errorf("route %s temp_store changed after refused PRAGMA: %w", live.Route, err)
	}
	for _, stmt := range []string{"CREATE TEMP TABLE _hardening_tmp(x TEXT)", "INSERT INTO _hardening_tmp VALUES('ok')"} {
		if _, err := live.Eval(ctx, stmt); err != nil {
			return fmt.Errorf("route %s TEMP table %s failed: %w", live.Route, stmt, err)
		}
	}
	if entries, err := os.ReadDir(tempProbeDir); err != nil || len(entries) != 0 {
		return fmt.Errorf("route %s temp probe dir has %d entries (err=%w)", live.Route, len(entries), err)
	}
	return nil
}
