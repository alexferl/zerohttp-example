package app

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	zh "github.com/alexferl/zerohttp"
	zcjwtauth "github.com/alexferl/zerohttp-contrib/middleware/jwtauth"
	zcratelimit "github.com/alexferl/zerohttp-contrib/middleware/ratelimit"
	zctracer "github.com/alexferl/zerohttp-contrib/middleware/tracer"
	zcstorage "github.com/alexferl/zerohttp-contrib/storage"
	"github.com/alexferl/zerohttp/healthcheck"
	zl "github.com/alexferl/zerohttp/log"
	"github.com/alexferl/zerohttp/middleware/compress"
	"github.com/alexferl/zerohttp/middleware/idempotency"
	"github.com/alexferl/zerohttp/middleware/jwtauth"
	"github.com/alexferl/zerohttp/middleware/mediatype"
	"github.com/alexferl/zerohttp/middleware/ratelimit"
	"github.com/alexferl/zerohttp/middleware/servertiming"
	"github.com/alexferl/zerohttp/middleware/tracer"
	"github.com/alexferl/zerohttp/openapi"
	"github.com/lestrrat-go/jwx/v3/jwa"
	"github.com/redis/go-redis/v9"

	"github.com/alexferl/zerohttp-example/config"
	"github.com/alexferl/zerohttp-example/handlers"
	"github.com/alexferl/zerohttp-example/store"
)

// apiVersionHeader is the response header name for API version info.
const apiVersionHeader = "X-API-Version"

// defaultMediaType is the default vendor media type for API versioning.
const defaultMediaType = "application/vnd.vinylstore.v1+json"

// apiVersionFunc transforms the negotiated media type into the API version header value.
// For vendor types: strips "application/vnd." prefix and "+json" suffix.
// For application/json: returns the default vendor type.
//
//	"application/vnd.vinylstore.v1+json" -> "vinylstore.v1"
//	"application/json"                   -> "vinylstore.v1"
func apiVersionFunc(mediaType string) string {
	// Treat application/json as the default vendor type for version extraction
	if mediaType == "application/json" {
		mediaType = defaultMediaType
	}
	s := strings.TrimPrefix(mediaType, "application/vnd.")
	if s == mediaType {
		return mediaType
	}
	s, _, _ = strings.Cut(s, "+")
	return s
}

func setupRoutes(app *zh.Server, h *handlers.Handler, jwtCfg jwtauth.Config, idempotencyCfg idempotency.Config, cfg *config.Config, redisClient *redis.Client) {
	// Public routes
	app.GET("/", zh.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		return zh.R.JSON(w, http.StatusOK, map[string]string{
			"message": "Welcome to the Vinyl Store API!",
			"version": "v1",
		})
	}))
	app.POST("/auth/login", zh.HandlerFunc(h.Login))
	app.POST("/users", zh.HandlerFunc(h.CreateUser))
	app.GET("/records", openapi.Handler(openapi.Endpoint{
		OperationID: "listRecords",
		Summary:     "List records",
		Tags:        []string{"records"},
	}, h.ListRecords))
	app.GET("/records/{id}", openapi.Handler(openapi.Endpoint{
		OperationID: "getRecord",
		Summary:     "Get a record",
		Tags:        []string{"records"},
	}, h.GetRecord))
	app.GET("/inventory", openapi.Handler(openapi.Endpoint{
		OperationID: "listInventory",
		Summary:     "List inventory",
		Tags:        []string{"inventory"},
	}, h.ListInventory))

	// Token refresh and logout (public but validate refresh token internally)
	// These don't require a valid access token - they work with refresh tokens
	app.POST("/auth/refresh", jwtauth.RefreshTokenHandler(jwtCfg))
	app.POST("/auth/logout", jwtauth.LogoutTokenHandler(jwtCfg))

	// Protected routes group - JWT middleware only applies to routes inside
	app.Group(func(r zh.Router) {
		r.Use(
			jwtauth.New(jwtCfg),
			setupAuthenticatedRateLimit(cfg, redisClient, app),
		)

		// User routes (owner only)
		r.Group(func(r2 zh.Router) {
			r2.Use(handlers.RequireOwner())
			r2.GET("/users/{id}", zh.HandlerFunc(h.GetUser))
			r2.PATCH("/users/{id}", zh.HandlerFunc(h.UpdateUser))
			r2.POST("/users/{id}/deactivate", zh.HandlerFunc(h.DeactivateUser))
		})

		// Order routes (POST uses idempotency)
		r.POST("/orders", zh.HandlerFunc(h.CreateOrder), idempotency.New(idempotencyCfg))
		r.GET("/orders", zh.HandlerFunc(h.ListOrders))
		r.GET("/orders/{id}", zh.HandlerFunc(h.GetOrder))
		r.POST("/orders/{id}/cancel", zh.HandlerFunc(h.CancelOrder))

		// Admin routes
		r.Group(func(r2 zh.Router) {
			r2.Use(handlers.RequireAdmin())
			r2.GET("/users", zh.HandlerFunc(h.ListUsers))
			r2.POST("/records", zh.HandlerFunc(h.CreateRecord))
			r2.PATCH("/records/{id}", zh.HandlerFunc(h.UpdateRecord))
			r2.POST("/records/{id}/archive", zh.HandlerFunc(h.ArchiveRecord))
			r2.POST("/inventory/{record_id}/restock", zh.HandlerFunc(h.RestockRecord))
		})
	})
}

