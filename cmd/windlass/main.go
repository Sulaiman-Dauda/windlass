package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/windlass-dev/windlass/internal/agent/local"
	"github.com/windlass-dev/windlass/internal/api"
	"github.com/windlass-dev/windlass/internal/alerts"
	"github.com/windlass-dev/windlass/internal/attention"
	"github.com/windlass-dev/windlass/internal/audit"
	"github.com/windlass-dev/windlass/internal/auth"
	"github.com/windlass-dev/windlass/internal/backups"
	"github.com/windlass-dev/windlass/internal/cleanup"
	"github.com/windlass-dev/windlass/internal/config"
	"github.com/windlass-dev/windlass/internal/deploy"
	"github.com/windlass-dev/windlass/internal/events"
	"github.com/windlass-dev/windlass/internal/git"
	"github.com/windlass-dev/windlass/internal/jobs"
	"github.com/windlass-dev/windlass/internal/mcp"
	"github.com/windlass-dev/windlass/internal/notify"
	"github.com/windlass-dev/windlass/internal/plugins"
	"github.com/windlass-dev/windlass/internal/projects"
	"github.com/windlass-dev/windlass/internal/proxy"
	"github.com/windlass-dev/windlass/internal/registries"
	"github.com/windlass-dev/windlass/internal/secrets"
	"github.com/windlass-dev/windlass/internal/selfstat"
	"github.com/windlass-dev/windlass/internal/server"
	"github.com/windlass-dev/windlass/internal/staging"
	"github.com/windlass-dev/windlass/internal/store"
	"github.com/windlass-dev/windlass/internal/store/db"
	"github.com/windlass-dev/windlass/internal/update"
	"github.com/windlass-dev/windlass/internal/version"
	"github.com/windlass-dev/windlass/migrations"
)

