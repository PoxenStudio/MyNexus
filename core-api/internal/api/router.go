package api

import (
	"path/filepath"

	"github.com/gin-gonic/gin"

	"mynexus/core-api/internal/api/handler"
	"mynexus/core-api/internal/api/middleware"
	"mynexus/core-api/internal/auth"
	"mynexus/core-api/internal/config"
	"mynexus/core-api/internal/coordinator"
	"mynexus/core-api/internal/dispatch"
	"mynexus/core-api/internal/service"
	"mynexus/core-api/internal/storage"
)

// NewRouter wires up all routes. Admin web-ui access requires a login session
// (see AuthHandler/middleware.RequireAuth); service/automation access uses an
// API Token instead (see the Tokens admin page) — either is accepted on
// protected routes. store is backend-agnostic (sqlite or postgres, see
// storage.Database) — the service layer below only ever sees the shared *sql.DB.
// workerClient and dispatcher are both constructed once in main.go (not
// here) so they can also be shared with the Worker health-check loop
// (main.go's watchWorkerHealth) and the gRPC server (grpcserver.New) — one
// persistent gRPC connection to Worker, and one Dispatcher (its in-process
// mutex only actually serializes dispatch attempts if every caller shares
// the same instance — see internal/dispatch.Dispatcher), not a separate
// one of each per entry point.
func NewRouter(cfg config.Config, store storage.Database, workerClient *coordinator.WorkerClient, dispatcher *dispatch.Dispatcher) *gin.Engine {
	r := gin.New()
	_ = r.SetTrustedProxies([]string{"127.0.0.1", "::1"})
	r.Use(gin.Recovery(), gin.Logger())
	r.Use(middleware.CORS(cfg.Server.CORSOrigins))
	r.Use(middleware.RateLimit(20, 40))

	db := store.DB()
	bookSvc := service.NewBookService(db, cfg.Storage.UploadDir)
	taskSvc := service.NewTaskService(db)
	chatSvc := service.NewChatService(db)
	tokenSvc := service.NewTokenService(db, cfg.Auth.TokenPrefix)
	userSvc := service.NewUserService(db)
	auditSvc := service.NewAuditService(db)
	llmUsageSvc := service.NewLLMUsageService(db)
	transfersSvc := service.NewTransferService(db, bookSvc, workerClient, filepath.Dir(cfg.Storage.UploadDir))
	if err := transfersSvc.Start(); err != nil {
		panic(err)
	}

	sessions := auth.NewSessionManager()

	sys := handler.NewSystemHandler(cfg, store, workerClient, auditSvc)
	books := handler.NewBookHandler(cfg, bookSvc, taskSvc, workerClient, dispatcher, auditSvc)
	tasks := handler.NewTaskHandler(cfg, taskSvc, bookSvc, workerClient, dispatcher, auditSvc)
	search := handler.NewSearchHandler(bookSvc, workerClient)
	chat := handler.NewChatHandler(chatSvc, workerClient, &cfg)
	tokens := handler.NewTokenHandler(tokenSvc, auditSvc)
	authH := handler.NewAuthHandler(userSvc, sessions, auditSvc, cfg.Storage.UploadDir)
	auditH := handler.NewAuditHandler(auditSvc)
	usersH := handler.NewUserHandler(userSvc, sessions, auditSvc)
	llmUsage := handler.NewLLMUsageHandler(llmUsageSvc)
	transfers := handler.NewTransferHandler(transfersSvc)
	mybooks := handler.NewMyBooksHandler(bookSvc, taskSvc, dispatcher)

	r.GET("/healthz", sys.Health)

	v1 := r.Group("/api/v1")
	{
		// Login/logout must be reachable without an existing session/token.
		v1.POST("/auth/login", middleware.LoginRateLimit(), authH.Login)
		v1.POST("/auth/logout", authH.Logout)
	}

	// protected: reachable by both roles (admin + plain user) once logged in.
	// adminOnly: dashboard/back-office routes — everything a "user" role
	// account must NOT see (books, tasks, tokens, audit log, system config,
	// user management). See middleware.RequireAdmin and the frontend's
	// meta.requiresAdmin route guard for the matching UI-side gate.
	protected := v1.Group("")
	protected.Use(middleware.RequireAuth(sessions, tokenSvc, cfg.Auth.TokenPrefix))
	{
		protected.GET("/auth/me", authH.Me)
		protected.POST("/auth/change-password", authH.ChangePassword)
		protected.POST("/auth/avatar", authH.UploadAvatar)
		protected.GET("/auth/avatar/:id", authH.ServeAvatar)

		chatGroup := protected.Group("/chat")
		chatGroup.Use(middleware.RequireChatEnabled(cfg.Chat.Enabled))
		{
			chatGroup.POST("/completions", chat.Completions)
			chatGroup.GET("/sessions", chat.ListSessions)
			chatGroup.GET("/sessions/:id", chat.GetSession)
			chatGroup.PUT("/sessions/:id", chat.RenameSession)
			chatGroup.DELETE("/sessions/:id", chat.DeleteSession)
		}

		adminOnly := protected.Group("")
		adminOnly.Use(middleware.RequireAdmin())
		{
			adminOnly.GET("/system/health", sys.Health)
			adminOnly.GET("/system/stats", sys.Stats)
			adminOnly.GET("/system/config", sys.Config)
			adminOnly.GET("/system/settings", sys.Settings)
			adminOnly.GET("/system/token-stats", llmUsage.TokenStats)
			adminOnly.PUT("/system/settings", sys.SaveSettings)
			adminOnly.POST("/system/test-provider", sys.TestProvider)

			adminOnly.POST("/books/import", books.Import)
			adminOnly.GET("/books/by-mybooks-id/:mybooks_id", books.AnalysisByMyBooksID)
			adminOnly.POST("/books/bulk-delete", books.BulkDelete)
			adminOnly.POST("/books/bulk-rebuild", books.BulkRebuild)
			adminOnly.GET("/books", books.List)
			adminOnly.GET("/books/:id", books.Get)
			adminOnly.GET("/books/:id/cover", books.Cover)
			adminOnly.GET("/books/:id/token-usage", llmUsage.BookTokenUsage)
			adminOnly.PUT("/books/:id", books.Update)
			adminOnly.PUT("/books/:id/summary", books.UpdateSummary)
			adminOnly.DELETE("/books/:id", books.Delete)
			adminOnly.GET("/books/:id/chunks", books.Chunks)
			adminOnly.POST("/books/:id/rebuild", books.Rebuild)
			adminOnly.POST("/books/:id/summarize", books.Summarize)
			adminOnly.POST("/books/:id/data-import", transfers.Import)
			adminOnly.GET("/books/:id/active-import", transfers.ActiveImport)

			adminOnly.GET("/tasks", tasks.List)
			adminOnly.GET("/tasks/:id", tasks.Get)
			adminOnly.POST("/tasks/:id/retry", tasks.Retry)
			adminOnly.POST("/tasks/:id/cancel", tasks.Cancel)
			adminOnly.GET("/transfer-jobs/:id", transfers.Get)
			adminOnly.POST("/transfer-jobs/:id/confirm", transfers.ConfirmImport)
			adminOnly.POST("/transfer-jobs/:id/cancel", transfers.CancelImport)

			adminOnly.POST("/search/hybrid", search.Hybrid)

			adminOnly.POST("/tokens", tokens.Create)
			adminOnly.GET("/tokens", tokens.List)
			adminOnly.DELETE("/tokens/:id", tokens.Revoke)

			adminOnly.GET("/audit-log", auditH.List)

			adminOnly.GET("/users", usersH.List)
			adminOnly.POST("/users", usersH.Create)
			adminOnly.PUT("/users/:id/role", usersH.SetRole)
			adminOnly.PUT("/users/:id/status", usersH.SetStatus)
			adminOnly.PUT("/users/:id/password", usersH.ResetPassword)

			adminOnly.POST("/mybooks/test", mybooks.Test)
			adminOnly.GET("/mybooks/search", mybooks.Search)
			adminOnly.POST("/mybooks/import", mybooks.Import)
		}
	}

	exportAPI := v1.Group("/internal/book-data")
	exportAPI.Use(middleware.RequireExportToken())
	{
		exportAPI.POST("/exports", transfers.CreateExport)
		exportAPI.GET("/exports/:id", transfers.GetExport)
	}

	// Worker-facing calls (task progress/complete/fail, keyword search) are no
	// longer HTTP — see internal/grpcserver, started separately in main.go.

	return r
}
