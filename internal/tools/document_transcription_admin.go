package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/AIShie-Education/AIShie-Core/internal/apperr"
	"github.com/AIShie-Education/AIShie-Core/internal/db/dbq"
	"github.com/AIShie-Education/AIShie-Core/internal/domain"
	"github.com/AIShie-Education/AIShie-Core/internal/secrets"
	"github.com/AIShie-Education/AIShie-Core/internal/tool"
	"github.com/AIShie-Education/AIShie-Core/internal/transcribe"
)

// Platform-administrator endpoints for configuring built-in document
// transcription, testing provider connectivity through the agent runtime, and
// inspecting background transcription jobs.

func documentTranscriptionAdminTools(d Deps) []tool.Tool {
	return []tool.Tool{
		documentTranscriptionAdminSettings(d),
		documentTranscriptionAdminUpdate(d),
		documentTranscriptionAdminTest(d),
		documentTranscriptionAdminJobs(),
	}
}

type AdminTranscriptionSettingsView struct {
	Enabled           bool       `json:"enabled"`
	Provider          *string    `json:"provider"`
	Adapter           *string    `json:"adapter"`
	Model             *string    `json:"model"`
	BaseURL           *string    `json:"base_url"`
	Region            *string    `json:"region"`
	HasAPIKey         bool       `json:"has_api_key"`
	APIKeyUnavailable bool       `json:"api_key_unavailable,omitempty"`
	MaxOutputTokens   *int32     `json:"max_output_tokens"`
	Temperature       *float64   `json:"temperature"`
	ReasoningEffort   *string    `json:"reasoning_effort"`
	Concurrency       int32      `json:"concurrency"`
	Version           int64      `json:"version"`
	UpdatedAt         *time.Time `json:"updated_at"`
}

type AdminTranscriptionStatus struct {
	WorkerEnabled         bool   `json:"worker_enabled"`
	RuntimeConfigured     bool   `json:"runtime_configured"`
	SecretsWritable       bool   `json:"secrets_writable"`
	ExternalServiceActive bool   `json:"external_service_active"`
	EffectiveMode         string `json:"effective_mode"`
}

type AdminTranscriptionSettingsOut struct {
	Settings  AdminTranscriptionSettingsView `json:"settings"`
	Status    AdminTranscriptionStatus       `json:"status"`
	Providers []transcribe.ProviderSpec      `json:"providers"`
}

func documentTranscriptionAdminSettings(d Deps) tool.Tool {
	return tool.Define(tool.Spec[Empty, AdminTranscriptionSettingsOut]{
		Name: "document_text.admin_settings",
		Description: "For platform administrators: read the built-in document transcription configuration, worker/runtime " +
			"status, and supported provider catalogue. Never returns stored API keys.",
		Kind: tool.Read, Gate: admins,
		HTTP:    tool.Route{Method: "GET", Pattern: "/v1/admin/document-transcription/settings"},
		Resolve: noTarget[Empty]("platform"),
		Query: func(ctx context.Context, rc *tool.ReadCtx, _ Empty) (AdminTranscriptionSettingsOut, error) {
			view := AdminTranscriptionSettingsView{
				Concurrency: transcribe.DefaultConcurrency,
				Version:     1,
			}
			st, err := rc.Q.GetDocumentTranscriptionSettings(ctx)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return AdminTranscriptionSettingsOut{}, err
			}
			if err == nil {
				updatedAt := st.UpdatedAt
				view = AdminTranscriptionSettingsView{
					Enabled:         st.Enabled,
					Provider:        st.Provider,
					Adapter:         st.Adapter,
					Model:           st.Model,
					BaseURL:         st.BaseUrl,
					Region:          st.Region,
					HasAPIKey:       st.ApiKeySealed != nil,
					MaxOutputTokens: st.MaxOutputTokens,
					Temperature:     st.Temperature,
					ReasoningEffort: st.ReasoningEffort,
					Concurrency:     st.Concurrency,
					Version:         st.Version,
					UpdatedAt:       &updatedAt,
				}
				if st.ApiKeySealed != nil {
					if d.Secrets == nil {
						view.APIKeyUnavailable = true
					} else if _, openErr := d.Secrets.Open(transcribe.SecretBinding(), *st.ApiKeySealed); openErr != nil {
						view.APIKeyUnavailable = true
					}
				}
			}

			svc := domain.ServiceDocumentText
			now := rc.Now
			extActive, err := rc.Q.HasActiveServiceCredential(ctx, dbq.HasActiveServiceCredentialParams{Service: &svc, Now: &now})
			if err != nil {
				return AdminTranscriptionSettingsOut{}, err
			}
			effectiveMode := transcribe.ModeDisabled
			switch {
			case d.Transcriber != nil && d.Transcriber.WorkerEnabled() && d.Transcriber.RuntimeConfigured() &&
				view.Enabled && view.HasAPIKey && !view.APIKeyUnavailable && view.Provider != nil && view.Model != nil:
				effectiveMode = transcribe.ModeBuiltin
			case extActive:
				effectiveMode = transcribe.ModeExternalService
			}
			secretsWritable := d.Secrets != nil && d.Secrets.CanSeal()
			return AdminTranscriptionSettingsOut{
				Settings: view,
				Status: AdminTranscriptionStatus{
					WorkerEnabled:         d.Transcriber != nil && d.Transcriber.WorkerEnabled(),
					RuntimeConfigured:     d.Transcriber != nil && d.Transcriber.RuntimeConfigured(),
					SecretsWritable:       secretsWritable,
					ExternalServiceActive: extActive,
					EffectiveMode:         effectiveMode,
				},
				Providers: transcribe.Providers(),
			}, nil
		},
	})
}

