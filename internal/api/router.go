package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"

	"database/sql"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	contract "hsoj/api"
	"hsoj/internal/audit"
	"hsoj/internal/auth"
	"hsoj/internal/content"
	"hsoj/internal/judge"
	"hsoj/internal/platform/config"
	"hsoj/internal/platform/httpx"
	"hsoj/internal/platform/iplocation"
	"hsoj/internal/platform/redisconn"
	"hsoj/internal/problem"
	"hsoj/internal/recaptcha"
	"hsoj/internal/social"
	"hsoj/internal/storage"
	"hsoj/internal/store"
	teamModel "hsoj/internal/team"
	"net/http"

	"hsoj/internal/translate"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type Server struct {
	cfg                config.Config
	auth               *auth.Service
	problemService     *problem.Service
	judgeService       *judge.Service
	teamService        *teamModel.Service
	contentService     *content.Service
	socialService      *social.Service
	storageService     *storage.Service
	contestBatchInputs contestBatchInputStore
	translator         *translate.Translator
	recaptcha          *recaptcha.Service
	captchaVerifier    *recaptchaVerifier
	redis              *redis.Client
	ipLocations        *iplocation.Resolver
	idempotency        *idempotencyCache
	// importTransport overrides the external temp-host fetcher's transport
	// in tests; the allowlist-enforcing redirect policy always stays.
	importTransport http.RoundTripper
	// importDomainSource is a test-only seam; production reads the latest SQL revision.
	importDomainSource func(context.Context) ([]string, error)
	// Database repositories commit mutations and history together.
	stateStore  *store.Store
	uploadQueue uploadQueue
}

// objectStoreAdapter bridges *storage.Service to the judge ObjectStore
// interface (Put materializes new objects, Record reuses registry entries).
type objectStoreAdapter struct{ service *storage.Service }

func (a objectStoreAdapter) Put(ctx context.Context, owner uuid.UUID, problemSlug string, content, contentType string) (judge.StoredObject, error) {
	record, err := a.service.Put(ctx, storage.UserData, owner, problemSlug, content, contentType)
	if err != nil {
		return judge.StoredObject{}, err
	}
	return judge.StoredObject{
		ID: record.ID, ObjectKey: record.ObjectKey, SHA256: record.Checksum, Bytes: record.Size,
		OwnerID: record.OwnerID, Category: string(record.Category), ProblemSlug: record.ProblemSlug,
	}, nil
}

func (a objectStoreAdapter) Record(fileID string) (judge.StoredObject, bool) {
	record, err := a.service.Record(fileID)
	if err != nil || record.Deleted {
		return judge.StoredObject{}, false
	}
	return judge.StoredObject{
		ID: record.ID, ObjectKey: record.ObjectKey, SHA256: record.Checksum, Bytes: record.Size,
		OwnerID: record.OwnerID, Category: string(record.Category), ProblemSlug: record.ProblemSlug,
	}, true
}

func (a objectStoreAdapter) Get(ctx context.Context, fileID string) (string, error) {
	return a.service.Get(ctx, fileID)
}

// ArtifactStore methods keep judge-result objects in their dedicated storage
// category. The result transaction registers all prepared rows atomically.
func (a objectStoreAdapter) PrepareJudgeArtifact(ctx context.Context, id string, owner uuid.UUID, slug string, size int64, scope judge.JudgeArtifactScope) (judge.StoredObject, error) {
	fileID, err := uuid.Parse(id)
	if err != nil {
		return judge.StoredObject{}, storage.ErrInvalid
	}
	record, err := a.service.PrepareJudgeArtifact(ctx, fileID, owner, slug, size, storage.JudgeArtifactScope{
		JobID: scope.JobID, RunID: scope.RunID, Attempt: scope.Attempt, CaseID: scope.CaseID,
		Kind: scope.Kind, SHA256: scope.SHA256,
	})
	if err != nil {
		if errors.Is(err, storage.ErrInvalid) || errors.Is(err, storage.ErrNotFound) {
			return judge.StoredObject{}, judge.ErrInvalidArtifactReference
		}
		return judge.StoredObject{}, err
	}
	return judge.StoredObject{
		ID: record.ID, ObjectKey: record.ObjectKey, SHA256: record.Checksum, Bytes: record.Size,
		OwnerID: record.OwnerID, Category: string(record.Category), ProblemSlug: record.ProblemSlug,
	}, nil
}

func (a objectStoreAdapter) RegisterJudgeArtifacts(ctx context.Context, tx *sql.Tx, records []judge.StoredObject) error {
	prepared := make([]storage.FileRecord, 0, len(records))
	for _, record := range records {
		prepared = append(prepared, storage.FileRecord{
			ID: record.ID, ObjectKey: record.ObjectKey, Checksum: record.SHA256, Size: record.Bytes,
			OwnerID: record.OwnerID, Category: storage.Category(record.Category), ProblemSlug: record.ProblemSlug,
			ContentType: "application/octet-stream",
		})
	}
	if err := a.service.RegisterJudgeArtifacts(ctx, tx, prepared); err != nil {
		if errors.Is(err, storage.ErrInvalid) {
			return judge.ErrInvalidArtifactReference
		}
		return err
	}
	return nil
}

func (a objectStoreAdapter) ReadJudgeArtifact(ctx context.Context, id string, owner uuid.UUID, slug string, scope judge.JudgeArtifactScope, maxBytes int64) ([]byte, error) {
	fileID, err := uuid.Parse(id)
	if err != nil {
		return nil, storage.ErrInvalid
	}
	return a.service.ReadJudgeArtifact(ctx, fileID, owner, slug, storage.JudgeArtifactScope{
		JobID: scope.JobID, RunID: scope.RunID, Attempt: scope.Attempt, CaseID: scope.CaseID,
		Kind: scope.Kind, SHA256: scope.SHA256,
	}, maxBytes)
}

// NewWithError requires durable dependencies before serving requests.
func NewWithError(cfg config.Config) (*Server, error) {
	if cfg.DatabaseURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is required")
	}
	if cfg.MinIOEndpoint == "" {
		return nil, fmt.Errorf("MINIO_ENDPOINT is required")
	}
	return newServer(cfg)
}

