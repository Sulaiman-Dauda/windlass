import { describe, expect, it, vi, beforeEach } from "vitest";
import type { ReactNode } from "react";
import { renderToString } from "react-dom/server";
import { MemoryRouter } from "react-router";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import Dashboard from "./Dashboard";
import OverviewTab from "../components/OverviewTab";

// The brief wait runs on a timer, which a server render never fires; the
// tests set whether it is still running or already over.
const wait = vi.hoisted(() => ({ over: true }));
vi.mock("../ui/useBriefWait", () => ({
  useBriefWait: (pending: boolean) => pending && !wait.over,
}));

// A cache with the fast reads answered and nothing else: every other query
// is still pending, as on a first load. Nothing fetches in a server render.
function client(seed: (qc: QueryClient) => void): QueryClient {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  qc.setQueryData(["auth", "status"], { needs_setup: false, authenticated: true, user: { id: 1, email: "a@example.com", role: "admin" } });
  seed(qc);
  return qc;
}

function render(qc: QueryClient, node: ReactNode): string {
  return renderToString(
    <QueryClientProvider client={qc}>
      <MemoryRouter>{node}</MemoryRouter>
    </QueryClientProvider>,
  );
}

const project = { id: 1, name: "website", source: "manual" as const, auto_deploy: false, created_at: "2026-12-21T10:00:00Z" };
const service = { service: "app", name: "website-app-1", state: "running", health: "", exit_code: 0, image: "nginx:alpine" };

describe("Dashboard with Needs you still on its way", () => {
  beforeEach(() => {
    wait.over = true;
  });

  it("draws the body from the project list once the brief wait is over", () => {
    const html = render(client((qc) => qc.setQueryData(["projects"], [project])), <Dashboard />);
    expect(html).toContain("All projects");
    expect(html).toContain("website");
    // Needs you keeps a space of its own above the body.
    expect(html).toContain('<div class="flex items-center px-[18px] py-3.5 text-md">');
  });

  it("holds the body during the brief wait, so a fast answer draws in one go", () => {
    wait.over = false;
    const html = render(client((qc) => qc.setQueryData(["projects"], [project])), <Dashboard />);
    expect(html).toContain("<h1");
    expect(html).not.toContain("All projects");
  });

  it("keeps no space once Needs you answers with nothing", () => {
    const html = render(
      client((qc) => {
        qc.setQueryData(["projects"], [project]);
        qc.setQueryData(["system", "attention"], { checked_at: "2026-12-21T10:00:00Z", items: [] });
      }),
      <Dashboard />,
    );
    expect(html).toContain("All projects");
    expect(html).not.toContain("py-3.5 text-md");
  });
});

describe("Dashboard version row", () => {
  beforeEach(() => {
    wait.over = true;
  });

  const current = { version: "v0.66", current_version: "v0.66", update_available: false, apply_supported: true };
  const found = { ...current, version: "v0.67", update_available: true };

  async function row(known: object, fail: boolean): Promise<string> {
    const qc = client((qc) => {
      qc.setQueryData(["projects"], [project]);
      qc.setQueryData(["system", "update"], known, { updatedAt: fail ? 1 : Date.now() });
    });
    // retryOnMount off, or a render starts the failed check again.
    qc.setDefaultOptions({ queries: { retry: false, retryOnMount: false } });
    if (fail) await qc.prefetchQuery({ queryKey: ["system", "update"], queryFn: () => Promise.reject(new Error("no answer")) });
    return render(qc, <Dashboard />).replaceAll("<!-- -->", "");
  }

  it("says latest only when the last check answered", async () => {
    expect(await row(current, false)).toContain("v0.66, latest");
    const failed = await row(current, true);
    expect(failed).toContain("v0.66, update check failed");
    expect(failed).not.toContain(", latest");
  });

  it("keeps an update already found when a later check fails", async () => {
    expect(await row(found, true)).toContain("v0.66, v0.67 available");
  });
});

describe("Overview tab with drift still on its way", () => {
  beforeEach(() => {
    wait.over = true;
  });

  const seeded = () => client((qc) => qc.setQueryData(["projects", "website", "services", "stats"], { services: [service] }));

  it("draws the services table once the brief wait is over", () => {
    const html = render(seeded(), <OverviewTab project="website" />);
    expect(html).toContain("website-app-1");
    expect(html).toContain("Live from docker compose ps");
  });

  it("draws nothing for drift while it is still on its way", () => {
    // Pending past the wait must look exactly like "no drift", so the usual
    // late answer moves nothing.
    const pending = render(seeded(), <OverviewTab project="website" />);
    const qc = seeded();
    qc.setQueryData(["projects", "website", "drift"], { drifted: false, services: [] });
    expect(pending).toBe(render(qc, <OverviewTab project="website" />));
  });

  it("holds the tab during the brief wait", () => {
    wait.over = false;
    const html = render(seeded(), <OverviewTab project="website" />);
    expect(html).not.toContain("website-app-1");
  });
});
