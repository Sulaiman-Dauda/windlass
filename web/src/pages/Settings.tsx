import { Fragment, useEffect, useState, type ChangeEvent, type ReactNode } from "react";
import { Link, NavLink, Navigate, useLocation, useParams, useSearchParams } from "react-router";
import { queryOptions, useMutation, useQueries, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "../api/client";
import { meQuery, useMe, useCan } from "../api/auth";
import { updateCheckQuery, useUpdateCheck } from "../api/system";
import { AuditLogSection } from "../components/AuditLog";
import { AlertChannels } from "../components/AlertChannels";
import {
  SCOPE_LABEL,
  expiryBody,
  tokenSettingsQuery,
  tokensQuery,
  useTokens,
  type APIToken,
  type CreatedToken,
  type Expiry,
  type TokenSettings,
} from "../api/tokens";
import { TokenExpiry } from "../components/TokenExpiry";
import { deleteUserToken, userTokensKey } from "../api/userTokens";
import { Page, Callout, FormError } from "../ui/Page";
import { Skeleton } from "../ui/Skeleton";
import { StableLabel } from "../ui/Stable";
import { Card, CardHeader, CardFooter } from "../ui/Card";
import { Button, IconButton, btn } from "../ui/Button";
import { Input, Select, Field, Switch, Textarea } from "../ui/Field";
import { StatusPill, Tag } from "../ui/Badge";
import { Icon, type IconName } from "../ui/Icon";
import { Segmented } from "../ui/Segmented";
import { CopyButton, CopyField } from "../ui/Copy";
import { useTheme, type ThemeMode } from "../ui/theme";
import { useConfirm } from "../ui/Modal";
import { useToast, errorText } from "../ui/Toast";
import { cn } from "../ui/cn";
import { formatBytes, formatDateTime, plural, shortKey, timeAgo } from "../ui/format";

interface Connection {
  id: number;
  provider: string;
  name: string;
}

// Each tab is a real route (/settings/<tab>) so sections are addressable:
// the sidebar update alert links to system, and OAuth redirects land on git.
// Admin tabs mirror the server, where /git, /registries and /system/* are admin-only.
const TABS: { value: string; label: string; icon: IconName; admin?: boolean }[] = [
  { value: "general", label: "General", icon: "settings" },
  { value: "auth", label: "Users and sign-in", icon: "users" },
  { value: "tokens", label: "API tokens", icon: "key" },
  { value: "git", label: "Git", icon: "gitBranch", admin: true },
  { value: "registries", label: "Registries", icon: "package", admin: true },
  { value: "backups", label: "Backups", icon: "archive", admin: true },
  { value: "alerts", label: "Alerts", icon: "bolt", admin: true },
  { value: "system", label: "System", icon: "server", admin: true },
  { value: "audit", label: "Audit log", icon: "shield", admin: true },
];

export default function Settings() {
  const { tab } = useParams();
  const can = useCan();
  const tabs = TABS.filter((t) => !t.admin || can("admin"));
  const current = tabs.find((t) => t.value === tab);
  const sectionLoading = useSectionLoading(tab ?? "", can("admin"));

  if (!current) {
    return <Navigate to="/settings/general" replace />;
  }

  return (
    <Page
      title="Settings"
      crumbs={[{ label: "Settings", to: "/settings/general" }, { label: current.label }]}
      description="Server-wide configuration. Changes here apply to every project."
    >
      <div className="grid grid-cols-1 gap-6 lg:grid-cols-[208px_minmax(0,1fr)] lg:gap-10">
        <nav
          aria-label="Settings sections"
          className="-mx-1 flex gap-1 overflow-x-auto px-1 [scrollbar-width:none] lg:sticky lg:top-16 lg:h-fit lg:flex-col lg:overflow-visible"
        >
          {tabs.map((t) => (
            <NavLink
              key={t.value}
              to={`/settings/${t.value}`}
              className={({ isActive }) =>
                cn(
                  "flex h-8 flex-none items-center gap-2.5 rounded-control px-2.5 text-sm transition-colors",
                  isActive ? "bg-sunken font-semibold text-fg" : "font-medium text-fg2 hover:bg-sunken hover:text-fg",
                )
              }
            >
              {({ isActive }) => (
                <>
                  <Icon name={t.icon} size={16} className={isActive ? "text-accent" : "text-fg3"} />
                  <StableLabel>{t.label}</StableLabel>
                </>
              )}
            </NavLink>
          ))}
        </nav>

        {sectionLoading ? (
          <Skeleton className="h-[420px] w-full rounded-card" />
        ) : (
        <div className="min-w-0 space-y-6">
          {tab === "general" && (
            <>
              <AppearanceSection />
              {can("admin") && <PanelDomainSection />}
            </>
          )}
          {tab === "auth" && (
            <>
              <UsersSection />
              <SecuritySection />
              <GitHubAppSection />
              <OAuthAppsSection />
            </>
          )}
          {tab === "tokens" && (
            <>
              <APITokensSection />
              {can("admin") && <TokenSettingsSection />}
            </>
          )}
          {tab === "git" && <GitConnections />}
          {tab === "registries" && <RegistryCredentials />}
          {tab === "backups" && (
            <>
              <S3DestinationSection />
              <VerifyMemorySection />
              <EncryptionSection />
            </>
          )}
          {tab === "alerts" && <AlertChannels />}
          {tab === "audit" && <AuditLogSection />}
          {tab === "system" && (
            <>
              <UpdateSection />
              <DockerStorageSection />
              <DiskWarningSection />
              <TagSuggestionSection />
            </>
          )}
        </div>
        )}
      </div>
    </Page>
  );
}

// ---------- Shared reads ----------
// The sections own these reads; the page also starts them so a section with
// several cards can wait for all of them before painting (see useSectionLoading).

const usersQuery = (admin: boolean) =>
  queryOptions<AdminUser[]>({ queryKey: ["users"], queryFn: () => api("/users"), retry: false, enabled: admin });
const githubAppQuery = (admin: boolean) =>
  queryOptions<GitHubAppStatus>({
    queryKey: ["system", "github-app"],
    queryFn: () => api("/system/github-app"),
    retry: false,
    enabled: admin,
  });
const oauthProvidersQuery = queryOptions<{ github: boolean; google: boolean }>({
  queryKey: ["auth", "oauth-providers"],
  queryFn: () => api("/auth/oauth/providers"),
});
const cleanupQuery = queryOptions<CleanupState>({
  queryKey: ["system", "docker", "cleanup"],
  queryFn: () => api("/system/docker/cleanup"),
  retry: false,
});
const attentionSettingsQuery = queryOptions<AttentionSettings>({
  queryKey: ["system", "attention", "settings"],
  queryFn: () => api("/system/attention/settings"),
  retry: false,
});
const deploySettingsQuery = queryOptions<DeploySettings>({
  queryKey: ["system", "deploy", "settings"],
  queryFn: () => api("/system/deploy/settings"),
  retry: false,
});

// Reads that decide whether a card shows at all, or how tall it is. A section
// paints once they have all answered, so a card that answers late cannot
// push the ones below it. Slow reads (docker system df) are left out: their
// cards keep a fixed size and fill in. A read for another tab stays disabled.
function useSectionLoading(tab: string, admin: boolean) {
  const auth = tab === "auth";
  const system = tab === "system";
  const tokens = tab === "tokens";
  const reads = useQueries({
    queries: [
      { ...meQuery, enabled: auth },
      { ...usersQuery(admin), enabled: auth && admin },
      { ...githubAppQuery(admin), enabled: auth && admin },
      { ...oauthProvidersQuery, enabled: auth },
      { ...updateCheckQuery(admin), enabled: system && admin },
      { ...cleanupQuery, enabled: system },
      { ...attentionSettingsQuery, enabled: system },
      { ...deploySettingsQuery, enabled: system },
      { ...tokensQuery, enabled: tokens },
      { ...tokenSettingsQuery(admin), enabled: tokens && admin },
    ],
  });
  return reads.some((q) => q.isLoading);
}

// ---------- Layout helpers ----------

/** A labelled row inside a settings card: text on the left, control on the right. */
function Row({ title, desc, children }: { title: ReactNode; desc?: ReactNode; children?: ReactNode }) {
  return (
    <div className="flex flex-wrap items-center justify-between gap-x-6 gap-y-3 px-5 py-4">
      <div className="min-w-0 flex-1">
        <div className="text-sm font-semibold text-fg">{title}</div>
        {desc && <div className="mt-0.5 text-sm text-fg3">{desc}</div>}
      </div>
      {children && <div className="flex flex-none flex-wrap items-center gap-2.5">{children}</div>}
    </div>
  );
}

function ListRow({ children, onRemove, removeLabel }: { children: ReactNode; onRemove?: () => void; removeLabel: string }) {
  return (
    <li className="flex items-center justify-between gap-3 px-5 py-3">
      <div className="flex min-w-0 flex-wrap items-center gap-2.5 text-sm">{children}</div>
      {onRemove && (
        <IconButton icon="trash" label={removeLabel} className="hover:bg-err-soft hover:text-err" onClick={onRemove} />
      )}
    </li>
  );
}

// ---------- Appearance ----------

function AppearanceSection() {
  const { mode, setMode } = useTheme();
  return (
    <Card>
      <CardHeader title="Appearance" description="Applies to this browser only." />
      <Row title="Theme" desc="Match system follows your device between light and dark.">
        <Segmented<ThemeMode>
          label="Theme"
          value={mode}
          onChange={setMode}
          options={[
            { value: "light", label: "Light", icon: <Icon name="sun" size={15} /> },
            { value: "system", label: "Match system", icon: <Icon name="monitor" size={15} /> },
            { value: "dark", label: "Dark", icon: <Icon name="moon" size={15} /> },
          ]}
        />
      </Row>
    </Card>
  );
}

// ---------- Panel domain ----------

interface PanelDomainStatus {
  hostname: string;
  url?: string;
  configured: boolean;
  proxy_available: boolean;
}

function PanelDomainSection() {
  const qc = useQueryClient();
  const toast = useToast();
  const status = useQuery<PanelDomainStatus>({
    queryKey: ["system", "panel-domain"],
    queryFn: () => api("/system/panel-domain"),
    retry: false,
  });
  const [hostname, setHostname] = useState("");
  useEffect(() => {
    if (status.data) setHostname(status.data.hostname);
  }, [status.data]);
  const save = useMutation<PanelDomainStatus, Error, string>({
    mutationFn: (value) => api("/system/panel-domain", { method: "PUT", body: JSON.stringify({ hostname: value }) }),
    onSuccess: (_d, value) => toast.ok(value ? "Panel domain saved" : "Panel domain removed"),
    onSettled: () => qc.invalidateQueries({ queryKey: ["system", "panel-domain"] }),
  });

  if (status.isError) return null;
  return (
    <Card>
      <CardHeader
        title="Panel domain"
        description="Serve this panel on its own hostname over HTTPS. Point the name's DNS A or AAAA record at the server first; Windlass adds its own Caddy route."
      />
      <form
        id="panel-domain"
        className="px-5 py-4"
        onSubmit={(e) => {
          e.preventDefault();
          save.mutate(hostname.trim());
        }}
      >
        <Field label="Hostname" className="max-w-md">
          <Input
            value={hostname}
            onChange={(e) => setHostname(e.target.value.toLowerCase())}
            placeholder="windlass.example.com"
            spellCheck={false}
          />
        </Field>
        {status.data?.configured && (
          <div className="mt-3 flex flex-wrap items-center gap-3">
            <StatusPill tone={status.data.proxy_available ? "ok" : "warn"} live={status.data.proxy_available}>
              {status.data.proxy_available ? "Active" : "Caddy unavailable"}
            </StatusPill>
            <a className="font-mono text-xs text-accent hover:underline" href={status.data.url}>
              {status.data.url}
            </a>
          </div>
        )}
        <div className="mt-3 empty:hidden">
          <FormError error={save.error} fallback="Could not configure the panel domain" />
        </div>
      </form>
      <CardFooter note="The panel stays reachable on its port as well.">
        {status.data?.configured && (
          <Button
            size="sm"
            variant="ghost"
            onClick={() => {
              setHostname("");
              save.mutate("");
            }}
          >
            Remove
          </Button>
        )}
        <Button type="submit" form="panel-domain" size="sm" variant="primary" loading={save.isPending}>
          Save
        </Button>
      </CardFooter>
    </Card>
  );
}

// ---------- Two-factor ----------

function SecuritySection() {
  const [enroll, setEnroll] = useState<{ secret: string; otpauth_url: string } | null>(null);
  const [code, setCode] = useState("");
  const qc = useQueryClient();
  const toast = useToast();
  const me = useMe();

  const begin = useMutation({
    mutationFn: () => api<{ secret: string; otpauth_url: string }>("/auth/totp/setup", { method: "POST" }),
    onSuccess: setEnroll,
  });
  const verify = useMutation({
    mutationFn: () => api("/auth/totp/verify", { method: "POST", body: JSON.stringify({ code }) }),
    onSuccess: () => {
      setEnroll(null);
      setCode("");
      toast.ok("Two-factor authentication is on");
      qc.invalidateQueries({ queryKey: ["auth", "me"] });
    },
  });
  const [disabling, setDisabling] = useState(false);
  const [offCode, setOffCode] = useState("");
  const disable = useMutation({
    mutationFn: () => api("/auth/totp/disable", { method: "POST", body: JSON.stringify({ code: offCode }) }),
    onSuccess: () => {
      setDisabling(false);
      setOffCode("");
      toast.ok("Two-factor authentication is off");
      qc.invalidateQueries({ queryKey: ["auth", "me"] });
    },
  });

  return (
    <Card>
      <CardHeader title="Two-factor authentication" description="For your account. Protects sign-in with a code from an authenticator app." />
      {me.data?.totp_enabled && disabling ? (
        <div className="space-y-3 px-5 py-4">
          <p className="text-sm text-fg2">
            Enter a current code from your authenticator app to turn two-factor off. Signing in will then need only your password.
          </p>
          <form
            className="flex flex-wrap items-end gap-2"
            onSubmit={(e) => {
              e.preventDefault();
              disable.mutate();
            }}
          >
            <Field label="Code" className="w-40">
              <Input
                autoFocus
                inputMode="numeric"
                autoComplete="one-time-code"
                maxLength={6}
                value={offCode}
                onChange={(e) => setOffCode(e.target.value.replace(/\D/g, ""))}
                placeholder="123456"
                className="text-center font-mono tracking-[0.3em]"
              />
            </Field>
            <Button type="submit" variant="danger" disabled={offCode.length !== 6} loading={disable.isPending}>
              Turn off
            </Button>
            <Button
              variant="ghost"
              onClick={() => {
                setDisabling(false);
                setOffCode("");
                disable.reset();
              }}
            >
              Cancel
            </Button>
          </form>
          <FormError error={disable.error} fallback="Invalid code" />
        </div>
      ) : me.data?.totp_enabled ? (
        <Row title="Authenticator app" desc="A code is required every time you sign in.">
          <StatusPill tone="ok">Enabled</StatusPill>
          <Button size="sm" onClick={() => setDisabling(true)}>
            Disable
          </Button>
        </Row>
      ) : enroll ? (
        <div className="space-y-3 px-5 py-4">
          <p className="text-sm text-fg2">
            Add this secret to your authenticator app (or open the link on your phone), then enter the 6-digit code it shows.
          </p>
          <Field as="div" label="Secret">
            <CopyField value={enroll.secret} />
          </Field>
          <Field as="div" label="Setup link">
            <CopyField value={enroll.otpauth_url} />
          </Field>
          <form
            className="flex flex-wrap items-end gap-2"
            onSubmit={(e) => {
              e.preventDefault();
              verify.mutate();
            }}
          >
            <Field label="Code" className="w-40">
              <Input
                autoFocus
                inputMode="numeric"
                autoComplete="one-time-code"
                maxLength={6}
                value={code}
                onChange={(e) => setCode(e.target.value.replace(/\D/g, ""))}
                placeholder="123456"
                className="text-center font-mono tracking-[0.3em]"
              />
            </Field>
            <Button type="submit" variant="primary" disabled={code.length !== 6} loading={verify.isPending}>
              Confirm
            </Button>
            <Button variant="ghost" onClick={() => setEnroll(null)}>
              Cancel
            </Button>
          </form>
          <FormError error={verify.error} fallback="Invalid code" />
        </div>
      ) : (
        <Row title="Authenticator app" desc="Any TOTP app works: 1Password, Authy, Google Authenticator.">
          <Button size="sm" icon="shield" onClick={() => begin.mutate()} loading={begin.isPending}>
            Set up
          </Button>
        </Row>
      )}
    </Card>
  );
}

// ---------- GitHub App ----------

interface GitHubAppStatus {
  configured: boolean;
  slug?: string;
  owner?: string;
  html_url?: string;
}

const githubAppErrors: Record<string, string> = {
  state_mismatch: "The creation state did not match. Try again.",
  missing_code: "GitHub did not return a creation code. Try again.",
  conversion_failed: "GitHub rejected the app manifest exchange. Try again.",
};

function GitHubAppSection() {
  const can = useCan();
  const app = useQuery(githubAppQuery(can("admin")));

  const [searchParams, setSearchParams] = useSearchParams();
  const created = searchParams.get("github_app");
  const appError = searchParams.get("github_app_error");

  if (!can("admin") || app.isError) return null;

  return (
    <Card>
      <CardHeader
        title="GitHub App"
        description="Connect GitHub in two clicks. Windlass sends GitHub a pre-filled app manifest; you confirm once and the credentials come back on their own: repository access and push deploys, nothing to copy."
      />
      <div className="space-y-3 px-5 py-4">
        {created && (
          <Callout tone="ok" title={`GitHub App ${created} created`} onClose={() => setSearchParams({}, { replace: true })}>
            Install it on your repositories from{" "}
            <Link to="/settings/git" className="underline">
              Settings, Git
            </Link>
            . To also sign in with GitHub, add the “Email addresses: read” account permission on GitHub: manifests
            cannot request it.
          </Callout>
        )}
        {appError && (
          <Callout tone="err" onClose={() => setSearchParams({}, { replace: true })}>
            {githubAppErrors[appError] ?? "GitHub App creation failed."}
          </Callout>
        )}

        {app.data?.configured ? (
          <div className="flex flex-wrap items-center gap-3">
            <StatusPill tone="ok">Configured</StatusPill>
            <span className="text-sm">
              <span className="font-mono font-medium text-fg">{app.data.slug}</span>
              {app.data.owner && <span className="text-fg3"> · owned by {app.data.owner}</span>}
            </span>
            <span className="ml-auto flex gap-2">
              {app.data.html_url && (
                <a href={app.data.html_url} target="_blank" rel="noreferrer" className={btn("secondary", "sm")}>
                  Manage on GitHub <Icon name="external" size={14} />
                </a>
              )}
              <Link to="/settings/git" className={btn("secondary", "sm")}>
                Install on repositories
              </Link>
            </span>
          </div>
        ) : (
          <a href="/api/v1/system/github-app/create" className={btn("primary", "md")}>
            <Icon name="github" size={16} /> Create GitHub App
          </a>
        )}
      </div>
    </Card>
  );
}

// ---------- OAuth applications ----------

function OAuthAppsSection() {
  const qc = useQueryClient();
  const can = useCan();
  const toast = useToast();
  const providers = useQuery(oauthProvidersQuery);

  const [provider, setProvider] = useState("github");
  const [clientId, setClientId] = useState("");
  const [clientSecret, setClientSecret] = useState("");

  const save = useMutation({
    mutationFn: () =>
      api(`/system/oauth/${provider}`, {
        method: "PUT",
        body: JSON.stringify({ client_id: clientId, client_secret: clientSecret }),
      }),
    onSuccess: () => {
      setClientId("");
      setClientSecret("");
      toast.ok(`${provider === "github" ? "GitHub" : "Google"} sign-in configured`);
      qc.invalidateQueries({ queryKey: ["auth", "oauth-providers"] });
    },
  });

  if (!can("admin")) return null;
  const callbackUrl = `${window.location.origin}/api/v1/auth/oauth/${provider}/callback`;

  return (
    <Card>
      <CardHeader
        title="Sign in with GitHub or Google"
        description="Manual setup: register an OAuth app with the callback URL below, then paste its credentials. Needed for Google; for GitHub, the GitHub App above is quicker."
        actions={
          <span className="flex gap-1.5">
            <StatusPill tone={providers.data?.github ? "ok" : "idle"}>GitHub</StatusPill>
            <StatusPill tone={providers.data?.google ? "ok" : "idle"}>Google</StatusPill>
          </span>
        }
      />
      <form
        id="oauth-app"
        className="space-y-4 px-5 py-4"
        onSubmit={(e) => {
          e.preventDefault();
          save.mutate();
        }}
      >
        <div className="flex flex-wrap items-end gap-3">
          <Field label="Provider" className="w-36">
            <Select value={provider} onChange={(e) => setProvider(e.target.value)}>
              <option value="github">GitHub</option>
              <option value="google">Google</option>
            </Select>
          </Field>
          <Field as="div" label="Callback URL" className="min-w-[240px] flex-1">
            <CopyField value={callbackUrl} />
          </Field>
        </div>
        <div className="flex flex-wrap items-end gap-3">
          <Field label="Client ID" className="min-w-[200px] flex-1">
            <Input required value={clientId} onChange={(e) => setClientId(e.target.value)} className="font-mono" />
          </Field>
          <Field label="Client secret" className="min-w-[200px] flex-1">
            <Input required type="password" autoComplete="off" value={clientSecret} onChange={(e) => setClientSecret(e.target.value)} />
          </Field>
        </div>
        <FormError error={save.error} fallback="Failed to save" />
      </form>
      <CardFooter note="The secret is stored encrypted and never shown again.">
        <Button type="submit" form="oauth-app" size="sm" variant="primary" loading={save.isPending}>
          Save credentials
        </Button>
      </CardFooter>
    </Card>
  );
}

// ---------- Git connections ----------

const gitErrorMessages: Record<string, string> = {
  not_configured: "The GitHub OAuth app is not configured.",
  state_mismatch: "The authorisation state did not match. Try connecting again.",
  exchange_failed: "GitHub rejected the authorisation code. Try connecting again.",
  profile_failed: "Connected, but the GitHub profile could not be read.",
  app_install_failed: "The GitHub App installation could not be linked. Try again.",
};

function GitConnections() {
  const qc = useQueryClient();
  const toast = useToast();
  const confirm = useConfirm();
  const connections = useQuery<Connection[]>({ queryKey: ["git", "connections"], queryFn: () => api("/git/connections") });
  const providers = useQuery<{ github: boolean; google: boolean }>({
    queryKey: ["auth", "oauth-providers"],
    queryFn: () => api("/auth/oauth/providers"),
  });
  const app = useQuery<GitHubAppStatus>({
    queryKey: ["system", "github-app"],
    queryFn: () => api("/system/github-app"),
    retry: false,
  });

  const [searchParams, setSearchParams] = useSearchParams();
  const connected = searchParams.get("git_connected");
  const gitError = searchParams.get("git_error");

  const [provider, setProvider] = useState("github");
  const [name, setName] = useState("");
  const [token, setToken] = useState("");
  const [manualOpen, setManualOpen] = useState(false);

  const add = useMutation({
    mutationFn: () => api("/git/connections", { method: "POST", body: JSON.stringify({ provider, name, token }) }),
    onSuccess: () => {
      setName("");
      setToken("");
      setManualOpen(false);
      toast.ok("Connection added");
      qc.invalidateQueries({ queryKey: ["git", "connections"] });
    },
  });
  const remove = useMutation({
    mutationFn: (id: number) => api(`/git/connections/${id}`, { method: "DELETE" }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["git", "connections"] }),
    onError: (e) => toast.err("Could not remove the connection", errorText(e)),
  });

  return (
    <Card>
      <CardHeader
        title="Git connections"
        description="Access to private repositories. Tokens are stored encrypted and never written to disk."
        actions={
          <Button size="sm" variant="ghost" onClick={() => setManualOpen((o) => !o)}>
            {manualOpen ? "Cancel" : "Add a token manually"}
          </Button>
        }
      />
      <div className="space-y-4 px-5 py-4">
        {connected && (
          <Callout tone="ok" onClose={() => setSearchParams({}, { replace: true })}>
            GitHub account connected as <span className="font-mono">{connected}</span>.
          </Callout>
        )}
        {gitError && (
          <Callout tone="err" onClose={() => setSearchParams({}, { replace: true })}>
            {gitErrorMessages[gitError] ?? "GitHub connect failed."}
          </Callout>
        )}

        {app.data?.configured ? (
          <a href={`https://github.com/apps/${app.data.slug}/installations/new`} className={btn("primary", "md")}>
            <Icon name="github" size={16} /> Install GitHub App on repositories
          </a>
        ) : providers.data?.github ? (
          <a href="/api/v1/git/connections/github/connect" className={btn("primary", "md")}>
            <Icon name="github" size={16} /> Connect GitHub
          </a>
        ) : (
          <p className="text-sm text-fg3">
            Create the GitHub App in{" "}
            <Link to="/settings/auth" className="text-accent hover:underline">
              Users and sign-in
            </Link>{" "}
            for two-click connect, or add a token manually.
          </p>
        )}

        {manualOpen && (
          <form
            className="flex flex-wrap items-end gap-3 rounded-card border border-hairline bg-surface2 p-4"
            onSubmit={(e) => {
              e.preventDefault();
              add.mutate();
            }}
          >
            <Field label="Provider" className="w-32">
              <Select value={provider} onChange={(e) => setProvider(e.target.value)}>
                <option value="github">GitHub</option>
                <option value="gitlab">GitLab</option>
              </Select>
            </Field>
            <Field label="Name" className="w-44">
              <Input required value={name} onChange={(e) => setName(e.target.value)} placeholder="acme-bot" />
            </Field>
            <Field label="Token" className="min-w-[200px] flex-1">
              <Input required type="password" autoComplete="off" value={token} onChange={(e) => setToken(e.target.value)} placeholder="ghp_… or glpat-…" />
            </Field>
            <Button type="submit" variant="primary" loading={add.isPending}>
              Add
            </Button>
            <div className="basis-full empty:hidden">
              <FormError error={add.error} fallback="Failed" />
            </div>
          </form>
        )}
      </div>

      {connections.data && connections.data.length > 0 && (
        <ul className="divide-y divide-hairline border-t border-hairline">
          {connections.data.map((c) => (
            <ListRow
              key={c.id}
              removeLabel={`Remove ${c.name}`}
              onRemove={async () => {
                if (
                  await confirm({
                    title: `Remove ${c.name}?`,
                    body: "Projects that pull private repositories through it will fail to deploy until they get another connection.",
                    confirmLabel: "Remove connection",
                  })
                )
                  remove.mutate(c.id);
              }}
            >
              <Icon name={c.provider === "github" ? "github" : "gitBranch"} size={16} className="text-fg2" />
              <span className="font-mono font-medium text-fg">{c.name}</span>
              <Tag>{c.provider}</Tag>
            </ListRow>
          ))}
        </ul>
      )}
    </Card>
  );
}