func newServer(cfg config.Config) (server *Server, err error) {
	if cfg.ContestBatch == (config.ContestBatchConfig{}) {
		cfg.ContestBatch = config.DefaultContestBatchConfig()
	}
	if err := contract.Validate(); err != nil {
		return nil, fmt.Errorf("initialize API operation catalog: %w", err)
	}
	importTransport, err := newImportTransport(cfg)
	if err != nil {
		return nil, err
	}
	client, err := redisconn.New(cfg.RedisURL)
	if err != nil {
		return nil, err
	}
	authService := auth.New(cfg.JWTAccessSecret, cfg.JWTRefreshSecret, cfg.AccessTokenTTL, cfg.RefreshTokenTTL)
	teamService := teamModel.NewService(authService)
	problemService := problem.NewService(problemIdentities{accounts: authService, teams: teamService})
	contentService := content.NewService(teamService, authService)

	// PostgreSQL is the business source of truth; MinIO stores immutable bytes.
	var stateStore *store.Store
	var ipLocations *iplocation.Resolver
	defer func() {
		if server == nil {
			if ipLocations != nil {
				ipLocations.Close()
			}
			if stateStore != nil {
				_ = stateStore.DB.Close()
			}
			if client != nil {
				_ = client.Close()
			}
		}
	}()
	if cfg.DatabaseURL != "" {
		if opened, err := store.Open(cfg.DatabaseURL); err == nil {
			stateStore = opened
		} else {
			return nil, fmt.Errorf("initialize PostgreSQL: %w", err)
		}
	}
	var storageService *storage.Service
	{
		var db *sql.DB
		if stateStore != nil {
			db = stateStore.DB
		}
		if service, err := storage.NewWithJudgeArtifactStorage(cfg.MinIOEndpoint, cfg.MinIOAccessKey, cfg.MinIOSecretKey, cfg.MinIOBucket, cfg.JudgeArtifactBucket, cfg.JudgeArtifactAccessKey, cfg.JudgeArtifactSecretKey, cfg.MinIOUseSSL, db); err == nil {
			storageService = service
		} else {
			return nil, fmt.Errorf("initialize file storage: %w", err)
		}
	}
	problemService.SetStatementAttachmentValidator(func(actor uuid.UUID, slug string, id uuid.UUID, allowOwned bool) error {
		return storageService.ValidateStatementAttachment(context.Background(), actor, slug, id, allowOwned)
	})
	problemService.SetStatementAttachmentBinder(func(tx *sql.Tx, actor, problemID uuid.UUID, slug string, ids []uuid.UUID) error {
		return storageService.BindInitialStatementAttachments(context.Background(), tx, actor, problemID, slug, ids)
	})
	problemService.SetForkStatementAttachmentBinder(func(tx *sql.Tx, actor, problemID uuid.UUID, slug, sourceSlug string, ids []uuid.UUID) error {
		return storageService.BindForkStatementAttachments(context.Background(), tx, actor, problemID, slug, sourceSlug, ids)
	})
	problemService.SetStatementPDFValidator(func(id uuid.UUID) error {
		record, err := storageService.Record(id.String())
		if err != nil || record.Category != storage.Assets {
			return problem.ErrInvalidInput
		}
		mediaType, _, err := mime.ParseMediaType(record.ContentType)
		if err != nil || mediaType != "application/pdf" {
			return problem.ErrInvalidInput
		}
		return nil
	})
	problemService.SetTestAssetStore(func(actor uuid.UUID, slug string, asset problem.Asset) (problem.Asset, error) {
		if asset.FileID != uuid.Nil {
			record, err := storageService.Record(asset.FileID.String())
			// 合法引用：本题的 testdata 文件，或本题文件空间（problem_file，
			// 左侧文件树）里的文件——测试点回存会把手动编辑写进文件树。
			if err != nil || record.ProblemSlug != slug || asset.Text != "" ||
				(record.Category != storage.TestData && record.Category != storage.ProblemFile) {
				return problem.Asset{}, problem.ErrInvalidInput
			}
			return asset, nil
		}
		if asset.Text == "" && !asset.ForceObject {
			return asset, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		record, err := storageService.Put(ctx, storage.TestData, actor, slug, asset.Text, "text/plain; charset=utf-8")
		if err != nil {
			return problem.Asset{}, err
		}
		return problem.Asset{FileID: uuid.MustParse(record.ID)}, nil
	})
	if stateStore != nil {
		if err := audit.EnsureSettings(context.Background(), stateStore.DB, operationDefaults()); err != nil {
			return nil, fmt.Errorf("initialize audit settings: %w", err)
		}
		if err := authService.UseDatabase(stateStore.DB); err != nil {
			return nil, fmt.Errorf("initialize accounts: %w", err)
		}
		if err := teamService.UseDatabase(stateStore.DB); err != nil {
			return nil, err
		}
		if err := problemService.UseDatabase(stateStore.DB); err != nil {
			return nil, err
		}
	} else {
		slog.Warn("PostgreSQL not configured; business state and file registry are memory-only")
	}
	if cfg.AuditGeoIPV4Path != "" || cfg.AuditGeoIPV6Path != "" {
		ipLocations, err = iplocation.NewResolver(cfg.AuditGeoIPV4Path, cfg.AuditGeoIPV6Path)
		if err != nil {
			return nil, fmt.Errorf("initialize audit GeoIP resolver: %w", err)
		}
	}
	// The judge problem store is wrapped with the contest temporary-privilege
	// bypass: registered participants may read and submit a contest's private
	// problems while the contest runs.
	judgeService := judge.NewService(contestProblemStore{
		ProblemStore: problemService, system: problemService, teams: teamService,
	}, teamIdentities{accounts: authService, teams: teamService})
	teamService.SetSubmissionSource(contestSubmissionSource{judge: judgeService})
	judgeService.SetContestVisibilitySource(teamService)
	judgeService.SetTeamAccessSource(teamService)
	judgeService.SetContestBatchLimits(cfg.ContestBatch)
	if storageService != nil {
		storageService.SetMaxContestBatchInputBytes(cfg.ContestBatch.MultipartLimitBytes())
		judgeService.SetObjectStore(objectStoreAdapter{service: storageService})
		judgeService.SetArtifactStore(objectStoreAdapter{service: storageService})
		// Jobs reference the object store by endpoint/bucket; the worker
		// authenticates with its own credentials.  Offline/memory runs (no
		// MinIO configured, nothing ever published) keep jobs protocol-valid
		// with a nominal endpoint.
		storageEndpoint, storageBucket := cfg.MinIOEndpoint, cfg.MinIOBucket
		if storageEndpoint == "" {
			storageEndpoint = "127.0.0.1:9000"
		}
		if storageBucket == "" {
			storageBucket = "hsoj-files"
		}
		judgeService.SetStorageInfo(storageEndpoint, storageBucket, cfg.MinIOUseSSL)
	}

	if stateStore != nil {
		if err := judgeService.UseDatabase(stateStore.DB); err != nil {
			return nil, err
		}
		if err := contentService.UseDatabase(stateStore.DB); err != nil {
			return nil, err
		}
	}
	if stateStore != nil {
		var ready bool
		if err := stateStore.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM translate.config UNION ALL SELECT 1 FROM translate.tasks)`).Scan(&ready); err != nil {
			return nil, err
		}
	}
	// Translation subsystem: authorized editors queue work (rate-limited for
	// non-admins); a 3-worker pool calls the admin-configured
	// OpenAI-compatible provider and applies the result as a new locale
	// authored by the requesting user.
	var businessDB *sql.DB
	if stateStore != nil {
		businessDB = stateStore.DB
	}
	captchaSettings := recaptcha.New(businessDB)
	if _, err := captchaSettings.Current(context.Background()); err != nil {
		return nil, fmt.Errorf("initialize recaptcha settings: %w", err)
	}
	if businessDB != nil {
		if err := ensureDefaultImportDomains(context.Background(), businessDB); err != nil {
			return nil, fmt.Errorf("initialize file import domains: %w", err)
		}
		var importDomainsJSON string
		if err := businessDB.QueryRowContext(context.Background(), `SELECT to_json(domains)::text FROM storage.file_import_domain_revisions ORDER BY revision_no DESC LIMIT 1`).Scan(&importDomainsJSON); err != nil {
			return nil, fmt.Errorf("initialize file import domains: %w", err)
		}
		var importDomains []string
		if err := json.Unmarshal([]byte(importDomainsJSON), &importDomains); err != nil || importDomains == nil {
			return nil, fmt.Errorf("initialize file import domains: invalid current revision")
		}
	}
	translator := translate.NewDatabase(businessDB, 3,
		func(ctx context.Context, job translate.Job) error {
			content := job.Content
			content.Branch = aiBranchName(job.SourceLanguage, job.TargetLanguage, job.CreatedDay)
			content.Language = job.TargetLanguage
			_, err := problemService.ApplyTranslatedBranchForProblem(job.Actor, job.ProblemID, job.ProblemSlug, content,
				fmt.Sprintf("AI translated from %s to %s (task %s)", job.SourceBranch, job.TargetLanguage, job.TaskID))
			return err
		},
		func(ctx context.Context, task *translate.Task) (translate.Job, error) {
			if task.ProblemID == uuid.Nil {
				return translate.Job{}, fmt.Errorf("task has no immutable problem identity and cannot run safely")
			}
			currentSlug := task.ProblemSlug
			if businessDB != nil {
				if err := businessDB.QueryRowContext(ctx, `SELECT slug FROM problem.problems WHERE id=$1 AND deleted_at IS NULL`, task.ProblemID).Scan(&currentSlug); err != nil {
					return translate.Job{}, fmt.Errorf("problem not found")
				}
			}
			detail, err := problemService.Problem(task.Actor, currentSlug)
			if err == nil && (detail.ID != task.ProblemID || !problemService.CanID(task.Actor, task.ProblemID, problem.PermissionEdit)) {
				err = problem.ErrNotFound
			}
			if err != nil {
				return translate.Job{}, fmt.Errorf("problem not found")
			}
			resolvedTask := *task
			resolvedTask.ProblemSlug = currentSlug
			return newTranslationJob(detail, &resolvedTask)
		},
	)

	if cfg.MinIOEndpoint != "" {
		slog.Info("MinIO file storage enabled", "bucket", cfg.MinIOBucket)
	} else {
		slog.Warn("MinIO not configured; file bytes are memory-only")
	}
	storageService.SetProblemFileRevisionHook(problemService.RecordFileRevision)
	if stateStore == nil {
		storageService.SetProblemFileHeadReader(problemService.CurrentFileManifest)
	}
	server = &Server{
		recaptcha:       captchaSettings,
		captchaVerifier: newRecaptchaVerifier(),
		cfg:             cfg, auth: authService, problemService: problemService,
		judgeService:       judgeService,
		teamService:        teamService,
		contentService:     contentService,
		storageService:     storageService,
		contestBatchInputs: storageService,
		translator:         translator,
		redis:              client,
		ipLocations:        ipLocations,
		idempotency:        newIdempotencyCache(),
		stateStore:         stateStore,
		importTransport:    importTransport,
	}
	if stateStore != nil {
		service, err := social.New(stateStore.DB, client)
		if err != nil {
			return nil, fmt.Errorf("initialize community: %w", err)
		}
		server.socialService = service
	}
	return server, nil
}
func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Group(func(r chi.Router) {
		r.Use(s.auditOperation)

		// Public surface: registration checks closure before CAPTCHA and idempotency.
		r.With(s.requireRegistrationOpen, s.recaptchaMiddleware, s.withIdempotency).Post("/auth/register", s.register)
		r.Group(func(r chi.Router) {
			r.Use(s.recaptchaMiddleware)
			r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
				httpx.Write(w, r, http.StatusOK, map[string]any{"status": "ok", "time": time.Now()})
			})
			r.Get("/auth/capabilities", s.authCapabilities)
			r.Get("/auth/recaptcha-policy", s.recaptchaPolicy)
			r.Get("/site-pages/home", s.homepageProfile)
			r.Get("/site-pages/{page}", s.sitePage)
			r.Get("/i18n/locales", s.locales)
			r.Get("/i18n/translations", s.translations)
			r.Get("/personal/shares/{token}", s.fileSharePublic)
			r.Post("/personal/shares/{token}/download", s.fileShareDownload)
			r.Group(func(r chi.Router) {
				r.Use(s.withIdempotency)
				r.Post("/auth/login", s.login)
				r.Post("/auth/logout", s.logout)
				r.Post("/auth/refresh", s.refresh)
			})
		})

		// Authenticated surface: auth first, then the single route-level reCAPTCHA gate.
		r.Group(func(r chi.Router) {
			r.Use(s.requireAuth, s.recaptchaMiddleware)

			// Auth, personal account, preferences, and read-proof exchange.
			r.Post("/auth/recaptcha/{action}", s.recaptchaReadProof)
			r.Get("/auth/me", s.me)
			r.Get("/personal/favorites", s.favorites)
			r.Get("/personal/favorites/status", s.favoriteStatus)
			r.Get("/personal/profile/revisions", s.profileRevisions)
			r.Get("/personal/preferences/history", s.preferencesHistory)
			r.Get("/personal/preferences/history/{revisionId}", s.preferencesHistoryDetail)
			r.Get("/personal/files/import/domains", s.fileImportDomainsPublic)
			r.Group(func(r chi.Router) {
				r.Use(s.withIdempotency)
				r.Put("/personal/favorites", s.favorites)
				r.Patch("/personal/profile", s.updateProfile)
				r.Post("/personal/profile/revisions/{revisionId}/restore", s.restoreProfile)
				r.Patch("/personal/preferences", s.preferences)
				r.With(s.requireReason).Post("/personal/preferences/history/{revisionId}/restore", s.restorePreferences)
				r.Patch("/auth/email", s.changeEmail)
				r.Patch("/auth/password", s.changePassword)
			})

			// Teams and users.
			r.Get("/users", s.users)
			r.Get("/users/search", s.userSearch)
			r.Get("/users/{id}/profile", s.publicProfile)
			r.Get("/teams", s.listTeams)
			r.Get("/teams/{teamId}", s.teamProfile)
			r.Get("/teams/{teamId}/blacklist", s.listBlacklist)
			r.Get("/teams/{teamId}/me", s.teamMe)
			r.Get("/teams/{teamId}/users", s.teamUsers)
			r.Get("/teams/{teamId}/history", s.teamHistory)
			r.Get("/teams/{teamId}/history/{revisionId}", s.teamHistoryDetail)
			r.Get("/teams/{teamId}/join-requests", s.teamRequests)
			r.Get("/teams/{teamId}/invitations", s.teamInvitations)
			r.Get("/teams/invitations/{invitationId}", s.teamInvitation)
			r.Group(func(r chi.Router) {
				r.Use(s.withIdempotency)
				r.Post("/teams", s.createTeamDomain)
				r.Patch("/teams/{teamId}", s.patchTeam)
				r.Post("/teams/{teamId}/blacklist", s.addBlacklist)
				r.Post("/teams/join-by-uuid", s.joinTeamByUUID)
				r.Post("/teams/{teamId}/members/permissions", s.teamBatchPermissions)
				r.Patch("/teams/{teamId}/profile", s.teamProfile)
				r.Post("/teams/{teamId}/history/{revisionId}/restore", s.restoreTeamHistory)
				r.Post("/teams/{teamId}/join-requests/{requestId}/decision", s.teamRequests)
				r.Post("/teams/{teamId}/invitations", s.teamInvitations)
				r.Patch("/teams/{teamId}/invitations/{invitationId}", s.teamInvitations)
				r.Post("/teams/invitations/{invitationId}/accept", s.teamInvitation)
				r.Group(func(r chi.Router) {
					r.Use(s.requireReason)
					r.Post("/teams/{teamId}/members", s.addTeamMember)
					r.Delete("/teams/{teamId}/members/{userId}", s.removeTeamMember)
					r.Delete("/teams/{teamId}/blacklist/{userId}", s.removeBlacklist)
				})
			})

			// Problems and problem sets.
			r.Get("/problems", s.problems)
			r.Get("/problems/catalog/banks", s.problemBanks)
			r.Get("/problems/catalog/types", s.problemTypes)
			r.Get("/problems/catalog/tags", s.tags)
			r.Get("/problems/catalog/languages", s.languages)
			r.Get("/problems/translation-tasks/{taskId}", s.translateTaskStatus)
			r.Get("/problems/{slug}", s.problem)
			r.Get("/problems/{slug}/statistics", s.problemStatistics)
			r.Get("/problems/{slug}/translation-tasks", s.problemTranslationTasks)
			r.Get("/problems/{slug}/editor", s.problemEditor)
			r.Get("/problems/{slug}/editor/testdata", s.problemEditorTestdata)
			r.Get("/problems/{slug}/history/{section}", s.problemSectionHistory)
			r.Get("/problems/{slug}/history/{section}/{revisionId}", s.problemSectionHistoryDetail)
			r.Get("/problems/{slug}/attachments", s.problemStatementAttachments)
			r.Get("/problems/{slug}/attachments/{fileId}", s.problemStatementAttachmentDownload)
			r.Get("/problems/{slug}/editor/attachments/{fileId}", s.editorStatementAttachmentDownload)
			r.Get("/problems/{slug}/acl", s.problemACL)
			r.Get("/problems/{slug}/files", s.problemFileList)
			r.Get("/problems/{slug}/testdata/files/{fileId}/preview", s.testdataFilePreview)
			r.Post("/problems/{slug}/ide/run", s.ideRun)
			r.Post("/problems/{slug}/translate", s.translateProblem)
			r.With(withUploadTimeout(uploadTimeout), s.requireUploadEditorVersion).Post("/problems/{slug}/files", s.problemFileUpload)
			r.With(withUploadTimeout(uploadTimeout), s.requireUploadEditorVersion, s.withIdempotency).Post("/problems/{slug}/files/import", s.problemFileImport)
			r.Group(func(r chi.Router) {
				r.Use(s.requireEditorVersion, s.withIdempotency)
				r.Post("/problems/{slug}/files/operations", s.problemFileOperations)
				r.Patch("/problems/{slug}/files/{fileId}", s.problemFileMove)
				r.Delete("/problems/{slug}/files/{fileId}", s.problemFileDelete)
				r.Post("/problems/{slug}/files/delete-batch", s.problemFileDeleteBatch)
				r.Post("/problems/{slug}/files/move-batch", s.problemFileMoveBatch)
				r.Post("/problems/{slug}/files/{fileId}/extract", s.problemFileExtract)
			})
			r.Group(func(r chi.Router) {
				r.Use(s.withIdempotency)
				r.Post("/problems", s.createProblem)
				r.Post("/problems/{slug}/fork", s.forkProblem)
				r.Patch("/problems/{slug}/editor", s.patchProblemEditor)
				r.With(s.requireReason).Patch("/problems/{slug}/slug", s.renameProblem)
				r.Post("/problems/{slug}/publish", s.publishProblemEditor)
				r.Post("/problems/{slug}/history/{section}/{revisionId}/restore", s.restoreProblemSection)
				r.With(withUploadTimeout(uploadTimeout)).Post("/problems/{slug}/attachments", s.problemStatementAttachments)
				r.Group(func(r chi.Router) {
					r.Use(s.requireReason)
					r.Delete("/problems/{slug}", s.deleteProblem)
					r.Post("/problems/{slug}/restore", s.restoreProblem)
					r.Post("/problems/{slug}/acl", s.batchProblemGrants)
					r.Patch("/problems/{slug}/acl/settings", s.updateProblemACLSettings)
					r.Patch("/problems/{slug}/owner", s.transferProblemOwnership)
				})
			})
			r.Get("/problem-sets", s.problemSets)
			r.Get("/problem-sets/{id}", s.problemSetDetail)
			r.Get("/problem-sets/{id}/problems", s.problemSetProblems)
			r.Get("/problem-sets/{id}/scores", s.problemSetScores)
			r.Get("/problem-sets/{id}/history", s.problemSetHistory)
			r.Group(func(r chi.Router) {
				r.Use(s.withIdempotency)
				r.Post("/problem-sets", s.problemSetCreate)
				r.Patch("/problem-sets/{id}", s.problemSetPatch)
				r.Post("/problem-sets/{id}/history/{version}/restore", s.problemSetRestore)
			})

			// Personal files, drive, and upload progress stream.
			r.With(s.authorizeFileAccess).Get("/personal/files/{id}/download-url", s.downloadURL)
			r.With(s.authorizeFileAccess).Get("/personal/files/{id}/raw", s.fileRaw)
			r.With(withUploadTimeout(uploadTimeout)).Post("/personal/files/upload", s.uploadFileMultipart)
			r.Post("/personal/files/download-batch", s.downloadFileBatch)
			r.Group(func(r chi.Router) {
				r.Use(withUploadTimeout(uploadTimeout), s.withIdempotency)
				r.Post("/personal/files", s.uploadFile)
				r.Post("/personal/files/import", s.importFile)
			})
			r.Get("/personal/drive", s.driveMe)
			r.Get("/personal/drive/entries", s.driveEntriesList)
			r.With(withUploadTimeout(uploadTimeout)).Post("/personal/drive/entries", s.driveEntriesRequest)
			r.Post("/personal/drive/uploads/{operationId}/resolve", s.driveUploadResolve)
			r.Get("/personal/drive/history", s.driveHistory)
			r.Get("/personal/drive/history/{operationId}", s.driveHistoryDetail)
			r.Get("/personal/drive/history/{operationId}/changes", s.driveHistoryChanges)
			r.Get("/personal/drive/shares", s.driveSharesList)
			r.Post("/personal/drive/shares", s.driveShareCreate)
			r.Patch("/personal/drive/shares/{shareId}", s.driveShareRevoke)
			r.Group(func(r chi.Router) {
				r.Use(s.withIdempotency)
				r.Post("/personal/drive/operations", s.driveOperation)
				r.Post("/personal/drive/history/{operationId}/restore", s.driveHistoryRestore)
			})
			r.Get("/uploads/{uploadId}/events", s.uploadEvents)

			// Submissions.
			r.Get("/submissions", s.submissions)
			r.Get("/submissions/{submissionId}", s.submission)
			r.Get("/submissions/{submissionId}/result", s.submissionResult)
			r.Get("/submissions/{submissionId}/revisions", s.submissionRevisions)
			r.Get("/submissions/{submissionId}/sharing", s.submissionSharing)
			r.Get("/submissions/{submissionId}/revisions/{revisionId}/cases/{caseId}/previews", s.submissionCasePreviews)
			r.Get("/submissions/{submissionId}/revisions/{revisionId}/cases/{caseId}/testdata/{kind}", s.submissionCaseTestdata)
			r.Get("/submissions/{submissionId}/events", s.submissionEvents)
			r.With(withUploadTimeout(uploadTimeout)).Post("/submissions/temporary/files", s.uploadTemporaryFiles)
			r.Post("/submissions/temporary", s.createTemporarySubmission)
			r.Group(func(r chi.Router) {
				r.Use(s.withIdempotency)
				r.With(withMultipartUploadTimeout(uploadTimeout)).Post("/submissions", s.createSubmission)
				r.Post("/submissions/{submissionId}/fork", s.forkTemporarySubmission)
				r.Patch("/submissions/{submissionId}/sharing", s.submissionSharing)
				r.With(s.requireReason).Post("/submissions/{submissionId}/rejudge", s.rejudgeSubmission)
			})

			// Contests.
			r.Get("/virtual-participations", s.listVirtualParticipations)
			r.Get("/contests", s.listContests)
			r.Get("/contests/{contestId}", s.getContest)
			r.Get("/contests/{contestId}/batches", s.contestBatches)
			r.Get("/contests/{contestId}/batches/{batchId}", s.contestBatch)
			r.Get("/contests/{contestId}/scoreboard", s.contestScoreboard)
			r.Get("/contests/{contestId}/statistics", s.contestStatistics)
			r.Get("/contests/{contestId}/virtual/{virtualId}", s.getContestVirtual)
			r.Get("/contests/{contestId}/virtual/{virtualId}/scoreboard", s.contestVirtualScoreboard)
			r.Get("/contests/{contestId}/virtual/{virtualId}/submissions", s.contestVirtualSubmissions)
			r.Get("/contests/{contestId}/virtual/{virtualId}/problems/{problemLabel}", s.contestVirtualProblem)
			r.Get("/contests/{contestId}/acl", s.contestACL)
			r.Get("/contests/{contestId}/history/{section}", s.contestHistory)
			r.Get("/contests/{contestId}/history/{section}/{revisionId}", s.contestHistoryDetail)
			r.Get("/contests/{contestId}/problems/{problemLabel}/attachments", s.contestProblemStatementAttachments)
			r.Get("/contests/{contestId}/problems/{problemLabel}/attachments/{fileId}", s.contestProblemStatementAttachmentDownload)
			r.Get("/contests/{contestId}/acl/history", s.contestACLHistory)
			r.Get("/contests/{contestId}/acl/history/{revisionId}", s.contestACLDetail)
			r.Get("/contests/{contestId}/invitations", s.contestInvitations)
			r.Get("/contests/{contestId}/invitations/{invitationId}/history", s.contestInvitationHistory)
			r.Get("/contests/invitations/{invitationId}", s.contestInvitationPreview)
			r.Get("/contests/{contestId}/submissions", s.contestSubmissions)
			r.Get("/contests/{contestId}/problems/{problemLabel}", s.contestProblem)
			r.With(withUploadTimeout(uploadTimeout), s.withIdempotency).Post("/contests/{contestId}/problems/{problemLabel}/attachments", s.contestProblemStatementAttachments)
			r.With(withMultipartUploadTimeout(uploadTimeout), s.requireContestBatchTarget, s.trackContestBatchIngress, s.withIdempotencyLimit(s.contestBatchMultipartLimit())).Post("/contests/{contestId}/batches", s.createContestBatch)
			r.With(withMultipartUploadTimeout(uploadTimeout), s.withIdempotency).Post("/contests/{contestId}/virtual/{virtualId}/submit", s.contestVirtualSubmit)
			r.Group(func(r chi.Router) {
				r.Use(s.withIdempotency)
				r.Post("/contests", s.createContest)
				r.Post("/contests/{contestId}/virtual", s.createContestVirtual)
				r.Patch("/contests/{contestId}/virtual/{virtualId}", s.updateContestVirtual)
				r.Post("/contests/{contestId}/acl", s.contestACLChange)
				r.Post("/contests/{contestId}/history/{section}/{revisionId}/restore", s.contestHistoryRestore)
				r.Post("/contests/{contestId}/invitations", s.contestInvitationWrite)
				r.Patch("/contests/{contestId}/invitations/{invitationId}", s.contestInvitationWrite)
				r.Post("/contests/{contestId}/invitations/{invitationId}/restore", s.contestInvitationRestore)
				r.Post("/contests/invitations/{invitationId}/accept", s.contestInvitationAccept)
				r.Post("/contests/{contestId}/register", s.contestRegister)
				r.Patch("/contests/{contestId}", s.updateContest)
				r.Patch("/contests/{contestId}/batches/{batchId}", s.renameContestBatch)
				r.With(s.requireReason).Post("/contests/{contestId}/batches/{batchId}/terminate", s.terminateContestBatch)
				r.Post("/contests/{contestId}/submit", s.contestSubmit)
				r.With(s.requireReason).Delete("/contests/{contestId}", s.deleteContest)
			})

			// Pastes, chat, blogs, comments, and discussions.
			r.Get("/pastes", s.pastes)
			r.Get("/pastes/{id}", s.paste)
			r.Get("/pastes/{id}/history", s.pasteHistory)
			r.Get("/pastes/{id}/history/{version}", s.paste)
			r.Get("/chat/conversations", s.chatConversations)
			r.Get("/chat/conversations/with/{userId}", s.chatConversations)
			r.Get("/chat/conversations/{id}/messages", s.chatMessages)
			r.Get("/chat/events", s.chatEvents)
			r.Get("/blogs", s.listPosts)
			r.Get("/blogs/{slug}", s.getPost)
			r.Get("/blogs/{slug}/revisions", s.postRevisions)
			r.Get("/blogs/{slug}/revisions/{revisionNo}", s.postRevision)
			r.Get("/blogs/{slug}/operations", s.postOperations)
			r.Get("/blogs/{slug}/comments", s.listPostComments)
			r.Get("/blogs/{slug}/comments/{id}", s.getComment)
			r.Get("/blogs/{slug}/comments/{id}/revisions", s.commentRevisions)
			r.Get("/blogs/{slug}/comments/{id}/revisions/{revisionNo}", s.commentRevision)
			r.Get("/blogs/{slug}/comments/{id}/operations", s.commentOperations)
			r.Get("/discussions", s.listDiscussions)
			r.Get("/discussions/{id}", s.getDiscussion)
			r.Get("/discussions/{id}/revisions", s.discussionRevisions)
			r.Get("/discussions/{id}/revisions/{revisionNo}", s.discussionRevision)
			r.Get("/discussions/{id}/operations", s.discussionOperations)
			r.Get("/discussions/{id}/replies", s.listFloors)
			r.Get("/discussions/{discussionId}/replies/{id}", s.getFloor)
			r.Get("/discussions/{discussionId}/replies/{id}/revisions", s.floorRevisions)
			r.Get("/discussions/{discussionId}/replies/{id}/revisions/{revisionNo}", s.floorRevision)
			r.Get("/discussions/{discussionId}/replies/{id}/operations", s.floorOperations)
			r.Put("/blogs/{slug}/vote", s.setPostVote)
			r.Put("/blogs/{slug}/comments/{id}/reactions", s.setCommentReaction)
			r.Put("/discussions/{discussionId}/replies/{id}/reactions", s.setFloorReaction)
			r.Group(func(r chi.Router) {
				r.Use(s.withIdempotency)
				r.Post("/pastes", s.pastes)
				r.Patch("/pastes/{id}", s.pastes)
				r.Delete("/pastes/{id}", s.pastes)
				r.Post("/chat/messages", s.chatMessages)
				r.Post("/blogs", s.createPost)
				r.Patch("/blogs/{slug}", s.updatePost)
				r.Post("/blogs/{slug}/moderate", s.moderatePost)
				r.Post("/blogs/{slug}/expose", s.exposePost)
				r.Post("/blogs/{slug}/comments", s.createComment)
				r.Patch("/blogs/{slug}/comments/{id}", s.updateComment)
				r.Post("/discussions", s.createDiscussion)
				r.Patch("/discussions/{id}", s.updateDiscussion)
				r.Post("/discussions/{id}/lock", s.lockDiscussion)
				r.Post("/discussions/{id}/pin", s.pinDiscussion)
				r.Post("/discussions/{id}/moderate", s.moderateDiscussion)
				r.Post("/discussions/{id}/replies", s.createFloor)
				r.Patch("/discussions/{discussionId}/replies/{id}", s.updateFloor)
				r.Group(func(r chi.Router) {
					r.Use(s.requireReason)
					r.Delete("/blogs/{slug}", s.deletePost)
					r.Post("/blogs/{slug}/restore", s.restorePost)
					r.Post("/blogs/{slug}/revisions/{revisionId}/restore", s.restorePostRevision)
					r.Delete("/blogs/{slug}/comments/{id}", s.deleteComment)
					r.Post("/blogs/{slug}/comments/{id}/restore", s.restoreComment)
					r.Post("/blogs/{slug}/comments/{id}/revisions/{revisionId}/restore", s.restoreCommentRevision)
					r.Delete("/discussions/{id}", s.deleteDiscussion)
					r.Post("/discussions/{id}/restore", s.restoreDiscussion)
					r.Post("/discussions/{id}/revisions/{revisionId}/restore", s.restoreDiscussionRevision)
					r.Delete("/discussions/{discussionId}/replies/{id}", s.deleteFloor)
					r.Post("/discussions/{discussionId}/replies/{id}/restore", s.restoreFloor)
					r.Post("/discussions/{discussionId}/replies/{id}/revisions/{revisionId}/restore", s.restoreFloorRevision)
				})
			})

			// Platform administration.
			r.Group(func(r chi.Router) {
				r.Use(s.requirePlatformAdmin)
				r.Get("/admin/file-import-domains", s.adminFileImportDomains)
				r.Get("/admin/auth/settings", s.loginSettings)
				r.Get("/admin/logs/settings", s.auditSettings)
				r.Get("/admin/llm", s.adminGetLLMConfig)
				r.Get("/admin/judge/workers", s.adminJudgeWorkers)
				r.Get("/admin/judge/queue", s.adminJudgeQueue)
				r.Put("/admin/llm", s.adminPutLLMConfig)
				r.Post("/admin/llm/test", s.adminTestLLMConfig)
				r.Group(func(r chi.Router) {
					r.Use(s.withIdempotency)
					r.Put("/admin/logs/settings", s.updateAuditSettings)
					r.Group(func(r chi.Router) {
						r.Use(s.requireReason)
						r.Post("/admin/judge/queue/{jobId}/terminate", s.adminTerminateJudgeJob)
						r.Patch("/admin/judge/queue/{jobId}/priority", s.adminSetJudgeJobPriority)
						r.Patch("/admin/judge/workers/{workerId}/freeze", s.adminSetJudgeWorkerFrozen)
						r.Put("/admin/file-import-domains", s.updateFileImportDomains)
						r.Post("/admin/users/permissions", s.siteBatchPermissions)
						r.Put("/admin/users/{userId}/tags", s.adminSetUserTags)
						r.Patch("/admin/site-pages/home", s.updateHomepage)
						r.Patch("/admin/auth/settings", s.updateLoginSettings)
						r.Patch("/admin/blogs/{slug}/settings", s.updatePostSettings)
					})
				})
			})
			r.With(s.requireSiteResourceManager(teamModel.PermProblemManageAll), s.withIdempotency, s.requireReason).Post("/admin/problems/{slug}/rejudge", s.rejudgeProblem)

			// Scoped platform capabilities. The middleware re-reads role and the
			// effective site override rows on every request.
			r.Group(func(r chi.Router) {
				r.With(s.requireAdminCapability("admin.logs.view")).Get("/admin/logs", s.adminLogs)
				r.With(s.requireAdminCapability("admin.submissions.view")).Get("/admin/submissions", s.adminSubmissions)
				r.With(s.requireAdminCapability("admin.submissions.view")).Get("/admin/submissions/batches", s.adminContestBatches)
				r.With(s.requireAdminCapability("admin.submissions.view")).Get("/admin/submissions/batches/{batchId}", s.adminContestBatch)
				r.With(s.requireAdminCapability("admin.submissions.view")).Get("/admin/submissions/batches/{batchId}/log", s.adminContestBatchLog)
				r.With(s.requireAdminCapability("admin.users.manage")).Get("/admin/users", s.adminListUsers)
				r.With(s.requireAdminCapability("admin.users.manage")).Patch("/admin/users/{userId}", s.adminPatchUser)
				r.With(s.requireAdminCapability("admin.users.manage")).Patch("/admin/users/{userId}/password", s.adminSetPassword)
				r.With(s.requireAdminCapability("admin.recaptcha.manage")).Get("/admin/recaptcha", s.recaptchaPolicy)
				r.With(s.requireAdminCapability("admin.translate.manage")).Get("/admin/translate/tasks", s.adminTranslateTasks)
				r.With(s.requireAdminCapability("admin.translate.manage")).Get("/admin/translate/concurrency", s.adminTranslateConcurrency)
				r.With(s.requireAdminCapability("admin.translate.manage")).Post("/admin/translate/tasks/{taskId}/cancel", s.adminTranslateTaskCancel)
				r.With(s.requireAdminCapability("admin.translate.manage")).Post("/admin/translate/tasks/{taskId}/retry", s.adminTranslateTaskRetry)
				r.With(s.requireAdminCapability("admin.translate.manage")).Put("/admin/translate/concurrency", s.adminPutTranslateConcurrency)
				r.With(s.requireAdminCapability("admin.trash.manage")).Get("/admin/trash", s.adminTrash)
				r.With(s.requireAdminCapability("admin.trash.manage")).Get("/admin/problems/trash", s.adminProblemTrash)
				r.Group(func(r chi.Router) {
					r.Use(s.requireAdminCapability("admin.trash.manage"))
					r.Use(s.withIdempotency)
					r.With(s.requireReason).Post("/admin/trash/{type}/{id}/restore", s.adminTrashRestore)
				})
				r.Group(func(r chi.Router) {
					r.Use(s.requireAdminCapability("admin.problem_banks.manage"))
					r.Use(s.withIdempotency)
					r.Post("/admin/problem-banks", s.createProblemBank)
					r.With(s.requireReason).Patch("/admin/problem-banks/{bankId}", s.updateProblemBank)
				})
				r.Group(func(r chi.Router) {
					r.Use(s.requireAdminCapability("admin.recaptcha.manage"))
					r.Use(s.withIdempotency)
					r.With(s.requireReason).Put("/admin/recaptcha", s.updateRecaptcha)
				})
			})
		})
	})
	return r
}
func decode(r *http.Request, v any) error {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	return nil
}

func (s *Server) requireReason(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxIdempotentRequestBody+1))
		_ = r.Body.Close()
		if err != nil || len(body) > maxIdempotentRequestBody {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "privileged write requires a JSON reason", nil)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var input struct {
			Reason string `json:"reason"`
		}
		if json.NewDecoder(r.Body).Decode(&input) != nil || strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 2048 {
			httpx.Fail(w, r, http.StatusBadRequest, "reason_required", "privileged writes require a non-empty reason", nil)
			return
		}
		setOperationAuditReason(r, strings.TrimSpace(input.Reason))
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}
func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var x struct{ Email, Password, DisplayName string }
	if decode(r, &x) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "email, password and displayName are required", map[string]any{"fields": []string{"email", "password", "displayName"}, "reason": "format"})
		return
	}
	ip := s.auditClientIP(r)
	issued, e := s.auth.RegisterSession(r.Context(), auth.AuthRequest{IP: ip}, x.Email, x.Password, x.DisplayName)
	if errors.Is(e, auth.ErrRegistrationClosed) {
		httpx.Fail(w, r, 403, "registration_closed", "registration is closed", nil)
		return
	}
	if errors.Is(e, auth.ErrInvalidProfile) {
		httpx.Fail(w, r, 400, "invalid_input", "password must be 12-72 characters", map[string]any{"field": "password", "reason": "length"})
		return
	}
	if errors.Is(e, auth.ErrEmailExists) {
		httpx.Fail(w, r, 409, "email_exists", "email already exists", nil)
		return
	}
	if e != nil {
		httpx.Fail(w, r, 503, "database_error", "authentication service unavailable", nil)
		return
	}
	setOperationAuditActor(r, issued.User.ID)
	s.writeRefreshCookieWithTTL(w, r, issued.RefreshToken, issued.RefreshTTL)
	httpx.Write(w, r, 201, map[string]any{"user": issued.User, "accessToken": issued.AccessToken})
}
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var x struct{ Email, Password string }
	if decode(r, &x) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "email and password are required", map[string]any{"fields": []string{"email", "password"}, "reason": "format"})
		return
	}
	ip := s.auditClientIP(r)
	issued, e := s.auth.LoginSession(r.Context(), auth.AuthRequest{IP: ip}, x.Email, x.Password)
	if errors.Is(e, auth.ErrUnauthorized) {
		httpx.Fail(w, r, 401, "invalid_credentials", "email or password is incorrect", map[string]any{"field": "password"})
		return
	}
	if e != nil {
		httpx.Fail(w, r, 503, "database_error", "authentication service unavailable", nil)
		return
	}
	setOperationAuditActor(r, issued.User.ID)
	s.writeRefreshCookieWithTTL(w, r, issued.RefreshToken, issued.RefreshTTL)
	httpx.Write(w, r, 200, map[string]any{"user": issued.User, "accessToken": issued.AccessToken})
}
func (s *Server) refresh(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie("refresh_token")
	if err != nil {
		httpx.Fail(w, r, 401, "unauthorized", "refresh token required", nil)
		return
	}
	ip := s.auditClientIP(r)
	issued, err := s.auth.RefreshSession(r.Context(), auth.AuthRequest{IP: ip}, c.Value)
	if errors.Is(err, auth.ErrUnauthorized) {
		httpx.Fail(w, r, 401, "unauthorized", "refresh token invalid or replayed", nil)
		return
	}
	if err != nil {
		httpx.Fail(w, r, 503, "database_error", "authentication service unavailable", nil)
		return
	}
	setOperationAuditActor(r, issued.User.ID)
	s.writeRefreshCookieWithTTL(w, r, issued.RefreshToken, issued.RefreshTTL)
	httpx.Write(w, r, 200, map[string]any{"user": issued.User, "accessToken": issued.AccessToken, "refreshTokenRotated": issued.RefreshToken != ""})
}
func (s *Server) writeRefreshCookie(w http.ResponseWriter, r *http.Request, token string) {
	s.writeRefreshCookieWithTTL(w, r, token, s.auth.RefreshTTL())
}

func (s *Server) writeRefreshCookieWithTTL(w http.ResponseWriter, r *http.Request, token string, ttl time.Duration) {
	// The browser sees /api/auth/... behind the proxy. Root scope works with
	// both direct API requests and deployments using any proxy prefix.
	http.SetCookie(w, &http.Cookie{Name: "refresh_token", Value: token, Path: "/", HttpOnly: true, Secure: s.secureRefreshCookie(r), SameSite: http.SameSiteLaxMode, MaxAge: int(ttl.Seconds()), Expires: time.Now().Add(ttl)})
	s.expireRefreshCookie(w, r, "/auth")
}
func (s *Server) locales(w http.ResponseWriter, r *http.Request) {
	httpx.Write(w, r, 200, []map[string]any{{"code": "zh-CN", "name": "简体中文", "isDefault": true}, {"code": "en-US", "name": "English", "isDefault": false}})
}
func (s *Server) translations(w http.ResponseWriter, r *http.Request) {
	locale := r.URL.Query().Get("locale")
	if locale == "" {
		locale = "zh-CN"
	}
	httpx.Write(w, r, 200, map[string]any{"locale": locale, "namespace": "ui", "translations": map[string]string{"app.name": "HsOJ", "common.submit": "提交"}})
}
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		id, e := s.auth.ParseAccess(p)
		if e != nil {
			httpx.Fail(w, r, 401, "unauthorized", "authentication required", nil)
			return
		}
		u, ok := s.auth.UserByID(id)
		if !ok {
			httpx.Fail(w, r, 401, "unauthorized", "user not found", nil)
			return
		}
		setOperationAuditActor(r, u.ID)
		next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
	})
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	overrides := s.teamService.OverridesFor(uuid.Nil, u.ID, true)
	siteOverrides := s.teamService.SiteOverridesFor(u.ID)
	adminPermissions, err := s.teamService.AdminPermissions(r.Context(), u.ID)
	if err != nil {
		slog.Error("auth me admin permission resolution failed", "user", u.ID, "error", err)
		httpx.Fail(w, r, http.StatusInternalServerError, "internal_error", "account could not be loaded", nil)
		return
	}
	httpx.Write(w, r, 200, struct {
		auth.User
		AllowPermissions     []string `json:"allowPermissions"`
		DenyPermissions      []string `json:"denyPermissions"`
		SiteAllowPermissions []string `json:"siteAllowPermissions"`
		SiteDenyPermissions  []string `json:"siteDenyPermissions"`
		AdminPermissions     []string `json:"adminPermissions"`
	}{User: u, AllowPermissions: overrides.AllowPermissions, DenyPermissions: overrides.DenyPermissions, SiteAllowPermissions: siteOverrides.AllowPermissions, SiteDenyPermissions: siteOverrides.DenyPermissions, AdminPermissions: adminPermissions})
}

// adminProblemTrash serves GET /admin/problems/trash: every problem whose
// current revision is retracted, newest deletion first; q filters by
// case-insensitive slug/title substring; Accept-Language steers the title.
func (s *Server) adminProblemTrash(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	page, size := parsePageParams(r, 50, 100)
	items, total, err := s.problemService.AdminProblemTrashPage(u.ID, r.Header.Get("Accept-Language"), r.URL.Query().Get("q"), page, size)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	if items == nil {
		items = []problem.DeletedProblemSummary{}
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": items, "total": total, "page": page, "pageSize": size})
}

type adminTrashEntry struct {
	Type      string    `json:"type"`
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Version   int       `json:"version,omitempty"`
	DeletedAt time.Time `json:"deletedAt"`
	DeletedBy string    `json:"deletedBy,omitempty"`
	Reason    string    `json:"reason,omitempty"`
}

func (s *Server) adminTrash(w http.ResponseWriter, r *http.Request) {
	if s.stateStore == nil {
		httpx.Fail(w, r, 503, "database_unavailable", "recycle bin is unavailable", nil)
		return
	}
	typ := r.URL.Query().Get("type")
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	page, size := parsePageParams(r, 50, 100)
	offset := (page - 1) * size
	if typ == "problems" {
		u, _ := s.auth.ContextUser(r.Context())
		entries, total, err := s.problemService.AdminProblemTrashPage(u.ID, r.Header.Get("Accept-Language"), q, page, size)
		if err != nil {
			s.writeProblemError(w, r, err)
			return
		}
		items := make([]adminTrashEntry, 0, len(entries))
		for _, entry := range entries {
			items = append(items, adminTrashEntry{Type: "problems", ID: entry.Slug, Title: entry.Title, DeletedAt: entry.DeletedAt, DeletedBy: entry.DeletedBy.String(), Reason: entry.Reason})
		}
		httpx.Write(w, r, 200, map[string]any{"items": items, "total": total, "page": page, "pageSize": size})
		return
	}
	var countSQL, rowsSQL string
	switch typ {
	case "contests":
		countSQL = `SELECT count(*) FROM contest.contests WHERE deleted_at IS NULL AND COALESCE(data->>'deletedAt','')<>'' AND ($1='' OR strpos(lower(data->>'name'),lower($1))>0)`
		rowsSQL = `SELECT c.id,data->>'name',(data->>'deletedAt')::timestamptz,coalesce(data->>'deletedBy',''),coalesce(data->>'deletedReason',''),0 FROM contest.contests c WHERE deleted_at IS NULL AND COALESCE(data->>'deletedAt','')<>'' AND ($1='' OR strpos(lower(data->>'name'),lower($1))>0) ORDER BY (data->>'deletedAt')::timestamptz DESC,id LIMIT $2 OFFSET $3`
	case "discussions":
		countSQL = `SELECT count(*) FROM content.discussions WHERE deleted_at IS NULL AND COALESCE(data->>'deletedAt','')<>'' AND ($1='' OR strpos(lower(data->>'title'),lower($1))>0)`
		rowsSQL = `SELECT id,data->>'title',(data->>'deletedAt')::timestamptz,coalesce((SELECT o.data->>'actorId' FROM content.operations o WHERE o.data->>'entityType'='discussion' AND o.data->>'entityId'=d.id AND o.data->>'action'='retract' ORDER BY (o.data->>'occurredAt')::timestamptz DESC LIMIT 1),''),coalesce((SELECT o.data->>'reason' FROM content.operations o WHERE o.data->>'entityType'='discussion' AND o.data->>'entityId'=d.id AND o.data->>'action'='retract' ORDER BY (o.data->>'occurredAt')::timestamptz DESC LIMIT 1),''),0 FROM content.discussions d WHERE deleted_at IS NULL AND COALESCE(data->>'deletedAt','')<>'' AND ($1='' OR strpos(lower(data->>'title'),lower($1))>0) ORDER BY (data->>'deletedAt')::timestamptz DESC,id LIMIT $2 OFFSET $3`
	case "blogs":
		countSQL = `SELECT count(*) FROM content.posts WHERE deleted_at IS NULL AND COALESCE(data->>'deletedAt','')<>'' AND ($1='' OR strpos(lower(data->>'title'),lower($1))>0 OR strpos(lower(data->>'slug'),lower($1))>0)`
		rowsSQL = `SELECT id,coalesce(data->>'title',data->>'slug'),(data->>'deletedAt')::timestamptz,coalesce((SELECT o.data->>'actorId' FROM content.operations o WHERE o.data->>'entityType'='post' AND o.data->>'entityId'=p.id AND o.data->>'action'='retract' ORDER BY (o.data->>'occurredAt')::timestamptz DESC LIMIT 1),''),coalesce((SELECT o.data->>'reason' FROM content.operations o WHERE o.data->>'entityType'='post' AND o.data->>'entityId'=p.id AND o.data->>'action'='retract' ORDER BY (o.data->>'occurredAt')::timestamptz DESC LIMIT 1),''),0 FROM content.posts p WHERE deleted_at IS NULL AND COALESCE(data->>'deletedAt','')<>'' AND ($1='' OR strpos(lower(data->>'title'),lower($1))>0 OR strpos(lower(data->>'slug'),lower($1))>0) ORDER BY (data->>'deletedAt')::timestamptz DESC,id LIMIT $2 OFFSET $3`
	case "pastes":
		countSQL = `SELECT count(*) FROM content.pastes p JOIN content.paste_revisions r ON r.paste_id=p.id AND r.revision_no=p.revision_no WHERE p.deleted_at IS NOT NULL AND ($1='' OR strpos(lower(r.body),lower($1))>0)`
		rowsSQL = `SELECT p.id::text,left(r.body,120),p.deleted_at,coalesce(p.deleted_by::text,''),coalesce(p.deleted_reason,''),p.revision_no FROM content.pastes p JOIN content.paste_revisions r ON r.paste_id=p.id AND r.revision_no=p.revision_no WHERE p.deleted_at IS NOT NULL AND ($1='' OR strpos(lower(r.body),lower($1))>0) ORDER BY p.deleted_at DESC,p.id LIMIT $2 OFFSET $3`
	default:
		httpx.Fail(w, r, 400, "invalid_input", "type must be problems, contests, discussions, blogs, or pastes", nil)
		return
	}
	ctx := r.Context()
	tx, err := s.stateStore.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		httpx.Fail(w, r, 500, "internal_error", "failed to read recycle bin", nil)
		return
	}
	defer tx.Rollback()
	var total int
	if err := tx.QueryRowContext(ctx, countSQL, q).Scan(&total); err != nil {
		httpx.Fail(w, r, 500, "internal_error", "failed to read recycle bin", nil)
		return
	}
	rows, err := tx.QueryContext(ctx, rowsSQL, q, size, offset)
	if err != nil {
		httpx.Fail(w, r, 500, "internal_error", "failed to read recycle bin", nil)
		return
	}
	defer rows.Close()
	items := []adminTrashEntry{}
	for rows.Next() {
		var it adminTrashEntry
		it.Type = typ
		if err = rows.Scan(&it.ID, &it.Title, &it.DeletedAt, &it.DeletedBy, &it.Reason, &it.Version); err != nil {
			httpx.Fail(w, r, 500, "internal_error", "failed to read recycle bin", nil)
			return
		}
		items = append(items, it)
	}
	if rows.Err() != nil {
		httpx.Fail(w, r, 500, "internal_error", "failed to read recycle bin", nil)
		return
	}
	rows.Close()
	if err := tx.Commit(); err != nil {
		httpx.Fail(w, r, 500, "internal_error", "failed to read recycle bin", nil)
		return
	}
	httpx.Write(w, r, 200, map[string]any{"items": items, "total": total, "page": page, "pageSize": size})
}

func (s *Server) adminTrashRestore(w http.ResponseWriter, r *http.Request) {
	if s.stateStore == nil {
		httpx.Fail(w, r, 503, "database_unavailable", "recycle bin is unavailable", nil)
		return
	}
	var input struct {
		Reason          string `json:"reason"`
		ExpectedVersion int    `json:"expectedVersion"`
	}
	if decode(r, &input) != nil || strings.TrimSpace(input.Reason) == "" {
		httpx.Fail(w, r, 400, "invalid_input", "reason is required", nil)
		return
	}
	u, _ := s.auth.ContextUser(r.Context())
	id := chi.URLParam(r, "id")
	var err error
	switch chi.URLParam(r, "type") {
	case "problems":
		_, err = s.problemService.RestoreProblemFromTrash(r.Context(), u.ID, id, input.Reason)
	case "contests":
		var contestID uuid.UUID
		contestID, err = uuid.Parse(id)
		if err != nil {
			httpx.Fail(w, r, 400, "invalid_input", "id must be a UUID", nil)
			return
		}
		_, err = s.teamService.RestoreDeletedContest(r.Context(), u.ID, contestID, input.Reason)
	case "blogs":
		if _, e := uuid.Parse(id); e != nil {
			httpx.Fail(w, r, 400, "invalid_input", "id must be a UUID", nil)
			return
		}
		var slug string
		if e := s.stateStore.DB.QueryRowContext(r.Context(), `SELECT data->>'slug' FROM content.posts WHERE id=$1`, id).Scan(&slug); e != nil {
			if errors.Is(e, sql.ErrNoRows) {
				httpx.Fail(w, r, 404, "not_found", "blog not found", nil)
			} else {
				httpx.Fail(w, r, 500, "internal_error", "failed to find blog", nil)
			}
			return
		}
		_, _, err = s.contentService.RestorePostFromTrash(r.Context(), u.ID, slug, input.Reason)
	case "discussions":
		var discussionID uuid.UUID
		discussionID, err = uuid.Parse(id)
		if err != nil {
			httpx.Fail(w, r, 400, "invalid_input", "id must be a UUID", nil)
			return
		}
		_, _, err = s.contentService.RestoreDiscussionFromTrash(r.Context(), u.ID, discussionID, input.Reason)
	case "pastes":
		var pasteID uuid.UUID
		pasteID, err = uuid.Parse(id)
		if err != nil {
			httpx.Fail(w, r, 400, "invalid_input", "id must be a UUID", nil)
			return
		}
		if s.socialService == nil {
			httpx.Fail(w, r, 503, "social_unavailable", "paste service unavailable", nil)
			return
		}
		_, err = s.socialService.RestorePaste(r.Context(), u.ID, pasteID, input.ExpectedVersion, input.Reason)
	default:
		httpx.Fail(w, r, 400, "invalid_input", "unknown recycle bin type", nil)
		return
	}
	if err != nil {
		switch chi.URLParam(r, "type") {
		case "pastes":
			s.socialError(w, r, err)
		case "blogs", "discussions":
			s.writeContentError(w, r, err)
		case "contests":
			s.writeTeamError(w, r, err)
		default:
			s.writeProblemError(w, r, err)
		}
		return
	}
	httpx.Write(w, r, 200, map[string]any{"restored": true})
}

// users serves GET /users: the public directory.  Anonymous access allowed;
// q filters by case-insensitive displayName/signature substring, cursor
// pagination orders by createdAt descending.
func (s *Server) users(w http.ResponseWriter, r *http.Request) {
	limit := 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 100 {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "limit must be an integer between 1 and 100", map[string]any{"field": "limit", "reason": "range"})
			return
		}
		limit = parsed
	}
	viewer, _ := s.auth.ContextUser(r.Context())
	_ = viewer
	requestPage, pageSize := 0, 0
	cursor := r.URL.Query().Get("cursor")
	if r.URL.Query().Get("page") != "" || r.URL.Query().Get("pageSize") != "" {
		requestPage, pageSize = parsePageParams(r, 50, 100)
		limit = pageSize
		offset := int(^uint(0) >> 1)
		if requestPage-1 <= offset/limit {
			offset = (requestPage - 1) * limit
		}
		cursor = base64.URLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
	}
	page := s.auth.PublicUsers(r.URL.Query().Get("q"), cursor, limit)
	response := map[string]any{"items": page.Items, "total": page.Total, "page": requestPage, "pageSize": pageSize}
	if page.NextCursor != "" {
		response["nextCursor"] = page.NextCursor
	}
	httpx.Write(w, r, http.StatusOK, response)
}

func (s *Server) publicProfile(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid user id", nil)
		return
	}
	p, ok := s.auth.PublicProfileByID(id)
	if !ok {
		httpx.Fail(w, r, 404, "not_found", "user profile not found", nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, p)
}
func (s *Server) optionalViewerID(r *http.Request) uuid.UUID {
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if token == "" {
		return uuid.Nil
	}
	id, err := s.auth.ParseAccess(token)
	if err != nil {
		return uuid.Nil
	}
	if _, ok := s.auth.UserByID(id); !ok {
		return uuid.Nil
	}
	return id
}
func (s *Server) updateProfile(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var x auth.ProfileInput
	if decode(r, &x) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid profile", nil)
		return
	}
	revision, err := s.auth.UpdateProfile(u.ID, x)
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid profile", nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, revision)
}
func (s *Server) profileRevisions(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	revisions, ok := s.auth.ProfileHistory(u.ID)
	if !ok {
		httpx.Fail(w, r, 404, "not_found", "user not found", nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": revisions})
}
func (s *Server) restoreProfile(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "revisionId"))
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid revision id", nil)
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid profile restore request", nil)
		return
	}
	revision, err := s.auth.RestoreProfile(u.ID, id, input.Reason)
	if err != nil {
		httpx.Fail(w, r, 404, "not_found", "profile revision not found", nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, revision)
}
func (s *Server) preferences(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var x auth.PreferencesInput
	if decode(r, &x) != nil || (x.PreferredLocale == nil && x.DefaultCodeOpen == nil) {
		httpx.Fail(w, r, 400, "invalid_input", "preferredLocale or defaultCodeOpen is required", nil)
		return
	}
	updated, err := s.auth.UpdatePreferences(u.ID, x)
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid preferredLocale", nil)
		return
	}
	httpx.Write(w, r, 200, updated)
}
func (s *Server) changeEmail(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var x struct {
		CurrentPassword string `json:"currentPassword"`
		NewEmail        string `json:"newEmail"`
	}
	if decode(r, &x) != nil || x.CurrentPassword == "" || x.NewEmail == "" {
		httpx.Fail(w, r, 400, "invalid_input", "currentPassword and newEmail are required", nil)
		return
	}
	ip := s.auditClientIP(r)
	issued, err := s.auth.ChangeEmailSession(r.Context(), auth.AuthRequest{IP: ip}, u.ID, x.CurrentPassword, x.NewEmail)
	if errors.Is(err, auth.ErrUnauthorized) {
		httpx.Fail(w, r, 401, "invalid_credentials", "currentPassword is incorrect", map[string]any{"field": "password"})
		return
	}
	if errors.Is(err, auth.ErrEmailExists) {
		httpx.Fail(w, r, 409, "email_exists", "email already exists", nil)
		return
	}
	if errors.Is(err, auth.ErrInvalidProfile) {
		httpx.Fail(w, r, 400, "invalid_input", "invalid email", nil)
		return
	}
	if err != nil {
		httpx.Fail(w, r, 503, "database_error", "authentication service unavailable", nil)
		return
	}
	s.writeRefreshCookieWithTTL(w, r, issued.RefreshToken, issued.RefreshTTL)
	httpx.Write(w, r, http.StatusOK, map[string]any{"user": issued.User, "accessToken": issued.AccessToken})
}
func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var x struct {
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
	}
	if decode(r, &x) != nil || x.CurrentPassword == "" || x.NewPassword == "" {
		httpx.Fail(w, r, 400, "invalid_input", "currentPassword and newPassword are required", nil)
		return
	}
	ip := s.auditClientIP(r)
	issued, err := s.auth.ChangePasswordSession(r.Context(), auth.AuthRequest{IP: ip}, u.ID, x.CurrentPassword, x.NewPassword)
	if errors.Is(err, auth.ErrUnauthorized) {
		httpx.Fail(w, r, 401, "invalid_credentials", "currentPassword is incorrect", map[string]any{"field": "password"})
		return
	}
	if errors.Is(err, auth.ErrInvalidProfile) {
		httpx.Fail(w, r, 400, "invalid_input", "password must contain at least 12 characters", nil)
		return
	}
	if err != nil {
		httpx.Fail(w, r, 503, "database_error", "authentication service unavailable", nil)
		return
	}
	s.writeRefreshCookieWithTTL(w, r, issued.RefreshToken, issued.RefreshTTL)
	httpx.Write(w, r, http.StatusOK, map[string]any{"accessToken": issued.AccessToken, "passwordChanged": true})
}

func (s *Server) problems(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var filter problem.ListFilter
	if raw := r.URL.Query().Get("teamId"); raw != "" {
		teamID, err := uuid.Parse(raw)
		if err != nil || teamID == uuid.Nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid teamId", nil)
			return
		}
		filter.TeamID = &teamID
	}
	if raw := r.URL.Query().Get("ownerId"); raw != "" {
		ownerID, err := uuid.Parse(raw)
		if err != nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid ownerId", nil)
			return
		}
		filter.OwnerID = ownerID
	}
	if raw := r.URL.Query().Get("bankId"); raw != "" {
		bankID, err := uuid.Parse(raw)
		if err != nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid bankId", map[string]any{"field": "bankId", "reason": "format"})
			return
		}
		filter.BankID = bankID
	}
	// bankIds: comma-separated multi-bank form (matches ANY listed bank).
	for _, raw := range strings.Split(r.URL.Query().Get("bankIds"), ",") {
		if raw = strings.TrimSpace(raw); raw == "" {
			continue
		}
		bankID, err := uuid.Parse(raw)
		if err != nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid bankIds entry", map[string]any{"field": "bankIds", "reason": "format"})
			return
		}
		filter.BankIDs = append(filter.BankIDs, bankID)
	}
	filter.Scope = r.URL.Query().Get("scope")
	if filter.Scope != "" && filter.Scope != "public" && filter.Scope != "owned" && filter.Scope != "shared" && filter.Scope != "all" {
		httpx.Fail(w, r, 400, "invalid_input", "invalid problem scope", nil)
		return
	}
	// Advanced search: q (slug/title/tag substring), difficulty (integer,
	// bigger = harder; 0/unset = unrated), tags.
	filter.Q = r.URL.Query().Get("q")
	if raw := r.URL.Query().Get("difficulty"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "difficulty must be a non-negative integer (bigger = harder)",
				map[string]any{"field": "difficulty", "reason": "range"})
			return
		}
		filter.Difficulty = problem.Difficulty(parsed)
	}
	if raw := r.URL.Query().Get("tags"); raw != "" {
		filter.Tags = strings.Split(raw, ",")
	}
	// Offset pagination: one page per request (the catalog is growing into
	// the thousands; the client no longer pulls the whole list).
	page, pageSize := parsePageParams(r, 50, 100)
	pageItems, total, err := s.problemService.ListProblemPage(u.ID, filter, page, pageSize)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	s.fillProblemStats(u.ID, pageItems)
	httpx.Write(w, r, http.StatusOK, map[string]any{
		"items": pageItems, "total": total, "page": page, "pageSize": pageSize,
	})
}

// parsePageParams reads 1-based page + pageSize with defaults and bounds.
func parsePageParams(r *http.Request, defaultSize, max int) (int, int) {
	page := 1
	if raw := r.URL.Query().Get("page"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 1 {
			page = parsed
		}
	}
	size := defaultSize
	if raw := r.URL.Query().Get("pageSize"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 1 {
			size = parsed
			if size > max {
				size = max
			}
		}
	}
	return page, size
}
func (s *Server) createProblem(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var x problem.ProblemInput
	if decode(r, &x) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid problem", nil)
		return
	}
	if !s.teamService.AllowedByDefault(u.ID, uuid.Nil, teamModel.PermProblemCreate) {
		httpx.Fail(w, r, 403, "forbidden", "problem creation is disabled", nil)
		return
	}
	if x.TimeLimitMS == 0 {
		x.TimeLimitMS = 1000
	}
	if x.MemoryLimitKB == 0 {
		x.MemoryLimitKB = 262144
	}
	created, err := s.problemService.CreateProblem(u.ID, x)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, created)
}
func (s *Server) problem(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	detail, err := s.problemService.ReaderProblem(u.ID, chi.URLParam(r, "slug"))
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	if r.URL.Query().Get("published") == "true" {
		if published, ok := problem.PublishedDetail(detail); ok {
			detail = published
		}
	}
	if detail.CurrentRevision.TypeCode == "output_only" {
		if data, err := s.problemService.LatestPublishedTestData(u.ID, detail.Slug); err == nil {
			detail.SubmissionFiles, _ = problem.OutputFiles(data)
		}
	}
	withDetail := []problem.ProblemSummary{detail.ProblemSummary}
	s.fillProblemStats(u.ID, withDetail)
	detail.ProblemSummary = withDetail[0]
	httpx.Write(w, r, http.StatusOK, detail)
}

// fillProblemStats materializes the read-time statistics: per-problem
// judged-submission counts plus the caller's solve state (omitted for
// anonymous callers and never-submitted problems).
func (s *Server) fillProblemStats(actor uuid.UUID, summaries []problem.ProblemSummary) {
	if len(summaries) == 0 {
		return
	}
	ids := make([]uuid.UUID, len(summaries))
	for i, item := range summaries {
		ids[i] = item.ID
	}
	stats, statuses, err := s.judgeService.ProblemReadStats(actor, ids)
	if err != nil {
		panic(err)
	}
	for i := range summaries {
		if stat, ok := stats[summaries[i].ID]; ok {
			summaries[i].Stats = &stat
		}
		if status, ok := statuses[summaries[i].ID]; ok && actor != uuid.Nil {
			summaries[i].MyStatus = status
		}
	}
}

// tags serves GET /tags: login required, no captcha; q filters
// case-insensitively, empty q returns the most used tags.
func (s *Server) tags(w http.ResponseWriter, r *http.Request) {
	page := 1
	if raw := r.URL.Query().Get("page"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 10000 {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "page must be an integer between 1 and 10000", map[string]any{"field": "page", "reason": "range"})
			return
		}
		page = parsed
	}
	limit := 10
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 50 {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "limit must be an integer between 1 and 50", map[string]any{"field": "limit", "reason": "range"})
			return
		}
		limit = parsed
	}
	items := s.problemService.ListTagsPage(r.URL.Query().Get("q"), limit, (page-1)*limit)
	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": items, "hasMore": hasMore})
}

// problemMetaPatch serves PATCH /problems/{slug}/meta: tags/difficulty are
// curation data — no revision is created; edit permission applies.

// languages serves the pinned-language catalog (two-level picker model).
func (s *Server) languages(w http.ResponseWriter, r *http.Request) {
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": problem.LanguageVersions()})
}

func (s *Server) problemBanks(w http.ResponseWriter, r *http.Request) {
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": s.problemService.Banks()})
}
func (s *Server) createProblemBank(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input problem.BankInput
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid problem bank", nil)
		return
	}
	created, err := s.problemService.CreateBank(u.ID, input)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, created)
}
func (s *Server) updateProblemBank(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "bankId"))
	if err != nil {
		s.writeProblemError(w, r, problem.ErrInvalidInput)
		return
	}
	var input problem.BankUpdateInput
	if decode(r, &input) != nil {
		s.writeProblemError(w, r, problem.ErrInvalidInput)
		return
	}
	updated, err := s.problemService.UpdateBank(u.ID, id, input)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, updated)
}
func (s *Server) problemTypes(w http.ResponseWriter, r *http.Request) {
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": s.problemService.Types()})
}

func (s *Server) deleteProblem(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid problem retraction request", nil)
		return
	}
	result, err := s.problemService.DeleteProblemWithResult(u.ID, chi.URLParam(r, "slug"), input.Reason)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"deleted": true, "archivedSlug": result.ArchivedSlug})
}
func (s *Server) restoreProblem(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid problem restore request", nil)
		return
	}
	restored, err := s.problemService.RestoreProblem(u.ID, chi.URLParam(r, "slug"), input.Reason)
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, restored)
}

// testdataFilePreview serves the manager-only small-file preview: edit
// permission on the problem, the file must be this problem's testdata, and
// only UTF-8 text strictly below 1024 bytes carries content.  Independent
// from the student download policies, which stay untouched.
func (s *Server) testdataFilePreview(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	slug := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "slug")))
	fileID, err := uuid.Parse(chi.URLParam(r, "fileId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid file id", nil)
		return
	}
	if _, err := s.problemService.SystemProblem(slug); err != nil {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "problem not found", nil)
		return
	}
	if !s.problemService.Can(u.ID, slug, problem.PermissionEdit) {
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "problem edit permission is required", nil)
		return
	}
	// 合法来源：本题的 testdata 文件，或本题文件空间（左侧文件树——测试点
	// 可引用树内文件）里的文件。
	record, err := s.storageService.Record(fileID.String())
	if err != nil || record.ProblemSlug != slug ||
		(record.Category != storage.TestData && record.Category != storage.ProblemFile) {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "testdata file not found", nil)
		return
	}
	if !s.problemService.CanDownloadBoundFile(u.ID, fileID, slug) {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "testdata file not found", nil)
		return
	}
	preview := struct {
		FileID      string  `json:"fileId"`
		Size        int64   `json:"size"`
		ContentType string  `json:"contentType"`
		Editable    bool    `json:"editable"`
		Text        *string `json:"text,omitempty"`
	}{FileID: record.ID, Size: record.Size, ContentType: record.ContentType}
	if record.Size < 1024 {
		// Zero bytes are trivially valid UTF-8; avoid the content read.
		if record.Size == 0 {
			preview.Editable = true
			empty := ""
			preview.Text = &empty
		} else if content, err := s.storageService.Get(r.Context(), record.ID); err == nil && utf8.ValidString(content) {
			preview.Editable = true
			preview.Text = &content
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.Write(w, r, http.StatusOK, preview)
}

func (s *Server) writeProblemError(w http.ResponseWriter, r *http.Request, err error) {
	var draftInvalid *problem.DraftValidationError
	switch {
	case errors.As(err, &draftInvalid):
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", draftInvalid.Message, nil)
	case errors.Is(err, problem.ErrRevisionConflict):
		httpx.Fail(w, r, http.StatusConflict, "revision_conflict", "problem revision changed; preserve local edits and reload before retrying", nil)
	case errors.Is(err, problem.ErrProblemIdentityChanged):
		httpx.Fail(w, r, http.StatusConflict, "problem_identity_changed", "problem identity changed; reload the problem before retrying", nil)
	case errors.Is(err, problem.ErrLinkLossNotConfirmed):
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "explicit confirmation that previous links may stop resolving is required", nil)
	case errors.Is(err, problem.ErrActiveTranslations):
		httpx.Fail(w, r, http.StatusConflict, "active_translations", "problem has active translation tasks; wait for them to finish before changing or archiving it", nil)
	case errors.Is(err, problem.ErrInvalidCurrentRevision):
		httpx.Fail(w, r, http.StatusInternalServerError, "invalid_problem_revision_state", "problem current revision is invalid", nil)
	case errors.Is(err, problem.ErrInvalidInput):
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid problem request", nil)
	case errors.Is(err, problem.ErrSlugExists):
		httpx.Fail(w, r, http.StatusConflict, "slug_exists", "problem or bank slug already exists", nil)
	case errors.Is(err, problem.ErrRemoteBank):
		httpx.Fail(w, r, http.StatusUnprocessableEntity, "remote_bank_unavailable", "remote problem banks are reserved for a future adapter", nil)
	case errors.Is(err, problem.ErrUnauthorized):
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "permission denied", nil)
	case errors.Is(err, problem.ErrNotFound):
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "problem resource not found", nil)
	default:
		httpx.Fail(w, r, http.StatusInternalServerError, "internal_error", "problem operation failed", nil)
	}
}
func (s *Server) workspaces(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	httpx.Write(w, r, 200, map[string]any{"items": []any{map[string]any{"type": "personal", "ownerId": u.ID}}})
}
func (s *Server) submissions(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	query := judge.SubmissionQuery{
		Scope:       r.URL.Query().Get("scope"),
		ProblemSlug: r.URL.Query().Get("problemSlug"),
		Cursor:      r.URL.Query().Get("cursor"),
	}
	if query.Scope == "all" && !s.auth.IsAdmin(u.ID) {
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "platform administrator access required", nil)
		return
	}
	var sortErr error
	query.Sort, sortErr = judge.ParseSubmissionSort(r.URL.Query().Get("sort"))
	query.Subject = r.URL.Query().Get("subject")
	if sortErr != nil || len(query.Sort) > 0 && strings.TrimSpace(query.ProblemSlug) == "" || query.Subject != "" && query.Subject != "all" && query.Subject != "personal" && query.Subject != "team" || query.Subject != "" && query.Scope != "team" {
		httpx.Fail(w, r, 400, "invalid_input", "invalid submission sorting or subject filter", map[string]any{"field": "sort"})
		return
	}
	if query.Scope == "" {
		query.Scope = "mine"
	}
	if query.Scope != "mine" && query.Scope != "public" && query.Scope != "team" && query.Scope != "all" {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "scope must be mine, public, team or all", map[string]any{"field": "scope", "reason": "pattern"})
		return
	}
	if query.Scope == "all" && strings.TrimSpace(query.ProblemSlug) == "" {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "problemSlug is required with scope=all", map[string]any{"field": "problemSlug", "reason": "required"})
		return
	}
	if query.Scope == "all" {
		w.Header().Set("Cache-Control", "private, no-store")
	}
	for name, target := range map[string]*uuid.UUID{"contestId": &query.ContestID, "virtualId": &query.VirtualParticipationID, "teamId": &query.TeamID} {
		raw := r.URL.Query().Get(name)
		if raw == "" {
			continue
		}
		parsed, err := uuid.Parse(raw)
		if err != nil || (name == "teamId" && parsed == uuid.Nil) {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid "+name, nil)
			return
		}
		*target = parsed
	}
	if query.Scope == "team" && query.TeamID == uuid.Nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "teamId is required with scope=team", map[string]any{"field": "teamId", "reason": "format"})
		return
	}
	if raw := r.URL.Query().Get("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 100 {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "limit must be an integer between 1 and 100", map[string]any{"field": "limit", "reason": "range"})
			return
		}
		query.Limit = limit
	}
	// Substring search: q matches problem slug / submission id; user matches
	// a submitter by display name (or a verbatim submitter UUID).
	query.Q = r.URL.Query().Get("q")
	for _, status := range r.URL.Query()["status"] {
		if !validSubmissionListStatus(status) {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid submission status filter", map[string]any{"field": "status"})
			return
		}
		query.Statuses = append(query.Statuses, status)
	}
	query.Languages = r.URL.Query()["language"]
	var dateErr error
	query.CreatedFrom, query.CreatedBefore, dateErr = parseDirectoryDates(r.URL.Query())
	if dateErr != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", dateErr.Error(), nil)
		return
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("user")); raw != "" {
		if id, err := uuid.Parse(raw); err == nil {
			query.UserIDs = []uuid.UUID{id}
		} else {
			query.UserIDs = s.auth.SearchUserIDsByName(raw)
			if len(query.UserIDs) == 0 {
				// Unknown name: no match instead of an unfiltered listing.
				query.UserIDs = []uuid.UUID{uuid.New()}
			}
		}
	}
	if raw := r.URL.Query().Get("page"); raw != "" || r.URL.Query().Get("pageSize") != "" {
		page, pageSize := parsePageParams(r, 50, 100)
		query.Page, query.PageSize = page, pageSize
		items, total, err := s.judgeService.ListPaged(u.ID, query)
		if err != nil {
			s.writeJudgeError(w, r, err)
			return
		}
		httpx.Write(w, r, http.StatusOK, map[string]any{
			"items": items, "total": total, "page": page, "pageSize": pageSize,
		})
		return
	}
	items, next, err := s.judgeService.ListPage(u.ID, query)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	response := map[string]any{"items": items}
	if next != "" {
		response["nextCursor"] = next
	} else {
		response["nextCursor"] = nil
	}
	httpx.Write(w, r, http.StatusOK, response)
}

func (s *Server) adminSubmissions(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	query := judge.SubmissionQuery{Q: r.URL.Query().Get("q"), Languages: r.URL.Query()["language"]}
	query.RestrictedAdmin = !s.auth.IsAdmin(u.ID)
	for _, status := range r.URL.Query()["status"] {
		if !validSubmissionListStatus(status) {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid submission status filter", map[string]any{"field": "status"})
			return
		}
		query.Statuses = append(query.Statuses, status)
	}
	var err error
	query.CreatedFrom, query.CreatedBefore, err = parseDirectoryDates(r.URL.Query())
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", err.Error(), nil)
		return
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("user")); raw != "" {
		if id, e := uuid.Parse(raw); e == nil {
			query.UserIDs = []uuid.UUID{id}
		} else {
			query.UserIDs = s.auth.SearchUserIDsByName(raw)
			if len(query.UserIDs) == 0 {
				query.UserIDs = []uuid.UUID{uuid.New()}
			}
		}
	}
	query.Page, query.PageSize = parsePageParams(r, 50, 100)
	items, total, err := s.judgeService.AdminListPaged(u.ID, query)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": items, "total": total, "page": query.Page, "pageSize": query.PageSize})
}

func (s *Server) submission(w http.ResponseWriter, r *http.Request) {
	s.writeSubmissionOrResult(w, r, false)
}

func (s *Server) submissionResult(w http.ResponseWriter, r *http.Request) {
	s.writeSubmissionOrResult(w, r, true)
}

func (s *Server) writeSubmissionOrResult(w http.ResponseWriter, r *http.Request, resultOnly bool) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "submissionId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid submission id", nil)
		return
	}
	view, err := s.judgeService.View(u.ID, id)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	s.populateCompileArtifactPreviews(ctx, &view)
	cancel()
	w.Header().Set("Cache-Control", "private, no-store")
	if resultOnly {
		httpx.Write(w, r, http.StatusOK, view.CurrentRevision)
		return
	}
	httpx.Write(w, r, http.StatusOK, view)
}

func (s *Server) submissionRevisions(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "submissionId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid submission id", nil)
		return
	}
	view, err := s.judgeService.View(u.ID, id)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	s.populateCompileArtifactPreviews(ctx, &view)
	cancel()
	w.Header().Set("Cache-Control", "private, no-store")
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": view.Revisions})
}

func (s *Server) submissionEvents(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "submissionId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid submission id", nil)
		return
	}
	events, cancel, err := s.judgeService.Subscribe(u.ID, id)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	defer cancel()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("X-Request-ID", httpx.RequestID(r))
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	writeEvent(w, flusher, "stream.open", map[string]any{"submissionId": id.String()})
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	view, err := s.judgeService.View(u.ID, id)
	var previous []byte
	if err == nil {
		writeEvent(w, flusher, "submission.snapshot", view)
		previous, _ = json.Marshal(view)
	}
	writeChanged := func(current judge.SubmissionView) {
		raw, err := json.Marshal(current)
		if err != nil || bytes.Equal(previous, raw) {
			return
		}
		previous = raw
		writeEvent(w, flusher, "submission.updated", current)
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			// Keep the connection alive through proxies and recheck permissions.
			current, err := s.judgeService.View(u.ID, id)
			if err != nil {
				return
			}
			writeChanged(current)
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		case _, ok := <-events:
			if !ok {
				return
			}
			current, viewErr := s.judgeService.View(u.ID, id)
			if viewErr != nil {
				return
			}
			writeChanged(current)
		}
	}
}

func writeEvent(w http.ResponseWriter, flusher http.Flusher, name string, data any) {
	raw, err := json.Marshal(data)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, raw)
	if flusher != nil {
		flusher.Flush()
	}
}

func (s *Server) createSubmission(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	uploadID, progress := uploadProgressID(w, r)
	if r.URL.Query().Has("uploadId") && !progress {
		return
	}
	var input submissionRequest
	if s.decodeSubmissionWithProgress(w, r, u.ID, uploadID, progress, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid submission payload", map[string]any{"reason": "format"})
		return
	}
	s.publishUploadPhase(r, u.ID, uploadID, progress, "saving", 1, 1, -1, 0)
	teamID := uuid.Nil
	if input.TeamID != nil {
		if *input.TeamID == uuid.Nil {
			httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid teamId", map[string]any{"field": "teamId", "reason": "format"})
			return
		}
		teamID = *input.TeamID
	}
	if !s.teamService.AllowedByDefault(u.ID, uuid.Nil, teamModel.PermSubmissionCreate) {
		httpx.Fail(w, r, 403, "forbidden", "submission permission denied", nil)
		return
	}
	var publisher judge.JobPublisher
	if s.redis != nil {
		publisher = func(ctx context.Context, job judge.Job) error {
			_, err := judge.PublishJob(ctx, s.redis, s.cfg.JudgeJobsStream, job)
			return err
		}
	}
	created, err := s.judgeService.Create(r.Context(), judge.SubmissionInput{
		Actor: u.ID, TeamID: teamID, ProblemSlug: input.ProblemSlug, Language: input.Language,
		Answers: input.Answers, SourceText: input.Source, PartnerSourceText: input.PartnerSource, DefaultOpen: u.DefaultCodeOpen, OpenSource: input.OpenSource, Public: input.Public,
		Reason:         input.Reason,
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
	}, publisher)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusAccepted, created)
}

func (s *Server) rejudgeSubmission(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "submissionId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid submission id", nil)
		return
	}
	var publisher judge.JobPublisher
	if s.redis != nil {
		publisher = func(ctx context.Context, job judge.Job) error {
			_, err := judge.PublishJob(ctx, s.redis, s.cfg.JudgeJobsStream, job)
			return err
		}
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid rejudge request", nil)
		return
	}
	updated, err := s.judgeService.Rejudge(r.Context(), u.ID, id, input.Reason, publisher)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusAccepted, updated)
}

func (s *Server) rejudgeProblem(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	if !s.problemService.Can(u.ID, chi.URLParam(r, "slug"), problem.PermissionManage) {
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "problem management permission required", nil)
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid rejudge request", nil)
		return
	}
	count, err := s.judgeService.RejudgeProblem(r.Context(), u.ID, chi.URLParam(r, "slug"), input.Reason)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusAccepted, map[string]int{"queued": count})
}

func (s *Server) requireSiteResourceManager(permission teamModel.Permission) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			actor, ok := s.auth.ContextUser(r.Context())
			if !ok || !s.teamService.CanManageSiteResource(actor.ID, permission) {
				httpx.Fail(w, r, http.StatusForbidden, "forbidden", "site resource management permission required", nil)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ideRun serves POST /problems/{slug}/ide/run: the online IDE compile-and-
// run.  Body {language, source, input, expectedOutput?}; returns stdout/stderr plus
// stdout formatted in TopCoder brace notation when it parses as a flat list
// (unparseable output is returned verbatim).
func (s *Server) ideRun(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	if s.teamService.HasActiveContestProblem(u.ID, chi.URLParam(r, "slug"), time.Now().UTC()) {
		s.writeJudgeError(w, r, judge.ErrContestSubmissionRequired)
		return
	}
	var input struct {
		Language       string  `json:"language"`
		Source         string  `json:"source"`
		Input          string  `json:"input"`
		ExpectedOutput *string `json:"expectedOutput"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "language, source and input are required", map[string]any{"fields": []string{"language", "source", "input"}, "reason": "format"})
		return
	}
	var publisher judge.JobPublisher
	if s.redis != nil {
		publisher = func(ctx context.Context, job judge.Job) error {
			_, err := judge.PublishJob(ctx, s.redis, s.cfg.JudgeJobsStream, job)
			return err
		}
	}
	jobID, runID, err := s.judgeService.RunSample(r.Context(), judge.SampleRunRequest{
		Actor: u.ID, ProblemSlug: chi.URLParam(r, "slug"), Language: input.Language,
		Source: input.Source, SampleInput: input.Input, ExpectedOutput: input.ExpectedOutput,
	}, publisher)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	result, err := s.judgeService.WaitSample(r.Context(), jobID)
	if err != nil {
		s.writeJudgeError(w, r, err)
		return
	}
	readSample := func(kind string) (string, bool) {
		content, readErr := s.judgeService.ReadSampleArtifact(r.Context(), u.ID, chi.URLParam(r, "slug"), jobID, kind)
		if readErr != nil {
			s.writeJudgeError(w, r, readErr)
			return "", false
		}
		return string(content), true
	}
	stdout, ok := readSample("output")
	if !ok {
		return
	}
	stderr, ok := readSample("stderr")
	if !ok {
		return
	}
	compileError, ok := readSample("compileOutput")
	if !ok {
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{
		"jobId": jobID, "runId": runID,
		"verdict":      result.Verdict,
		"stdout":       judge.FormatTopCoderValue(stdout),
		"stderr":       stderr,
		"compileError": compileError,
	})
}

