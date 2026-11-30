package transcribe

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AIShie-Education/AIShie-Core/internal/blob"
	"github.com/AIShie-Education/AIShie-Core/internal/db/dbq"
	"github.com/AIShie-Education/AIShie-Core/internal/domain"
	"github.com/AIShie-Education/AIShie-Core/internal/secrets"
	"github.com/AIShie-Education/AIShie-Core/internal/wake"
)

const (
	// ModeDisabled indicates neither the built-in worker nor an external service is active.
	ModeDisabled = "disabled"
	// ModeBuiltin indicates Core's built-in worker handles queued files via AR.
	ModeBuiltin = "builtin"
	// ModeExternalService indicates an external document_text service credential is active.
	ModeExternalService = "external_service"

	// advisoryLockKey serializes claiming across multiple Core replicas ("AISTRNS").
	advisoryLockKey int64 = 0x41495354524e53
	pollInterval          = 15 * time.Second
	lockRetryDelay        = 10 * time.Second
	claimLease            = 5 * time.Minute
	maxClaimBatch         = 4
	maxTextAttempts       = 5
)

var wakeSubscriberID = uuid.MustParse("00000000-0000-0000-0000-00000000a157")

// Completion carries a finished transcription outcome back to Core's text table.
type Completion struct {
	VersionID uuid.UUID
	FileID    uuid.UUID
	LeaseID   uuid.UUID
	Status    string
	Body      *string
	Pages     *int32
	Model     *string
	Reason    *string
}

// CompletionFunc commits a transcription Completion to PostgreSQL.
type CompletionFunc func(ctx context.Context, c Completion) error

// Runner is the inference/probe backend (implemented by *RuntimeClient).
type Runner interface {
	Probe(ctx context.Context, model RunnerModel) (ProbeResult, error)
	Transcribe(ctx context.Context, req TranscribeRequest) (*TranscribeResult, error)
}

// Options configures a built-in transcription Service.
type Options struct {
	Pool                  *pgxpool.Pool
	Blob                  blob.Store
	Secrets               *secrets.Keyring
	Runtime               Runner
	Wake                  *wake.Hub
	Complete              CompletionFunc
	AllowPrivateEndpoints bool
	Enabled               bool
	Log                   *slog.Logger
	Now                   func() time.Time
}

// Service coordinates platform transcription settings, health probes, and
// background queue execution across replicas.
type Service struct {
	pool         *pgxpool.Pool
	blob         blob.Store
	secrets      *secrets.Keyring
	runtime      Runner
	wake         *wake.Hub
	complete     CompletionFunc
	allowPrivate bool
	enabledFlag  bool
	log          *slog.Logger
	now          func() time.Time

	pokeCh chan struct{}
	doneCh chan struct{}

	mu       sync.Mutex
	inflight int
}

// New constructs a transcription Service.
func New(opts Options) *Service {
	log := opts.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Service{
		pool:         opts.Pool,
		blob:         opts.Blob,
		secrets:      opts.Secrets,
		runtime:      opts.Runtime,
		wake:         opts.Wake,
		complete:     opts.Complete,
		allowPrivate: opts.AllowPrivateEndpoints,
		enabledFlag:  opts.Enabled,
		log:          log,
		now:          now,
		pokeCh:       make(chan struct{}, 1),
		doneCh:       make(chan struct{}, 8),
	}
}

// WorkerEnabled reports whether TRANSCRIBE env flag allows the built-in worker.
func (s *Service) WorkerEnabled() bool { return s != nil && s.enabledFlag }

// RuntimeConfigured reports whether an agent runtime client is wired.
func (s *Service) RuntimeConfigured() bool { return s != nil && s.runtime != nil }

// SecretsWritable reports whether SECRETS_KEY can seal new API keys.
func (s *Service) SecretsWritable() bool { return s != nil && s.secrets != nil && s.secrets.CanSeal() }

// AllowPrivateEndpoints reports whether custom base_url may target private hosts.
func (s *Service) AllowPrivateEndpoints() bool { return s != nil && s.allowPrivate }