// ---------- Registries ----------

interface RegistryCredential {
  id: number;
  host: string;
  username: string;
  updated_at: string;
  verified_at?: string;
}

/**
 * Container registry credentials.
 *
 * Applied to the host with a real `docker login`, not held inside Windlass, so
 * `docker compose pull` keeps working with the panel stopped. That is the
 * promise in docs/life-without-the-panel, and it is worth saying on the screen
 * so nobody assumes the panel is doing something clever and unremovable.
 */
function RegistryCredentials() {
  const qc = useQueryClient();
  const toast = useToast();
  const confirm = useConfirm();
  const creds = useQuery<RegistryCredential[]>({
    queryKey: ["registries"],
    queryFn: () => api("/registries"),
  });
  // GitHub's registry takes a GitHub token, so an account that is already
  // connected saves finding a second one. Offered rather than applied on
  // connect: copying a repo-scoped token into the registry store without
  // asking would leave a wider secret about than the job needs.
  const gitConns = useQuery<Connection[]>({
    queryKey: ["git", "connections"],
    queryFn: () => api("/git/connections"),
  });
  const github = gitConns.data?.find((c) => c.provider === "github");

  const [host, setHost] = useState("ghcr.io");
  const [username, setUsername] = useState("");
  const [secret, setSecret] = useState("");
  const [warning, setWarning] = useState<string | null>(null);

  const save = useMutation({
    mutationFn: () =>
      api<{ credential: RegistryCredential; warning?: string }>("/registries", {
        method: "PUT",
        body: JSON.stringify({ host, username, secret }),
      }),
    onSuccess: (res) => {
      setSecret("");
      // Stored but the login failed: worth saying, because the credential is
      // saved and somebody would otherwise assume it works.
      setWarning(res.warning ?? null);
      if (!res.warning) toast.ok(`Signed in to ${host}`);
      qc.invalidateQueries({ queryKey: ["registries"] });
    },
  });
  const remove = useMutation({
    mutationFn: (id: number) => api(`/registries/${id}`, { method: "DELETE" }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["registries"] }),
    onError: (e) => toast.err("Could not remove the credential", errorText(e)),
  });
  const fromGit = useMutation({
    mutationFn: (id: number) =>
      api<{ credential: RegistryCredential | null }>(`/registries/from-git/${id}`, { method: "POST" }),
    onSuccess: (res) => {
      setWarning(
        res.credential && !res.credential.verified_at
          ? "Stored, but that connection's token cannot pull packages. Add read:packages to it, or enter a registry token below."
          : null,
      );
      qc.invalidateQueries({ queryKey: ["registries"] });
    },
  });

  return (
    <Card>
      <CardHeader
        title="Container registries"
        description="Credentials for private images. Applied to the host with docker login, so pulls keep working if Windlass is stopped or removed. Tokens are stored encrypted and never returned."
      />
      <div className="space-y-4 px-5 py-4">
        {warning && (
          <Callout tone="err" title="Saved, but signing in failed" onClose={() => setWarning(null)}>
            {warning}
          </Callout>
        )}

        {github && (
          <div className="flex flex-wrap items-center gap-3 rounded-card border border-hairline bg-surface2 px-4 py-3">
            <Icon name="github" size={18} className="text-fg2" />
            <span className="min-w-0 flex-1 text-sm text-fg2">
              Use the <span className="font-mono font-medium text-fg">{github.name}</span> connection for ghcr.io. Its
              token needs read:packages.
            </span>
            <Button size="sm" loading={fromGit.isPending} onClick={() => fromGit.mutate(github.id)}>
              Use for ghcr.io
            </Button>
          </div>
        )}

        <form
          id="registry"
          className="flex flex-wrap items-end gap-3"
          onSubmit={(e) => {
            e.preventDefault();
            save.mutate();
          }}
        >
          <Field label="Registry" className="w-44">
            <Input required value={host} onChange={(e) => setHost(e.target.value)} placeholder="ghcr.io" className="font-mono" />
          </Field>
          <Field label="Username" className="w-44">
            <Input required value={username} onChange={(e) => setUsername(e.target.value)} placeholder="your-github-user" />
          </Field>
          <Field label="Token" className="min-w-[200px] flex-1">
            <Input required type="password" autoComplete="off" value={secret} onChange={(e) => setSecret(e.target.value)} placeholder="read:packages token" />
          </Field>
          <Button type="submit" variant="primary" loading={save.isPending}>
            Save and sign in
          </Button>
        </form>
        <FormError error={save.error} fallback="Failed" />
      </div>

      {creds.data && creds.data.length > 0 ? (
        <ul className="divide-y divide-hairline border-t border-hairline">
          {creds.data.map((c) => (
            <ListRow
              key={c.id}
              removeLabel={`Remove ${c.host}`}
              onRemove={async () => {
                if (
                  await confirm({
                    title: `Remove the ${c.host} credential?`,
                    body: "Windlass logs the host out of this registry. Private images from it will fail to pull.",
                    confirmLabel: "Remove credential",
                  })
                )
                  remove.mutate(c.id);
              }}
            >
              <Icon name="package" size={16} className="text-fg2" />
              <span className="font-mono font-medium text-fg">{c.host}</span>
              <span className="text-fg3">{c.username}</span>
              {c.verified_at ? <StatusPill tone="ok">Signed in</StatusPill> : <StatusPill tone="err">Never signed in</StatusPill>}
            </ListRow>
          ))}
        </ul>
      ) : (
        creds.data && (
          <CardFooter
            note={
              <>
                Nothing configured. A project pulling a private image fails with <span className="font-mono">unauthorized</span> until one
                is added.
              </>
            }
          />
        )
      )}
    </Card>
  );
}