func (s *Server) writeJudgeError(w http.ResponseWriter, r *http.Request, err error) {
	var penalty *teamModel.ContestPenaltyError
	switch {
	case errors.Is(err, judge.ErrContestSubmissionRequired):
		httpx.Fail(w, r, http.StatusForbidden, "contest_submission_required", "submit this problem through its active contest", nil)
	case errors.As(err, &penalty), errors.Is(err, teamModel.ErrContestNotRunning), errors.Is(err, teamModel.ErrNotRegistered), errors.Is(err, teamModel.ErrSubmissionLimit), errors.Is(err, teamModel.ErrContestNotFound), errors.Is(err, teamModel.ErrForbidden):
		s.writeTeamError(w, r, err)
	case errors.Is(err, judge.ErrUnsupportedLanguage):
		httpx.Fail(w, r, http.StatusBadRequest, "unsupported_language", "language not supported by this problem", nil)
	case errors.Is(err, judge.ErrProblemNotReady):
		httpx.Fail(w, r, http.StatusBadRequest, "problem_not_ready", "problem revision is not published", nil)
	case errors.Is(err, judge.ErrJudgeConfigInvalid):
		httpx.Fail(w, r, http.StatusBadRequest, "judge_config_invalid", "problem judge configuration is invalid", nil)
	case errors.Is(err, judge.ErrPartnerSourceMismatch):
		httpx.Fail(w, r, http.StatusBadRequest, "partner_source_mismatch", "dual-source communication requires both sources", nil)
	case errors.Is(err, judge.ErrTestdataUnpublished):
		httpx.Fail(w, r, http.StatusBadRequest, "testdata_unpublished", "problem has no published test data", nil)
	case errors.Is(err, judge.ErrSharingConflict):
		httpx.Fail(w, r, http.StatusConflict, "sharing_conflict", "submission sharing changed; reload before saving", nil)
	case errors.Is(err, judge.ErrInvalidSubmission), errors.Is(err, judge.ErrInvalidArtifactReference):
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid submission request", nil)
	case errors.Is(err, judge.ErrSubmissionForbidden):
		httpx.Fail(w, r, http.StatusForbidden, "forbidden", "submission permission denied", nil)
	case errors.Is(err, judge.ErrSubmissionNotFound), errors.Is(err, problem.ErrNotFound):
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "submission not found", nil)
	case errors.Is(err, judge.ErrJudgeUnavailable):
		httpx.Fail(w, r, http.StatusServiceUnavailable, "judge_unavailable", "judge queue is unavailable", nil)
	default:
		slog.Error("submission operation failed", "requestId", httpx.RequestID(r), "err", err)
		httpx.Fail(w, r, http.StatusInternalServerError, "internal_error", "submission operation failed", nil)
	}
}