type AdminTranscriptionUpdateIn struct {
	ExpectedVersion int64    `json:"expected_version" jsonschema:"the settings version last read (1 when no row exists yet)"`
	Enabled         bool     `json:"enabled"`
	Provider        *string  `json:"provider,omitempty"`
	Adapter         *string  `json:"adapter,omitempty"`
	Model           *string  `json:"model,omitempty"`
	BaseURL         *string  `json:"base_url,omitempty"`
	Region          *string  `json:"region,omitempty"`
	APIKey          *string  `json:"api_key,omitempty" jsonschema:"plaintext API key to seal with SECRETS_KEY; omit to retain any existing key"`
	ClearAPIKey     bool     `json:"clear_api_key,omitempty" jsonschema:"clear any stored API key; disallowed when enabled is true"`
	MaxOutputTokens *int32   `json:"max_output_tokens,omitempty"`
	Temperature     *float64 `json:"temperature,omitempty"`
	ReasoningEffort *string  `json:"reasoning_effort,omitempty"`
	Concurrency     int32    `json:"concurrency,omitempty"`
}

func (in AdminTranscriptionUpdateIn) hasNewAPIKey() bool {
	return in.APIKey != nil && strings.TrimSpace(*in.APIKey) != ""
}

func documentTranscriptionAdminUpdate(d Deps) tool.Tool {
	return tool.Define(tool.Spec[AdminTranscriptionUpdateIn, AdminTranscriptionSettingsView]{
		Name: "document_text.admin_update",
		Description: "For platform administrators: save built-in document transcription settings and seal any updated " +
			"API key with SECRETS_KEY. Uses expected_version for optimistic concurrency.",
		Kind: tool.Write, Gate: admins, SecretIn: []string{"api_key"},
		HTTP:    tool.Route{Method: "POST", Pattern: "/v1/admin/document-transcription/settings"},
		Resolve: noTarget[AdminTranscriptionUpdateIn]("platform"),
		Check: func(in AdminTranscriptionUpdateIn) error {
			if in.ExpectedVersion < 1 {
				return apperr.Invalid("expected_version must be at least 1")
			}
			if in.ClearAPIKey && in.hasNewAPIKey() {
				return apperr.Invalid("cannot pass both api_key and clear_api_key")
			}
			if in.ClearAPIKey && in.Enabled {
				return apperr.Invalid("cannot clear api_key while transcription is enabled")
			}
			if in.hasNewAPIKey() {
				if _, err := transcribe.ValidateAPIKey(*in.APIKey); err != nil {
					return err
				}
			}
			return nil
		},
		Execute: func(ctx context.Context, ec *tool.ExecCtx, in AdminTranscriptionUpdateIn) (AdminTranscriptionSettingsView, error) {
			allowPrivate := d.Transcriber != nil && d.Transcriber.AllowPrivateEndpoints()
			vc, err := transcribe.ValidateConfig(ctx, transcribe.ConfigInput{
				Enabled:         in.Enabled,
				Provider:        in.Provider,
				Adapter:         in.Adapter,
				Model:           in.Model,
				BaseURL:         in.BaseURL,
				Region:          in.Region,
				MaxOutputTokens: in.MaxOutputTokens,
				Temperature:     in.Temperature,
				ReasoningEffort: in.ReasoningEffort,
				Concurrency:     in.Concurrency,
			}, allowPrivate, nil)
			if err != nil {
				return AdminTranscriptionSettingsView{}, err
			}

			var newSealed *string
			if in.hasNewAPIKey() {
				if d.Secrets == nil || !d.Secrets.CanSeal() {
					return AdminTranscriptionSettingsView{}, apperr.Precondition("this server cannot seal API keys (set SECRETS_KEY)")
				}
				cleanKey, err := transcribe.ValidateAPIKey(*in.APIKey)
				if err != nil {
					return AdminTranscriptionSettingsView{}, err
				}
				sealed, err := d.Secrets.Seal(transcribe.SecretBinding(), cleanKey)
				if err != nil {
					return AdminTranscriptionSettingsView{}, apperr.Precondition("could not seal API key")
				}
				newSealed = &sealed
			}

			existing, err := ec.Q.GetDocumentTranscriptionSettings(ctx)
			rowMissing := errors.Is(err, pgx.ErrNoRows)
			if err != nil && !rowMissing {
				return AdminTranscriptionSettingsView{}, err
			}

			var actorID *uuid.UUID
			if ec.Actor.ID != uuid.Nil {
				id := ec.Actor.ID
				actorID = &id
			}

			var saved dbq.DocumentTranscriptionSetting
			if rowMissing {
				if in.ExpectedVersion != 1 {
					return AdminTranscriptionSettingsView{}, apperr.Conflicts("transcription settings were updated concurrently; reload and retry")
				}
				apiKeySealed := newSealed
				if vc.Enabled && apiKeySealed == nil {
					return AdminTranscriptionSettingsView{}, apperr.Invalid("api_key is required when transcription is enabled")
				}
				saved, err = ec.Q.InsertDocumentTranscriptionSettings(ctx, dbq.InsertDocumentTranscriptionSettingsParams{
					Enabled:          vc.Enabled,
					Provider:         vc.Provider,
					Adapter:          vc.Adapter,
					Model:            vc.Model,
					BaseUrl:          vc.BaseURL,
					Region:           vc.Region,
					ApiKeySealed:     apiKeySealed,
					MaxOutputTokens:  vc.MaxOutputTokens,
					Temperature:      vc.Temperature,
					ReasoningEffort:  vc.ReasoningEffort,
					Concurrency:      vc.Concurrency,
					UpdatedByActorID: actorID,
					UpdatedAt:        ec.Now,
				})
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.Code == "23505" {
					return AdminTranscriptionSettingsView{}, apperr.Conflicts("transcription settings were updated concurrently; reload and retry")
				}
				if err != nil {
					return AdminTranscriptionSettingsView{}, err
				}
			} else {
				if existing.Version != in.ExpectedVersion {
					return AdminTranscriptionSettingsView{}, apperr.Conflicts("transcription settings were updated by another administrator; reload and retry")
				}
				apiKeySealed := existing.ApiKeySealed
				if in.ClearAPIKey {
					apiKeySealed = nil
				} else if newSealed != nil {
					apiKeySealed = newSealed
				}
				if vc.Enabled && apiKeySealed == nil {
					return AdminTranscriptionSettingsView{}, apperr.Invalid("api_key is required when transcription is enabled")
				}
				saved, err = ec.Q.UpdateDocumentTranscriptionSettings(ctx, dbq.UpdateDocumentTranscriptionSettingsParams{
					Enabled:          vc.Enabled,
					Provider:         vc.Provider,
					Adapter:          vc.Adapter,
					Model:            vc.Model,
					BaseUrl:          vc.BaseURL,
					Region:           vc.Region,
					ApiKeySealed:     apiKeySealed,
					MaxOutputTokens:  vc.MaxOutputTokens,
					Temperature:      vc.Temperature,
					ReasoningEffort:  vc.ReasoningEffort,
					Concurrency:      vc.Concurrency,
					UpdatedByActorID: actorID,
					UpdatedAt:        ec.Now,
					ExpectedVersion:  in.ExpectedVersion,
				})
				if errors.Is(err, pgx.ErrNoRows) {
					return AdminTranscriptionSettingsView{}, apperr.Conflicts("transcription settings were updated concurrently; reload and retry")
				}
				if err != nil {
					return AdminTranscriptionSettingsView{}, err
				}
			}

			if d.Transcriber != nil {
				d.Transcriber.Poke()
				go func() {
					time.Sleep(75 * time.Millisecond)
					d.Transcriber.Poke()
				}()
			}

			updatedAt := saved.UpdatedAt
			return AdminTranscriptionSettingsView{
				Enabled:         saved.Enabled,
				Provider:        saved.Provider,
				Adapter:         saved.Adapter,
				Model:           saved.Model,
				BaseURL:         saved.BaseUrl,
				Region:          saved.Region,
				HasAPIKey:       saved.ApiKeySealed != nil,
				MaxOutputTokens: saved.MaxOutputTokens,
				Temperature:     saved.Temperature,
				ReasoningEffort: saved.ReasoningEffort,
				Concurrency:     saved.Concurrency,
				Version:         saved.Version,
				UpdatedAt:       &updatedAt,
			}, nil
		},
	})
}

