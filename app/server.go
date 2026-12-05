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

// WelcomeResponse is the API root response.
type WelcomeResponse struct {
	Message string `json:"message"`
	Version string `json:"version"`
}

func setupRoutes(app *zh.Server, h *handlers.Handler, jwtCfg jwtauth.Config, idempotencyCfg idempotency.Config, cfg *config.Config, redisClient *redis.Client) {
	// Public routes
	app.GET("/", openapi.Handler(openapi.Endpoint{
		OperationID: "welcome",
		Summary:     "API welcome",
		Tags:        []string{"meta"},
	}, func(_ http.ResponseWriter, _ *http.Request, _ *openapi.NoBody) (*WelcomeResponse, error) {
		return &WelcomeResponse{
			Message: "Welcome to the Vinyl Store API!",
			Version: "v1",
		}, nil
	}))
	app.POST("/auth/login", openapi.Handler(openapi.Endpoint{
		OperationID: "login",
		Summary:     "Log in",
		Tags:        []string{"auth"},
	}, h.Login))
	app.POST("/users", openapi.Handler(openapi.Endpoint{
		OperationID: "createUser",
		Summary:     "Create a user",
		Tags:        []string{"users"},
		Status:      http.StatusCreated,
	}, h.CreateUser))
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
			r2.GET("/users/{id}", openapi.Handler(openapi.Endpoint{
				OperationID: "getUser",
				Summary:     "Get a user",
				Tags:        []string{"users"},
			}, h.GetUser))
			r2.PATCH("/users/{id}", openapi.Handler(openapi.Endpoint{
				OperationID: "updateUser",
				Summary:     "Update a user",
				Tags:        []string{"users"},
			}, h.UpdateUser))
			r2.POST("/users/{id}/deactivate", openapi.Handler(openapi.Endpoint{
				OperationID: "deactivateUser",
				Summary:     "Deactivate a user",
				Tags:        []string{"users"},
			}, h.DeactivateUser))
		})

		// Order routes (POST uses idempotency)
		r.POST("/orders", openapi.Handler(openapi.Endpoint{
			OperationID: "createOrder",
			Summary:     "Create an order",
			Tags:        []string{"orders"},
			Status:      http.StatusCreated,
		}, h.CreateOrder), idempotency.New(idempotencyCfg))
		r.GET("/orders", openapi.Handler(openapi.Endpoint{
			OperationID: "listOrders",
			Summary:     "List orders",
			Tags:        []string{"orders"},
		}, h.ListOrders))
		r.GET("/orders/{id}", openapi.Handler(openapi.Endpoint{
			OperationID: "getOrder",
			Summary:     "Get an order",
			Tags:        []string{"orders"},
		}, h.GetOrder))
		r.POST("/orders/{id}/cancel", openapi.Handler(openapi.Endpoint{
			OperationID: "cancelOrder",
			Summary:     "Cancel an order",
			Tags:        []string{"orders"},
		}, h.CancelOrder))

		// Admin routes
		r.Group(func(r2 zh.Router) {
			r2.Use(handlers.RequireAdmin())
			r2.GET("/users", openapi.Handler(openapi.Endpoint{
				OperationID: "listUsers",
				Summary:     "List users",
				Tags:        []string{"users"},
			}, h.ListUsers))
			r2.POST("/records", openapi.Handler(openapi.Endpoint{
				OperationID: "createRecord",
				Summary:     "Create a record",
				Tags:        []string{"records"},
				Status:      http.StatusCreated,
			}, h.CreateRecord))
			r2.PATCH("/records/{id}", openapi.Handler(openapi.Endpoint{
				OperationID: "updateRecord",
				Summary:     "Update a record",
				Tags:        []string{"records"},
			}, h.UpdateRecord))
			r2.POST("/records/{id}/archive", openapi.Handler(openapi.Endpoint{
				OperationID: "archiveRecord",
				Summary:     "Archive a record",
				Tags:        []string{"records"},
			}, h.ArchiveRecord))
			r2.POST("/inventory/{record_id}/restock", openapi.Handler(openapi.Endpoint{
				OperationID: "restockRecord",
				Summary:     "Restock a record",
				Tags:        []string{"inventory"},
			}, h.RestockRecord))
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