// ---------- Backups ----------

interface S3Status {
  configured: boolean;
  endpoint: string;
  region: string;
  bucket: string;
  key_prefix: string;
}

function S3DestinationSection() {
  const qc = useQueryClient();
  const toast = useToast();
  const status = useQuery<S3Status>({
    queryKey: ["system", "backups-s3"],
    queryFn: () => api("/system/backups/s3"),
  });
  const [form, setForm] = useState({ endpoint: "", region: "", bucket: "", key_prefix: "", access_key: "", secret_key: "" });
  useEffect(() => {
    if (status.data?.configured) {
      const { endpoint, region, bucket, key_prefix } = status.data;
      setForm((f) => ({ ...f, endpoint, region, bucket, key_prefix }));
    }
  }, [status.data]);
  const set = (key: keyof typeof form) => (e: ChangeEvent<HTMLInputElement>) =>
    setForm((f) => ({ ...f, [key]: e.target.value }));
  const save = useMutation({
    mutationFn: () => api("/system/backups/s3", { method: "PUT", body: JSON.stringify(form) }),
    onSuccess: () => {
      setForm((f) => ({ ...f, access_key: "", secret_key: "" }));
      toast.ok("S3 destination saved");
      qc.invalidateQueries({ queryKey: ["system", "backups-s3"] });
    },
  });

  return (
    <Card>
      <CardHeader
        title="S3 destination"
        description="Where a project's backups go when its schedule stores them in S3. Works with AWS S3, Cloudflare R2, MinIO and other services that accept path-style requests."
        actions={
          status.data && (
            <StatusPill tone={status.data.configured ? "ok" : "idle"}>
              {status.data.configured ? "Configured" : "Not configured"}
            </StatusPill>
          )
        }
      />
      <form
        id="s3-destination"
        className="space-y-4 px-5 py-4"
        onSubmit={(e) => {
          e.preventDefault();
          save.mutate();
        }}
      >
        <div className="flex flex-wrap items-start gap-3">
          <Field label="Endpoint" hint="Without the bucket name." className="min-w-[240px] flex-[2]">
            <Input
              required
              type="url"
              value={form.endpoint}
              onChange={set("endpoint")}
              placeholder="https://s3.eu-west-2.amazonaws.com"
              spellCheck={false}
              className="font-mono"
            />
          </Field>
          <Field label="Region" hint="Blank means auto, which R2 expects." className="min-w-[160px] flex-1">
            <Input value={form.region} onChange={set("region")} placeholder="auto" spellCheck={false} className="font-mono" />
          </Field>
        </div>
        <div className="flex flex-wrap items-start gap-3">
          <Field label="Bucket" className="min-w-[200px] flex-1">
            <Input required value={form.bucket} onChange={set("bucket")} spellCheck={false} className="font-mono" />
          </Field>
          <Field label="Key prefix" hint="Optional, for sharing a bucket." className="min-w-[200px] flex-1">
            <Input value={form.key_prefix} onChange={set("key_prefix")} placeholder="windlass/" spellCheck={false} className="font-mono" />
          </Field>
        </div>
        <div className="flex flex-wrap items-start gap-3">
          <Field label="Access key ID" className="min-w-[200px] flex-1">
            <Input required autoComplete="off" value={form.access_key} onChange={set("access_key")} spellCheck={false} className="font-mono" />
          </Field>
          <Field label="Secret access key" className="min-w-[200px] flex-1">
            <Input required type="password" autoComplete="off" value={form.secret_key} onChange={set("secret_key")} />
          </Field>
        </div>
        <FormError error={save.error} fallback="Could not save the S3 destination" />
      </form>
      <CardFooter note="Keys are stored encrypted and never shown again, so enter both each time you save.">
        <Button type="submit" form="s3-destination" size="sm" variant="primary" loading={save.isPending}>
          Save
        </Button>
      </CardFooter>
    </Card>
  );
}