func setupTracer(ctx context.Context, cfg *config.Config) (*zctracer.OTelTracer, func()) {
	if !cfg.Tracer.Enabled {
		return nil, func() {}
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	tracerImpl, shutdown, err := zctracer.NewGRPCDefault(ctx, cfg.App.Name, cfg.Tracer.Endpoint, cfg.Tracer.Insecure)
	if err != nil {
		zl.GetGlobalLogger().Fatal("Failed to create tracer", zl.E(err))
	}
	return tracerImpl, shutdown
}

func setupRedisStorage(ctx context.Context, cfg config.RedisConfig) (*redis.Client, *zcstorage.RedisStorage) {
	client := redis.NewClient(&redis.Options{Addr: cfg.Addr})
	if err := client.Ping(ctx).Err(); err != nil {
		zl.GetGlobalLogger().Fatal("Failed to connect to Redis", zl.E(err))
	}

	storage := zcstorage.NewRedisStorage(client, zcstorage.RedisStorageConfig{
		KeyPrefix: cfg.KeyPrefix,
		LockTTL:   cfg.LockTTL,
	})
	return client, storage
}

func setupJWTConfig(redisStorage *zcstorage.RedisStorage, cfg *config.Config) (jwtauth.Config, error) {
	keySet, err := loadOrCreateKey(cfg.JWT.PrivateKeyPath)
	if err != nil {
		return jwtauth.Config{}, err
	}

	zcfg := zcjwtauth.Config{
		KeySet:    keySet,
		Algorithm: jwa.ES256(),
		Storage:   redisStorage,
	}

	return jwtauth.Config{
		Store:           zcjwtauth.NewTokenStore(zcfg),
		RequiredClaims:  []string{"sub"},
		AccessTokenTTL:  cfg.JWT.AccessTokenTTL,
		RefreshTokenTTL: cfg.JWT.RefreshTokenTTL,
	}, nil
}

func setupIdempotencyConfig(redisStorage *zcstorage.RedisStorage) idempotency.Config {
	storeAdapter, err := idempotency.NewStorageAdapter(redisStorage)
	if err != nil {
		zl.GetGlobalLogger().Fatal("Failed to create idempotency store", zl.E(err))
	}

	return idempotency.Config{
		Store:    storeAdapter,
		Required: true,
		TTL:      24 * time.Hour,
	}
}

func setupHealthcheck(app *zh.Server, redisClient *redis.Client, mongoStore *store.MongoStore) {
	checkDependencies := func(w http.ResponseWriter, r *http.Request) error {
		if err := redisClient.Ping(r.Context()).Err(); err != nil {
			return zh.NewProblemDetail(http.StatusServiceUnavailable, "Redis not available").Render(w)
		}
		if err := mongoStore.Ping(r.Context()); err != nil {
			return zh.NewProblemDetail(http.StatusServiceUnavailable, "MongoDB not available").Render(w)
		}
		return zh.R.Text(w, http.StatusOK, "ok")
	}

	healthcheck.New(app, healthcheck.Config{
		LivenessHandler:  func(w http.ResponseWriter, r *http.Request) error { return zh.R.Text(w, http.StatusOK, "ok") },
		ReadinessHandler: checkDependencies,
		StartupHandler:   checkDependencies,
	})
}

func setupMiddleware(cfg *config.Config, redisClient *redis.Client, server *zh.Server, tracerImpl *zctracer.OTelTracer) []zh.MiddlewareFunc {
	var middlewares []zh.MiddlewareFunc

	middlewares = append(middlewares,
		servertiming.New(),
		compress.New(),
		tracer.New(tracerImpl),
		mediatype.New(mediatype.Config{
			AllowedTypes: []string{
				"application/json",
				defaultMediaType,
			},
			DefaultType:        defaultMediaType,
			ResponseTypeHeader: apiVersionHeader,
			ResponseTypeFunc:   apiVersionFunc,
		}),
	)

	if cfg.RateLimit.Enabled {
		middlewares = append(middlewares, setupTieredRateLimit(cfg, redisClient, server)...)
	}

	return middlewares
}

// setupAuthenticatedRateLimit creates rate limit middleware for authenticated users
func setupAuthenticatedRateLimit(cfg *config.Config, redisClient *redis.Client, app *zh.Server) zh.MiddlewareFunc {
	if !cfg.RateLimit.Enabled || !cfg.RateLimit.Authenticated.Enabled {
		return nil
	}

	rate := cfg.RateLimit.Authenticated.Rate
	window := cfg.RateLimit.Authenticated.Window
	authStore := zcratelimit.NewRedisStore(redisClient, zcratelimit.RedisStoreConfig{
		Algorithm: ratelimit.TokenBucket,
		Rate:      rate,
		Window:    window,
	})
	authConfig := ratelimit.Config{
		Store:         authStore,
		Rate:          rate,
		Window:        window,
		KeyExtractor:  ratelimit.JWTSubjectKeyExtractor(),
		IncludedPaths: []string{"/orders*", "/auth/logout"},
	}
	app.Logger().Info("Rate limiting: authenticated tier enabled",
		zl.F("limit", fmt.Sprintf("%d/%s", rate, window)),
		zl.F("key_by", "JWT subject"))

	return ratelimit.New(authConfig)
}

// setupTieredRateLimit creates multiple rate limit middlewares for different tiers
func setupTieredRateLimit(cfg *config.Config, redisClient *redis.Client, server *zh.Server) []zh.MiddlewareFunc {
	var middlewares []zh.MiddlewareFunc

	if cfg.RateLimit.Public.Enabled {
		rate := cfg.RateLimit.Authenticated.Rate
		window := cfg.RateLimit.Authenticated.Window
		publicStore := zcratelimit.NewRedisStore(redisClient, zcratelimit.RedisStoreConfig{
			Algorithm: ratelimit.TokenBucket,
			Rate:      rate,
			Window:    window,
		})
		publicConfig := ratelimit.Config{
			Store:         publicStore,
			Rate:          rate,
			Window:        window,
			KeyExtractor:  ratelimit.IPKeyExtractor(),
			IncludedPaths: []string{"/records*", "/inventory", "/users"},
		}
		middlewares = append(middlewares, ratelimit.New(publicConfig))
		server.Logger().Info("Rate limiting: public tier enabled",
			zl.F("limit", fmt.Sprintf("%d/%s", cfg.RateLimit.Public.Rate, window)),
			zl.F("key_by", "IP"))
	}

	if cfg.RateLimit.AuthEndpoints.Enabled {
		rate := cfg.RateLimit.Authenticated.Rate
		window := cfg.RateLimit.Authenticated.Window
		loginStore := zcratelimit.NewRedisStore(redisClient, zcratelimit.RedisStoreConfig{
			Algorithm: ratelimit.TokenBucket,
			Rate:      rate,
			Window:    window,
		})
		loginConfig := ratelimit.Config{
			Store:         loginStore,
			Rate:          rate,
			Window:        window,
			KeyExtractor:  ratelimit.IPKeyExtractor(),
			IncludedPaths: []string{"/auth/login", "/auth/refresh"},
		}
		middlewares = append(middlewares, ratelimit.New(loginConfig))
		server.Logger().Info("Rate limiting: auth endpoints tier enabled",
			zl.F("limit", fmt.Sprintf("%d/%s", cfg.RateLimit.AuthEndpoints.Rate, window)),
			zl.F("key_by", "IP"))
	}

	return middlewares
}

// setupOpenAPI collects the typed handlers into an OpenAPI 3.1 document and
// serves it at /openapi.json.
func setupOpenAPI(app *zh.Server) {
	doc, err := openapi.Collect(app, openapi.Config{
		Info: openapi.Info{
			Title:       "Vinyl Store API",
			Description: "A vinyl record store API built with zerohttp.",
			Version:     "v1",
		},
		Tags: []openapi.Tag{
			{Name: "records", Description: "Vinyl records"},
			{Name: "inventory", Description: "Stock levels"},
		},
	})
	if err != nil {
		zl.GetGlobalLogger().Fatal("Failed to build OpenAPI document", zl.E(err))
	}

	app.GET("/openapi.json", doc.Handler())
}