func main() {
	// Answer --version and --help, and refuse anything else, before run()
	// touches the data directory: a stray `windlass --version` on an installed
	// host must not start a second server against the same database.
	if code, exit := handleArgs(os.Args[1:], os.Stdout, os.Stderr); exit {
		os.Exit(code)
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "windlass:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		Level: cfg.LogLevel,
	}))
	slog.SetDefault(logger)

	// Storage: SQLite metadata DB + key files, all under DataDir/data.
	dataDir := filepath.Join(cfg.DataDir, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dataDir, 0o700); err != nil {
		return err
	}
	// Before the database is opened: a second instance must not touch it.
	unlock, err := lockDataDir(dataDir)
	if err != nil {
		return err
	}
	defer unlock()
	sqlDB, err := store.Open(filepath.Join(dataDir, "windlass.db"))
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	if err := store.Migrate(sqlDB, migrations.FS); err != nil {
		return err
	}
	queries := db.New(sqlDB)

	sessionKey, err := secrets.LoadKey(filepath.Join(dataDir, "session.key"))
	if err != nil {
		return err
	}
	box, err := secrets.Load(filepath.Join(dataDir, "secret.key"))
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	authSvc, err := auth.NewService(ctx, queries, sessionKey, box, logger)
	if err != nil {
		return err
	}

	// The agent is the single privileged boundary (principle 11).
	ag, err := local.New(local.Config{ProjectsDir: cfg.ProjectsDir, CaddyAdmin: cfg.CaddyAdmin,
		PanelUpstream: cfg.PanelUpstream})
	if err != nil {
		return err
	}

	bus := events.NewBus()
	projectSvc := projects.New(queries, ag, box, bus, logger)
	if err := projectSvc.Reconcile(ctx); err != nil {
		return fmt.Errorf("reconcile projects: %w", err)
	}

	gitSvc := git.New(queries, box, logger)
	registrySvc := registries.New(queries, box, logger)
	// Log the host in at boot as well as before each pull, so a box that was
	// restarted can pull by hand without waiting for a deployment to run.
	if err := registrySvc.Apply(ctx, ag.Docker()); err != nil {
		logger.Warn("could not apply registry credentials at startup", "error", err)
	}
	runner := jobs.NewRunner(queries, logger)
	deploySvc := deploy.New(queries, ag, projectSvc, gitSvc, registrySvc, runner, bus, logger)
	go func() {
		if err := runner.Run(ctx); err != nil {
			logger.Error("job runner stopped", "error", err)
		}
	}()

	proxySvc := proxy.New(queries, ag, projectSvc, bus, logger)
	go proxySvc.Run(ctx)

	backupSvc := backups.New(queries, ag, projectSvc, box, bus, logger)
	backupSvc.SetDeployHold(deploySvc)
	// Before the scheduler and the API, so only a backup a previous run
	// left pending is marked failed.
	if err := backupSvc.FailInterrupted(ctx); err != nil {
		logger.Warn("could not mark interrupted backups failed", "error", err)
	}
	go backupSvc.RunScheduler(ctx)

	update.Repo = cfg.UpdateRepo
	update.RepoID = cfg.UpdateRepoID
	update.Token = cfg.UpdateToken
	if err := update.CheckRepoConfig(); err != nil {
		logger.Warn("update checks are refused", "error", err)
	}
	updateSvc := update.New(logger, cfg.DataDir, stop)

	pluginSvc := plugins.New(queries, cfg.DataDir, logger)
	pluginSvc.StartEnabled(ctx)
	defer pluginSvc.StopAll()

	auditLog := audit.New(queries, logger)
	cleanupSvc := cleanup.New(ctx, queries, ag.Docker(), logger, func(ctx context.Context, action string, detail any) {
		auditLog.Write(ctx, 0, action, "system", "docker", "", detail)
	})
	deploySvc.OnSucceeded(cleanupSvc.AfterDeploy)
	go cleanup.SweepHelpers(ctx, ag.Docker(), logger)
	mcpSrv := mcp.New(mcp.Config{
		Version:   version.Version,
		APIPrefix: "/api/v1",
		EnvValues: api.MCPEnvValues(projectSvc),
		Audit:     api.MCPAudit(auditLog),
	})

	notifySvc := notify.New(queries, box, logger)
	go notifySvc.Run(ctx)

	selfRing := selfstat.NewRing()
	go selfRing.Run(ctx)

	attentionSvc := attention.New(queries, ag, proxySvc, updateSvc, logger)
	attentionSvc.SetDrift(deploySvc)
	go watchDrift(ctx, bus, attentionSvc)
	go alerts.New(queries, ag, attentionSvc, notifySvc, bus, logger).Run(ctx)

	a := &api.API{
		Auth:       authSvc,
		Audit:      auditLog,
		Projects:   projectSvc,
		Deploy:     deploySvc,
		Staging:    staging.New(queries, ag, projectSvc, deploySvc, gitSvc, proxySvc, logger),
		Proxy:      proxySvc,
		Git:        gitSvc,
		Registries: registrySvc,
		Backups:    backupSvc,
		Update:     updateSvc,
		Plugins:    pluginSvc,
		Agent:      ag,
		Bus:        bus,
		Queries:    queries,
		Box:        box,
		Logger:     logger,
		MCP:        mcpSrv,
		Attention:  attentionSvc,
		Cleanup:    cleanupSvc,
		SelfStat:   selfRing,
		Notify:     notifySvc,
	}

	handler, err := server.New(cfg, logger, a)
	if err != nil {
		return err
	}
	// The MCP tools call the API through the same handler, with every
	// middleware, so a token is checked exactly as a REST client's would be.
	mcpSrv.SetAPI(handler)

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("windlass starting", "addr", cfg.Addr, "version", version.Version)
		server.NotifySystemd("READY=1")
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err = srv.Shutdown(shutdownCtx)
	deploySvc.DropWaiting("Windlass stopped; waiting deploys are kept in memory only")
	// ctx has ended, so an automatic clean-up stops; wait for it to record
	// its result before the database closes.
	cleanupSvc.Wait()
	return err
}

// watchDrift marks the drift rows stale when a deploy finishes or a
// project's files change, so Needs you does not show drift a deploy has
// just fixed for the rest of DriftTTL.
func watchDrift(ctx context.Context, bus *events.Bus, svc *attention.Service) {
	ch, cancel := bus.Subscribe("deployment", "project")
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-ch:
			switch e.Type {
			case "deployment.done", "project.file_changed", "project.env_changed", "project.deleted":
				svc.DriftChanged()
			}
		}
	}
}