func (s *Server) ConsumeJudgeResults(ctx context.Context) error {
	if s.socialService != nil {
		go s.socialService.Run(ctx)
	}
	go s.dispatchJudgeJobs(ctx)
	s.runContestBatchPreparation(ctx)
	for ctx.Err() == nil {
		err := judge.ConsumeResults(ctx, s.redis, s.cfg.JudgeResultsStream, "backend-results", "api-1", s.handleJudgeResult, s.handleJudgeProgress)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		slog.Error("judge delivery interrupted; retrying pending messages", "error", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return ctx.Err()
}

func (s *Server) handleJudgeProgress(ctx context.Context, updates []judge.ProgressUpdate) error {
	err := s.judgeService.ApplyProgressBatch(ctx, updates)
	if errors.Is(err, judge.ErrSubmissionNotFound) || errors.Is(err, judge.ErrInvalidSubmission) {
		return nil
	}
	return err
}

// handleJudgeResult applies one judge result.  Unknown submissions and
// semantically invalid results are logged and skipped (ACK + continue) — a
// single bad worker message must never stop the consumer; only genuine
// persistence failures propagate and halt the loop for operators.
func (s *Server) handleJudgeResult(ctx context.Context, result judge.JobResult) error {
	// Online-IDE sample runs are not submissions; park their results for
	// the polling waiter (bounded map, pruned on read).
	err := s.judgeService.ApplyResultContext(ctx, result)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, judge.ErrSubmissionNotFound), errors.Is(err, problem.ErrNotFound):
		// Online-IDE sample runs are not submissions; park their results
		// for the polling waiter.
		sampleErr := s.judgeService.StoreSampleResultContext(ctx, result)
		if errors.Is(sampleErr, judge.ErrSubmissionNotFound) {
			return nil
		}
		return sampleErr
	case errors.Is(err, judge.ErrInvalidSubmission):
		slog.Error("judge result rejected as invalid; skipping",
			"jobId", result.JobID, "runId", result.RunID, "attempt", result.Attempt)
		return nil
	default:
		return err
	}
}