// Poke wakes the worker loop after settings or credentials change.
func (s *Service) Poke() {
	if s == nil {
		return
	}
	select {
	case s.pokeCh <- struct{}{}:
	default:
	}
}

// Active reports whether document transcription is currently available and how.
// Explicit built-in settings take precedence over any lingering external
// document_text service credentials so upgrading an existing installation does
// not leave the built-in worker blocked.
func (s *Service) Active(ctx context.Context, q dbq.Querier) (active bool, mode string, err error) {
	if s == nil {
		return false, ModeDisabled, nil
	}
	if s.enabledFlag && s.runtime != nil && s.secrets != nil {
		st, err := q.GetDocumentTranscriptionSettings(ctx)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, ModeDisabled, err
		}
		if err == nil && st.Enabled && st.Provider != nil && st.Adapter != nil && st.Model != nil && st.ApiKeySealed != nil {
			if _, openErr := s.secrets.Open(SecretBinding(), *st.ApiKeySealed); openErr == nil {
				return true, ModeBuiltin, nil
			}
		}
	}
	svc := domain.ServiceDocumentText
	now := s.now().UTC()
	ext, err := q.HasActiveServiceCredential(ctx, dbq.HasActiveServiceCredentialParams{
		Service: &svc,
		Now:     &now,
	})
	if err != nil {
		return false, ModeDisabled, err
	}
	if ext {
		return true, ModeExternalService, nil
	}
	return false, ModeDisabled, nil
}

// Probe validates endpoint policy and forwards a lightweight connectivity check
// to the agent runtime without persisting anything.
func (s *Service) Probe(ctx context.Context, cfg ValidatedConfig, apiKey string) (ProbeResult, error) {
	if s == nil || s.runtime == nil {
		return ProbeResult{Result: "unreachable"}, nil
	}
	model := s.buildRunnerModel(cfg, apiKey)
	return s.runtime.Probe(ctx, model)
}

func (s *Service) buildRunnerModel(cfg ValidatedConfig, apiKey string) RunnerModel {
	maxTokens := DefaultMaxOutputTokens
	if cfg.MaxOutputTokens != nil && *cfg.MaxOutputTokens > 0 {
		maxTokens = int(*cfg.MaxOutputTokens)
	}
	var provider, adapter, modelID, region, reasoning string
	if cfg.Provider != nil {
		provider = *cfg.Provider
	}
	if cfg.Adapter != nil {
		adapter = *cfg.Adapter
	}
	if cfg.Model != nil {
		modelID = *cfg.Model
	}
	if cfg.Region != nil {
		region = *cfg.Region
	}
	if cfg.ReasoningEffort != nil {
		reasoning = *cfg.ReasoningEffort
	}
	return RunnerModel{
		Adapter:         adapter,
		Provider:        provider,
		ModelID:         modelID,
		BaseURL:         cfg.BaseURL,
		APIKey:          apiKey,
		Region:          region,
		Headers:         map[string]string{},
		MaxOutputTokens: maxTokens,
		Temperature:     cfg.Temperature,
		ReasoningEffort: reasoning,
		Hosted:          !s.allowPrivate,
	}
}

