import { describe, expect, it } from "vitest";
import { renderToString } from "react-dom/server";
import { MemoryRouter } from "react-router";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import BackupsTab from "./BackupsTab";

const done = {
  id: 1, kind: "manual", destination: "local", size: 1024, status: "done",
  db_dump: "included", created_at: "2026-12-21T10:00:00Z",
};

function row(backup: object): string {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  qc.setQueryData(["projects", "shop", "backups"], [backup]);
  return renderToString(
    <QueryClientProvider client={qc}>
      <MemoryRouter>
        <BackupsTab project="shop" />
      </MemoryRouter>
    </QueryClientProvider>,
  ).replaceAll("<!-- -->", "");
}

describe("Backups tab, databases a dump leaves out", () => {
  it("names them and does not call the backup complete", () => {
    const html = row({ ...done, databases_left_out: ["analytics", "odd name"] });
    expect(html).toContain("Databases not backed up");
    expect(html).toContain("analytics, odd name");
    expect(html).toContain("Some databases left out");
    expect(html).not.toContain("Complete");
  });

  it("says nothing when the dump holds them all", () => {
    const html = row(done);
    expect(html).toContain("Complete");
    expect(html).not.toContain("left out");
    expect(html).not.toContain("not backed up");
  });
});
