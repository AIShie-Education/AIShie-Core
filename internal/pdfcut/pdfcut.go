// Package pdfcut inspects PDFs and extracts contiguous page ranges without
// invoking external binaries. All parsing and decompression are bounded by
// context deadlines and memory/object limits so malformed or hostile PDFs
// fail safely.
package pdfcut

import (
	"bytes"
	"context"
	"errors"
	"fmt"
)

var (
	// ErrNotPDF reports that the input does not begin with a PDF header.
	ErrNotPDF = errors.New("pdfcut: not a PDF")
	// ErrCorrupt reports a damaged or unreadable PDF structure.
	ErrCorrupt = errors.New("pdfcut: corrupt PDF")
	// ErrEncrypted reports a PDF encrypted with a user password or unsupported handler.
	ErrEncrypted = errors.New("pdfcut: PDF requires a password")
	// ErrLimit reports that the PDF exceeds configured parsing or decompression limits.
	ErrLimit = errors.New("pdfcut: PDF exceeds limits")
)

// Limits bound what reading or slicing one PDF may spend.
type Limits struct {
	MaxInflated int64
	MaxEntry    int64
	MaxDepth    int
	MaxTokens   int
	MaxParts    int
	MaxObjects  int
}

// DefaultLimits returns conservative resource limits suitable for course documents.
func DefaultLimits() Limits {
	return Limits{
		MaxInflated: 96 << 20,
		MaxEntry:    32 << 20,
		MaxDepth:    256,
		MaxTokens:   8_000_000,
		MaxParts:    2000,
		MaxObjects:  500_000,
	}
}

// Info describes a parsed PDF's page count and encryption state.
type Info struct {
	Pages     int
	Encrypted bool
}

// Inspect validates data as a PDF and returns its page count and encryption flag.
// Files with an empty user password (owner-restrictions only) succeed with
// Encrypted=true; files requiring a password return ErrEncrypted.
func Inspect(ctx context.Context, data []byte) (Info, error) {
	return inspectWithLimits(ctx, data, DefaultLimits())
}

func inspectWithLimits(ctx context.Context, data []byte, lim Limits) (info Info, err error) {
	if !isPDF(data) {
		return Info{}, ErrNotPDF
	}
	defer recoverCorrupt(&info, &err)
	d, err := openPDF(data, newBudget(ctx, lim))
	if err != nil {
		return Info{}, mapError(err)
	}
	_, total := d.pages(lim.MaxParts + 1)
	if d.err != nil {
		return Info{}, mapError(d.err)
	}
	if total < 1 {
		return Info{}, fmt.Errorf("%w: PDF has no pages", ErrCorrupt)
	}
	return Info{Pages: total, Encrypted: d.crypt != nil}, nil
}

// Slice returns a standalone valid PDF containing only the 1-based inclusive
// page range [first, last]. When selecting all pages of an unencrypted PDF,
// data is returned unchanged.
func Slice(ctx context.Context, data []byte, first, last int) ([]byte, error) {
	return sliceWithLimits(ctx, data, first, last, DefaultLimits())
}

func sliceWithLimits(ctx context.Context, data []byte, first, last int, lim Limits) (out []byte, err error) {
	if first < 1 || last < first {
		return nil, fmt.Errorf("%w: invalid page range %d..%d", ErrCorrupt, first, last)
	}
	if !isPDF(data) {
		return nil, ErrNotPDF
	}
	defer recoverCorrupt(&out, &err)
	d, err := openPDF(data, newBudget(ctx, lim))
	if err != nil {
		return nil, mapError(err)
	}
	pages, total := d.pages(max(last, lim.MaxParts))
	if d.err != nil {
		return nil, mapError(d.err)
	}
	if total < 1 {
		return nil, fmt.Errorf("%w: PDF has no pages", ErrCorrupt)
	}
	if last > total {
		last = total
	}
	if first > last {
		return nil, fmt.Errorf("%w: page range %d..%d outside 1..%d", ErrCorrupt, first, last, total)
	}
	if first == 1 && last == total && d.crypt == nil {
		return data, nil
	}
	if last > len(pages) {
		return nil, fmt.Errorf("%w: page %d past page limit %d", ErrLimit, last, len(pages))
	}
	res, err := d.buildSlice(pages[first-1 : last])
	if err != nil {
		return nil, mapError(err)
	}
	return res, nil
}

func recoverCorrupt[T any](_ *T, errp *error) {
	if r := recover(); r != nil {
		*errp = fmt.Errorf("%w: panic while reading PDF", ErrCorrupt)
	}
}

func mapError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrEncrypted), errors.Is(err, ErrLimit), errors.Is(err, ErrNotPDF), errors.Is(err, ErrCorrupt),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	default:
		return fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
}

func isPDF(data []byte) bool {
	return bytes.Contains(data[:min(len(data), 1024)], []byte("%PDF-"))
}

type budget struct {
	ctx      context.Context
	lim      Limits
	inflated int64
	tokens   int
}

func newBudget(ctx context.Context, lim Limits) *budget {
	d := DefaultLimits()
	if lim.MaxInflated <= 0 {
		lim.MaxInflated = d.MaxInflated
	}
	if lim.MaxEntry <= 0 {
		lim.MaxEntry = d.MaxEntry
	}
	lim.MaxEntry = min(lim.MaxEntry, lim.MaxInflated)
	if lim.MaxDepth <= 0 {
		lim.MaxDepth = d.MaxDepth
	}
	if lim.MaxTokens <= 0 {
		lim.MaxTokens = d.MaxTokens
	}
	if lim.MaxParts <= 0 {
		lim.MaxParts = d.MaxParts
	}
	if lim.MaxObjects <= 0 {
		lim.MaxObjects = d.MaxObjects
	}
	return &budget{ctx: ctx, lim: lim}
}

func (b *budget) inflate(n int64) error {
	b.inflated += n
	if b.inflated > b.lim.MaxInflated {
		return limitf("PDF decompresses to more than %d MiB", b.lim.MaxInflated>>20)
	}
	return nil
}

func (b *budget) left() int64 {
	return max(min(b.lim.MaxEntry, b.lim.MaxInflated-b.inflated), 0)
}

func (b *budget) tick() error {
	b.tokens++
	if b.tokens > b.lim.MaxTokens {
		return limitf("PDF holds more than %d elements", b.lim.MaxTokens)
	}
	if b.tokens&1023 == 0 {
		return b.alive()
	}
	return nil
}

func (b *budget) alive() error {
	if err := b.ctx.Err(); err != nil {
		return err
	}
	return nil
}

func limitf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrLimit, fmt.Sprintf(format, args...))
}

func malformedf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrCorrupt, fmt.Sprintf(format, args...))
}
