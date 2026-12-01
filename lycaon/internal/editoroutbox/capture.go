package editoroutbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Capture copies only the frames published by each document's current header.
// The caller holds the native store lock and owns an empty staging directory.
func Capture(ctx context.Context, root, target string, recordFile func(string) error) error {
	if err := Validate(ctx, root); err != nil {
		return err
	}
	source := filepath.Join(root, Directory())
	entries, err := os.ReadDir(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		src := filepath.Join(source, entry.Name())
		dst := filepath.Join(target, Directory(), entry.Name())
		if err := captureDocument(ctx, src, dst, recordFile); err != nil {
			return err
		}
	}
	return nil
}

func captureDocument(ctx context.Context, source, target string, recordFile func(string) error) error {
	raw, err := os.ReadFile(filepath.Join(source, format.Header))
	if errors.Is(err, os.ErrNotExist) {
		return nil // No published transaction.
	}
	if err != nil {
		return err
	}
	var h header
	if err := json.Unmarshal(raw, &h); err != nil {
		return err
	}
	in, err := os.Open(filepath.Join(source, h.Log))
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if err := os.MkdirAll(target, 0700); err != nil {
		return err
	}
	logPath := filepath.Join(target, h.Log)
	out, err := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	var offset int64
	for i, frame := range h.Frames {
		if err := ctx.Err(); err != nil {
			return err
		}
		if frame.Length > format.MaxDocumentBytes-offset {
			return fmt.Errorf("editor backup exceeds document limit")
		}
		if _, err := io.CopyN(out, io.NewSectionReader(in, frame.Offset, frame.Length), frame.Length); err != nil {
			return err
		}
		h.Frames[i].Offset = offset
		offset += frame.Length
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := recordFile(logPath); err != nil {
		return err
	}
	h.LogBytes = offset
	raw, err = json.Marshal(h)
	if err != nil {
		return err
	}
	headerPath := filepath.Join(target, format.Header)
	if err := os.WriteFile(headerPath, raw, 0600); err != nil {
		return err
	}
	return recordFile(headerPath)
}
