import { test, expect } from "@playwright/test";
import { panelData } from "./staging-fixture";

// The API token form in a real browser, with the API mocked: "Never expires"
// warns before the token is made, and goes when an admin turns it off (#227).

test("a token that never expires warns first, and the choice follows the setting", async ({ page }) => {
  let allowed = true;
  const sent: unknown[] = [];
  const token = { id: 1, name: "ci", prefix: "wl_pat_0123", scope: "write", can_read_secrets: false, expires_at: null,
    expired: false, last_used_at: null, last_used_ip: null, created_at: "2026-12-21T00:00:00Z", revoked_at: null };
  const tokens: (typeof token)[] = [];
  await page.route("**/api/v1/**", (route) => {
    const req = route.request();
    const path = new URL(req.url()).pathname.replace("/api/v1", "");
    if (path === "/auth/tokens/settings") {
      if (req.method() === "PUT") allowed = req.postDataJSON().allow_never_expires;
      return route.fulfill({ json: { allow_never_expires: allowed } });
    }
    if (path === "/auth/tokens" && req.method() === "POST") {
      sent.push(req.postDataJSON());
      tokens.push(token);
      return route.fulfill({ status: 201, json: { ...token, token: "wl_pat_example" } });
    }
    return route.fulfill({ json: path === "/auth/tokens" ? tokens : panelData(path, "admin") ?? {} });
  });

  await page.goto("/settings/tokens");
  const expiry = page.getByLabel("Expires after");
  const warning = page.getByRole("status").getByText("This token works until someone revokes it");
  await expect(expiry).toHaveValue("90");
  await expect(warning).toHaveCount(0);

  await page.getByLabel("Name").fill("ci");
  await expiry.selectOption("never");
  await expect(warning).toBeVisible();
  await page.getByRole("button", { name: "Create token" }).click();
  await expect(page.getByRole("listitem").getByText("Never expires")).toBeVisible();
  await expect(expiry).toHaveValue("90");
  expect(sent).toEqual([{ name: "ci", scope: "write", never_expires: true, can_read_secrets: false }]);

  // Turned off with "never" picked: the choice and the warning both go.
  await expiry.selectOption("never");
  await page.getByRole("switch", { name: "Allow tokens that never expire" }).click();
  await expect(expiry.locator("option", { hasText: "Never expires" })).toHaveCount(0);
  await expect(expiry).toHaveValue("90");
  await expect(warning).toHaveCount(0);
});