// ---------- API tokens ----------

// Read and deploy tokens act as a viewer, which never sees env values.
const scopeCanReadSecrets = (scope: APIToken["scope"]) => scope === "write" || scope === "admin";

const EXPIRY_DAYS = [7, 30, 90, 180, 365];

// One token row, shared by your own tokens and the tokens an admin opens for a user.
function TokenRow({ t, onRevoke }: { t: APIToken; onRevoke: (id: number) => void }) {
  const confirm = useConfirm();
  const active = !t.revoked_at && !t.expired;
  return (
    <ListRow
      removeLabel={`Revoke ${t.name}`}
      onRemove={
        active
          ? async () => {
              if (
                await confirm({
                  title: `Revoke ${t.name}?`,
                  body: "Anything using it stops working straight away. This cannot be undone.",
                  confirmLabel: "Revoke token",
                })
              )
                onRevoke(t.id);
            }
          : undefined
      }
    >
      <Icon name="key" size={16} className={active ? "text-fg2" : "text-fg3"} />
      <span className={cn("font-medium", active ? "text-fg" : "text-fg3")}>{t.name}</span>
      <span className="font-mono text-xs text-fg3">{t.prefix}…</span>
      <Tag tone={t.scope === "admin" ? "accent" : "idle"}>{SCOPE_LABEL[t.scope]}</Tag>
      {t.can_read_secrets && <Tag tone="warn">Env values</Tag>}
      {t.revoked_at ? (
        <Tag tone="err">Revoked</Tag>
      ) : t.expired ? (
        <Tag tone="err">Expired</Tag>
      ) : (
        <TokenExpiry t={t} />
      )}
      <span className="text-xs text-fg3">
        {t.last_used_at ? `Used ${timeAgo(t.last_used_at)}${t.last_used_ip ? ` from ${t.last_used_ip}` : ""}` : "Never used"}
      </span>
    </ListRow>
  );
}

