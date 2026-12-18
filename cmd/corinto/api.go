package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/majimtor/corinto/internal/api"
	"github.com/majimtor/corinto/internal/auth"
	"github.com/majimtor/corinto/internal/health"
	"github.com/majimtor/corinto/internal/ingest"
	"github.com/majimtor/corinto/internal/limits"
	"github.com/majimtor/corinto/internal/link"
	"github.com/majimtor/corinto/internal/panel"
	"github.com/majimtor/corinto/internal/postgres"
	"github.com/majimtor/corinto/internal/rollup"
	"github.com/majimtor/corinto/internal/webhook"
)

// schemaCheckTimeout bounds the check of the schema version at start, so
// that a database that does not answer stops the start instead of hanging
// it.
const schemaCheckTimeout = 10 * time.Second

// runAPI runs the role api: it checks the schema, holds the database pool,
// serves the management API and the panel on one port and answers the
// health endpoints on another.
func runAPI(ctx context.Context, getenv func(string) string, logger *slog.Logger) error {
	env := environment{getenv: getenv}
	databaseURL := env.require("CORINTO_DATABASE_URL")
	apiAddr := env.require("CORINTO_API_ADDR")
	healthAddr := env.require("CORINTO_HEALTH_ADDR")
	redirectDomain := env.require("CORINTO_REDIRECT_DOMAIN")
	secretsKey := env.require("CORINTO_SECRETS_KEY")
	if err := env.err(); err != nil {
		return err
	}
	// The key the secrets of the webhook sources are sealed under. A
	// process without it could neither create a source nor open the secret
	// of one, so it does not start. Neither error repeats what was given.
	key, err := webhook.ParseKey(secretsKey)
	if err != nil {
		return fmt.Errorf("CORINTO_SECRETS_KEY: %w", err)
	}
	sealer, err := webhook.NewSealer(key)
	if err != nil {
		return fmt.Errorf("CORINTO_SECRETS_KEY: %w", err)
	}
	// Optional: without it no forwarding header is believed.
	proxies, err := limits.ParseProxies(getenv("CORINTO_TRUSTED_PROXIES"))
	if err != nil {
		return fmt.Errorf("CORINTO_TRUSTED_PROXIES: %w", err)
	}
	// Optional: without it the session cookie of the panel is the one for
	// HTTPS.
	cookie, err := panel.ParseCookieForm(getenv("CORINTO_SESSION_COOKIE"))
	if err != nil {
		return fmt.Errorf("CORINTO_SESSION_COOKIE: %w", err)
	}

	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return fmt.Errorf("configure the database pool: %w", err)
	}
	defer pool.Close()

	// A process does not start against a schema it was not built with, and
	// so it does not start without the database either: there is no way to
	// know. Once started, an outage shows in the readiness endpoint.
	checkCtx, cancel := context.WithTimeout(ctx, schemaCheckTimeout)
	defer cancel()
	if err := postgres.CheckSchema(checkCtx, pool); err != nil {
		return err
	}

	// Built before anything listens: a server that does not serve exactly
	// its contract does not start.
	links, inbox, aggregates := link.NewStore(pool, redirectDomain, rand.Reader), ingest.NewStore(pool, logger), rollup.NewReader(pool)
	keys := auth.NewKeys(pool, rand.Reader)
	// What a message of a source has to be is said by the contract, which
	// the API holds: its reader is what the receptions are built with.
	conversion, err := api.ConversionReader(ctx)
	if err != nil {
		return err
	}
	receptions := webhook.NewReceptions(pool, conversion, time.Now)
	unread := webhook.NewTally(receptions, logger)
	handler, err := api.New(ctx, api.Settings{
		Logger:         logger,
		Keys:           keys,
		TrustedProxies: proxies,
		Links:          links,
		Inbox:          inbox,
		Aggregates:     aggregates,
		Sources:        webhook.NewSources(pool, sealer, rand.Reader),
		Conversions:    webhook.NewConversions(pool),
		Receipts:       webhook.NewReceipts(pool, time.Now),
		Receptions:     receptions,
		Unread:         unread,
	})
	if err != nil {
		return err
	}
	pages, err := panel.New(ctx, panel.Settings{
		Logger:         logger,
		Links:          links,
		Inbox:          inbox,
		Aggregates:     aggregates,
		Sessions:       auth.NewSessions(pool, rand.Reader),
		Keys:           keys,
		Cookie:         cookie,
		TrustedProxies: proxies,
	})
	if err != nil {
		return err
	}

	var lc net.ListenConfig
	apiListener, err := lc.Listen(ctx, "tcp", apiAddr)
	if err != nil {
		return fmt.Errorf("listen for the API on %s: %w", apiAddr, err)
	}
	healthListener, err := lc.Listen(ctx, "tcp", healthAddr)
	if err != nil {
		_ = apiListener.Close()
		return fmt.Errorf("listen for health checks on %s: %w", healthAddr, err)
	}
	logger.InfoContext(ctx, "api listening", "addr", apiListener.Addr().String())
	logger.InfoContext(ctx, "health endpoints listening", "addr", healthListener.Addr().String())

	// The two servers live and stop together: when one ends, for whatever
	// reason, the other is told to, and the process waits for both.
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	// The counts of the receptions refused unread outlive the servers:
	// what the last requests add is written once they have been answered.
	counting, stopCounting := context.WithCancel(context.WithoutCancel(ctx))
	defer stopCounting()
	counted := make(chan struct{})
	go func() {
		defer close(counted)
		unread.Run(counting)
	}()
	ended := make(chan error, 2)
	go func() { ended <- api.Serve(ctx, apiListener, served(handler, pages), logger) }()
	go func() { ended <- health.Serve(ctx, healthListener, pool.Ping, nil, logger) }()
	first := <-ended
	stop()
	err = errors.Join(first, <-ended)
	stopCounting()
	<-counted
	return err
}

// served returns what the port of the api process answers with: the
// management API under /v1, and the pages of the panel everywhere else.
// The two share a port and nothing more: the API authenticates by key and
// the panel by session, and neither reads what the other is given.
func served(management, pages http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1" || strings.HasPrefix(r.URL.Path, "/v1/") {
			management.ServeHTTP(w, r)
			return
		}
		pages.ServeHTTP(w, r)
	})
}