// --- LLM provider configuration (platform admins) ---

func (s *Server) adminGetLLMConfig(w http.ResponseWriter, r *http.Request) {
	httpx.Write(w, r, http.StatusOK, s.translator.Config())
}

func (s *Server) adminPutLLMConfig(w http.ResponseWriter, r *http.Request) {
	var input translate.Config
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input",
			"body must be an object with provider, baseUrl, model and apiKey", map[string]any{"reason": "format"})
		return
	}
	input.Provider = strings.TrimSpace(input.Provider)
	missing := []string{}
	for _, field := range []struct{ name, value string }{{"provider", input.Provider}, {"model", input.Model}} {
		if strings.TrimSpace(field.value) == "" {
			missing = append(missing, field.name)
		}
	}
	if input.Provider != translate.ProviderCodex {
		if strings.TrimSpace(input.BaseURL) == "" {
			missing = append(missing, "baseUrl")
		}
		if strings.TrimSpace(input.APIKey) == "" {
			missing = append(missing, "apiKey")
		}
	}
	if len(missing) > 0 {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "provider and model are required; HTTP providers also require baseUrl and apiKey", map[string]any{"fields": missing, "reason": "format"})
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	if err := s.translator.UpdateConfig(actor.ID, input); err != nil {
		httpx.Fail(w, r, 500, "database_error", "cannot save provider settings", nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, s.translator.Config())
}