function APITokensSection() {
  const qc = useQueryClient();
  const toast = useToast();
  const can = useCan();
  const tokens = useTokens();

  const [name, setName] = useState("");
  const [scope, setScope] = useState<APIToken["scope"]>("write");
  const [picked, setPicked] = useState<Expiry>(90);
  const [secrets, setSecrets] = useState(false);
  const [created, setCreated] = useState<CreatedToken | null>(null);
  const neverAllowed = useQuery(tokenSettingsQuery(can("admin"))).data?.allow_never_expires ?? false;
  // The choice goes when an admin turns it off, so a picked "never" falls back.
  const expiry = picked === "never" && !neverAllowed ? 90 : picked;

  const create = useMutation({
    mutationFn: () =>
      api<CreatedToken>("/auth/tokens", {
        method: "POST",
        body: JSON.stringify({ name, scope, ...expiryBody(expiry), can_read_secrets: secrets && scopeCanReadSecrets(scope) }),
      }),
    onSuccess: (res) => {
      setCreated(res);
      setName("");
      setSecrets(false);
      setPicked(90);
      qc.invalidateQueries({ queryKey: ["tokens"] });
    },
    // Another admin may have just turned the choice off.
    onError: () => qc.invalidateQueries({ queryKey: ["token-settings"] }),
  });
  const revoke = useMutation({
    mutationFn: (id: number) => api(`/auth/tokens/${id}`, { method: "DELETE" }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["tokens"] }),
    onError: (e) => toast.err("Could not revoke the token", errorText(e)),
  });

  return (
    <Card>
      <CardHeader
        title="API tokens"
        description="For scripts, CI and AI agents. A token acts as you, limited to the access you pick. It can never manage users, tokens or sign-in, change the panel domain or backup destination, update Windlass, open a terminal, delete a project or restore a backup."
      />
      <div className="space-y-4 px-5 py-4">
        {created && (
          <Callout tone="ok" title={`Copy the ${created.name} token now`} onClose={() => setCreated(null)}>
            <p>It is shown once. Keep it in a password manager or your secret store.</p>
            <CopyField value={created.token} className="mt-2.5" />
            <p className="mt-2 text-xs text-fg3">
              Send it as <span className="font-mono">Authorization: Bearer &lt;token&gt;</span>.
            </p>
            {(created.scope === "read" || created.scope === "deploy") && (
              // A new tab, so this callout and the token it shows once stay put.
              <Link
                to="/agents"
                target="_blank"
                rel="noreferrer"
                className="mt-2 inline-flex items-center gap-1 text-sm font-medium text-accent hover:underline"
              >
                Connect an agent with it <Icon name="external" size={13} />
              </Link>
            )}
          </Callout>
        )}

        {can("admin") ? (
          <form
            className="space-y-4"
            onSubmit={(e) => {
              e.preventDefault();
              create.mutate();
            }}
          >
            <div>
              <div className="flex flex-wrap items-end gap-3">
                <Field label="Name" className="min-w-[200px] flex-1">
                  <Input required maxLength={100} value={name} onChange={(e) => setName(e.target.value)} placeholder="deploy-bot" />
                </Field>
                <Field label="Access" className="w-44">
                  <Select value={scope} onChange={(e) => setScope(e.target.value as APIToken["scope"])}>
                    <option value="read">{SCOPE_LABEL.read}</option>
                    <option value="deploy">{SCOPE_LABEL.deploy}</option>
                    <option value="write">{SCOPE_LABEL.write}</option>
                    <option value="admin">{SCOPE_LABEL.admin}</option>
                  </Select>
                </Field>
                <Field label="Expires after" className="w-36">
                  <Select
                    value={expiry}
                    onChange={(e) => setPicked(e.target.value === "never" ? "never" : Number(e.target.value))}
                  >
                    {EXPIRY_DAYS.map((d) => (
                      <option key={d} value={d}>
                        {d} days
                      </option>
                    ))}
                    {neverAllowed && <option value="never">Never expires</option>}
                  </Select>
                </Field>
              </div>
              {/* Always rendered, so a screen reader announces what appears in it. */}
              <div role="status">
                {expiry === "never" && (
                  <Callout tone="warn" title="This token works until someone revokes it" className="mt-4">
                    If it leaks, whoever has it keeps this access until you notice. Set an expiry unless the job
                    cannot be given a new token.
                  </Callout>
                )}
              </div>
            </div>
            <Switch
              checked={secrets}
              onChange={setSecrets}
              disabled={!scopeCanReadSecrets(scope)}
              label="Can read env values"
              description="Off, env values come back as ******** and writing them back keeps the stored value. A token that can deploy can still reach secrets through a container, so store it as carefully as the secrets."
            />
            <div className="flex flex-wrap items-center gap-3">
              <Button type="submit" variant="primary" icon="plus" loading={create.isPending}>
                Create token
              </Button>
              <FormError error={create.error} fallback="Failed" />
            </div>
          </form>
        ) : (
          <p className="text-sm text-fg3">Only admins can create tokens. You can see and revoke any you hold.</p>
        )}
      </div>

      {tokens.data && tokens.data.length > 0 ? (
        <ul className="divide-y divide-hairline border-t border-hairline">
          {tokens.data.map((t) => (
            <TokenRow key={t.id} t={t} onRevoke={(id) => revoke.mutate(id)} />
          ))}
        </ul>
      ) : (
        tokens.data && <CardFooter note="No tokens yet." />
      )}
    </Card>
  );
}

function TokenSettingsSection() {
  const qc = useQueryClient();
  const toast = useToast();
  const query = tokenSettingsQuery(true);
  const state = useQuery(query);
  const save = useMutation<TokenSettings, Error, boolean>({
    mutationFn: (allow_never_expires) =>
      api("/auth/tokens/settings", { method: "PUT", body: JSON.stringify({ allow_never_expires }) }),
    onSuccess: (data) => {
      qc.setQueryData(query.queryKey, data);
      toast.ok(data.allow_never_expires ? "Tokens that never expire are allowed" : "New tokens must expire");
    },
  });

  if (!state.data) return null;
  return (
    <Card>
      <CardHeader title="Token expiry" />
      <div className="space-y-3 px-5 py-4">
        <Switch
          checked={save.isPending ? save.variables : state.data.allow_never_expires}
          disabled={save.isPending}
          onChange={(next) => save.mutate(next)}
          label="Allow tokens that never expire"
          description="Off, every new token needs an expiry of up to 365 days. Tokens that already never expire keep working until you revoke them."
        />
        <div className="empty:hidden">
          <FormError error={save.error} fallback="Could not save the setting" />
        </div>
      </div>
    </Card>
  );
}

// ---------- Users ----------

interface AdminUser {
  id: number;
  email: string;
  role: string;
  totp_enabled: boolean;
  oauth: string;
  disabled: boolean;
}

