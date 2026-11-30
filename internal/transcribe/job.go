package transcribe

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"mime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AIShie-Education/AIShie-Core/internal/apperr"
	"github.com/AIShie-Education/AIShie-Core/internal/db/dbq"
	"github.com/AIShie-Education/AIShie-Core/internal/pdfcut"
)

const (
	MaxFileBytes      int64 = 64 << 20
	maxRawSliceBytes        = 45 << 20
	MaxPDFPages             = 500
	defaultChunkPages       = 15
	heartbeatEvery          = 90 * time.Second
	jobTimeout              = 45 * time.Minute
	chunkTimeout            = 240 * time.Second
	inspectTimeout          = 20 * time.Second
	maxChunkAttempts        = 3
)

const (
	JobRunning   = "running"
	JobSucceeded = "succeeded"
	JobFailed    = "failed"
	JobSkipped   = "skipped"

	ReasonTooLarge          = "too_large"
	ReasonTooManyPages      = "too_many_pages"
	ReasonUnsupportedFormat = "unsupported_format"
	ReasonEncrypted         = "encrypted"
	ReasonEmpty             = "empty"
	ReasonInvalidPDF        = "invalid_pdf"
	ReasonFetchFailed       = "fetch_failed"
	ReasonModelError        = "model_error"
	ReasonLeaseLost         = "lease_lost"
	ReasonInterrupted       = "interrupted"
)

var errFileTooLarge = errors.New("transcribe: file exceeds max bytes")

type dropCause struct{ reason string }

func (d dropCause) Error() string { return "transcribe: " + d.reason }

type jobItem struct {
	VersionID   uuid.UUID
	FileID      uuid.UUID
	DocumentID  uuid.UUID
	CourseID    uuid.UUID
	LeaseID     uuid.UUID
	Attempts    int32
	Filename    string
	StorageKey  string
	ContentType string
	ByteSize    int64
}

type jobStore interface {
	InsertJob(ctx context.Context, item jobItem, provider, model *string, now time.Time) (uuid.UUID, error)
	RenewLease(ctx context.Context, versionID, fileID, leaseID uuid.UUID, until, now time.Time) error
	TouchJob(ctx context.Context, jobID uuid.UUID, now time.Time) error
	FinishJob(ctx context.Context, arg dbq.FinishDocumentTranscriptionJobParams) error
	ReadBlob(ctx context.Context, key string, limit int64) ([]byte, error)
}

type job struct {
	item     jobItem
	cfg      activeRuntimeConfig
	store    jobStore
	runner   Runner
	complete CompletionFunc
	log      *slog.Logger
	now      func() time.Time

	mu              sync.Mutex
	jobID           uuid.UUID
	pages           *int32
	chunks          int32
	inputTokens     int64
	outputTokens    int64
	reasoningTokens int64
	costPUSD        int64
	unpricedChunks  int32
}

type outcome struct {
	textStatus string // done | failed | skipped
	jobState   string // succeeded | failed | skipped
	body       *string
	pages      *int32
	model      *string
	errorCode  string
	errorMsg   string
	dropOnly   bool
}

