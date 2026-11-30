package transcribe

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AIShie-Education/AIShie-Core/internal/auth"
	"github.com/AIShie-Education/AIShie-Core/internal/db/dbq"
)

func TestCleanAndFitAndTooLongLine(t *testing.T) {
	raw := "```markdown\r\nHello world\r\n```"
	got := Clean(raw, 3)
	want := "## 第 3 頁\n\nHello world"
	if got != want {
		t.Fatalf("Clean:\n got: %q\nwant: %q", got, want)
	}

	already := "## 第 4 頁\n\nSlide content"
	if Clean(already, 1) != already {
		t.Fatalf("Clean modified existing heading: %q", Clean(already, 1))
	}

	if Clean("   \n\t ", 1) != "" {
		t.Fatal("expected empty output on blank text")
	}

	longDoc := "## 第 1 頁\n\nFirst page.\n\n## 第 2 頁\n\n" + strings.Repeat("a", 80) + "\n\n## 第 3 頁\n\nThird."
	fitted := Fit(longDoc, 85)
	if len(fitted) > 85 {
		t.Fatalf("Fit exceeded limit: %d > 85 (%q)", len(fitted), fitted)
	}
	if !strings.Contains(fitted, TooLongLine) || !strings.Contains(fitted, "## 第 1 頁") || strings.Contains(fitted, "## 第 2 頁") {
		t.Fatalf("Fit cut at wrong boundary: %q", fitted)
	}

	if !HasTooLongLine("ok\n"+strings.Repeat("x", 9000), MaxSingleLineBytes) {
		t.Fatal("expected HasTooLongLine to trigger")
	}
	if HasTooLongLine("short line\nanother line", MaxSingleLineBytes) {
		t.Fatal("unexpected HasTooLongLine trigger")
	}
}

func TestValidateConfigAndEndpointSSRF(t *testing.T) {
	ctx := context.Background()
	strp := func(s string) *string { return &s }

	lookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "api.openai.com":
			return []netip.Addr{netip.MustParseAddr("104.18.0.1")}, nil
		case "internal.corp":
			return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
		default:
			return nil, fmt.Errorf("unknown host %s", host)
		}
	}

	vc, err := ValidateConfig(ctx, ConfigInput{
		Enabled:  true,
		Provider: strp("gemini"),
		Model:    strp("gemini-2.5-flash"),
	}, false, lookup)
	if err != nil {
		t.Fatalf("valid gemini config failed: %v", err)
	}
	if vc.Adapter == nil || *vc.Adapter != "gemini" || vc.Concurrency != DefaultConcurrency {
		t.Fatalf("unexpected defaults: %+v", vc)
	}

	// Bedrock requires region when enabled; non-bedrock rejects region.
	if _, err := ValidateConfig(ctx, ConfigInput{
		Enabled:  true,
		Provider: strp("bedrock"),
		Model:    strp("anthropic.claude-3-5-sonnet"),
	}, false, lookup); err == nil {
		t.Fatal("expected bedrock without region to fail")
	}
	if _, err := ValidateConfig(ctx, ConfigInput{
		Enabled:  false,
		Provider: strp("openai"),
		Adapter:  strp("openai_responses"),
		Model:    strp("gpt-4o-mini"),
		Region:   strp("us-east-1"),
	}, false, lookup); err == nil {
		t.Fatal("expected region on openai to fail")
	}

	// Private / loopback / non-HTTPS base URLs are rejected unless allowPrivate=true.
	for _, u := range []string{
		"http://api.openai.com/v1",
		"https://127.0.0.1/v1",
		"https://localhost:8080/v1",
		"https://169.254.169.254/latest",
		"https://internal.corp/v1",
	} {
		if _, err := ValidateEndpoint(ctx, u, false, lookup); err == nil {
			t.Fatalf("expected SSRF rejection for %s", u)
		}
	}
	if _, err := ValidateEndpoint(ctx, "http://127.0.0.1:9000/v1", true, lookup); err != nil {
		t.Fatalf("expected private endpoint to be allowed when allowPrivate=true: %v", err)
	}
}

type fakeJobStore struct {
	mu       sync.Mutex
	blobs    map[string][]byte
	started  dbq.InsertDocumentTranscriptionJobParams
	finished []dbq.FinishDocumentTranscriptionJobParams
}

func (f *fakeJobStore) InsertJob(_ context.Context, item jobItem, provider, model *string, _ time.Time) (uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = dbq.InsertDocumentTranscriptionJobParams{
		VersionID: item.VersionID,
		FileID:    item.FileID,
		Provider:  provider,
		Model:     model,
	}
	return uuid.New(), nil
}