// --- Translation tasks ---

func canonicalTargetLocale(raw string) string {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	if normalized == "zh-cn" {
		return "zh-CN"
	}
	if normalized == "en-us" {
		return "en-US"
	}
	return normalized
}

// aiBranchLabel shortens a locale for branch naming (中/英).
func aiBranchLabel(locale string) string {
	switch locale {
	case "zh-CN":
		return "中"
	case "en-US":
		return "英"
	}
	return locale
}

// aiBranchName 命名翻译产物分支：AI-中译英-YYYYMMDD / AI-英译中-YYYYMMDD；
// 同语言（润色）时为 AI-中润色-YYYYMMDD。同日重译覆盖同名分支。
func aiBranchName(sourceLanguage, targetLanguage, day string) string {
	source, target := aiBranchLabel(sourceLanguage), aiBranchLabel(targetLanguage)
	if source == target {
		return fmt.Sprintf("AI-%s润色-%s", source, day)
	}
	return fmt.Sprintf("AI-%s译%s-%s", source, target, day)
}

// translationRateLimit caps non-admin users at 3 problems per hour.
const translationRateLimit = 3

func (s *Server) translateProblem(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	var input struct {
		TargetLocale string `json:"targetLocale"`
		SourceBranch string `json:"sourceBranch"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "targetLocale is required",
			map[string]any{"field": "targetLocale", "reason": "format"})
		return
	}
	targetLocale := canonicalTargetLocale(input.TargetLocale)
	if targetLocale != "zh-CN" && targetLocale != "en-US" {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "targetLocale must be zh-CN or en-US",
			map[string]any{"field": "targetLocale", "reason": "pattern"})
		return
	}
	if !s.auth.IsAdmin(u.ID) && s.translator.CountRecentByActor(u.ID, time.Hour) >= translationRateLimit {
		httpx.Fail(w, r, http.StatusTooManyRequests, "translation_rate_limited",
			"non-admin users may translate at most 3 problems per hour", nil)
		return
	}
	slug := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "slug")))
	detail, err := s.problemService.Problem(u.ID, slug)
	if err == nil && !s.problemService.Can(u.ID, slug, problem.PermissionEdit) {
		err = problem.ErrNotFound
	}
	if err != nil {
		s.writeProblemError(w, r, err)
		return
	}
	// 源分支 = 请求指定的分支（用户当前打开的分支）；缺省回落自动挑选。
	// 同语言翻译（润色）与对已有翻译的重译均允许，全部交给 LLM 处理。
	sourceBranch := strings.TrimSpace(input.SourceBranch)
	if sourceBranch != "" {
		if translationBranchByName(detail.CurrentRevision.Branches, sourceBranch) == nil {
			httpx.Fail(w, r, http.StatusBadRequest, "translation_rejected", "source branch not found", nil)
			return
		}
	} else if translationSourceBranch(detail.CurrentRevision.Branches, targetLocale) == nil {
		httpx.Fail(w, r, http.StatusBadRequest, "translation_rejected", "no non-AI branch with a title to translate from", nil)
		return
	}
	task, err := s.translator.EnqueueForProblem(detail.ID, slug, sourceBranch, targetLocale, u.ID)
	if err != nil {
		httpx.Fail(w, r, http.StatusServiceUnavailable, "translation_rejected", err.Error(), nil)
		return
	}
	httpx.Write(w, r, http.StatusAccepted, task)
}

func (s *Server) translateTaskStatus(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "taskId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid task id", map[string]any{"field": "taskId", "reason": "format"})
		return
	}
	task, ok := s.translator.TaskWithPosition(id)
	if !ok || task.ProblemID == uuid.Nil || (task.Actor != u.ID && !s.auth.IsAdmin(u.ID)) {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "translation task not found", nil)
		return
	}
	if !s.auth.IsAdmin(u.ID) {
		if !s.problemService.CanID(u.ID, task.ProblemID, problem.PermissionEdit) {
			httpx.Fail(w, r, http.StatusNotFound, "not_found", "translation task not found", nil)
			return
		}
	}
	httpx.Write(w, r, http.StatusOK, task)
}

// problemTranslationTasks exposes a bounded, actor-private task list for one
// currently editable problem. Completed tasks are retained in the newest 50.
func (s *Server) problemTranslationTasks(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	slug := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "slug")))
	detail, err := s.problemService.Problem(u.ID, slug)
	if err != nil || !s.problemService.CanID(u.ID, detail.ID, problem.PermissionEdit) {
		s.writeProblemError(w, r, problem.ErrNotFound)
		return
	}
	items := s.translator.TasksForProblem(detail.ID, u.ID)
	httpx.Write(w, r, http.StatusOK, map[string]any{"items": items})
}

// adminTranslateTasks serves GET /admin/translate/tasks: the live
// translation queue (pending with positions) plus recent history.
func (s *Server) adminTranslateTasks(w http.ResponseWriter, r *http.Request) {
	items := s.translator.Snapshot()
	pending, running := 0, 0
	selected := make([]translate.TaskView, 0, len(items))
	for _, item := range items {
		active := item.Status == translate.StatusPending || item.Status == translate.StatusRunning
		if item.Status == translate.StatusPending {
			pending++
		}
		if item.Status == translate.StatusRunning {
			running++
		}
		if r.URL.Query().Get("activeOnly") != "true" || active {
			selected = append(selected, item)
		}
	}
	page := resourcePage(r, selected, 50)
	page["pending"], page["running"] = pending, running
	httpx.Write(w, r, http.StatusOK, page)
}

// adminTranslateConcurrency serves GET/PUT /admin/translate/concurrency:
// the live worker-pool size for translations, admin-settable from the
// queue page (persisted via the LLM config entity).
func (s *Server) adminTranslateConcurrency(w http.ResponseWriter, r *http.Request) {
	httpx.Write(w, r, http.StatusOK, map[string]any{"concurrency": s.translator.Concurrency()})
}

func (s *Server) adminPutTranslateConcurrency(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Concurrency int `json:"concurrency"`
	}
	if decode(r, &input) != nil || input.Concurrency < 1 || input.Concurrency > translate.MaxTranslatorConcurrency {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input",
			fmt.Sprintf("concurrency must be an integer in [1, %d]", translate.MaxTranslatorConcurrency), nil)
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	config := s.translator.Config()
	config.Concurrency = input.Concurrency
	if err := s.translator.UpdateConfig(actor.ID, config); err != nil {
		httpx.Fail(w, r, 500, "database_error", "cannot save concurrency", nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"concurrency": s.translator.Concurrency()})
}

// adminTranslateTaskCancel stops a pending/running translation (platform
// admins).  In-flight LLM requests finish, but the task records a terminal
// "stopped" failure and leaves the queue.
func (s *Server) adminTranslateTaskCancel(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "taskId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid task id", nil)
		return
	}
	view, ok := s.translator.Cancel(id, u.ID)
	if !ok {
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "translation task not found", nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, view)
}

// adminTranslateTaskRetry re-queues a failed/stopped/completed translation
// with the same problem, source branch and target locale.
func (s *Server) adminTranslateTaskRetry(w http.ResponseWriter, r *http.Request) {
	u, _ := s.auth.ContextUser(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "taskId"))
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid task id", nil)
		return
	}
	view, err := s.translator.Retry(id, u.ID)
	if err != nil {
		httpx.Fail(w, r, http.StatusBadRequest, "translation_rejected", err.Error(), nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, view)
}

// adminTestLLMConfig probes the configured provider with a minimal chat
// completion, letting admins distinguish a bad key (401) from a bad model
// (other 4xx with the provider's message) from success.
func (s *Server) adminTestLLMConfig(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	if err := s.translator.TestConnection(ctx); err != nil {
		httpx.Write(w, r, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	httpx.Write(w, r, http.StatusOK, map[string]any{"ok": true})
}

// translationBranchByName returns the titled branch with the exact name —
// the user-requested translation source (AI branches included: refining an
// AI translation is legitimate).
func translationBranchByName(branches []problem.LocalizedContent, name string) *problem.LocalizedContent {
	for i := range branches {
		if branches[i].Branch == name && strings.TrimSpace(branches[i].Title) != "" {
			return &branches[i]
		}
	}
	return nil
}

// translationSourceBranch picks the branch to translate FROM when the
// request did not name one: prefer a titled non-AI branch whose language
// hint differs from the target; fall back to any titled non-AI branch.
func translationSourceBranch(branches []problem.LocalizedContent, target string) *problem.LocalizedContent {
	var fallback *problem.LocalizedContent
	for i := range branches {
		if strings.TrimSpace(branches[i].Title) == "" || strings.HasPrefix(branches[i].Branch, "AI-") {
			continue
		}
		if fallback == nil {
			fallback = &branches[i]
		}
		if branches[i].Language != target {
			return &branches[i]
		}
	}
	return fallback
}

func newTranslationJob(detail problem.ProblemDetail, task *translate.Task) (translate.Job, error) {
	source := translationBranchByName(detail.CurrentRevision.Branches, task.SourceBranch)
	if source == nil {
		source = translationSourceBranch(detail.CurrentRevision.Branches, task.TargetLocale)
	}
	if source == nil {
		return translate.Job{}, fmt.Errorf("no source branch to translate from")
	}
	sourceLanguage := source.Language
	if sourceLanguage == "" {
		// Unhinted branch: assume the other side of the pair for naming.
		if task.TargetLocale == "zh-CN" {
			sourceLanguage = "en-US"
		} else {
			sourceLanguage = "zh-CN"
		}
	}
	day := time.Now().Format("20060102")
	job := translate.Job{
		TaskID: task.ID, ProblemID: detail.ID, ProblemSlug: task.ProblemSlug, Actor: task.Actor,
		SourceBranch: source.Branch, SourceLanguage: sourceLanguage,
		TargetLanguage: task.TargetLocale,
		CreatedDay:     day,
		Content:        problem.CloneContent(*source),
	}
	return job, nil
}

func (s *Server) dispatchJudgeJobs(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if err := s.judgeService.DispatchContestBatchTerminations(ctx, func(signalCtx context.Context, ids []uuid.UUID) error {
			if s.redis == nil {
				return judge.ErrJudgeUnavailable
			}
			boundedCtx, cancel := context.WithTimeout(signalCtx, 2*time.Second)
			defer cancel()
			members := make([]any, len(ids))
			for i, id := range ids {
				members[i] = id.String()
			}
			if err := s.redis.SAdd(boundedCtx, "oj:judge:terminated", members...).Err(); err != nil {
				return err
			}
			return judge.RemoveReadyJudgeJobs(boundedCtx, s.redis, s.cfg.JudgeJobsStream, ids)
		}); err != nil && ctx.Err() == nil {
			slog.Error("contest batch termination dispatch failed", "error", err)
		}
		if err := s.judgeService.DispatchReadyJobs(ctx, s.redis, s.cfg.JudgeJobsStream); err != nil && ctx.Err() == nil {
			slog.Error("judge dispatch failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Close releases worker and connection resources after request shutdown.
func (s *Server) Close() {
	if s.translator != nil {
		s.translator.Close()
	}
	if s.redis != nil {
		_ = s.redis.Close()
	}
	if s.ipLocations != nil {
		s.ipLocations.Close()
	}
	if s.stateStore != nil {
		_ = s.stateStore.DB.Close()
	}
}
