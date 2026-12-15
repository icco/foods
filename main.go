// Package main serves a remote MCP server for logging food, water and
// workouts by talking to an assistant such as Gemini, with Google sign-in.
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/go-chi/chi/v5"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/unrolled/secure"
	"go.icco.me/foods/internal/foodapi"
	"go.icco.me/foods/internal/oauth"
	"go.icco.me/foods/internal/service"
	"go.icco.me/foods/internal/store"
	"go.icco.me/foods/internal/tools"
	"go.icco.me/gutil/logging"
	"go.icco.me/gutil/tracing"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.uber.org/zap"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	gormtracing "gorm.io/plugin/opentelemetry/tracing"
)

const serviceName = "foods"

// version is set at build time.
var version = "dev"

// csp allows nothing because every route returns plain text, JSON or a redirect.
const csp = "default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

type config struct {
	DatabaseURL   string
	BaseURL       string
	GoogleID      string
	GoogleSecret  string
	AllowedEmails []string
	RedirectHosts []string
	USDAKey       string
	Port          string
}

func list(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func loadConfig(getenv func(string) string) (*config, error) {
	c := &config{
		DatabaseURL:   getenv("DATABASE_URL"),
		BaseURL:       strings.TrimRight(getenv("BASE_URL"), "/"),
		GoogleID:      getenv("GOOGLE_CLIENT_ID"),
		GoogleSecret:  getenv("GOOGLE_CLIENT_SECRET"),
		AllowedEmails: list(getenv("ALLOWED_EMAILS")),
		RedirectHosts: append(append([]string{}, oauth.DefaultRedirectHosts...), list(getenv("REDIRECT_HOSTS"))...),
		USDAKey:       getenv("USDA_API_KEY"),
		Port:          getenv("PORT"),
	}
	if c.Port == "" {
		c.Port = "8080"
	}
	var missing []string
	for k, v := range map[string]string{"DATABASE_URL": c.DatabaseURL, "BASE_URL": c.BaseURL, "GOOGLE_CLIENT_ID": c.GoogleID, "GOOGLE_CLIENT_SECRET": c.GoogleSecret, "USDA_API_KEY": c.USDAKey} {
		if v == "" {
			missing = append(missing, k)
		}
	}
	if len(c.AllowedEmails) == 0 {
		missing = append(missing, "ALLOWED_EMAILS")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing required settings: %s", strings.Join(missing, ", "))
	}
	if !strings.HasPrefix(c.BaseURL, "https://") && !strings.HasPrefix(c.BaseURL, "http://localhost") {
		return nil, errors.New("BASE_URL must be https")
	}
	return c, nil
}

func main() {
	log := logging.Must(logging.NewLogger(serviceName))
	if err := runMain(log); err != nil {
		log.Errorw("exit", zap.Error(err))
		os.Exit(1)
	}
}

func runMain(log *zap.SugaredLogger) error {
	defer logging.Sync(log)
	ctx, stop := signal.NotifyContext(logging.NewContext(context.Background(), log), os.Interrupt, syscall.SIGTERM)
	defer stop()
	shutdown, err := tracing.Init(ctx, serviceName)
	if err != nil {
		return fmt.Errorf("init tracing: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdown(shutdownCtx); err != nil {
			log.Warnw("tracing shutdown", zap.Error(err))
		}
	}()
	return run(ctx, os.Getenv, log)
}

func run(ctx context.Context, getenv func(string) string, log *zap.SugaredLogger) error {
	cfg, err := loadConfig(getenv)
	if err != nil {
		return err
	}
	db, err := gorm.Open(postgres.Open(cfg.DatabaseURL), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	if err := db.Use(gormtracing.NewPlugin(gormtracing.WithoutMetrics(), gormtracing.WithoutQueryVariables())); err != nil {
		return fmt.Errorf("use tracing plugin: %w", err)
	}
	google, err := oauth.NewGoogle(ctx, cfg.GoogleID, cfg.GoogleSecret, cfg.BaseURL+"/callback")
	if err != nil {
		return err
	}
	h, err := newHandler(ctx, cfg, db, google, foodapi.New(cfg.USDAKey), log)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: ":" + cfg.Port, Handler: h, ReadHeaderTimeout: 10 * time.Second}
	drained := make(chan error, 1)
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		drained <- srv.Shutdown(shutdownCtx)
	}()
	log.Infow("listening", "addr", srv.Addr, "mcp", cfg.BaseURL+"/mcp")
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	if err := <-drained; err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}

func newHandler(ctx context.Context, cfg *config, db *gorm.DB, up oauth.Upstream, foods service.FoodDatabases, log *zap.SugaredLogger) (http.Handler, error) {
	st := store.New(db)
	if err := st.Migrate(ctx); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	as := &oauth.Server{DB: db, Users: st, Upstream: up, BaseURL: cfg.BaseURL, AllowedEmails: cfg.AllowedEmails, RedirectHosts: cfg.RedirectHosts, Now: time.Now}
	if err := as.Migrate(ctx); err != nil {
		return nil, fmt.Errorf("migrate oauth: %w", err)
	}

	m := mcp.NewServer(&mcp.Implementation{Name: serviceName, Version: version}, &mcp.ServerOptions{Instructions: tools.Instructions})
	tools.Register(m, service.New(st, foods))
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return m }, &mcp.StreamableHTTPOptions{Stateless: true})
	protected := auth.RequireBearerToken(as.Verify, &auth.RequireBearerTokenOptions{ResourceMetadataURL: as.ResourceMetadataURL(), Scopes: []string{oauth.Scope}})(mcpHandler)

	r := chi.NewRouter()
	r.Use(logging.Middleware(log.Desugar()))
	r.Use(secure.New(secure.Options{ContentSecurityPolicy: csp}).Handler)
	r.Get("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintf(w, "foods: a food tracking MCP server. Add %s/mcp as a custom connector.\n", cfg.BaseURL)
	})
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		sqlDB, err := db.DB()
		if err == nil {
			err = sqlDB.PingContext(r.Context())
		}
		if err != nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ok")
	})
	as.Routes(r)
	r.Handle("/mcp", protected)
	wrapped := otelhttp.NewHandler(r, "foods", otelhttp.WithFilter(func(req *http.Request) bool {
		switch req.URL.Path {
		case "/healthz", "/metrics":
			return false
		default:
			return true
		}
	}))
	return wrapped, nil
}