// Run runs the background transcription loop until ctx is cancelled, waiting
// for any in-flight jobs to finish before returning.
func (s *Service) Run(ctx context.Context) {
	if s == nil || !s.enabledFlag || s.pool == nil || s.blob == nil || s.complete == nil {
		return
	}
	for {
		if ctx.Err() != nil {
			return
		}
		if err := s.runOnceWithLock(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("transcription worker lost lock or connection", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-s.pokeCh:
		case <-time.After(lockRetryDelay):
		}
	}
}

func (s *Service) runOnceWithLock(ctx context.Context) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()

	lockQ := dbq.New(conn)
	got, err := lockQ.TryJobLock(ctx, advisoryLockKey)
	if err != nil || !got {
		return err
	}
	defer func() {
		relCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := lockQ.ReleaseJobLock(relCtx, advisoryLockKey); err != nil {
			_ = conn.Conn().Close(relCtx)
		}
	}()

	var jobsWG sync.WaitGroup
	defer jobsWG.Wait()

	var wakeCh <-chan struct{}
	if s.wake != nil {
		if w, ok := s.wake.Subscribe(wakeSubscriberID, wake.Filter{AnyCourse: true, Kinds: []string{wake.KindTextQueued}}); ok {
			defer w.Close()
			ch := make(chan struct{}, 1)
			go func() {
				defer close(ch)
				for {
					why := w.Wait(ctx, time.Now().Add(time.Hour))
					if why == wake.Cancelled || why == wake.ShutDown {
						return
					}
					select {
					case ch <- struct{}{}:
					default:
					}
				}
			}()
			wakeCh = ch
		}
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		if ctx.Err() != nil {
			return nil
		}
		if err := conn.Ping(ctx); err != nil {
			return err
		}
		more, err := s.claimCycle(ctx, &jobsWG)
		if err != nil && ctx.Err() == nil {
			s.log.Warn("transcription claim cycle failed", "err", err)
		}
		if more {
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-s.pokeCh:
		case <-s.doneCh:
		case <-wakeCh:
		case <-ticker.C:
		}
	}
}

type activeRuntimeConfig struct {
	provider string
	adapter  string
	modelID  string
	model    RunnerModel
	conc     int
}

func (s *Service) claimCycle(ctx context.Context, wg *sync.WaitGroup) (bool, error) {
	q := dbq.New(s.pool)
	_, mode, err := s.Active(ctx, q)
	if err != nil || mode != ModeBuiltin {
		return false, err
	}
	st, err := q.GetDocumentTranscriptionSettings(ctx)
	if err != nil {
		return false, err
	}
	cfg, ok, err := s.resolveSettings(st)
	if err != nil || !ok {
		return false, err
	}

	free := cfg.conc - s.inflightCount()
	if free <= 0 {
		return false, nil
	}
	batch := min(free, maxClaimBatch)
	now := s.now().UTC()
	until := now.Add(claimLease)

	if err := q.ExhaustTexts(ctx, dbq.ExhaustTextsParams{
		Now:         now,
		MaxAttempts: maxTextAttempts,
	}); err != nil {
		return false, err
	}

	rows, err := q.ClaimTexts(ctx, dbq.ClaimTextsParams{
		ClaimedUntil: &until,
		CredentialID: nil,
		Now:          &now,
		MaxAttempts:  maxTextAttempts,
		MaxRows:      int32(batch),
	})
	if err != nil || len(rows) == 0 {
		return false, err
	}
	sortClaimed(rows)

	store := &pgJobStore{pool: s.pool, blob: s.blob}
	for _, r := range rows {
		s.incInflight(1)
		wg.Add(1)
		item := claimToJobItem(r)
		jobCfg := cfg
		go func() {
			defer wg.Done()
			defer func() {
				s.incInflight(-1)
				select {
				case s.doneCh <- struct{}{}:
				default:
				}
			}()
			j := &job{
				item:     item,
				cfg:      jobCfg,
				store:    store,
				runner:   s.runtime,
				complete: s.complete,
				log:      s.log,
				now:      s.now,
			}
			j.run(ctx)
		}()
	}
	return len(rows) == batch && free > len(rows), nil
}

func (s *Service) resolveSettings(st dbq.DocumentTranscriptionSetting) (activeRuntimeConfig, bool, error) {
	if !st.Enabled || st.Provider == nil || st.Adapter == nil || st.Model == nil || st.ApiKeySealed == nil {
		return activeRuntimeConfig{}, false, nil
	}
	if s.secrets == nil {
		return activeRuntimeConfig{}, false, nil
	}
	apiKey, err := s.secrets.Open(SecretBinding(), *st.ApiKeySealed)
	if err != nil {
		return activeRuntimeConfig{}, false, err
	}
	vc := ValidatedConfig{
		Enabled:         st.Enabled,
		Provider:        st.Provider,
		Adapter:         st.Adapter,
		Model:           st.Model,
		BaseURL:         st.BaseUrl,
		Region:          st.Region,
		MaxOutputTokens: st.MaxOutputTokens,
		Temperature:     st.Temperature,
		ReasoningEffort: st.ReasoningEffort,
		Concurrency:     st.Concurrency,
	}
	conc := int(st.Concurrency)
	if conc < MinConcurrency {
		conc = DefaultConcurrency
	} else if conc > MaxConcurrency {
		conc = MaxConcurrency
	}
	return activeRuntimeConfig{
		provider: *st.Provider,
		adapter:  *st.Adapter,
		modelID:  *st.Model,
		model:    s.buildRunnerModel(vc, apiKey),
		conc:     conc,
	}, true, nil
}