func (f *fakeJobStore) RenewLease(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, time.Time, time.Time) error {
	return nil
}
func (f *fakeJobStore) TouchJob(context.Context, uuid.UUID, time.Time) error { return nil }
func (f *fakeJobStore) FinishJob(_ context.Context, arg dbq.FinishDocumentTranscriptionJobParams) error {
	f.mu.Lock()
	f.finished = append(f.finished, arg)
	f.mu.Unlock()
	return nil
}
func (f *fakeJobStore) ReadBlob(_ context.Context, key string, limit int64) ([]byte, error) {
	b, ok := f.blobs[key]
	if !ok {
		return nil, fmt.Errorf("missing blob %s", key)
	}
	if int64(len(b)) > limit {
		return nil, errFileTooLarge
	}
	return b, nil
}

func testPDF(t *testing.T, pageTexts []string) []byte {
	t.Helper()
	type obj struct {
		num  int
		body string
	}
	var objs []obj
	next := 1
	alloc := func() int { n := next; next++; return n }

	catNum := alloc()
	pagesNum := alloc()
	fontNum := alloc()
	objs = append(objs, obj{fontNum, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"})

	var kids []string
	for _, txt := range pageTexts {
		streamText := fmt.Sprintf("BT /F1 12 Tf 72 720 Td (%s) Tj ET", txt)
		var comp bytes.Buffer
		zw := zlib.NewWriter(&comp)
		_, _ = zw.Write([]byte(streamText))
		_ = zw.Close()

		cNum := alloc()
		objs = append(objs, obj{
			cNum,
			fmt.Sprintf("<< /Length %d /Filter /FlateDecode >>\nstream\n%s\nendstream", comp.Len(), comp.String()),
		})
		pNum := alloc()
		objs = append(objs, obj{
			pNum,
			fmt.Sprintf("<< /Type /Page /Parent %d 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>",
				pagesNum, fontNum, cNum),
		})
		kids = append(kids, fmt.Sprintf("%d 0 R", pNum))
	}

	objs = append(objs,
		obj{catNum, fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R >>", pagesNum)},
		obj{pagesNum, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(kids))},
	)

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, next)
	for n := 1; n < next; n++ {
		for _, o := range objs {
			if o.num == n {
				offsets[n] = buf.Len()
				fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", o.num, o.body)
			}
		}
	}
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", next)
	for n := 1; n < next; n++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[n])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root %d 0 R >>\nstartxref\n%d\n%%%%EOF\n", next, catNum, xref)
	return buf.Bytes()
}

