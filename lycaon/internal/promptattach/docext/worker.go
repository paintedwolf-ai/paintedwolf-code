package docext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	execpkg "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/promptattach/attacherr"
	"github.com/lycaon/lycaon/internal/promptattach/docformat"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/tsawler/tabula"
)

const (
	workerArg         = "__pw_document_extract_worker__"
	workerRequestName = "request.json"
	workerDocument    = "document"
)

type workerRequest struct {
	Format       docformat.Format
	DocumentPath string
	Input        boundedRequest
}

type workerResponse struct {
	Result       Result
	ErrorCode    string
	ErrorMessage string
	ErrorLimit   attacherr.Limit
}

func init() {
	if len(os.Args) == 2 && os.Args[1] == workerArg {
		os.Exit(runExtractionWorker(os.Stdin))
	}
}

func extractInWorker(ctx context.Context, format docformat.Format, req boundedRequest) (Result, error) {
	executable, err := os.Executable()
	if err != nil {
		return Result{}, attacherr.Unsupported("document worker is unavailable")
	}
	workerDir, err := os.MkdirTemp("", "pw-document-worker-*")
	if err != nil {
		return Result{}, attacherr.Unsupported("document worker staging is unavailable")
	}
	defer func() { _ = os.RemoveAll(workerDir) }()
	requestPath := filepath.Join(workerDir, workerRequestName)
	documentPath := filepath.Join(workerDir, workerDocument+docformat.Ext(format))
	if err := os.WriteFile(documentPath, req.Bytes, 0o600); err != nil {
		return Result{}, attacherr.Unsupported("document worker staging is unavailable")
	}
	if err := writeWorkerRequest(requestPath, workerRequest{Format: format, DocumentPath: documentPath, Input: req}); err != nil {
		return Result{}, attacherr.Unsupported("document worker request could not be encoded")
	}
	requestLocation := fseffect.Location{Root: workerDir, Rel: workerRequestName}
	output, exitCode, runErr := execpkg.Run(ctx, executable, []string{workerArg}, execpkg.ExecOpts{
		Launch:    execpkg.HostLaunch("document_extract_worker"),
		NoTimeout: true,
		// JSON writes a control character as six bytes.
		MaxOutputBytes: 6*req.Bounds.MaxExtractedBytes + 64<<10,
		Stdin:          &execpkg.StdinSpec{From: &requestLocation},
		AppendEnv: []string{
			"GOMEMLIMIT=" + strconv.FormatInt(req.Bounds.MaxWorkerMemoryBytes, 10) + "B",
			"GOMAXPROCS=2",
			"TMPDIR=" + workerDir,
			"TMP=" + workerDir,
			"TEMP=" + workerDir,
		},
	})
	if errors.Is(runErr, execpkg.ErrOutputTruncated) {
		return Result{}, attacherr.TooLarge("document worker output exceeded its boundary")
	}
	if runErr != nil || exitCode != 0 {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return Result{}, attacherr.TooLarge("document parser exceeded its resource boundary")
	}
	var response workerResponse
	if err := json.NewDecoder(bytes.NewReader(output)).Decode(&response); err != nil {
		return Result{}, attacherr.Unsupported("document worker returned an invalid response")
	}
	if response.ErrorCode != "" {
		switch response.ErrorCode {
		case attacherr.CodeTooLarge:
			return Result{}, attacherr.OverLimit(response.ErrorLimit, response.ErrorMessage)
		default:
			return Result{}, attacherr.Unsupported(response.ErrorMessage)
		}
	}
	return response.Result, nil
}

func writeWorkerRequest(path string, request workerRequest) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	encodeErr := json.NewEncoder(f).Encode(request)
	closeErr := f.Close()
	return errors.Join(encodeErr, closeErr)
}

func runExtractionWorker(input io.Reader) int {
	var request workerRequest
	if err := json.NewDecoder(input).Decode(&request); err != nil {
		return 2
	}
	if err := applyWorkerMemoryLimit(request.Input.Bounds.MaxWorkerMemoryBytes); err != nil {
		return 2
	}
	result, err := extractBuiltInDirect(request)
	response := workerResponse{Result: result.bounded(request.Input.Bounds.MaxExtractedBytes)}
	if err != nil {
		response.ErrorCode = attacherr.CodeOf(err)
		if response.ErrorCode == "" {
			response.ErrorCode = attacherr.CodeUnsupported
		}
		var typed *attacherr.Error
		if errors.As(err, &typed) {
			response.ErrorMessage, response.ErrorLimit = typed.Message, typed.Limit
		} else {
			response.ErrorMessage = err.Error()
		}
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(response); err != nil {
		return 3
	}
	return 0
}

func extractBuiltInDirect(request workerRequest) (Result, error) {
	format, req := request.Format, request.Input
	switch format {
	case docformat.PDF, docformat.DOCX, docformat.XLSX, docformat.PPTX, docformat.ODT:
		return extractTabulaDirect(format, req, request.DocumentPath)
	case docformat.ODS, docformat.ODP, docformat.RTF:
		raw, err := os.ReadFile(request.DocumentPath)
		if err != nil {
			return Result{}, attacherr.Unsupported("could not read the staged document")
		}
		req.Bytes = raw
		if format == docformat.RTF {
			return extractRTFDirect(req)
		}
		return extractODFDirect(format, req)
	default:
		return Result{}, attacherr.Unsupported("document worker does not support this format")
	}
}

func extractTabulaDirect(format docformat.Format, req boundedRequest, path string) (Result, error) {
	ex := tabula.Open(path)
	count, err := ex.PageCount()
	if err != nil {
		return Result{}, attacherr.Unsupported("document extract failed")
	}
	maxUnits := req.Bounds.MaxPages
	if format == docformat.PPTX {
		maxUnits = req.Bounds.MaxSlides
	}
	read := count
	if count > maxUnits {
		if format != docformat.PDF || !req.LeadingPages {
			return Result{}, overUnits(count, maxUnits)
		}
		read = maxUnits
		ex = ex.PageRange(1, read)
	}
	text, _, err := ex.Text()
	if err != nil {
		return Result{}, attacherr.Unsupported("document extract failed")
	}
	text = strings.TrimSpace(text)
	scanned := text == "" && (format == docformat.PDF || format == docformat.PPTX)
	return Result{Text: text, UnitCount: count, UnitsRead: read, ScannedNoText: scanned}, nil
}

func overUnits(found, allowed int) error {
	return attacherr.OverLimit(attacherr.Limit{Kind: attacherr.LimitUnits, Allowed: int64(allowed), Found: int64(found)}, "document exceeds page/slide cap")
}

// bounded cuts the text to maxBytes.
func (r Result) bounded(maxBytes int) Result {
	if maxBytes > 0 && len(r.Text) > maxBytes {
		r.Text, r.TextCut = runeclamp.CutBytes(r.Text, maxBytes), true
	}
	return r
}
