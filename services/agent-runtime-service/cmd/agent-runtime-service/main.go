// Command agent-runtime-service hosts the agent runtime + tool
// registry plane (S8.1.b ADR-0030 absorbed tool-registry-service).
//
// Foundation port: full agents CRUD + runs + steps + human-approval,
// plus OpenAI-style chat-completions and copilot ask routes backed by
// the injectable ai-kernel-go LLM runtime. The tool-registry HTTP
// routes (`/api/v1/agent-runtime/tools`) port alongside
// libs/ai-kernel-go/handlers/tools in a follow-up slice.
//
// AI-event Kafka producer wires alongside libs/event-bus-data-go in a
// follow-up slice; the Topic, TxnIDPrefix, AiEventKind enum and
// envelope shape are pinned now in internal/aievents.
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/jackc/pgx/v5/pgxpool"

	authmw "github.com/openfoundry/openfoundry-go/libs/auth-middleware"
	"github.com/openfoundry/openfoundry-go/libs/capabilities/probes"
	"github.com/openfoundry/openfoundry-go/libs/observability"
	"github.com/openfoundry/openfoundry-go/services/agent-runtime-service/internal/config"
	"github.com/openfoundry/openfoundry-go/services/agent-runtime-service/internal/handlers"
	"github.com/openfoundry/openfoundry-go/services/agent-runtime-service/internal/repo"
	aimodels "github.com/openfoundry/openfoundry-go/libs/ai-kernel-go/models"
	"github.com/openfoundry/openfoundry-go/services/agent-runtime-service/internal/server"
)

var version = "dev"

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	cfg, err := config.FromEnv()
	if err != nil {
		slog.Error("config load failed", slog.String("error", err.Error()))
		os.Exit(1)
	}
	if cfg.Service.Version == "dev" {
		cfg.Service.Version = version
	}

	log := observability.InitLogging(cfg.Service.Name, cfg.Service.Version)
	shutdownTracing, err := observability.InitTracing(ctx, cfg.Service.Name, cfg.Service.Version)
	if err != nil {
		log.Error("tracing init failed", slog.String("error", err.Error()))
		os.Exit(1)
	}
	defer func() { _ = shutdownTracing(context.Background()) }()

	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Error("pgx pool failed", slog.String("error", err.Error()))
		os.Exit(1)
	}
	defer pool.Close()
	if err := repo.Migrate(ctx, pool); err != nil {
		log.Error("migrations failed", slog.String("error", err.Error()))
		os.Exit(1)
	}

	if cfg.KafkaBootstrap == "" {
		log.Warn("KAFKA_BOOTSTRAP_SERVERS unset — ai.events.v1 producer wires in follow-up slice")
	}

	var purposeCheckpoint *authmw.PurposeCheckpointClient
	if cfg.PurposeCheckpointURL != "" {
		purposeCheckpoint = authmw.NewPurposeCheckpointClient(cfg.PurposeCheckpointURL)
	} else {
		log.Warn("AUTHORIZATION_POLICY_SERVICE_URL/PURPOSE_CHECKPOINT_URL unset — sensitive AI chat purpose checks are disabled")
	}

	jwt := authmw.NewJWTConfig(cfg.JWTSecret)
	h := &handlers.Handlers{Repo: &repo.Repo{Pool: pool}, AllowFakeLLMProvider: cfg.AllowFakeLLMProvider, PurposeCheckpoint: purposeCheckpoint}
	// Helix-style: load a configured LLM provider (Claude via host shim)
	// so /copilot/ask and /chat/completions use a real runtime.
	{
		var p aimodels.LlmProvider
		var cred string
		qerr := pool.QueryRow(ctx, "SELECT id,name,provider_type,model_name,endpoint_url,api_mode,COALESCE(credential_reference,''),max_output_tokens FROM ai_providers WHERE enabled ORDER BY (name='claude-via-shim') DESC, created_at LIMIT 1").
			Scan(&p.ID, &p.Name, &p.ProviderType, &p.ModelName, &p.EndpointURL, &p.APIMode, &cred, &p.MaxOutputTokens)
		if qerr == nil && p.EndpointURL != "" {
			if cred == "" {
				cred = "claude-cli"
			}
			p.CredentialReference = &cred
			p.CredentialConfigured = true
			p.Enabled = true
			h.Provider = &p
			log.Info("llm provider loaded", slog.String("name", p.Name), slog.String("endpoint", p.EndpointURL))
		} else {
			log.Warn("no llm provider loaded from db", slog.String("error", func() string { if qerr != nil { return qerr.Error() }; return "empty endpoint" }()))
		}
	}
	metrics := observability.NewMetrics()

	srv := server.New(cfg, jwt, h, metrics, probes.Postgres("primary", pool))
	if err := server.Run(ctx, srv, log); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("server exited with error", slog.String("error", err.Error()))
		os.Exit(1)
	}
}
