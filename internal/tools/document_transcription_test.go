package tools_test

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
	"strings"
	"testing"
	"time"

	"github.com/AIShie-Education/AIShie-Core/internal/apperr"
	"github.com/AIShie-Education/AIShie-Core/internal/auth"
	"github.com/AIShie-Education/AIShie-Core/internal/blob"
	"github.com/AIShie-Education/AIShie-Core/internal/domain"
	"github.com/AIShie-Education/AIShie-Core/internal/secrets"
	"github.com/AIShie-Education/AIShie-Core/internal/testkit"
	"github.com/AIShie-Education/AIShie-Core/internal/tools"
	"github.com/AIShie-Education/AIShie-Core/internal/transcribe"
)

func testTranscriptionKeyring(t *testing.T) *secrets.Keyring {
	t.Helper()
	keyBytes := make([]byte, secrets.KeySize)
	for i := range keyBytes {
		keyBytes[i] = byte(i + 1)
	}
	kr, err := secrets.NewKeyring(keyBytes)
	if err != nil {
		t.Fatal(err)
	}
	return kr
}

func testTranscriptionAsserter(t *testing.T) *auth.Asserter {
	t.Helper()
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	a, err := auth.NewAsserter(nil, auth.AssertionConfig{
		Issuer:    "https://core.example",
		Audiences: []string{"https://runtime.example/runtime"},
		TTL:       time.Minute,
		Key:       edPriv,
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func testMinimalPDF(t *testing.T, text string) []byte {
	t.Helper()
	var comp bytes.Buffer
	zw := zlib.NewWriter(&comp)
	_, _ = fmt.Fprintf(zw, "BT /F1 12 Tf 72 720 Td (%s) Tj ET", text)
	_ = zw.Close()

	objs := []struct {
		num  int
		body string
	}{
		{1, "<< /Type /Catalog /Pages 2 0 R >>"},
		{2, "<< /Type /Pages /Kids [4 0 R] /Count 1 >>"},
		{3, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"},
		{4, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 3 0 R >> >> /Contents 5 0 R >>"},
		{5, fmt.Sprintf("<< /Length %d /Filter /FlateDecode >>\nstream\n%s\nendstream", comp.Len(), comp.String())},
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs)+1)
	for _, o := range objs {
		offsets[o.num] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", o.num, o.body)
	}
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for i := 1; i < len(offsets); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return buf.Bytes()
}

func TestDocumentTranscriptionAdminLifecycleAndMe(t *testing.T) {
	kr := testTranscriptionKeyring(t)
	asserter := testTranscriptionAsserter(t)

	var probedAuth, probedProvider string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/runtime/api/v1/services/core/transcribe/probe" {
			http.NotFound(w, r)
			return
		}
		probedAuth = r.Header.Get("Authorization")
		var body struct {
			Model transcribe.RunnerModel `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		probedProvider = body.Model.Provider
		_ = json.NewEncoder(w).Encode(transcribe.ProbeResult{Result: "ok", LatencyMS: 14})
	}))
	defer srv.Close()

	rtClient, err := transcribe.NewRuntimeClient(srv.URL+"/runtime", "https://runtime.example/runtime", asserter)
	if err != nil {
		t.Fatal(err)
	}

	p := testkit.NewPlatformWithDeps(t, func(d *tools.Deps) {
		d.Secrets = kr
		d.Transcriber = transcribe.New(transcribe.Options{
			Secrets:               kr,
			Runtime:               rtClient,
			AllowPrivateEndpoints: true,
			Enabled:               true,
		})
	})
	admin := p.Actor("human", "Admin")
	p.Exec(`UPDATE actor SET platform_role = 'admin' WHERE id = $1`, admin)
	dan := p.Actor("human", "Dan")

	// Non-admin cannot access any document_text admin tool.
	for _, tc := range []struct {
		name string
		args m
	}{
		{"document_text.admin_settings", m{}},
		{"document_text.admin_update", m{"expected_version": 1, "enabled": false}},
		{"document_text.admin_test", m{"provider": "gemini", "model": "gemini-2.5-flash", "api_key": "k"}},
		{"document_text.admin_jobs", m{}},
	} {
		out := p.MustCall(dan, tc.name, tc.args, "k-"+tc.name)
		if out.Status != domain.StatusDenied || out.Error == nil || out.Error.Code != apperr.Forbidden {
			t.Fatalf("%s for non-admin: got %+v, want Forbidden", tc.name, out)
		}
	}

	// Initially disabled on me.get and settings at version 1.
	me := testkit.Result[tools.MeOut](t, p.MustCall(dan, "me.get", m{}, ""))
	if me.DocumentTranscription {
		t.Fatal("expected me.document_transcription=false initially")
	}

	initSet := testkit.Result[tools.AdminTranscriptionSettingsOut](t, p.MustCall(admin, "document_text.admin_settings", m{}, ""))
	if initSet.Settings.Version != 1 || initSet.Settings.HasAPIKey || len(initSet.Providers) != 8 {
		t.Fatalf("unexpected initial settings: %+v", initSet)
	}

	// Version conflict before first insert.
	conflictOut := p.MustCall(admin, "document_text.admin_update", m{"expected_version": 2, "enabled": false}, "k-badver")
	if conflictOut.Status != domain.StatusFailed || conflictOut.Error == nil || conflictOut.Error.Code != apperr.Conflict {
		t.Fatalf("expected conflict on stale expected_version=2, got %+v", conflictOut)
	}

	// Save valid config with API key -> version becomes 2 and me.get reports true.
	const secretKey = "sk-test-super-secret-transcription-key"
	updOut := p.MustCall(admin, "document_text.admin_update", m{
		"expected_version": 1,
		"enabled":          true,
		"provider":         "gemini",
		"adapter":          "gemini",
		"model":            "gemini-2.5-flash",
		"api_key":          secretKey,
		"concurrency":      3,
	}, "k-save-1")
	if updOut.Status != domain.StatusExecuted {
		t.Fatalf("admin_update failed: %+v", updOut)
	}
	saved := testkit.Result[tools.AdminTranscriptionSettingsView](t, updOut)
	if !saved.Enabled || !saved.HasAPIKey || saved.Version != 2 || saved.Concurrency != 3 {
		t.Fatalf("unexpected saved view: %+v", saved)
	}

	// Verify API key never leaked into the action payload or error logs.
	var storedPayload string
	if err := p.Pool.QueryRow(context.Background(), `SELECT payload::text FROM action WHERE id = $1`, updOut.ActionID).Scan(&storedPayload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(storedPayload, secretKey) {
		t.Fatalf("secret key leaked into action payload: %s", storedPayload)
	}

	me = testkit.Result[tools.MeOut](t, p.MustCall(dan, "me.get", m{}, ""))
	if !me.DocumentTranscription {
		t.Fatal("expected me.document_transcription=true after saving enabled config")
	}

	// Probe reuses stored sealed key without requiring plaintext api_key in request.
	testOut := p.MustCall(admin, "document_text.admin_test", m{
		"provider": "gemini",
		"model":    "gemini-2.5-flash",
	}, "k-probe-1")
	if testOut.Status != domain.StatusExecuted {
		t.Fatalf("admin_test failed: %+v", testOut)
	}
	probeRes := testkit.Result[transcribe.ProbeResult](t, testOut)
	if probeRes.Result != "ok" || probedProvider != "gemini" || !strings.HasPrefix(probedAuth, "Bearer ") {
		t.Fatalf("unexpected probe result=%+v provider=%q auth=%q", probeRes, probedProvider, probedAuth)
	}

	// Disable and clear key.
	disOut := p.MustCall(admin, "document_text.admin_update", m{
		"expected_version": 2,
		"enabled":          false,
		"provider":         "gemini",
		"adapter":          "gemini",
		"model":            "gemini-2.5-flash",
		"clear_api_key":    true,
		"concurrency":      2,
	}, "k-disable-1")
	if disOut.Status != domain.StatusExecuted {
		t.Fatalf("disable failed: %+v", disOut)
	}
	me = testkit.Result[tools.MeOut](t, p.MustCall(dan, "me.get", m{}, ""))
	if me.DocumentTranscription {
		t.Fatal("expected me.document_transcription=false after disabling")
	}

	// Active external document_text service credential turns me.document_transcription on
	// and surfaces external_service mode when built-in is disabled.
	issued := testkit.Result[tools.ServiceIssueCredentialOut](t, p.MustCall(admin, "service.issue_credential", m{
		"scope": "document_text",
		"label": "ext-worker",
	}, "k-ext-issue"))
	me = testkit.Result[tools.MeOut](t, p.MustCall(dan, "me.get", m{}, ""))
	if !me.DocumentTranscription {
		t.Fatal("expected me.document_transcription=true while external document_text credential is active")
	}
	extSet := testkit.Result[tools.AdminTranscriptionSettingsOut](t, p.MustCall(admin, "document_text.admin_settings", m{}, ""))
	if !extSet.Status.ExternalServiceActive || extSet.Status.EffectiveMode != transcribe.ModeExternalService {
		t.Fatalf("expected external_service status, got %+v", extSet.Status)
	}

	// Enabling built-in transcription overrides a lingering external credential.
	reEnableOut := p.MustCall(admin, "document_text.admin_update", m{
		"expected_version": 3,
		"enabled":          true,
		"provider":         "gemini",
		"adapter":          "gemini",
		"model":            "gemini-2.5-flash",
		"api_key":          secretKey,
		"concurrency":      2,
	}, "k-reenable-over-ext")
	if reEnableOut.Status != domain.StatusExecuted {
		t.Fatalf("re-enable over external credential failed: %+v", reEnableOut)
	}
	overSet := testkit.Result[tools.AdminTranscriptionSettingsOut](t, p.MustCall(admin, "document_text.admin_settings", m{}, ""))
	if !overSet.Status.ExternalServiceActive || overSet.Status.EffectiveMode != transcribe.ModeBuiltin {
		t.Fatalf("expected builtin override status, got %+v", overSet.Status)
	}
	me = testkit.Result[tools.MeOut](t, p.MustCall(dan, "me.get", m{}, ""))
	if !me.DocumentTranscription {
		t.Fatal("expected me.document_transcription=true while builtin overrides external credential")
	}

	// Disabling built-in falls back to external_service until the credential is revoked.
	reDisableOut := p.MustCall(admin, "document_text.admin_update", m{
		"expected_version": 4,
		"enabled":          false,
		"provider":         "gemini",
		"adapter":          "gemini",
		"model":            "gemini-2.5-flash",
		"clear_api_key":    true,
		"concurrency":      2,
	}, "k-redisable-over-ext")
	if reDisableOut.Status != domain.StatusExecuted {
		t.Fatalf("re-disable failed: %+v", reDisableOut)
	}
	backToExt := testkit.Result[tools.AdminTranscriptionSettingsOut](t, p.MustCall(admin, "document_text.admin_settings", m{}, ""))
	if !backToExt.Status.ExternalServiceActive || backToExt.Status.EffectiveMode != transcribe.ModeExternalService {
		t.Fatalf("expected external_service after disabling builtin, got %+v", backToExt.Status)
	}

	_ = p.MustCall(admin, "service.revoke_credential", m{
		"scope":         "document_text",
		"credential_id": issued.CredentialID,
	}, "k-ext-revoke")
	me = testkit.Result[tools.MeOut](t, p.MustCall(dan, "me.get", m{}, ""))
	if me.DocumentTranscription {
		t.Fatal("expected me.document_transcription=false after revoking external credential")
	}
	revokedSet := testkit.Result[tools.AdminTranscriptionSettingsOut](t, p.MustCall(admin, "document_text.admin_settings", m{}, ""))
	if revokedSet.Status.ExternalServiceActive || revokedSet.Status.EffectiveMode != transcribe.ModeDisabled {
		t.Fatalf("expected disabled status after revoking credential, got %+v", revokedSet.Status)
	}
}

func TestDocumentTranscriptionWorkerEndToEnd(t *testing.T) {
	kr := testTranscriptionKeyring(t)
	asserter := testTranscriptionAsserter(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/runtime/api/v1/services/core/transcribe" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(transcribe.TranscribeResult{
			Text:         "## 第 1 頁\n\nCS101 Lecture Notes",
			FinishReason: "stop",
			Usage:        transcribe.Usage{Input: 120, Output: 45},
			CostPUSD:     12_500_000_000,
			Priced:       true,
		})
	}))
	defer srv.Close()

	rtClient, err := transcribe.NewRuntimeClient(srv.URL+"/runtime", "https://runtime.example/runtime", asserter)
	if err != nil {
		t.Fatal(err)
	}

	c := testkit.NewCS101WithDeps(t, 1, func(d *tools.Deps) {
		d.Secrets = kr
		d.Transcriber = transcribe.New(transcribe.Options{
			Secrets:               kr,
			Runtime:               rtClient,
			AllowPrivateEndpoints: true,
			Enabled:               true,
		})
	})

	admin := c.Actor("human", "Admin")
	c.Exec(`UPDATE actor SET platform_role = 'admin' WHERE id = $1`, admin)

	upd := c.MustCall(admin, "document_text.admin_update", m{
		"expected_version": 1,
		"enabled":          true,
		"provider":         "openai",
		"adapter":          "openai_responses",
		"model":            "gpt-4o-mini",
		"api_key":          "sk-worker-test-key",
		"concurrency":      2,
	}, "k-worker-setup")
	if upd.Status != domain.StatusExecuted {
		t.Fatalf("admin_update failed: %+v", upd)
	}

	// Issue a lingering external credential to verify built-in worker is not blocked.
	if out := c.MustCall(admin, "service.issue_credential", m{
		"scope": "document_text",
		"label": "legacy-external",
	}, "k-legacy-ext"); out.Status != domain.StatusExecuted {
		t.Fatalf("issue legacy credential failed: %+v", out)
	}

	uploadPDF := func(title, filename, keySuffix string) tools.DocumentCreateOut {
		pdfBytes := testMinimalPDF(t, title)
		upOut := testkit.Result[tools.UploadURLOut](t, c.MustCall(c.Sato, "document.upload_url", m{
			"course_id":    c.Course,
			"kind":         "material",
			"content_type": "application/pdf",
		}, "k-up-url-"+keySuffix))
		key, ct, err := c.Blob.Redeem(strings.TrimPrefix(upOut.UploadURL, "http://lms.test"+blob.BlobPath), "PUT")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Blob.Put(context.Background(), key, ct, bytes.NewReader(pdfBytes), int64(len(pdfBytes))); err != nil {
			t.Fatal(err)
		}
		return testkit.Result[tools.DocumentCreateOut](t, c.MustCall(c.Sato, "document.create", m{
			"course_id": c.Course,
			"kind":      "material",
			"title":     title,
			"files":     []m{{"upload_token": upOut.UploadToken, "filename": filename}},
		}, "k-doc-create-"+keySuffix))
	}

	created := uploadPDF("Week 1 Slides", "week1.pdf", "active")
	archived := uploadPDF("Archived Slides", "archived.pdf", "arch")
	if out := c.MustCall(c.Sato, "document.archive", m{"course_id": c.Course, "document_id": archived.DocumentID}, "k-arch"); out.Status != domain.StatusExecuted {
		t.Fatalf("archive document failed: %+v", out)
	}
	exhausted := uploadPDF("Exhausted Slides", "exhausted.pdf", "exh")
	c.Exec(`UPDATE document_version_text SET attempts = 5 WHERE document_id = $1`, exhausted.DocumentID)

	// Run Core's built-in transcription worker briefly against Postgres + Blob.
	workerCtx, cancelWorker := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelWorker()
	workerSvc := transcribe.New(transcribe.Options{
		Pool:                  c.Pool,
		Blob:                  c.Blob,
		Secrets:               kr,
		Runtime:               rtClient,
		Complete:              tools.CompleteTranscribedFile(c.Pool, time.Now),
		AllowPrivateEndpoints: true,
		Enabled:               true,
	})
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		workerSvc.Run(workerCtx)
	}()

	var txtOut tools.DocumentTextOut
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		got := testkit.Result[tools.DocumentTextOut](t, c.MustCall(c.Sato, "document.text", m{
			"course_id":   c.Course,
			"document_id": created.DocumentID,
			"file_id":     created.FileIDs[0],
		}, ""))
		txtOut = got
		if got.Text.Status == "done" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancelWorker()
	<-workerDone

	if txtOut.Text.Status != "done" || txtOut.Text.Body == nil || !strings.Contains(*txtOut.Text.Body, "CS101 Lecture Notes") {
		t.Fatalf("expected transcribed text done, got: %+v", txtOut)
	}

	exhOut := testkit.Result[tools.DocumentTextOut](t, c.MustCall(c.Sato, "document.text", m{
		"course_id":   c.Course,
		"document_id": exhausted.DocumentID,
		"file_id":     exhausted.FileIDs[0],
	}, ""))
	if exhOut.Text.Status != "failed" || exhOut.Text.Reason == nil || *exhOut.Text.Reason != "attempts_exhausted" {
		t.Fatalf("expected exhausted file to fail with attempts_exhausted, got: %+v", exhOut)
	}

	jobsRes := testkit.Result[tools.AdminTranscriptionJobsOut](t, c.MustCall(admin, "document_text.admin_jobs", m{"limit": 10}, ""))
	if jobsRes.Summary.Pending != 0 || jobsRes.Summary.Succeeded24h != 1 || jobsRes.Summary.Cost24hUSD != "0.012500" || jobsRes.Summary.Unpriced24h != 0 ||
		len(jobsRes.Jobs) != 1 || jobsRes.Jobs[0].InputTokens != 120 || jobsRes.Jobs[0].OutputTokens != 45 ||
		jobsRes.Jobs[0].CostUSD != "0.012500" || jobsRes.Jobs[0].Unpriced {
		t.Fatalf("unexpected jobs output: %+v", jobsRes)
	}
}
