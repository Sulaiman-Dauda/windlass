// Package api contains the /api/v1 HTTP handlers. Handlers stay thin:
// validate the request, call a service, write a response.
package api

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/attention"
	"github.com/windlass-dev/windlass/internal/audit"
	"github.com/windlass-dev/windlass/internal/auth"
	"github.com/windlass-dev/windlass/internal/backups"
	"github.com/windlass-dev/windlass/internal/cleanup"
	"github.com/windlass-dev/windlass/internal/deploy"
	"github.com/windlass-dev/windlass/internal/events"
	"github.com/windlass-dev/windlass/internal/git"
	"github.com/windlass-dev/windlass/internal/notify"
	"github.com/windlass-dev/windlass/internal/plugins"
	"github.com/windlass-dev/windlass/internal/projects"
	"github.com/windlass-dev/windlass/internal/proxy"
	"github.com/windlass-dev/windlass/internal/registries"
	"github.com/windlass-dev/windlass/internal/secrets"
	"github.com/windlass-dev/windlass/internal/selfstat"
	"github.com/windlass-dev/windlass/internal/staging"
	"github.com/windlass-dev/windlass/internal/store/db"
	"github.com/windlass-dev/windlass/internal/update"
)

type API struct {
	Auth       *auth.Service
	Audit      *audit.Log
	Projects   *projects.Service
	Deploy     *deploy.Service
	Staging    *staging.Service
	Proxy      *proxy.Service
	Git        *git.Service
	Registries *registries.Service
	Backups    *backups.Service
	Update     *update.Service
	Plugins    *plugins.Service
	Agent      agent.Agent
	Bus        *events.Bus
	Queries    *db.Queries
	Box        *secrets.Box
	Logger     *slog.Logger
	// MCP serves the Model Context Protocol at /mcp when set. It needs an
	// API token and calls these routes in process with it.
	MCP http.Handler
	// Attention builds the Needs you list.
	Attention *attention.Service
	// Cleanup is the image and build-cache clean-up; nil turns its
	// routes off.
	Cleanup *cleanup.Service
	// SelfStat holds the panel's memory over the last hour; nil leaves the
	// history out of /system/metrics.
	SelfStat *selfstat.Ring
	// Notify holds alert channels and the outbox; nil turns its routes off.
	Notify *notify.Service

	authLimiter *authRateLimiter
	// preflightLimiter is separate so checks never lock an IP out of sign-in.
	preflightLimiter *authRateLimiter
	disk             diskCache
}

// agentUpReq builds the standard up request for manual start actions.
func agentUpReq(project string) agent.ComposeUpReq {
	return agent.ComposeUpReq{Project: project, RemoveOrphans: true}
}