func (s *Service) inflightCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inflight
}

func (s *Service) incInflight(delta int) {
	s.mu.Lock()
	s.inflight += delta
	s.mu.Unlock()
}

func sortClaimed(rows []dbq.ClaimTextsRow) {
	slices.SortFunc(rows, func(a, b dbq.ClaimTextsRow) int {
		switch {
		case a.Backfill != b.Backfill:
			if a.Backfill {
				return 1
			}
			return -1
		case !a.QueuedAt.Equal(b.QueuedAt):
			if a.Backfill {
				return b.QueuedAt.Compare(a.QueuedAt)
			}
			return a.QueuedAt.Compare(b.QueuedAt)
		case a.VersionID != b.VersionID:
			return strings.Compare(a.VersionID.String(), b.VersionID.String())
		}
		return int(a.Position - b.Position)
	})
}

func claimToJobItem(r dbq.ClaimTextsRow) jobItem {
	var lease uuid.UUID
	if r.LeaseID != nil {
		lease = *r.LeaseID
	}
	return jobItem{
		VersionID:   r.VersionID,
		FileID:      r.FileID,
		DocumentID:  r.DocumentID,
		CourseID:    r.CourseID,
		LeaseID:     lease,
		Attempts:    r.Attempts,
		Filename:    r.Filename,
		StorageKey:  r.StorageKey,
		ContentType: r.ContentType,
		ByteSize:    r.ByteSize,
	}
}

type pgJobStore struct {
	pool *pgxpool.Pool
	blob blob.Store
}

func (p *pgJobStore) InsertJob(ctx context.Context, item jobItem, provider, model *string, now time.Time) (uuid.UUID, error) {
	return dbq.New(p.pool).InsertDocumentTranscriptionJob(ctx, dbq.InsertDocumentTranscriptionJobParams{
		VersionID:  item.VersionID,
		FileID:     item.FileID,
		CourseID:   item.CourseID,
		DocumentID: item.DocumentID,
		Filename:   item.Filename,
		MediaType:  nonEmptyMediaType(item.ContentType),
		ByteSize:   max(item.ByteSize, 0),
		Attempts:   max(item.Attempts, 1),
		Provider:   provider,
		Model:      model,
		Now:        now,
	})
}

func (p *pgJobStore) RenewLease(ctx context.Context, versionID, fileID, leaseID uuid.UUID, until, now time.Time) error {
	_, err := dbq.New(p.pool).RenewTextLease(ctx, dbq.RenewTextLeaseParams{
		VersionID:    versionID,
		FileID:       fileID,
		LeaseID:      &leaseID,
		ClaimedUntil: &until,
		Now:          now,
	})
	return err
}

func (p *pgJobStore) TouchJob(ctx context.Context, jobID uuid.UUID, now time.Time) error {
	return dbq.New(p.pool).TouchDocumentTranscriptionJob(ctx, dbq.TouchDocumentTranscriptionJobParams{
		Now: now,
		ID:  jobID,
	})
}

func (p *pgJobStore) FinishJob(ctx context.Context, arg dbq.FinishDocumentTranscriptionJobParams) error {
	return dbq.New(p.pool).FinishDocumentTranscriptionJob(ctx, arg)
}

func (p *pgJobStore) ReadBlob(ctx context.Context, key string, limit int64) ([]byte, error) {
	rc, info, err := p.blob.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	if info.Size > limit {
		return nil, errFileTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errFileTooLarge
	}
	return data, nil
}