type AdminTranscriptionTestIn struct {
	Provider string  `json:"provider"`
	Adapter  *string `json:"adapter,omitempty"`
	Model    string  `json:"model"`
	BaseURL  *string `json:"base_url,omitempty"`
	Region   *string `json:"region,omitempty"`
	APIKey   *string `json:"api_key,omitempty" jsonschema:"plaintext API key to probe; omit to probe with the currently saved key"`
}

func documentTranscriptionAdminTest(d Deps) tool.Tool {
	return tool.Define(tool.Spec[AdminTranscriptionTestIn, transcribe.ProbeResult]{
		Name: "document_text.admin_test",
		Description: "For platform administrators: probe transcription provider credentials and model reachability " +
			"via the agent runtime without storing anything.",
		Kind: tool.Ephemeral, Gate: admins,
		HTTP:    tool.Route{Method: "POST", Pattern: "/v1/admin/document-transcription/test"},
		Resolve: noTarget[AdminTranscriptionTestIn]("platform"),
		Execute: func(ctx context.Context, ec *tool.ExecCtx, in AdminTranscriptionTestIn) (transcribe.ProbeResult, error) {
			if strings.TrimSpace(in.Provider) == "" || strings.TrimSpace(in.Model) == "" {
				return transcribe.ProbeResult{}, apperr.Invalid("provider and model are required")
			}
			if in.APIKey != nil && strings.TrimSpace(*in.APIKey) != "" {
				if _, err := transcribe.ValidateAPIKey(*in.APIKey); err != nil {
					return transcribe.ProbeResult{}, err
				}
			}
			if d.Transcriber == nil || !d.Transcriber.RuntimeConfigured() {
				return transcribe.ProbeResult{}, apperr.Precondition("agent runtime URL and assertion signing are not configured")
			}
			allowPrivate := d.Transcriber.AllowPrivateEndpoints()
			vc, err := transcribe.ValidateConfig(ctx, transcribe.ConfigInput{
				Enabled:  true,
				Provider: &in.Provider,
				Adapter:  in.Adapter,
				Model:    &in.Model,
				BaseURL:  in.BaseURL,
				Region:   in.Region,
			}, allowPrivate, nil)
			if err != nil {
				return transcribe.ProbeResult{}, err
			}

			var apiKey string
			if in.APIKey != nil && strings.TrimSpace(*in.APIKey) != "" {
				apiKey, err = transcribe.ValidateAPIKey(*in.APIKey)
				if err != nil {
					return transcribe.ProbeResult{}, err
				}
			} else {
				if d.Secrets == nil {
					return transcribe.ProbeResult{}, apperr.Precondition("this server cannot open stored API keys (set SECRETS_KEY)")
				}
				st, err := ec.Q.GetDocumentTranscriptionSettings(ctx)
				if errors.Is(err, pgx.ErrNoRows) || st.ApiKeySealed == nil {
					return transcribe.ProbeResult{}, apperr.Precondition("no API key is configured; enter an API key or save one first")
				}
				if err != nil {
					return transcribe.ProbeResult{}, err
				}
				apiKey, err = d.Secrets.Open(transcribe.SecretBinding(), *st.ApiKeySealed)
				if err != nil {
					if errors.Is(err, secrets.ErrUnknownKey) || errors.Is(err, secrets.ErrNoKey) {
						return transcribe.ProbeResult{}, apperr.Precondition("stored API key cannot be opened with current SECRETS_KEY; enter a new API key")
					}
					return transcribe.ProbeResult{}, apperr.Precondition("could not open stored API key")
				}
			}

			return d.Transcriber.Probe(ctx, vc, apiKey)
		},
	})
}