func (a *API) Routes(r chi.Router) {
	// Bound every API request before any JSON decoder or webhook verifier can
	// allocate from it. Credential bodies have a much smaller nested limit.
	r.Use(limitRequestBody(6 << 20))
	r.NotFound(NotFound)
	r.MethodNotAllowed(MethodNotAllowed)

	// 20 credential attempts per IP per minute.
	a.authLimiter = newAuthRateLimiter(20, time.Minute)
	a.preflightLimiter = newAuthRateLimiter(20, time.Minute)

	// Public
	r.Get("/system/health", handleHealth)
	r.Get("/openapi.yaml", handleOpenAPI)
	r.Get("/auth/status", a.handleAuthStatus)
	// Before the claim the setup token opens it; afterwards admins only.
	r.Get("/system/preflight", a.handlePreflight)
	r.With(limitRequestBody(64<<10)).Post("/auth/setup", a.limitAuth(a.handleSetup))
	r.With(limitRequestBody(64<<10)).Post("/auth/login", a.limitAuth(a.handleLogin))
	r.Post("/auth/logout", a.handleLogout)
	r.Get("/auth/oauth/providers", a.handleOAuthProviders)
	r.Get("/auth/oauth/{provider}/start", a.handleOAuthStart)
	r.Get("/auth/oauth/{provider}/callback", a.handleOAuthCallback)
	r.With(limitRequestBody(64<<10)).Post("/auth/oauth/totp", a.limitAuth(a.handleOAuthTOTP))
	r.Post("/webhooks/github-app", a.handleAppWebhook)
	r.Post("/webhooks/{provider}/{project}", a.handleWebhook)

	// Authenticated
	r.Group(func(r chi.Router) {
		r.Use(auth.RequireAuth)
		r.Get("/auth/me", a.handleMe)
		r.Get("/auth/tokens/current", a.handleCurrentToken)
		if a.MCP != nil {
			r.Handle("/mcp", a.MCP)
			// The AI agents page reads these, so they exist only with /mcp.
			r.Get("/mcp/tools", handleMCPTools)
			r.Get("/mcp/endpoint", a.handleMCPEndpoint)
		}
		// Browser-only: a token must never manage tokens or second factors.
		r.Group(func(r chi.Router) {
			r.Use(auth.RejectToken)
			r.Route("/auth/tokens", a.tokenRoutes)
			r.Post("/auth/totp/setup", a.handleTOTPSetup)
			r.Post("/auth/totp/verify", a.handleTOTPVerify)
			r.Post("/auth/totp/disable", a.limitAuth(a.handleTOTPDisable))
		})
		r.Get("/events", a.handleGlobalEvents)
		r.Get("/proxy/status", a.handleProxyStatus)
		r.Get("/system/metrics", a.handleSystemMetrics)
		r.Get("/system/disk", a.handleSystemDisk)
		if a.Attention != nil {
			r.Get("/system/attention", a.handleAttention)
		}
		// GitHub redirects the admin's browser here after authorizing the
		// repo-scope connect flow; the session cookie authenticates it.
		r.With(auth.RejectToken, auth.RequireRole("admin")).
			Get("/auth/oauth/github/callback/git", a.handleGitConnectCallback)
		r.Route("/projects", a.projectRoutes)
		r.Route("/git", a.gitRoutes)
		r.Route("/registries", a.registryRoutes)
		if a.Notify != nil {
			r.Route("/notifications", a.notificationRoutes)
		}
		r.Route("/templates", a.templateRoutes)
		r.Route("/plugins", a.pluginRoutes)
		r.Route("/users", a.userRoutes)
		r.Group(func(r chi.Router) {
			r.Use(auth.RequireRole("admin"))
			r.Get("/system/backups/s3", a.handleGetS3Config)
			r.Get("/system/backups/settings", a.handleGetBackupSettings)
			r.Get("/system/backups/encryption", a.handleGetBackupEncryption)
			r.Get("/system/update", a.handleCheckUpdate)
			r.Get("/system/docker/images", a.handleImageDiskUsage)
			r.Post("/system/docker/images/prune", a.handlePruneImages)
			if a.Cleanup != nil {
				r.Get("/system/docker/cleanup", a.handleGetCleanup)
				r.Put("/system/docker/cleanup", a.handleSetCleanup)
				r.Post("/system/docker/cleanup/run", a.handleRunCleanup)
			}
			if a.Attention != nil {
				r.Get("/system/attention/settings", a.handleGetAttentionSettings)
				r.Put("/system/attention/settings", a.handleSetAttentionSettings)
			}
			r.Get("/system/audit", a.handleListAudit)
			r.Get("/system/audit/actions", a.handleListAuditActions)
			r.Get("/system/audit/export", a.handleExportAudit)
			r.Get("/system/deploy/settings", a.handleGetDeploySettings)
			r.Put("/system/deploy/settings", a.handleSetDeploySettings)
			r.Get("/system/panel-domain", a.handleGetPanelDomain)
			r.Get("/system/github-app", a.handleGitHubAppStatus)
			// Browser-only. Each of these can move the panel, replace the
			// binary, change who can sign in, or send every backup to
			// another bucket: not something a leaked token should reach.
			r.Group(func(r chi.Router) {
				r.Use(auth.RejectToken)
				r.Put("/system/backups/s3", a.handleSetS3Config)
				r.Put("/system/backups/settings", a.handleSetBackupSettings)
				r.Post("/system/backups/encryption/check", a.handleStartKeyCheck)
				r.Put("/system/backups/encryption", a.handleFinishKeyCheck)
				r.Delete("/system/backups/encryption", a.handleDisableBackupEncryption)
				r.Post("/system/update", a.handleApplyUpdate)
				r.Put("/system/panel-domain", a.handleSetPanelDomain)
				r.Put("/system/oauth/{provider}", a.handleSetOAuthConfig)
				r.Get("/system/github-app/create", a.handleGitHubAppCreate)
				r.Get("/system/github-app/callback", a.handleGitHubAppCallback)
			})
		})
	})
}

// MCPEnvValues returns the values the MCP server scrubs from a project's
// output: its .env, and the values its top-level Compose files set inline,
// which the panel hides from viewers the same way. Keys are the variable
// names, an inline one prefixed "file#n:" so no value overwrites another. A
// Compose file that cannot be read or parsed is an error, so the server
// withholds the text rather than scrub it with half the values.
func MCPEnvValues(p *projects.Service) func(ctx context.Context, project string) (map[string]string, error) {
	return func(ctx context.Context, project string) (map[string]string, error) {
		env, err := p.ReadEnv(ctx, project)
		if err != nil {
			return nil, err
		}
		values := make(map[string]string, len(env))
		maps.Copy(values, env)
		files, err := p.ListFiles(ctx, project, ".")
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if f.IsDir || !projects.IsComposeFile(f.Name) {
				continue
			}
			data, err := p.ReadFile(ctx, project, f.Name)
			if err != nil {
				return nil, err
			}
			inline, err := composeInlineValues(string(data))
			if err != nil {
				return nil, fmt.Errorf("%s: %w", f.Name, err)
			}
			for i, kv := range inline {
				values[fmt.Sprintf("%s#%d:%s", f.Name, i, kv[0])] = kv[1]
			}
		}
		return values, nil
	}
}

// MCPAudit returns the hook the MCP server calls after a write tool's
// route has succeeded. It writes the mcp.call line beside the route's own,
// with the same user, token and address. The write may finish after the
// MCP client has gone, so the line must not depend on its request staying
// open.
func MCPAudit(l *audit.Log) func(r *http.Request, tool, project string) {
	return func(r *http.Request, tool, project string) {
		user, _ := auth.UserFrom(r.Context())
		l.Write(context.WithoutCancel(r.Context()), user.ID, "mcp.call", "project", project, remoteIP(r),
			map[string]string{"tool": tool})
	}
}