function UsersSection() {
  const qc = useQueryClient();
  const toast = useToast();
  const confirm = useConfirm();
  const can = useCan();
  const me = useMe();
  const users = useQuery(usersQuery(can("admin")));
  const [email, setEmail] = useState("");
  const [password, setPassword] = useState("");
  const [role, setRole] = useState("member");

  const create = useMutation({
    mutationFn: () => api("/users", { method: "POST", body: JSON.stringify({ email, password, role }) }),
    onSuccess: () => {
      toast.ok(`Added ${email}`);
      setEmail("");
      setPassword("");
      qc.invalidateQueries({ queryKey: ["users"] });
    },
  });
  const resetTOTP = useMutation({
    mutationFn: (id: number) => api(`/users/${id}/totp`, { method: "DELETE" }),
    onSuccess: () => {
      toast.ok("Two-factor reset", "They can sign in with their password and set it up again.");
      qc.invalidateQueries({ queryKey: ["users"] });
    },
    onError: (e) => toast.err("Could not reset two-factor", errorText(e)),
  });
  const remove = useMutation({
    mutationFn: (id: number) => api(`/users/${id}`, { method: "DELETE" }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["users"] }),
    onError: (e) => toast.err("Could not remove the user", errorText(e)),
  });
  // One user's tokens are open at a time; the list loads only once it is opened.
  const [openTokensFor, setOpenTokensFor] = useState<number | null>(null);
  const userTokens = useQuery<APIToken[]>({
    queryKey: userTokensKey(openTokensFor),
    queryFn: () => api(`/users/${openTokensFor}/tokens`),
    enabled: openTokensFor !== null,
    retry: false,
  });
  const revokeUserToken = useMutation({
    mutationFn: ({ userId, id }: { userId: number; id: number }) => deleteUserToken(qc, userId, id),
    onError: (e) => toast.err("Could not revoke the token", errorText(e)),
  });

  if (!can("admin") || users.isError) return null;

  return (
    <Card>
      <CardHeader
        title="Users"
        description="Viewers can look but not change anything. Members deploy and edit projects. Admins also manage users and server settings."
      />
      <form
        className="flex flex-wrap items-end gap-3 px-5 py-4"
        onSubmit={(e) => {
          e.preventDefault();
          create.mutate();
        }}
      >
        <Field label="Email" className="min-w-[200px] flex-1">
          <Input required type="email" value={email} onChange={(e) => setEmail(e.target.value)} />
        </Field>
        <Field label="Password" className="w-48">
          <Input
            type="password"
            minLength={10}
            autoComplete="new-password"
            value={password}
            onChange={(e) => setPassword(e.target.value)}
            placeholder="Empty: OAuth only"
          />
        </Field>
        <Field label="Role" className="w-32">
          <Select value={role} onChange={(e) => setRole(e.target.value)}>
            <option value="viewer">Viewer</option>
            <option value="member">Member</option>
            <option value="admin">Admin</option>
          </Select>
        </Field>
        <Button type="submit" variant="primary" icon="plus" loading={create.isPending}>
          Add user
        </Button>
        <div className="basis-full empty:hidden">
          <FormError error={create.error} fallback="Failed" />
        </div>
      </form>
      {users.data && users.data.length > 0 && (
        <ul className="divide-y divide-hairline border-t border-hairline">
          {users.data.map((u) => (
            <Fragment key={u.id}>
            <ListRow
              removeLabel={`Remove ${u.email}`}
              onRemove={
                u.id === me.data?.id
                  ? undefined
                  : async () => {
                      if (
                        await confirm({
                          title: `Remove ${u.email}?`,
                          body: "They are signed out everywhere and can no longer reach this panel.",
                          confirmLabel: "Remove user",
                        })
                      )
                        remove.mutate(u.id);
                    }
              }
            >
              <span className="grid h-7 w-7 place-items-center rounded-full border border-hairline bg-sunken text-2xs font-bold uppercase text-fg2">
                {u.email.slice(0, 2)}
              </span>
              <span className="font-medium text-fg">{u.email}</span>
              {u.id === me.data?.id && <span className="text-xs text-fg3">(you)</span>}
              <Tag tone={u.role === "admin" ? "accent" : "idle"}>{u.role}</Tag>
              {u.totp_enabled && <Tag tone="ok">2FA</Tag>}
              {u.oauth && <Tag>{u.oauth}</Tag>}
              {u.disabled && <Tag tone="err">Disabled</Tag>}
              {u.totp_enabled && u.id !== me.data?.id && (
                <Button
                  size="sm"
                  variant="ghost"
                  loading={resetTOTP.isPending && resetTOTP.variables === u.id}
                  onClick={async () => {
                    if (
                      await confirm({
                        title: `Reset two-factor for ${u.email}?`,
                        body: "For someone who has lost their authenticator. Their next sign-in needs only their password, until they set it up again.",
                        confirmLabel: "Reset two-factor",
                      })
                    )
                      resetTOTP.mutate(u.id);
                  }}
                >
                  Reset 2FA
                </Button>
              )}
              <Button
                size="sm"
                variant="ghost"
                onClick={() => setOpenTokensFor(openTokensFor === u.id ? null : u.id)}
              >
                {openTokensFor === u.id ? "Hide tokens" : "Tokens"}
              </Button>
            </ListRow>
            {openTokensFor === u.id && (
              <li className="px-5 pb-4">
                <div className="overflow-hidden rounded-lg border border-hairline">
                  {userTokens.isError ? (
                    <p className="px-4 py-3 text-sm text-err">{errorText(userTokens.error)}</p>
                  ) : userTokens.data ? (
                    userTokens.data.length > 0 ? (
                      <ul className="divide-y divide-hairline">
                        {userTokens.data.map((t) => (
                          <TokenRow key={t.id} t={t} onRevoke={(id) => revokeUserToken.mutate({ userId: u.id, id })} />
                        ))}
                      </ul>
                    ) : (
                      <p className="px-4 py-3 text-sm text-fg3">No tokens yet.</p>
                    )
                  ) : (
                    <p className="px-4 py-3 text-sm text-fg3">Loading…</p>
                  )}
                </div>
              </li>
            )}
            </Fragment>
          ))}
        </ul>
      )}
    </Card>
  );
}

// ---------- Docker storage ----------

interface ImageDiskUsage {
  total_count: number;
  active_count: number;
  total_bytes: number;
  reclaimable_bytes: number;
}

interface SystemDisk {
  docker?: { build_cache: { bytes: number; reclaimable_bytes: number } };
}

interface CleanupSettings {
  auto: boolean;
  image_days: number;
  keep_deployments: number;
  build_cache_gb: number;
}

interface CleanupRun {
  trigger: "deploy" | "manual";
  project?: string;
  finished_at: string;
  images: { deleted: number; reclaimed_bytes: number; failed: number; errors?: string[] };
  build_cache: { reclaimed_bytes: number; errors?: string[] };
  error?: string;
  skipped?: string;
}

interface CleanupState {
  settings: CleanupSettings;
  defaults: CleanupSettings;
  last: CleanupRun | null;
}

/** One sentence on what a run removed, or why it removed nothing. */
function describeRun(r: CleanupRun): string {
  if (r.skipped) return `Skipped, because ${r.skipped}. The next successful deployment runs it.`;
  const parts = [`removed ${plural(r.images.deleted, "image")} (${formatBytes(r.images.reclaimed_bytes)})`];
  parts.push(`freed ${formatBytes(r.build_cache.reclaimed_bytes)} of build cache`);
  let text = parts.join(" and ") + ".";
  if (r.images.failed > 0) text += ` ${plural(r.images.failed, "image")} could not be removed.`;
  if (r.error) text += ` Problem: ${r.error}.`;
  return text.charAt(0).toUpperCase() + text.slice(1);
}

function runProblems(r: CleanupRun): string[] {
  return [...(r.images.errors ?? []), ...(r.build_cache.errors ?? [])];
}

