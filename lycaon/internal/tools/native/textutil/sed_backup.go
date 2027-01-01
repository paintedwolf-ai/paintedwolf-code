package textutil

import (
	"errors"
	"io"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools/native/nativeutility"
)

// sedBackup keeps the original staged backup and optional replay spool through
// publication. Seekable captures replay their original verified descriptor.
type sedBackup struct {
	stage   commandprogram.StagedOutput
	replay  io.ReadCloser
	spool   *scratch.ByteSpool
	working func()
	room    *tooloutput.Room
}

func (b *sedBackup) Close() error {
	var err error
	if b.spool != nil {
		err = b.spool.Close()
		b.spool = nil
	}
	if b.room != nil {
		b.room.Close()
		b.room = nil
	}
	if b.working != nil {
		b.working()
		b.working = nil
	}
	b.replay = nil
	return err
}

type admittedSpoolWriter struct {
	room *tooloutput.Room
	dst  io.Writer
	size int64
}

func (w *admittedSpoolWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := w.room.Grow(w.size + int64(len(p))); err != nil {
		return 0, err
	}
	n, err := w.dst.Write(p)
	w.size += int64(n)
	return n, err
}

func (r *sedRun) prepareBackup(operand commandprogram.Field, original io.ReadCloser, suffix string) (*sedBackup, error) {
	inv := r.inv
	release, err := inv.ports.Memory.Reserve(inv.ctx, (64<<10)+256)
	if err != nil {
		return nil, err
	}
	backup := &sedBackup{working: release, replay: original}
	backup.stage, err = inv.openDestination(commandprogram.Field{Value: backupName(operand.Value, suffix), Span: operand.Span}, false)
	if err != nil {
		return backup, err
	}
	out := io.Writer(nativeutility.NewOutput(inv.ctx, backup.stage, "stream_bytes", inv.limit("stream_bytes")))
	seek, seekable := original.(io.Seeker)
	if !seekable {
		if inv.ports.Admission == nil {
			return backup, errors.New("sed backup replay requires program spill admission")
		}
		backup.room = tooloutput.NewSpillRoom(inv.ctx, inv.ports.Admission)
		backup.spool, err = scratch.NewByteSpool()
		if err != nil {
			return backup, err
		}
		spoolOut := &admittedSpoolWriter{room: backup.room, dst: backup.spool}
		out = io.MultiWriter(out, nativeutility.NewOutput(inv.ctx, spoolOut, "spill_bytes", inv.limit("spill_bytes")))
	}
	chunk := make([]byte, 64<<10)
	if _, err := io.CopyBuffer(out, original, chunk); err != nil {
		return backup, err
	}
	if seekable {
		_, err = seek.Seek(0, io.SeekStart)
		return backup, err
	}
	reader, err := backup.spool.Reader()
	if err != nil {
		return backup, err
	}
	backup.replay = io.NopCloser(reader)
	return backup, nil
}