func (j *job) run(ctx context.Context) {
	if j.item.LeaseID == uuid.Nil {
		j.log.Warn("transcription claim had nil lease_id", "version", j.item.VersionID, "file", j.item.FileID)
		return
	}

	providerPtr := &j.cfg.provider
	modelPtr := &j.cfg.modelID
	if isPlainTextMIME(mediaTypeOnly(j.item.ContentType)) {
		providerPtr = nil
		tf := TextFileModel
		modelPtr = &tf
	}

	start := j.now().UTC()
	insCtx, insCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	id, insErr := j.store.InsertJob(insCtx, j.item, providerPtr, modelPtr, start)
	insCancel()
	if insErr != nil {
		j.log.Warn("insert transcription job row failed", "version", j.item.VersionID, "file", j.item.FileID, "err", insErr)
	}
	j.jobID = id

	workCtx, cancelTimeout := context.WithTimeoutCause(ctx, jobTimeout, dropCause{ReasonInterrupted})
	defer cancelTimeout()
	workCtx, cancelDrop := context.WithCancelCause(workCtx)
	defer cancelDrop(nil)

	hbCtx, stopHB := context.WithCancel(workCtx)
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		j.heartbeat(hbCtx, cancelDrop)
	}()

	res := j.process(workCtx)
	stopHB()
	<-hbDone

	var dc dropCause
	if cause := context.Cause(workCtx); errors.As(cause, &dc) {
		res = outcome{jobState: JobFailed, errorCode: dc.reason, errorMsg: "worker stopped or lost lease", dropOnly: true}
	} else if workCtx.Err() != nil && res.jobState == "" {
		res = outcome{jobState: JobFailed, errorCode: ReasonInterrupted, errorMsg: "worker interrupted", dropOnly: true}
	}

	if !res.dropOnly && res.textStatus != "" {
		res = j.commitText(workCtx, res)
	}
	j.finishJob(res)
}

func (j *job) heartbeat(ctx context.Context, drop context.CancelCauseFunc) {
	t := time.NewTicker(heartbeatEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := j.now().UTC()
		if err := j.store.RenewLease(ctx, j.item.VersionID, j.item.FileID, j.item.LeaseID, now.Add(claimLease), now); err != nil {
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, pgx.ErrNoRows) {
				drop(dropCause{ReasonLeaseLost})
				return
			}
			j.log.Warn("renew text lease failed", "version", j.item.VersionID, "file", j.item.FileID, "err", err)
			continue
		}
		if j.jobID != uuid.Nil {
			_ = j.store.TouchJob(ctx, j.jobID, now)
		}
	}
}

func (j *job) process(ctx context.Context) outcome {
	if j.item.ByteSize > MaxFileBytes {
		return skippedOutcome(ReasonTooLarge, "file exceeds 64 MiB transcription limit")
	}
	data, err := j.store.ReadBlob(ctx, j.item.StorageKey, MaxFileBytes)
	if err != nil {
		if ctx.Err() != nil {
			return outcome{jobState: JobFailed, errorCode: ReasonInterrupted, errorMsg: "worker interrupted", dropOnly: true}
		}
		if errors.Is(err, errFileTooLarge) {
			return skippedOutcome(ReasonTooLarge, "file exceeds 64 MiB transcription limit")
		}
		j.log.Warn("failed to open blob for transcription", "version", j.item.VersionID, "file", j.item.FileID, "err", err)
		return failedOutcome(ReasonFetchFailed, "stored file could not be read")
	}

	switch classifyFile(j.item.ContentType, data) {
	case kindPlainText:
		return j.ingestText(data)
	case kindPDF:
		return j.transcribePDF(ctx, data)
	default:
		return skippedOutcome(ReasonUnsupportedFormat, "unsupported file format")
	}
}

