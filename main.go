package main

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
	"github.com/jeffreyp/goread2/internal/assets"
	"github.com/jeffreyp/goread2/internal/auth"
	"github.com/jeffreyp/goread2/internal/config"
	"github.com/jeffreyp/goread2/internal/database"
	"github.com/jeffreyp/goread2/internal/handlers"
	"github.com/jeffreyp/goread2/internal/middleware"
	"github.com/jeffreyp/goread2/internal/secrets"
	"github.com/jeffreyp/goread2/internal/services"
)

// version is set at build time via -ldflags "-X main.version=YYYY.MM.DD" for local builds,
// or via the BUILD_VERSION env variable when deployed to App Engine (which builds server-side).
// Falls back to "dev" when running without either (e.g. go run main.go).
var version = "dev"

func init() {
	if v := os.Getenv("BUILD_VERSION"); v != "" {
		version = v
	}
}

func main() {
	// Load configuration
	cfg := config.Load()
	log.Printf("Subscription system enabled: %v", cfg.SubscriptionEnabled)

	// Validate environment configuration
	if err := config.ValidateEnvironmentConfig(); err != nil {
		log.Fatalf("Configuration validation failed: %v", err)
	}

	// Warn about potentially unhandled environment variables
	config.WarnAboutUnhandledEnvVars()

	// Initialize database
	db, err := database.InitDB()
	if err != nil {
		log.Fatal("Failed to initialize database:", err)
	}

	// Initialize rate limiter and scheduler for DDoS prevention
	rateLimiter := services.NewDomainRateLimiter(services.RateLimiterConfig{
		RequestsPerMinute: cfg.RateLimitRequestsPerMinute,
		BurstSize:         cfg.RateLimitBurstSize,
	})

	// Initialize services
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	feedService := services.NewFeedService(db, rateLimiter)
	feedService.Start(ctx)
	subscriptionService := services.NewSubscriptionService(db)
	auditService := services.NewAuditService(db)
	authService := auth.NewAuthService(db)
	sessionManager := auth.NewSessionManager(db)
	csrfManager := auth.NewCSRFManager()

	// Initialize rate limiters for auth and API endpoints
	// Auth: 10 requests per second with burst of 20
	authRateLimiter := auth.NewRateLimiter(10, 20)
	// API: 30 requests per second with burst of 50
	apiRateLimiter := auth.NewRateLimiter(30, 50)
	// Webhook: 5 requests per second with burst of 10 (Stripe traffic is low-volume)
	webhookRateLimiter := auth.NewRateLimiter(5, 10)
	// Data export and manual feed refresh have their own, stricter limits.
	exportRateLimiter := auth.NewExportRateLimiter()
	refreshRateLimiter := auth.NewFeedRefreshRateLimiter()

	// Initialize feed scheduler for staggered updates
	feedScheduler := services.NewFeedScheduler(feedService, rateLimiter, services.SchedulerConfig{
		UpdateWindow:  cfg.SchedulerUpdateWindow,
		MinInterval:   cfg.SchedulerMinInterval,
		MaxConcurrent: cfg.SchedulerMaxConcurrent,
	})

	// DISABLED: Always-on scheduler loop to reduce costs
	// Feed updates are now triggered by cron job only (every 1 hour)
	// This saves ~$30-60/month in instance hours
	// if err := feedScheduler.Start(); err != nil {
	// 	log.Printf("Warning: Failed to start feed scheduler: %v", err)
	// }

	// Validate OAuth configuration
	if err := authService.ValidateConfig(); err != nil {
		log.Fatal("OAuth configuration error:", err)
	}

	// Initialize payment service and validate Stripe configuration only if subscriptions are enabled
	var paymentService *services.PaymentService
	if cfg.SubscriptionEnabled {
		paymentService = services.NewPaymentService(db, subscriptionService)

		// Validate Stripe configuration is REQUIRED when subscriptions are enabled
		// This prevents exposing insecure webhook endpoints without proper authentication
		if err := paymentService.ValidateStripeConfig(); err != nil {
			log.Fatalf("FATAL: Subscription system is enabled but Stripe configuration is incomplete: %v\n"+
				"Either provide all Stripe credentials (STRIPE_SECRET_KEY, STRIPE_PUBLISHABLE_KEY, STRIPE_WEBHOOK_SECRET, STRIPE_PRICE_ID)\n"+
				"or disable subscriptions by setting SUBSCRIPTION_ENABLED=false", err)
		}
		log.Println("Stripe configuration validated successfully")
	} else {
		log.Println("Subscription system is disabled")
		// Users who subscribed while the flag was on are still billed, so
		// account deletion must still be able to cancel their subscriptions.
		if _, _, _, _, err := secrets.GetStripeCredentials(context.Background()); err == nil {
			paymentService = services.NewPaymentService(db, subscriptionService)
			log.Println("Stripe credentials found: account deletion will still delete Stripe customers")
		} else {
			log.Printf("Warning: Stripe credentials unavailable (%v); deleting an account with a live subscription will fail until they are configured", err)
		}
	}

	// Initialize handlers
	feedHandler := handlers.NewFeedHandler(feedService, subscriptionService, feedScheduler, db)
	userDataService := services.NewUserDataService(db)
	if paymentService != nil {
		userDataService.SetCustomerDeleter(paymentService)
	}
	accountHandler := handlers.NewAccountHandler(userDataService, sessionManager)
	retentionHandler := handlers.NewRetentionHandler(services.NewRetentionService(db, userDataService))

	// Wire up Cloud Tasks for the cron endpoints, production App Engine only.
	// Local dev and tests leave this unset, so cron handlers fall back to
	// their in-process behavior (see FeedHandler.RefreshFeeds).
	if os.Getenv("GAE_ENV") == "standard" {
		taskQueue, err := services.NewCloudTasksQueue(ctx)
		if err != nil {
			log.Printf("Warning: Cloud Tasks unavailable, cron jobs will run in-process: %v", err)
		} else {
			defer func() {
				if err := taskQueue.Close(); err != nil {
					log.Printf("Warning: failed to close Cloud Tasks client: %v", err)
				}
			}()
			feedHandler.SetTaskQueue(taskQueue)
			accountHandler.SetTaskQueue(taskQueue)
			retentionHandler.SetTaskQueue(taskQueue)
		}
	}

	articleHandler := handlers.NewArticleHandler(feedService)
	authHandler := handlers.NewAuthHandler(authService, sessionManager, csrfManager)
	adminHandler := handlers.NewAdminHandler(subscriptionService, auditService)
	statsService := services.NewStatsService(db)
	adminStatsHandler := handlers.NewAdminStatsHandler(statsService)

	// Usage metrics are written to Cloud Monitoring on production App Engine
	// only; elsewhere the cron endpoint computes them without writing.
	var metricWriter services.MetricWriter
	if os.Getenv("GAE_ENV") == "standard" {
		writer, err := services.NewCloudMonitoringWriter(ctx)
		if err != nil {
			log.Printf("Warning: Cloud Monitoring unavailable, usage metrics will not be recorded: %v", err)
		} else {
			defer func() {
				if err := writer.Close(); err != nil {
					log.Printf("Warning: failed to close Cloud Monitoring client: %v", err)
				}
			}()
			metricWriter = writer
		}
	}
	usageMetricsHandler := handlers.NewUsageMetricsHandler(services.NewUsageMetricsService(statsService, metricWriter))
	var paymentHandler *handlers.PaymentHandler
	if cfg.SubscriptionEnabled && paymentService != nil {
		paymentHandler = handlers.NewPaymentHandler(paymentService, cfg.GoogleRedirectURL)
	}

	// Initialize middleware
	authMiddleware := auth.NewMiddleware(sessionManager)

	// Set up Gin with appropriate settings for App Engine
	if os.Getenv("GAE_ENV") == "standard" {
		gin.SetMode(gin.ReleaseMode)
	}

	r := gin.Default()

	// Configure trusted proxies to prevent IP spoofing
	// On App Engine, we don't set trusted proxies as we use X-Appengine-User-Ip instead
	// On local/self-hosted, we don't trust any proxies to prevent X-Forwarded-For spoofing
	if err := r.SetTrustedProxies(nil); err != nil {
		log.Printf("Warning: Failed to configure trusted proxies: %v", err)
	}

	// Add gzip compression for all responses
	r.Use(gzip.Gzip(gzip.DefaultCompression))

	// Security headers (CSP, HSTS, X-Frame-Options, etc.)
	r.Use(middleware.SecurityHeaders())

	// CORS: allow cross-origin requests only from ALLOWED_ORIGIN (if set)
	r.Use(middleware.CORS())

	// Limit request body size to prevent memory exhaustion; OPML uploads get 10MB.
	r.Use(middleware.RequestBodyLimit(1*1024*1024, map[string]int64{
		"/api/feeds/import": 10 * 1024 * 1024,
	}))

	// Simple caching: only cache static assets, nothing else. These headers
	// apply to the local server; on App Engine, app.yaml sets the same
	// expirations for /static. Templates reference CSS and JS through the
	// asset function, whose ?v= content hash changes on every rebuild, so
	// those can be cached for a year. Other files keep a short lifetime.
	r.Use(func(c *gin.Context) {
		path := c.Request.URL.Path

		if strings.HasPrefix(path, "/static/") {
			if strings.HasSuffix(path, ".css") || strings.HasSuffix(path, ".js") {
				c.Header("Cache-Control", "public, max-age=31536000")
			} else {
				c.Header("Cache-Control", "public, max-age=600")
			}
			c.Header("Vary", "Accept-Encoding")
		}

		c.Next()
	})

	// Explicit 404 for unmatched paths; see middleware.NotFoundHandler for why
	// Gin's built-in fallback is not sufficient under the gzip middleware.
	r.NoRoute(middleware.NotFoundHandler())

	staticAssets := assets.NewVersioner("web/static", "/static")
	r.SetFuncMap(template.FuncMap{"asset": staticAssets.URL})
	r.LoadHTMLGlob("web/templates/*")

	// Static files are handled by app.yaml in App Engine
	if os.Getenv("GAE_ENV") != "standard" {
		r.Static("/static", "./web/static")
	}

	// Public routes
	r.GET("/", func(c *gin.Context) {
		c.HTML(http.StatusOK, "index.html", gin.H{
			"title":   "GoRead2 - RSS Reader",
			"version": version,
		})
	})

	r.GET("/privacy", func(c *gin.Context) {
		c.HTML(http.StatusOK, "privacy.html", gin.H{
			"title": "Privacy Policy - GoRead2",
		})
	})

	// App Engine warmup request (see app.yaml's inbound_services: warmup) — required
	// before a version can gain traffic via `gcloud app versions migrate`/promote.
	r.GET("/_ah/warmup", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	// Protected pages
	r.GET("/account", authMiddleware.RequireAuthPage(), func(c *gin.Context) {
		c.HTML(http.StatusOK, "account.html", gin.H{
			"title": "Account Management - GoRead2",
		})
	})

	r.GET("/subscription", authMiddleware.RequireAuthPage(), func(c *gin.Context) {
		c.HTML(http.StatusOK, "account.html", gin.H{
			"title": "Subscription Management - GoRead2",
		})
	})

	// Subscription success/cancel pages (public) - only if subscriptions are enabled
	if cfg.SubscriptionEnabled && paymentHandler != nil {
		r.GET("/subscription/success", paymentHandler.SubscriptionSuccess)
		r.GET("/subscription/cancel", paymentHandler.SubscriptionCancel)
	}

	// Auth routes (public)
	authRoutes := r.Group("/auth")
	authRoutes.Use(auth.RateLimitMiddleware(authRateLimiter)) // Rate limiting for auth endpoints
	{
		authRoutes.GET("/login", authHandler.Login)
		authRoutes.GET("/callback", authHandler.Callback)
		authRoutes.POST("/token", authHandler.Token)
		authRoutes.POST("/logout", authMiddleware.CSRFMiddleware(csrfManager), authHandler.Logout)
		authRoutes.GET("/me", authMiddleware.OptionalAuth(), authHandler.Me)
	}
	// Local sign-in without Google; compiled in only with -tags devlogin
	// (make dev-login), and refused at runtime outside local databases.
	authHandler.RegisterDevLogin(authRoutes)

	// Cron endpoint - requires X-Appengine-Cron header in production or admin auth locally
	cronRoutes := r.Group("/cron")
	// In non-App Engine environments, require admin authentication
	if os.Getenv("GAE_ENV") != "standard" {
		cronRoutes.Use(authMiddleware.OptionalAuth()) // Allow admin to authenticate
	}
	{
		cronRoutes.GET("/refresh-feeds", feedHandler.RefreshFeeds)
		cronRoutes.POST("/refresh-feeds", feedHandler.RefreshFeeds)
		cronRoutes.GET("/cleanup-sessions", authHandler.CleanupExpiredSessions)
		cronRoutes.POST("/cleanup-sessions", authHandler.CleanupExpiredSessions)
		cronRoutes.GET("/cleanup-orphaned-articles", feedHandler.CleanupOrphanedUserArticles)
		cronRoutes.POST("/cleanup-orphaned-articles", feedHandler.CleanupOrphanedUserArticles)
		cronRoutes.GET("/apply-retention", retentionHandler.CronRetention)
		cronRoutes.POST("/apply-retention", retentionHandler.CronRetention)
		cronRoutes.GET("/retry-pending-deletions", retentionHandler.CronRetryPendingDeletions)
		cronRoutes.POST("/retry-pending-deletions", retentionHandler.CronRetryPendingDeletions)
		cronRoutes.GET("/record-usage-metrics", usageMetricsHandler.CronRecordUsageMetrics)
		cronRoutes.POST("/record-usage-metrics", usageMetricsHandler.CronRecordUsageMetrics)
	}

	// Cloud Tasks worker endpoints - dispatched only by the cron handlers
	// above (via Cloud Tasks), authenticated via the X-AppEngine-QueueName
	// header App Engine attaches to genuine task dispatches.
	taskRoutes := r.Group("/tasks")
	{
		taskRoutes.POST("/refresh-feeds", feedHandler.TaskRefreshFeeds)
		taskRoutes.POST("/cleanup-orphaned-articles", feedHandler.TaskCleanupOrphanedArticles)
		taskRoutes.POST("/delete-account", accountHandler.TaskDeleteAccount)
		taskRoutes.POST("/apply-retention", retentionHandler.TaskRetention)
		taskRoutes.POST("/retry-pending-deletions", retentionHandler.TaskRetryPendingDeletions)
	}

	// Protected API routes
	api := r.Group("/api")
	api.Use(auth.RateLimitMiddleware(apiRateLimiter)) // Rate limiting for API endpoints
	api.Use(authMiddleware.RequireAuth())
	api.Use(middleware.RequestCacheMiddleware())        // Request-scoped cache to eliminate duplicate DB calls
	api.Use(authMiddleware.CSRFMiddleware(csrfManager)) // CSRF protection for state-changing operations
	{
		api.GET("/feeds", feedHandler.GetFeeds)
		api.POST("/feeds", feedHandler.AddFeed)
		api.POST("/feeds/import", feedHandler.ImportOPML)
		api.GET("/feeds/export", feedHandler.ExportOPML)
		api.DELETE("/feeds/:id", feedHandler.DeleteFeed)
		api.GET("/feeds/:id/articles", feedHandler.GetArticles)
		api.GET("/feeds/unread-counts", feedHandler.GetUnreadCounts)
		api.GET("/subscription", feedHandler.GetSubscriptionInfo)
		api.GET("/account/stats", feedHandler.GetAccountStats)
		api.PUT("/account/max-articles", feedHandler.UpdateMaxArticlesOnFeedAdd)
		api.GET("/account/export", auth.RateLimitMiddleware(exportRateLimiter), accountHandler.ExportData)
		api.DELETE("/account", accountHandler.DeleteAccount)
		api.GET("/articles/:id", articleHandler.GetArticle)
		api.GET("/articles/starred", feedHandler.GetStarredArticles)
		api.POST("/articles/search", feedHandler.SearchArticles)
		api.POST("/articles/:id/read", feedHandler.MarkRead)
		api.POST("/articles/:id/star", feedHandler.ToggleStar)
		api.POST("/articles/mark-all-read", feedHandler.MarkAllRead)
		api.POST("/feeds/refresh", auth.UserRateLimitMiddleware(refreshRateLimiter), feedHandler.RefreshFeeds)

		// Payment/subscription routes - only if subscriptions are enabled
		if cfg.SubscriptionEnabled && paymentHandler != nil {
			api.GET("/stripe/config", paymentHandler.GetStripeConfig)
			api.POST("/subscription/checkout", paymentHandler.CreateCheckoutSession)
			api.POST("/subscription/portal", paymentHandler.CreateCustomerPortal)
		}
	}

	// Admin routes - require admin privileges
	admin := r.Group("/admin")
	admin.Use(authMiddleware.RequireAdmin())
	admin.Use(authMiddleware.CSRFMiddleware(csrfManager)) // CSRF protection for admin operations
	{
		admin.GET("/users", adminHandler.ListUsers)
		admin.GET("/users/:email", adminHandler.GetUserInfo)
		admin.POST("/users/:email/admin", adminHandler.SetAdminStatus)
		admin.POST("/users/:email/free-months", adminHandler.GrantFreeMonths)
		admin.GET("/audit-logs", adminHandler.GetAuditLogs)
		admin.GET("/stats", adminStatsHandler.GetStats)
	}

	// Webhook routes (public - no auth required) - only if subscriptions are enabled
	if cfg.SubscriptionEnabled && paymentHandler != nil {
		r.POST("/webhooks/stripe", auth.RateLimitMiddleware(webhookRateLimiter), paymentHandler.WebhookHandler)
	}

	// Initialize admin users from environment configuration
	if err := authService.InitializeAdminUsers(); err != nil {
		log.Printf("Warning: Failed to initialize admin users: %v", err)
	}

	// Get port from configuration
	port := cfg.Port

	listener, err := net.Listen("tcp", ":"+port)
	if err != nil {
		log.Fatalf("Failed to listen on port %s: %v", port, err)
	}
	// Once the first signal starts the drain, restore default signal
	// handling, so a second Ctrl-C stops the process at once.
	go func() {
		<-ctx.Done()
		stop()
	}()
	log.Printf("Listening and serving HTTP on :%s", port)
	if err := serveUntilDone(ctx, &http.Server{Handler: r}, listener, shutdownDrainTimeout); err != nil {
		log.Printf("Server error: %v", err)
	}
	// Returning runs the deferred cleanup, such as closing the Cloud Tasks
	// client, which log.Fatal would skip.
}

// shutdownDrainTimeout bounds how long in-flight requests may run after
// SIGTERM or SIGINT. App Engine sends SIGTERM before stopping an instance
// and kills the process if it is still running after its grace period.
const shutdownDrainTimeout = 10 * time.Second

// serveUntilDone serves on listener until ctx is cancelled, then stops
// accepting connections and waits up to drain for in-flight requests to
// finish. It returns nil after a clean shutdown, and the error otherwise.
func serveUntilDone(ctx context.Context, srv *http.Server, listener net.Listener, drain time.Duration) error {
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(listener) }()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}

	log.Printf("Shutdown signal received; draining in-flight requests for up to %s", drain)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), drain)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("graceful shutdown did not finish: %w", err)
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	log.Printf("Server stopped")
	return nil
}