func TestJobPlainTextPDFHalvingAndSkipped(t *testing.T) {
	ctx := context.Background()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	asserter, err := auth.NewAsserter(nil, auth.AssertionConfig{
		Issuer:    "https://core.example",
		Audiences: []string{"https://runtime.example/runtime"},
		TTL:       time.Minute,
		Key:       priv,
	})
	if err != nil {
		t.Fatal(err)
	}

	var callsMu sync.Mutex
	var prompts []string
	var authSeen string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsMu.Lock()
		authSeen = r.Header.Get("Authorization")
		callsMu.Unlock()

		var req TranscribeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		callsMu.Lock()
		prompts = append(prompts, req.UserPrompt)
		callsMu.Unlock()

		// 1-20 is initial chunk 1..15 and remainder 16..20; force length truncation on 1..15.
		if strings.Contains(req.UserPrompt, "pages 1 to 15") {
			_ = json.NewEncoder(w).Encode(TranscribeResult{
				Text:         "partial output truncated",
				FinishReason: "length",
				Usage:        Usage{Input: 100, Output: 50},
				CostPUSD:     1_500_000,
				Priced:       true,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(TranscribeResult{
			Text:         fmt.Sprintf("## 第 1 頁\n\n%s", req.Filename),
			FinishReason: "stop",
			Usage:        Usage{Input: 40, Output: 20},
			CostPUSD:     1_500_000,
			Priced:       true,
		})
	}))
	defer srv.Close()

	rt, err := NewRuntimeClient(srv.URL+"/runtime", "https://runtime.example/runtime", asserter)
	if err != nil {
		t.Fatal(err)
	}

	pages := make([]string, 20)
	for i := range pages {
		pages[i] = fmt.Sprintf("Page %d", i+1)
	}
	pdfBytes := testPDF(t, pages)

	store := &fakeJobStore{
		blobs: map[string][]byte{
			"notes.txt":  []byte("Hello\r\nMarkdown notes\r\n"),
			"slides.pdf": pdfBytes,
			"sheet.xlsx": []byte("PK\x03\x04binary-office-zip"),
		},
	}

	var completedMu sync.Mutex
	completed := map[string]Completion{}
	completeFn := func(_ context.Context, c Completion) error {
		completedMu.Lock()
		completed[c.FileID.String()] = c
		completedMu.Unlock()
		return nil
	}

	baseCfg := activeRuntimeConfig{
		provider: "openai",
		adapter:  "openai_responses",
		modelID:  "gpt-4o-mini",
		model:    RunnerModel{Adapter: "openai_responses", Provider: "openai", ModelID: "gpt-4o-mini", APIKey: "sk-secret-key", Headers: map[string]string{}, MaxOutputTokens: 8192},
		conc:     2,
	}

	run := func(name, ct string, dataLen int64) uuid.UUID {
		fid := uuid.New()
		j := &job{
			item: jobItem{
				VersionID:   uuid.New(),
				FileID:      fid,
				DocumentID:  uuid.New(),
				CourseID:    uuid.New(),
				LeaseID:     uuid.New(),
				Attempts:    1,
				Filename:    name,
				StorageKey:  name,
				ContentType: ct,
				ByteSize:    dataLen,
			},
			cfg:      baseCfg,
			store:    store,
			runner:   rt,
			complete: completeFn,
			now:      time.Now,
		}
		j.run(ctx)
		return fid
	}

	// 1. Plain text
	txtID := run("notes.txt", "text/plain; charset=utf-8", int64(len(store.blobs["notes.txt"])))
	tc := completed[txtID.String()]
	if tc.Status != "done" || tc.Model == nil || *tc.Model != TextFileModel || tc.Body == nil || *tc.Body != "Hello\nMarkdown notes\n" {
		t.Fatalf("unexpected plain text completion: %+v", tc)
	}

	// 2. Multi-page PDF with 15-page chunking + recursive halving on finish_reason="length"
	pdfID := run("slides.pdf", "application/pdf", int64(len(pdfBytes)))
	pc := completed[pdfID.String()]
	if pc.Status != "done" || pc.Pages == nil || *pc.Pages != 20 || pc.Model == nil || *pc.Model != "gpt-4o-mini" {
		t.Fatalf("unexpected PDF completion: %+v", pc)
	}
	if !strings.HasPrefix(authSeen, "Bearer ") {
		t.Fatalf("expected Bearer service assertion, got %q", authSeen)
	}
	// Expect 4 calls: 1..15 (length) -> 1..8, 9..15, then 16..20.
	if len(prompts) != 4 {
		t.Fatalf("expected 4 chunk calls (1..15 split + 16..20), got %d: %v", len(prompts), prompts)
	}

	// 3. Unsupported format
	xlsxID := run("sheet.xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", int64(len(store.blobs["sheet.xlsx"])))
	xc := completed[xlsxID.String()]
	if xc.Status != "skipped" || xc.Reason == nil || *xc.Reason != ReasonUnsupportedFormat {
		t.Fatalf("expected unsupported skip, got %+v", xc)
	}

	// Verify 3 finished job records were captured, including tokens and costs.
	if len(store.finished) != 3 {
		t.Fatalf("expected 3 job records, got %d", len(store.finished))
	}
	txtJob := store.finished[0]
	if txtJob.CostPusd != 0 || txtJob.UnpricedChunks != 0 {
		t.Fatalf("unexpected plain-text job cost accounting: %+v", txtJob)
	}
	pdfJob := store.finished[1]
	if pdfJob.State != JobSucceeded || *pdfJob.Chunks != 4 || pdfJob.InputTokens != 220 || pdfJob.OutputTokens != 110 ||
		pdfJob.CostPusd != 6_000_000 || pdfJob.UnpricedChunks != 0 {
		t.Fatalf("unexpected PDF job accounting: %+v", pdfJob)
	}
}

func TestJobUnpricedChunkTracking(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	asserter, err := auth.NewAsserter(nil, auth.AssertionConfig{
		Issuer:    "https://core.example",
		Audiences: []string{"https://runtime.example/runtime"},
		TTL:       time.Minute,
		Key:       priv,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(TranscribeResult{
			Text:         "## 第 1 頁\n\nUnpriced page",
			FinishReason: "stop",
			Usage:        Usage{Input: 50, Output: 10},
			CostPUSD:     0,
			Priced:       false,
		})
	}))
	defer srv.Close()

	rt, err := NewRuntimeClient(srv.URL+"/runtime", "https://runtime.example/runtime", asserter)
	if err != nil {
		t.Fatal(err)
	}
	pdfBytes := testPDF(t, []string{"Page 1"})
	store := &fakeJobStore{blobs: map[string][]byte{"unpriced.pdf": pdfBytes}}
	fid := uuid.New()
	j := &job{
		item: jobItem{
			VersionID: uuid.New(), FileID: fid, DocumentID: uuid.New(), CourseID: uuid.New(), LeaseID: uuid.New(),
			Attempts: 1, Filename: "unpriced.pdf", StorageKey: "unpriced.pdf", ContentType: "application/pdf", ByteSize: int64(len(pdfBytes)),
		},
		cfg: activeRuntimeConfig{
			provider: "openai", adapter: "openai_responses", modelID: "custom-model",
			model: RunnerModel{Adapter: "openai_responses", Provider: "openai", ModelID: "custom-model", APIKey: "sk-k", Headers: map[string]string{}, MaxOutputTokens: 8192},
			conc:  1,
		},
		store:    store,
		runner:   rt,
		complete: func(context.Context, Completion) error { return nil },
		now:      time.Now,
	}
	j.run(context.Background())

	if len(store.finished) != 1 || store.finished[0].CostPusd != 0 || store.finished[0].UnpricedChunks != 1 {
		t.Fatalf("unexpected unpriced job record: %+v", store.finished)
	}
}