func (j *job) ingestText(data []byte) outcome {
	trimmed := bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	if bytes.IndexByte(trimmed, 0) >= 0 {
		return skippedOutcome(ReasonUnsupportedFormat, "binary file cannot be ingested as plain text")
	}
	text := strings.ReplaceAll(string(trimmed), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.ToValidUTF8(text, "")
	if strings.TrimSpace(text) == "" {
		return skippedOutcome(ReasonEmpty, "text file contains no text")
	}
	text = Fit(text, MaxTextBytes)
	pages := int32(1)
	model := TextFileModel
	j.setPages(pages)
	return outcome{
		textStatus: "done",
		jobState:   JobSucceeded,
		body:       &text,
		pages:      &pages,
		model:      &model,
	}
}

func (j *job) transcribePDF(ctx context.Context, data []byte) outcome {
	ictx, icancel := context.WithTimeout(ctx, inspectTimeout)
	info, err := pdfcut.Inspect(ictx, data)
	icancel()
	if err != nil {
		switch {
		case errors.Is(err, pdfcut.ErrEncrypted):
			return skippedOutcome(ReasonEncrypted, "PDF requires a user password")
		case errors.Is(err, pdfcut.ErrLimit):
			return skippedOutcome(ReasonTooManyPages, "PDF exceeds page or complexity limits")
		default:
			return failedOutcome(ReasonInvalidPDF, "PDF could not be parsed")
		}
	}
	if info.Pages < 1 {
		return failedOutcome(ReasonInvalidPDF, "PDF contains no pages")
	}
	if info.Pages > MaxPDFPages {
		return skippedOutcome(ReasonTooManyPages, fmt.Sprintf("PDF has %d pages; maximum is %d", info.Pages, MaxPDFPages))
	}

	pages := int32(info.Pages)
	j.setPages(pages)

	var combined strings.Builder
	for first := 1; first <= info.Pages; first += defaultChunkPages {
		last := min(first+defaultChunkPages-1, info.Pages)
		part, oErr := j.transcribeRange(ctx, data, info.Pages, info.Encrypted, first, last)
		if oErr != nil {
			if ctx.Err() != nil {
				return outcome{jobState: JobFailed, errorCode: ReasonInterrupted, errorMsg: "worker interrupted", dropOnly: true}
			}
			if oErr.skip {
				return skippedOutcome(oErr.code, oErr.msg)
			}
			return failedOutcome(oErr.code, oErr.msg)
		}
		if part != "" {
			if combined.Len() > 0 {
				combined.WriteString("\n\n")
			}
			combined.WriteString(part)
		}
	}

	body := Fit(strings.TrimSpace(combined.String()), MaxTextBytes)
	if strings.TrimSpace(body) == "" {
		return failedOutcome(ReasonEmpty, "model returned no transcribed text")
	}
	model := j.cfg.modelID
	return outcome{
		textStatus: "done",
		jobState:   JobSucceeded,
		body:       &body,
		pages:      &pages,
		model:      &model,
	}
}

type chunkError struct {
	code string
	msg  string
	skip bool
}

func (j *job) transcribeRange(ctx context.Context, pdfData []byte, totalPages int, encrypted bool, first, last int) (string, *chunkError) {
	halves := func() (string, *chunkError) {
		mid := (first + last) / 2
		left, err := j.transcribeRange(ctx, pdfData, totalPages, encrypted, first, mid)
		if err != nil {
			return "", err
		}
		right, err := j.transcribeRange(ctx, pdfData, totalPages, encrypted, mid+1, last)
		if err != nil {
			return "", err
		}
		if left == "" {
			return right, nil
		}
		if right == "" {
			return left, nil
		}
		return left + "\n\n" + right, nil
	}

	sliceBytes := pdfData
	if encrypted || first != 1 || last != totalPages {
		sctx, scancel := context.WithTimeout(ctx, inspectTimeout)
		sliced, err := pdfcut.Slice(sctx, pdfData, first, last)
		scancel()
		if err != nil {
			switch {
			case errors.Is(err, pdfcut.ErrEncrypted):
				return "", &chunkError{code: ReasonEncrypted, msg: "PDF requires a user password", skip: true}
			case errors.Is(err, pdfcut.ErrLimit):
				return "", &chunkError{code: ReasonTooManyPages, msg: "PDF slice exceeded limits", skip: true}
			default:
				return "", &chunkError{code: ReasonInvalidPDF, msg: "failed to extract PDF page slice"}
			}
		}
		sliceBytes = sliced
	}

	if len(sliceBytes) > maxRawSliceBytes {
		if last > first {
			return halves()
		}
		return "", &chunkError{code: ReasonTooLarge, msg: "single PDF page exceeds size limit", skip: true}
	}

	req := TranscribeRequest{
		SystemPrompt: SystemPrompt,
		UserPrompt:   UserPrompt(j.item.Filename, first, last, totalPages),
		PDFBase64:    base64.StdEncoding.EncodeToString(sliceBytes),
		Filename:     fmt.Sprintf("pages-%d-%d.pdf", first, last),
		Model:        j.cfg.model,
		TimeoutMS:    int64(chunkTimeout / time.Millisecond),
	}

	var lastErr *chunkError
	for attempt := 1; attempt <= maxChunkAttempts; attempt++ {
		if attempt > 1 {
			backoff := time.Duration(attempt-1) * 1500 * time.Millisecond
			select {
			case <-ctx.Done():
				return "", &chunkError{code: ReasonInterrupted, msg: "worker interrupted"}
			case <-time.After(backoff):
			}
		}

		cctx, ccancel := context.WithTimeout(ctx, chunkTimeout+15*time.Second)
		res, err := j.runner.Transcribe(cctx, req)
		ccancel()
		if res != nil {
			j.addResult(res)
		}

		if err == nil {
			cleaned := Clean(res.Text, first)
			if res.FinishReason == "length" && last > first {
				return halves()
			}
			if cleaned != "" && !HasTooLongLine(cleaned, MaxSingleLineBytes) {
				return cleaned, nil
			}
			lastErr = &chunkError{code: ReasonModelError, msg: "model returned malformed or empty page text"}
			continue
		}

		if ctx.Err() != nil {
			return "", &chunkError{code: ReasonInterrupted, msg: "worker interrupted"}
		}

		var re *RuntimeError
		if errors.As(err, &re) {
			if (re.Kind == "context_overflow" || re.Kind == "timeout") && last > first {
				return halves()
			}
			lastErr = &chunkError{
				code: safeErrorCode(re.Kind),
				msg:  ClipRunes(re.Message, 300),
			}
			if !re.Retryable || re.Kind == "auth" || re.Kind == "bad_request" || re.Kind == "content_filter" {
				return "", lastErr
			}
			continue
		}

		lastErr = &chunkError{code: ReasonModelError, msg: "transcription runtime call failed"}
	}

	if last > first {
		return halves()
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", &chunkError{code: ReasonModelError, msg: "transcription failed"}
}

func (j *job) commitText(ctx context.Context, res outcome) outcome {
	comp := Completion{
		VersionID: j.item.VersionID,
		FileID:    j.item.FileID,
		LeaseID:   j.item.LeaseID,
		Status:    res.textStatus,
		Body:      res.body,
		Pages:     res.pages,
		Model:     res.model,
	}
	if res.textStatus != "done" {
		reason := res.errorCode
		if reason == "" {
			reason = ReasonModelError
		}
		comp.Reason = &reason
	}
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	err := j.complete(commitCtx, comp)
	if err == nil {
		return res
	}
	var ae *apperr.Error
	if errors.As(err, &ae) {
		j.log.Info("transcription completion ignored due to state change", "version", j.item.VersionID, "file", j.item.FileID, "err", ae.Message)
		return outcome{jobState: JobFailed, errorCode: ReasonLeaseLost, errorMsg: ClipRunes(ae.Message, 300), dropOnly: true}
	}
	j.log.Warn("transcription completion write failed", "version", j.item.VersionID, "file", j.item.FileID, "err", err)
	return outcome{jobState: JobFailed, errorCode: ReasonModelError, errorMsg: "failed to store transcription result", dropOnly: true}
}

func (j *job) finishJob(res outcome) {
	if j.jobID == uuid.Nil {
		return
	}
	j.mu.Lock()
	pages := j.pages
	chunks := j.chunks
	inTok := j.inputTokens
	outTok := j.outputTokens
	reasonTok := j.reasoningTokens
	costPUSD := j.costPUSD
	unpricedChunks := j.unpricedChunks
	j.mu.Unlock()

	if res.pages != nil {
		pages = res.pages
	}
	state := res.jobState
	if state == "" {
		state = JobFailed
	}
	var codePtr, msgPtr *string
	if state == JobFailed || state == JobSkipped {
		c := res.errorCode
		if c == "" {
			c = ReasonModelError
		}
		c = ClipRunes(c, 64)
		codePtr = &c
		if m := ClipRunes(res.errorMsg, 500); m != "" {
			msgPtr = &m
		}
	}
	fctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := j.store.FinishJob(fctx, dbq.FinishDocumentTranscriptionJobParams{
		State:           state,
		Pages:           pages,
		Chunks:          &chunks,
		InputTokens:     inTok,
		OutputTokens:    outTok,
		ReasoningTokens: reasonTok,
		CostPusd:        costPUSD,
		UnpricedChunks:  unpricedChunks,
		ErrorCode:       codePtr,
		ErrorMessage:    msgPtr,
		Now:             j.now().UTC(),
		ID:              j.jobID,
	}); err != nil {
		j.log.Warn("finish transcription job row failed", "job", j.jobID, "err", err)
	}
}

func (j *job) setPages(n int32) {
	j.mu.Lock()
	j.pages = &n
	j.mu.Unlock()
}

func (j *job) addResult(res *TranscribeResult) {
	u := res.Usage
	j.mu.Lock()
	j.chunks++
	j.inputTokens += u.Input + u.CacheRead + u.CacheWrite
	j.outputTokens += u.Output
	j.reasoningTokens += u.Reasoning
	if res.CostPUSD > 0 {
		if j.costPUSD > math.MaxInt64-res.CostPUSD {
			j.costPUSD = math.MaxInt64
		} else {
			j.costPUSD += res.CostPUSD
		}
	}
	if !res.Priced && j.unpricedChunks < math.MaxInt32 {
		j.unpricedChunks++
	}
	j.mu.Unlock()
}

type fileKind int

const (
	kindUnsupported fileKind = iota
	kindPlainText
	kindPDF
)

func classifyFile(contentType string, data []byte) fileKind {
	mt := mediaTypeOnly(contentType)
	switch {
	case mt == "application/pdf":
		return kindPDF
	case isPlainTextMIME(mt):
		return kindPlainText
	case mt == "" || mt == "application/octet-stream":
		if bytes.HasPrefix(data, []byte("%PDF-")) {
			return kindPDF
		}
		if looksPlainText(data) {
			return kindPlainText
		}
	}
	return kindUnsupported
}

func mediaTypeOnly(ct string) string {
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return ""
	}
	return strings.ToLower(mt)
}

func nonEmptyMediaType(ct string) string {
	if mt := mediaTypeOnly(ct); mt != "" {
		return mt
	}
	return "application/octet-stream"
}

func isPlainTextMIME(mt string) bool {
	switch mt {
	case "text/plain", "text/markdown", "text/x-markdown", "text/csv":
		return true
	}
	return false
}

func looksPlainText(data []byte) bool {
	trimmed := bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	if len(trimmed) == 0 || !utf8.Valid(trimmed) {
		return false
	}
	for _, b := range trimmed {
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' && b != '\f' {
			return false
		}
	}
	return true
}

func safeErrorCode(kind string) string {
	switch kind {
	case "rate_limited", "overloaded", "auth", "bad_request", "context_overflow", "content_filter", "server", "network", "timeout":
		return kind
	default:
		return ReasonModelError
	}
}

func skippedOutcome(code, msg string) outcome {
	return outcome{
		textStatus: "skipped",
		jobState:   JobSkipped,
		errorCode:  code,
		errorMsg:   msg,
	}
}

func failedOutcome(code, msg string) outcome {
	return outcome{
		textStatus: "failed",
		jobState:   JobFailed,
		errorCode:  code,
		errorMsg:   msg,
	}
}
