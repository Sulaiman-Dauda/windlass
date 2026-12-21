import { describe, expect, it } from "vitest";
import { renderToString } from "react-dom/server";
import { MemoryRouter } from "react-router";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { UpdateSection } from "./Settings";

const refusal = "WINDLASS_UPDATE_REPO is set to me/fork, so WINDLASS_UPDATE_REPO_ID must be set too";

function render(qc: QueryClient, role = "admin"): string {
  qc.setQueryData(["auth", "status"], { needs_setup: false, authenticated: true, user: { id: 1, email: "a@example.com", role } });
  return renderToString(
    <QueryClientProvider client={qc}>
      <MemoryRouter>
        <UpdateSection />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

async function failed(known?: object): Promise<QueryClient> {
  // retryOnMount off, or a render starts the failed check again.
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, retryOnMount: false } } });
  if (known) qc.setQueryData(["system", "update"], known, { updatedAt: 1 });
  await qc.prefetchQuery({ queryKey: ["system", "update"], queryFn: () => Promise.reject(new Error(refusal)) });
  return qc;
}

describe("Software updates card", () => {
  it("says why a check was refused and offers another", async () => {
    const html = render(await failed());
    expect(html).toContain("Could not check for updates");
    expect(html).toContain(refusal);
    expect(html).toContain("Check again");
    expect(html).not.toMatch(/up to date/i);
  });

  it("keeps an update already found when a later check fails", async () => {
    const html = render(await failed({ version: "v0.67", current_version: "v0.66", update_available: true, apply_supported: true }));
    expect(html).toContain("Version v0.67 is available.");
    expect(html).toContain("Update now");
  });

  it("stops claiming to be up to date when a later check fails", async () => {
    const html = render(await failed({ version: "v0.66", current_version: "v0.66", update_available: false, apply_supported: true }));
    expect(html).toContain(refusal);
    expect(html).not.toMatch(/up to date/i);
  });

  it("does not claim to be up to date before the check answers", () => {
    const html = render(new QueryClient());
    expect(html).toContain("Checking for updates");
    expect(html).not.toMatch(/up to date/i);
  });

  it("stays hidden from anyone but an admin", async () => {
    expect(render(await failed(), "member")).toBe("");
  });
});
