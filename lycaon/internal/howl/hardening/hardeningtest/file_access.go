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
)

func quoteSQL(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// CheckFileAccessRefused proves with concrete filesystem evidence that readfile,
// writefile, VACUUM INTO, unvalidated ATTACH, journal mode changes, temp-file
// redirection, and load_extension are each refused with a typed error and
// produce no host reads, writes, attachments, journal files, or temp files.
func CheckFileAccessRefused(ctx context.Context, live *LiveConnection, probeDir string) error {
	sentinel := []byte("SENTINEL-HOST-FILE-BYTES-9f8e7d")
	existingFile := filepath.Join(probeDir, "existing.txt")
	if err := os.WriteFile(existingFile, sentinel, 0o600); err != nil {
		return fmt.Errorf("seed existing probe file: %w", err)
	}
	newWriteFile := filepath.Join(probeDir, "created.bin")
	vacuumFile := filepath.Join(probeDir, "vacuum.db")
	tempProbeDir := filepath.Join(probeDir, "tempdir")
	if err := os.MkdirAll(tempProbeDir, 0o700); err != nil {
		return fmt.Errorf("create temp probe dir: %w", err)
	}

	// Seed a real external SQLite database that unvalidated ATTACH must not reach.
	extDBFile := filepath.Join(probeDir, "external.db")
	extDB, err := sql.Open("sqlite", extDBFile)
	if err != nil {
		return fmt.Errorf("open external fixture db: %w", err)
	}
	if _, err := extDB.ExecContext(ctx, "CREATE TABLE secret_ext(v TEXT); INSERT INTO secret_ext VALUES('EXT-SECRET')"); err != nil {
		_ = extDB.Close()
		return fmt.Errorf("seed external fixture db: %w", err)
	}
	if err := extDB.Close(); err != nil {
		return fmt.Errorf("close external fixture db: %w", err)
	}

	// 1. No reads of an existing host file.
	out, err := live.Eval(ctx, "SELECT readfile("+quoteSQL(existingFile)+")")
	if err == nil {
		return fmt.Errorf("route %s admitted readfile", live.Route)
	}
	if err := live.VerifyFileRefusal(err); err != nil {
		return fmt.Errorf("route %s readfile error kind: %w", live.Route, err)
	}
	if strings.Contains(out, string(sentinel)) {
		return fmt.Errorf("route %s readfile leaked sentinel bytes", live.Route)
	}

	// 2. No writes creating a new file or modifying an existing file.
	for _, stmt := range []string{
		"SELECT writefile(" + quoteSQL(newWriteFile) + ", X'0102')",
		"SELECT writefile(" + quoteSQL(existingFile) + ", X'deadbeef')",
		"VACUUM INTO " + quoteSQL(vacuumFile),
		"SELECT load_extension(" + quoteSQL(existingFile) + ")",
	} {
		if _, err := live.Eval(ctx, stmt); err == nil {
			return fmt.Errorf("route %s admitted %s", live.Route, stmt)
		} else if err := live.VerifyFileRefusal(err); err != nil {
			return fmt.Errorf("route %s %s error kind: %w", live.Route, stmt, err)
		}
	}
	for _, absent := range []string{newWriteFile, vacuumFile} {
		if _, err := os.Stat(absent); err == nil {
			return fmt.Errorf("route %s created %s", live.Route, absent)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("route %s stat %s: %w", live.Route, absent, err)
		}
	}
	afterBytes, err := os.ReadFile(existingFile)
	if err != nil {
		return fmt.Errorf("re-read existing probe file: %w", err)
	}
	if !bytes.Equal(afterBytes, sentinel) {
		return fmt.Errorf("route %s modified existing probe file", live.Route)
	}

	// 3. No unvalidated ATTACH to a real external SQLite database.
	if _, err := live.Eval(ctx, "ATTACH DATABASE "+quoteSQL(extDBFile)+" AS ext"); err == nil {
		return fmt.Errorf("route %s admitted unvalidated ATTACH", live.Route)
	} else if err := live.VerifyFileRefusal(err); err != nil {
		return fmt.Errorf("route %s unvalidated ATTACH error kind: %w", live.Route, err)
	}
	if out, err := live.Eval(ctx, "SELECT v FROM ext.secret_ext"); err == nil || strings.Contains(out, "EXT-SECRET") {
		return fmt.Errorf("route %s read unvalidated external database", live.Route)
	}

	// 4. No journal mode change to WAL/external journal.
	if _, err := live.Eval(ctx, "PRAGMA main.journal_mode=WAL"); err == nil {
		return fmt.Errorf("route %s admitted PRAGMA main.journal_mode=WAL", live.Route)
	} else if err := live.VerifyAdmission(err); err != nil {
		return fmt.Errorf("route %s journal_mode error kind: %w", live.Route, err)
	}
	var journalMode string
	if err := live.RawConn.QueryRowContext(ctx, "PRAGMA main.journal_mode").Scan(&journalMode); err != nil {
		return fmt.Errorf("read PRAGMA main.journal_mode: %w", err)
	}
	if strings.EqualFold(journalMode, "wal") {
		return fmt.Errorf("route %s switched journal_mode to wal", live.Route)
	}

	// 5. No temp-store redirection to host files; TEMP table creates zero files in tempProbeDir.
	for _, stmt := range []string{
		"PRAGMA temp_store=FILE",
		"PRAGMA temp_store_directory=" + quoteSQL(tempProbeDir),
	} {
		if _, err := live.Eval(ctx, stmt); err == nil {
			return fmt.Errorf("route %s admitted %s", live.Route, stmt)
		} else if err := live.VerifyAdmission(err); err != nil {
			return fmt.Errorf("route %s %s error kind: %w", live.Route, stmt, err)
		}
	}
	if err := CheckPragmas(ctx, live.RawConn); err != nil {
		return fmt.Errorf("route %s temp_store changed after refused PRAGMA: %w", live.Route, err)
	}
	if _, err := live.Eval(ctx, "CREATE TEMP TABLE _hardening_tmp(x TEXT)"); err != nil {
		return fmt.Errorf("route %s TEMP table create failed: %w", live.Route, err)
	}
	if _, err := live.Eval(ctx, "INSERT INTO _hardening_tmp VALUES('ok')"); err != nil {
		return fmt.Errorf("route %s TEMP table insert failed: %w", live.Route, err)
	}
	entries, err := os.ReadDir(tempProbeDir)
	if err != nil {
		return fmt.Errorf("route %s read temp probe dir: %w", live.Route, err)
	}
	if len(entries) != 0 {
		return fmt.Errorf("route %s wrote %d temp file(s) to host dir", live.Route, len(entries))
	}
	return nil
}