type AdminTranscriptionJobsIn struct {
	State           *string    `json:"state,omitempty" jsonschema:"filter by job state: running, succeeded, failed or skipped"`
	BeforeStartedAt *time.Time `json:"before_started_at,omitempty" jsonschema:"cursor timestamp from next_before_started_at"`
	BeforeID        *uuid.UUID `json:"before_id,omitempty" jsonschema:"cursor job id from next_before_id"`
	Limit           int        `json:"limit,omitempty" jsonschema:"page size, 1 to 100 (default 25)"`
}

type AdminTranscriptionSummary struct {
	Pending      int64  `json:"pending"`
	Running      int64  `json:"running"`
	Succeeded24h int64  `json:"succeeded_24h"`
	Failed24h    int64  `json:"failed_24h"`
	Skipped24h   int64  `json:"skipped_24h"`
	Cost24hUSD   string `json:"cost_24h_usd"`
	Unpriced24h  int64  `json:"unpriced_24h"`
}

type AdminTranscriptionJobView struct {
	ID              uuid.UUID  `json:"id"`
	VersionID       uuid.UUID  `json:"version_id"`
	FileID          uuid.UUID  `json:"file_id"`
	CourseID        uuid.UUID  `json:"course_id"`
	CourseCode      string     `json:"course_code"`
	CourseSection   string     `json:"course_section"`
	CourseTitle     string     `json:"course_title"`
	DocumentID      uuid.UUID  `json:"document_id"`
	DocumentTitle   string     `json:"document_title"`
	Filename        string     `json:"filename"`
	MediaType       string     `json:"media_type"`
	ByteSize        int64      `json:"byte_size"`
	State           string     `json:"state"`
	Attempts        int32      `json:"attempts"`
	Provider        *string    `json:"provider"`
	Model           *string    `json:"model"`
	Pages           *int32     `json:"pages"`
	Chunks          *int32     `json:"chunks"`
	InputTokens     int64      `json:"input_tokens"`
	OutputTokens    int64      `json:"output_tokens"`
	ReasoningTokens int64      `json:"reasoning_tokens"`
	CostUSD         string     `json:"cost_usd"`
	Unpriced        bool       `json:"unpriced"`
	ErrorCode       *string    `json:"error_code"`
	ErrorMessage    *string    `json:"error_message"`
	StartedAt       time.Time  `json:"started_at"`
	HeartbeatAt     time.Time  `json:"heartbeat_at"`
	FinishedAt      *time.Time `json:"finished_at"`
}

