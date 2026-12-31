package app

import (
	"errors"
	"maps"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
)

// bindRecordWrites makes the workers relation writable through the services that
// the task and worker_cancel tools use.
func (b *serveBuilder) bindRecordWrites(rows *worker.WorkerRows) error {
	service, err := recordrelations.WriteService(recordrelations.Workers)
	if err != nil {
		return err
	}
	if err := b.sessions.Records.Bind(service, rows); err != nil {
		return err
	}
	b.execution.Host.Executor.Records.SetWrites(toolexecution.RecordWrites{
		Store:    b.sessions.Records,
		Profiles: b.execution.Host.Boundary,
		Current:  b.sessions.Manager.ToolContext.Current,
		Preparers: map[string]func(tools.ToolContext) recordcommits.Preparer{
			service: func(tc tools.ToolContext) recordcommits.Preparer {
				return worker.WorkerRowPreparer{Rows: rows, Tool: tc}
			},
		},
	})
	return nil
}

// validateWorkerRowTask uses the session's task schema before policy reads
// the arguments. The row alone may also set the worker's results bound.
func validateWorkerRowTask(view *catalogview.View, args map[string]any) error {
	if view == nil {
		return errors.New("session tool catalog unavailable")
	}
	if view.Unavailable != nil {
		return view.Unavailable
	}
	meta, ok := view.ToolSchemas.ToolMeta(toolcontract.ToolTask)
	if !ok || !tools.SchemaRequiresValidation(meta.ArgsSchema) {
		return errors.New("session task schema unavailable")
	}
	if _, set := args["results_ahead"]; set {
		args = maps.Clone(args)
		delete(args, "results_ahead")
	}
	if reject := tools.ValidateCallArguments(toolcontract.ToolTask, args, meta.ArgsSchema, tools.ToolContext{}); reject != nil {
		return reject
	}
	return nil
}