function DockerStorageSection() {
  const qc = useQueryClient();
  const toast = useToast();
  const confirm = useConfirm();
  const usage = useQuery<ImageDiskUsage>({ queryKey: ["system", "docker", "images"], queryFn: () => api("/system/docker/images"), retry: false });
  const disk = useQuery<SystemDisk>({ queryKey: ["system", "disk"], queryFn: () => api("/system/disk"), retry: false });
  const state = useQuery(cleanupQuery);
  const [form, setForm] = useState<CleanupSettings | null>(state.data?.settings ?? null);
  useEffect(() => {
    if (state.data) setForm(state.data.settings);
  }, [state.data]);

  const refresh = () => {
    qc.invalidateQueries({ queryKey: ["system", "docker"] });
    qc.invalidateQueries({ queryKey: ["system", "disk"] });
  };
  const save = useMutation<CleanupState, Error, CleanupSettings>({
    mutationFn: (value) => api("/system/docker/cleanup", { method: "PUT", body: JSON.stringify(value) }),
    onSuccess: () => toast.ok("Clean-up settings saved"),
    onSettled: () => qc.invalidateQueries({ queryKey: ["system", "docker", "cleanup"] }),
  });
  const run = useMutation<CleanupRun>({
    mutationFn: () => api("/system/docker/cleanup/run", { method: "POST" }),
    onSuccess: (r) => {
      if (r.error || runProblems(r).length > 0) toast.err("Clean-up finished with problems", describeRun(r));
      else toast.ok("Clean-up finished", describeRun(r));
      refresh();
    },
    onError: (e) => toast.err("Clean-up failed", errorText(e)),
  });

  if (usage.isError || state.isError) return null;
  const u = usage.data;
  const cache = disk.data?.docker?.build_cache;
  const saved = state.data?.settings;
  const dirty = !!form && !!saved && JSON.stringify(form) !== JSON.stringify(saved);
  const last = state.data?.last;
  const number = (key: keyof Omit<CleanupSettings, "auto">) => (e: ChangeEvent<HTMLInputElement>) =>
    setForm((f) => (f ? { ...f, [key]: e.target.value === "" ? 0 : Number(e.target.value) } : f));

  return (
    <Card>
      <CardHeader
        title="Docker storage"
        description="Every build and pull leaves old images and build cache behind. Windlass clears them after each successful deployment."
      />
      <div className="grid grid-cols-2 divide-x divide-hairline border-b border-hairline sm:grid-cols-4">
        {[
          ["Images", u ? `${u.total_count}` : "…", u ? `${u.active_count} in use` : ""],
          ["Image size", u ? formatBytes(u.total_bytes) : "…", ""],
          ["Unused images", u ? formatBytes(u.reclaimable_bytes) : "…", "no container uses them"],
          ["Build cache", cache ? formatBytes(cache.bytes) : "…", "BuildKit included"],
        ].map(([label, value, sub]) => (
          <div key={label} className="px-5 py-4">
            <div className="text-xs text-fg3">{label}</div>
            <div className="mt-1 text-xl font-semibold tabular-nums tracking-[-0.02em] text-fg">{value}</div>
            {/* Always one line, so the tile keeps its height while Docker answers. */}
            <div className="text-xs text-fg3">{sub || "\u00a0"}</div>
          </div>
        ))}
      </div>
      {form && (
        <form
          id="docker-cleanup"
          className="space-y-4 px-5 py-4"
          onSubmit={(e) => {
            e.preventDefault();
            save.mutate(form);
          }}
        >
          <Switch
            checked={form.auto}
            onChange={(auto) => setForm({ ...form, auto })}
            label="Clean up after each successful deployment"
            description="A failed deployment cleans nothing. While another deployment is running it waits for the next successful one."
          />
          <div className="flex flex-wrap gap-4">
            <Field label="Keep unused images for" hint="days" className="w-44">
              <Input type="number" min={1} max={3650} required value={form.image_days} onChange={number("image_days")} />
            </Field>
            <Field label="Keep images of the last" hint="successful deployments per project" className="w-56">
              <Input type="number" min={1} max={100} required value={form.keep_deployments} onChange={number("keep_deployments")} />
            </Field>
            <Field label="Build cache limit" hint="GB; 0 clears all unused cache" className="w-48">
              <Input type="number" min={0} max={10000} required value={form.build_cache_gb} onChange={number("build_cache_gb")} />
            </Field>
          </div>
          {last && (
            <div className="text-xs text-fg3">
              <span className="text-fg2">
                Last run {formatDateTime(last.finished_at)}
                {last.trigger === "deploy" && last.project ? `, after deploying ${last.project}` : ", started by hand"}:
              </span>{" "}
              {describeRun(last)}
              {runProblems(last).length > 0 && (
                <ul className="mt-1 list-disc pl-4 font-mono">
                  {runProblems(last).map((p) => (
                    <li key={p}>{p}</li>
                  ))}
                </ul>
              )}
            </div>
          )}
          <div className="empty:hidden">
            <FormError error={save.error} fallback="Could not save the clean-up settings" />
          </div>
        </form>
      )}
      <CardFooter note="The images behind each project's recent deployments are always kept, so rollback and promotion still work.">
        <Button
          size="sm"
          loading={run.isPending}
          disabled={dirty}
          title={dirty ? "Save the settings first" : undefined}
          onClick={async () => {
            if (!saved) return;
            if (
              await confirm({
                title: "Clean up Docker storage now?",
                body: `Unused images older than ${plural(saved.image_days, "day")} are removed, except those behind each project's last ${plural(saved.keep_deployments, "successful deployment")}. Build cache is trimmed to ${saved.build_cache_gb} GB.`,
                confirmLabel: "Clean up",
              })
            )
              run.mutate();
          }}
        >
          Clean up now
        </Button>
        <Button type="submit" form="docker-cleanup" size="sm" variant="primary" loading={save.isPending} disabled={!dirty}>
          Save
        </Button>
      </CardFooter>
    </Card>
  );
}

// ---------- Disk warning ----------

interface AttentionSettings {
  settings: { disk_percent: number };
  defaults: { disk_percent: number };
  min: number;
  max: number;
}

// WholeNumberField is a required whole number within min and max.
function WholeNumberField(props: {
  label: string;
  hint: string;
  className: string;
  min: number;
  max: number;
  value: string;
  onChange: (value: string) => void;
}) {
  return (
    <Field label={props.label} hint={props.hint} className={props.className}>
      <Input
        type="number"
        min={props.min}
        max={props.max}
        step={1}
        required
        value={props.value}
        onChange={(e) => props.onChange(e.target.value)}
      />
    </Field>
  );
}

function DiskWarningSection() {
  const qc = useQueryClient();
  const toast = useToast();
  const state = useQuery(attentionSettingsQuery);
  const [value, setValue] = useState(state.data ? String(state.data.settings.disk_percent) : "");
  useEffect(() => {
    if (state.data) setValue(String(state.data.settings.disk_percent));
  }, [state.data]);
  const save = useMutation<AttentionSettings, Error, number>({
    mutationFn: (disk_percent) =>
      api("/system/attention/settings", { method: "PUT", body: JSON.stringify({ disk_percent }) }),
    onSuccess: () => toast.ok("Disk warning saved"),
    // The prefix also refreshes the Needs you list, which the server rebuilt.
    onSettled: () => qc.invalidateQueries({ queryKey: ["system", "attention"] }),
  });

  // Cached data stays on screen if a background refetch fails.
  if (!state.data) return null;
  const { min, max, defaults, settings } = state.data;
  const dirty = value === "" || Number(value) !== settings.disk_percent;

  return (
    <Card>
      <CardHeader
        title="Disk warning"
        description="Needs you shows a row when the projects volume is fuller than this."
      />
      <form
        id="disk-warning"
        className="space-y-4 px-5 py-4"
        onSubmit={(e) => {
          e.preventDefault();
          save.mutate(Number(value));
        }}
      >
        <WholeNumberField
          label="Warn when the disk is"
          hint={`% full, from ${min} to ${max}`}
          className="w-48"
          min={min}
          max={max}
          value={value}
          onChange={setValue}
        />
        <div className="empty:hidden">
          <FormError error={save.error} fallback="Could not save the disk warning" />
        </div>
      </form>
      <CardFooter note={`The default is ${defaults.disk_percent}%.`}>
        <Button type="submit" form="disk-warning" size="sm" variant="primary" loading={save.isPending} disabled={!dirty}>
          Save
        </Button>
      </CardFooter>
    </Card>
  );
}

interface BackupSettings {
  verify_memory_mb: number;
}

interface BackupSettingsState {
  settings: BackupSettings;
  defaults: BackupSettings;
  min: BackupSettings;
  max: BackupSettings;
}

function VerifyMemorySection() {
  const qc = useQueryClient();
  const toast = useToast();
  const key = ["system", "backups", "settings"];
  const state = useQuery<BackupSettingsState>({ queryKey: key, queryFn: () => api("/system/backups/settings") });
  const [value, setValue] = useState(state.data ? String(state.data.settings.verify_memory_mb) : "");
  useEffect(() => {
    if (state.data) setValue(String(state.data.settings.verify_memory_mb));
  }, [state.data]);
  const save = useMutation<void, Error, number>({
    mutationFn: (verify_memory_mb) =>
      api("/system/backups/settings", { method: "PUT", body: JSON.stringify({ verify_memory_mb }) }),
    onSuccess: () => toast.ok("Restore check memory saved"),
    onSettled: () => qc.invalidateQueries({ queryKey: key }),
  });

  if (!state.data) return null;
  const { min, max, defaults, settings } = state.data;
  const dirty = value === "" || Number(value) !== settings.verify_memory_mb;

  return (
    <Card>
      <CardHeader
        title="Restore check"
        description="A backup that checks its database dump loads it into a throwaway copy of the database, with no network, and counts the tables and rows. This is the most memory that copy may use. The check is skipped when the server has less than this plus 256 MiB free."
      />
      <form
        id="verify-memory"
        className="space-y-4 px-5 py-4"
        onSubmit={(e) => {
          e.preventDefault();
          save.mutate(Number(value));
        }}
      >
        <WholeNumberField
          label="Memory for the throwaway database"
          hint={`MiB, from ${min.verify_memory_mb} to ${max.verify_memory_mb}`}
          className="w-72"
          min={min.verify_memory_mb}
          max={max.verify_memory_mb}
          value={value}
          onChange={setValue}
        />
        <div className="empty:hidden">
          <FormError error={save.error} fallback="Could not save the memory limit" />
        </div>
      </form>
      <CardFooter note={`The default is ${defaults.verify_memory_mb} MiB.`}>
        <Button type="submit" form="verify-memory" size="sm" variant="primary" loading={save.isPending} disabled={!dirty}>
          Save
        </Button>
      </CardFooter>
    </Card>
  );
}

interface DeploySettings {
  tag_suggestions: boolean;
}

function TagSuggestionSection() {
  const qc = useQueryClient();
  const toast = useToast();
  const state = useQuery(deploySettingsQuery);
  const save = useMutation<DeploySettings, Error, boolean>({
    mutationFn: (tag_suggestions) =>
      api("/system/deploy/settings", { method: "PUT", body: JSON.stringify({ tag_suggestions }) }),
    onSuccess: (data) => {
      qc.setQueryData(["system", "deploy", "settings"], data);
      toast.ok(data.tag_suggestions ? "Tag suggestions on" : "Tag suggestions off");
    },
  });

  if (!state.data) return null;
  return (
    <Card>
      <CardHeader title="Missing image tags" />
      <div className="space-y-3 px-5 py-4">
        <Switch
          checked={save.isPending ? save.variables : state.data.tag_suggestions}
          disabled={save.isPending}
          onChange={(next) => save.mutate(next)}
          label="Suggest the nearest tag"
          description="When a deploy fails because a Docker Hub image tag does not exist, Windlass asks Docker Hub for the image's tags and shows the closest ones. Only the image name is sent. Other registries are not asked."
        />
        <div className="empty:hidden">
          <FormError error={save.error} fallback="Could not save the setting" />
        </div>
      </div>
    </Card>
  );
}