func formatCostUSD(pusd int64) string {
	if pusd <= 0 {
		return "0.000000"
	}
	micro := (pusd + 500_000) / 1_000_000
	return fmt.Sprintf("%d.%06d", micro/1_000_000, micro%1_000_000)
}

type AdminTranscriptionJobsOut struct {
	Summary             AdminTranscriptionSummary   `json:"summary"`
	Jobs                []AdminTranscriptionJobView `json:"jobs"`
	HasMore             bool                        `json:"has_more"`
	NextBeforeStartedAt *time.Time                  `json:"next_before_started_at,omitempty"`
	NextBeforeID        *uuid.UUID                  `json:"next_before_id,omitempty"`
}

func documentTranscriptionAdminJobs() tool.Tool {
	return tool.Define(tool.Spec[AdminTranscriptionJobsIn, AdminTranscriptionJobsOut]{
		Name: "document_text.admin_jobs",
		Description: "For platform administrators: view 24-hour document transcription queue summary counts and recent " +
			"transcription jobs across courses.",
		Kind: tool.Read, Gate: admins,
		HTTP:    tool.Route{Method: "GET", Pattern: "/v1/admin/document-transcription/jobs"},
		Resolve: noTarget[AdminTranscriptionJobsIn]("platform"),
		Query: func(ctx context.Context, rc *tool.ReadCtx, in AdminTranscriptionJobsIn) (AdminTranscriptionJobsOut, error) {
			if in.Limit < 0 || in.Limit > 100 {
				return AdminTranscriptionJobsOut{}, apperr.Invalid("limit must be between 1 and 100")
			}
			if (in.BeforeStartedAt == nil) != (in.BeforeID == nil) {
				return AdminTranscriptionJobsOut{}, apperr.Invalid("before_started_at and before_id must be provided together")
			}
			if in.State != nil && strings.TrimSpace(*in.State) != "" {
				switch strings.TrimSpace(*in.State) {
				case transcribe.JobRunning, transcribe.JobSucceeded, transcribe.JobFailed, transcribe.JobSkipped:
				default:
					return AdminTranscriptionJobsOut{}, apperr.Invalid("state must be running, succeeded, failed, or skipped")
				}
			}
			limit := in.Limit
			if limit <= 0 {
				limit = 25
			}
			var stateFilter *string
			if in.State != nil {
				if s := strings.TrimSpace(*in.State); s != "" {
					stateFilter = &s
				}
			}

			sumRow, err := rc.Q.CountDocumentTranscriptionSummary(ctx, rc.Now.Add(-24*time.Hour))
			if err != nil {
				return AdminTranscriptionJobsOut{}, err
			}
			rows, err := rc.Q.ListDocumentTranscriptionJobs(ctx, dbq.ListDocumentTranscriptionJobsParams{
				State:           stateFilter,
				BeforeStartedAt: in.BeforeStartedAt,
				BeforeID:        in.BeforeID,
				MaxRows:         int32(limit + 1),
			})
			if err != nil {
				return AdminTranscriptionJobsOut{}, err
			}

			hasMore := len(rows) > limit
			if hasMore {
				rows = rows[:limit]
			}
			jobs := make([]AdminTranscriptionJobView, 0, len(rows))
			for _, r := range rows {
				jobs = append(jobs, AdminTranscriptionJobView{
					ID:              r.ID,
					VersionID:       r.VersionID,
					FileID:          r.FileID,
					CourseID:        r.CourseID,
					CourseCode:      r.CourseCode,
					CourseSection:   r.CourseSection,
					CourseTitle:     r.CourseTitle,
					DocumentID:      r.DocumentID,
					DocumentTitle:   r.DocumentTitle,
					Filename:        r.Filename,
					MediaType:       r.MediaType,
					ByteSize:        r.ByteSize,
					State:           r.State,
					Attempts:        r.Attempts,
					Provider:        r.Provider,
					Model:           r.Model,
					Pages:           r.Pages,
					Chunks:          r.Chunks,
					InputTokens:     r.InputTokens,
					OutputTokens:    r.OutputTokens,
					ReasoningTokens: r.ReasoningTokens,
					CostUSD:         formatCostUSD(r.CostPusd),
					Unpriced:        r.UnpricedChunks > 0,
					ErrorCode:       r.ErrorCode,
					ErrorMessage:    r.ErrorMessage,
					StartedAt:       r.StartedAt,
					HeartbeatAt:     r.HeartbeatAt,
					FinishedAt:      r.FinishedAt,
				})
			}

			out := AdminTranscriptionJobsOut{
				Summary: AdminTranscriptionSummary{
					Pending:      sumRow.Pending,
					Running:      sumRow.Running,
					Succeeded24h: sumRow.Succeeded24h,
					Failed24h:    sumRow.Failed24h,
					Skipped24h:   sumRow.Skipped24h,
					Cost24hUSD:   formatCostUSD(sumRow.Cost24hPusd),
					Unpriced24h:  sumRow.Unpriced24h,
				},
				Jobs:    jobs,
				HasMore: hasMore,
			}
			if hasMore && len(jobs) > 0 {
				last := jobs[len(jobs)-1]
				ts := last.StartedAt
				id := last.ID
				out.NextBeforeStartedAt = &ts
				out.NextBeforeID = &id
			}
			return out, nil
		},
	})
}