// ---------- Updates ----------

export function UpdateSection() {
  const can = useCan();
  const check = useUpdateCheck(can("admin"));
  const apply = useMutation({ mutationFn: () => api("/system/update", { method: "POST" }) });

  // Arriving from the sidebar update alert (#updates) briefly highlights
  // this card so it's obvious where the click landed.
  const location = useLocation();
  const [flash, setFlash] = useState(false);
  useEffect(() => {
    if (location.hash === "#updates") {
      setFlash(true);
      const t = setTimeout(() => setFlash(false), 2000);
      return () => clearTimeout(t);
    }
  }, [location.hash]);

  if (!can("admin")) return null;

  // A container or WINDLASS_NO_SELF_UPDATE install still learns about new
  // versions, but gets no button the server would refuse.
  const info = check.data;
  let title = info ? `Running ${info.current_version}` : "Checking for updates";
  let desc = info ? "You're up to date." : "Asking GitHub for the latest release.";
  if (info?.update_available) {
    // A failed recheck does not take back an update already found.
    desc = `Version ${info.version} is available.`;
    if (!info.apply_supported) {
      desc += " This install doesn't update itself, so pull the new image or replace the binary the way it was installed.";
    }
  } else if (check.isError) {
    title = "Could not check for updates";
    desc = errorText(check.error, "The panel gave no reason.");
  }

  return (
    <div id="updates" className={cn("rounded-card transition-shadow duration-500", flash && "ring-2 ring-[var(--color-accent-fill)] ring-offset-2 ring-offset-panel")}>
      <Card>
        <CardHeader title="Software updates" description="Updating restarts the panel only. Deployed apps keep running." />
        <Row title={title} desc={desc}>
          {info?.update_available ? (
            <>
              <StatusPill tone="warn">Update available</StatusPill>
              {info.apply_supported && (
                <Button size="sm" variant="primary" icon="download" onClick={() => apply.mutate()} loading={apply.isPending}>
                  Update now
                </Button>
              )}
            </>
          ) : check.isError ? (
            <Button size="sm" onClick={() => void check.refetch()} loading={check.isFetching}>
              Check again
            </Button>
          ) : (
            info && <StatusPill tone="ok">Up to date</StatusPill>
          )}
        </Row>
        {(apply.isSuccess || apply.isError) && (
          <div className="px-5 pb-4">
            {apply.isSuccess && (
              <Callout tone="ok">Updating. The panel restarts in a few seconds. Deployed apps are unaffected.</Callout>
            )}
            {apply.isError && <Callout tone="err">{errorText(apply.error, "Update failed")}</Callout>}
          </div>
        )}
      </Card>
    </div>
  );
}

interface KeyChallenge {
  recipient: string;
  challenge: string;
}

/**
 * Encrypts new backups to one or two age public keys. A key is only used
 * once its owner has opened a code encrypted to it, so a typo cannot leave
 * every backup locked to a key nobody holds.
 */
function EncryptionSection() {
  const qc = useQueryClient();
  const toast = useToast();
  const confirm = useConfirm();
  const key = ["system", "backups", "encryption"];
  const state = useQuery<{ recipients: string[] }>({ queryKey: key, queryFn: () => api("/system/backups/encryption") });
  const [keys, setKeys] = useState("");
  const [challenges, setChallenges] = useState<KeyChallenge[] | null>(null);
  const [codes, setCodes] = useState<string[]>([]);

  const start = useMutation<{ challenges: KeyChallenge[] }, Error, string[]>({
    mutationFn: (recipients) =>
      api("/system/backups/encryption/check", { method: "POST", body: JSON.stringify({ recipients }) }),
    onSuccess: (res) => {
      setChallenges(res.challenges);
      setCodes(res.challenges.map(() => ""));
    },
  });
  const finish = useMutation<{ recipients: string[] }, Error, string[]>({
    mutationFn: (codes) => api("/system/backups/encryption", { method: "PUT", body: JSON.stringify({ codes }) }),
    onSuccess: () => {
      toast.ok("New backups will be encrypted");
      setKeys("");
      setChallenges(null);
      setCodes([]);
    },
    onSettled: () => qc.invalidateQueries({ queryKey: key }),
  });
  const disable = useMutation<void, Error, void>({
    mutationFn: () => api("/system/backups/encryption", { method: "DELETE" }),
    onSuccess: () => toast.ok("New backups will be plain"),
    onSettled: () => qc.invalidateQueries({ queryKey: key }),
  });

  if (!state.data) return null;
  const current = state.data.recipients;
  const on = current.length > 0;
  const pasted = keys
    .split("\n")
    .map((k) => k.trim())
    .filter(Boolean);

  return (
    <Card>
      <CardHeader
        title="Encryption"
        description="Encrypts each new backup with age before it is stored, here or in S3, so the archive cannot be read without your secret key. Windlass keeps only the public key; you need the secret key to restore. Lose it, and the backups made with it are lost too. Add a recovery key kept somewhere else as a second key."
      />
      <div className="space-y-4 px-5 py-4">
        {on ? (
          <div className="space-y-2">
            <p className="text-sm text-fg2">New backups are encrypted to:</p>
            {current.map((k) => (
              <CopyField key={k} value={k} className="max-w-xl" />
            ))}
          </div>
        ) : (
          <p className="text-sm text-fg2">Off. New backups are stored plain.</p>
        )}

        {challenges === null ? (
          <form
            id="encryption-keys"
            className="space-y-2"
            onSubmit={(e) => {
              e.preventDefault();
              start.mutate(pasted);
            }}
          >
            <Field
              label={on ? "Change the keys" : "Public keys"}
              hint="One age public key per line (age1...), from age-keygen. Two at most: yours and a recovery key."
            >
              <Textarea
                rows={2}
                spellCheck={false}
                autoComplete="off"
                className="max-w-xl font-mono text-xs"
                value={keys}
                onChange={(e) => setKeys(e.target.value)}
                placeholder="age1..."
              />
            </Field>
            <div className="empty:hidden">
              <FormError error={start.error} fallback="Could not check the keys" />
            </div>
          </form>
        ) : (
          <form
            id="encryption-codes"
            className="space-y-4"
            onSubmit={(e) => {
              e.preventDefault();
              finish.mutate(codes);
            }}
          >
            <p className="text-sm text-fg2">
              Prove you hold each secret key. Save each challenge as <code>challenge.age</code>, run{" "}
              <code>age -d -i key.txt challenge.age</code> where your secret key is, and paste the code it prints. This
              runs out after 30 minutes.
            </p>
            {challenges.map((c, i) => (
              <div key={c.recipient} className="space-y-2">
                <div className="flex items-center gap-2">
                  <span className="font-mono text-xs text-fg2">{shortKey(c.recipient)}</span>
                  <CopyButton value={c.challenge} label="Copy challenge" />
                </div>
                <pre className="max-w-xl overflow-x-auto rounded-control border border-hairline bg-sunken p-3 font-mono text-[11px] leading-snug text-fg2">
                  {c.challenge}
                </pre>
                <Field label={`Code for key ${i + 1}`}>
                  <Input
                    className="w-72 font-mono"
                    autoComplete="off"
                    spellCheck={false}
                    placeholder="xxxx-xxxx-xxxx-xxxx"
                    value={codes[i] ?? ""}
                    onChange={(e) => setCodes(codes.map((v, j) => (j === i ? e.target.value : v)))}
                  />
                </Field>
              </div>
            ))}
            <div className="empty:hidden">
              <FormError error={finish.error} fallback="Could not check the codes" />
            </div>
          </form>
        )}
        <div className="empty:hidden">
          <FormError error={disable.error} fallback="Could not turn encryption off" />
        </div>
      </div>
      <CardFooter note="Backups already made keep the keys they were made with.">
        {challenges === null ? (
          <>
            {on && (
              <Button
                size="sm"
                variant="secondary"
                loading={disable.isPending}
                onClick={async () => {
                  if (
                    await confirm({
                      title: "Turn off backup encryption?",
                      body: "New backups will be stored plain, readable by anyone who reaches the backup folder or the bucket. Backups already made stay encrypted.",
                      confirmLabel: "Turn off",
                      tone: "danger",
                    })
                  )
                    disable.mutate();
                }}
              >
                Turn off
              </Button>
            )}
            <Button
              type="submit"
              form="encryption-keys"
              size="sm"
              variant="primary"
              loading={start.isPending}
              disabled={pasted.length === 0}
            >
              Check keys
            </Button>
          </>
        ) : (
          <>
            <Button
              size="sm"
              variant="secondary"
              onClick={() => {
                setChallenges(null);
                setCodes([]);
                finish.reset();
              }}
            >
              Cancel
            </Button>
            <Button
              type="submit"
              form="encryption-codes"
              size="sm"
              variant="primary"
              loading={finish.isPending}
              disabled={codes.some((c) => c.trim() === "")}
            >
              {on ? "Use these keys" : "Turn on"}
            </Button>
          </>
        )}
      </CardFooter>
    </Card>
  );
}
