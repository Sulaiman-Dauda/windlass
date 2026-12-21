import { describe, expect, it } from "vitest";
import { expiryBody, expiryText } from "./tokens";

describe("expiryBody", () => {
  it("asks for a token that never expires by name, never as a number of days", () => {
    expect(expiryBody("never")).toEqual({ never_expires: true });
    expect(expiryBody(30)).toEqual({ expires_in_days: 30 });
  });
});

describe("expiryText", () => {
  it("does not turn a missing expiry into a date", () => {
    expect(expiryText({ expires_at: null })).toBe("Never expires");
    expect(expiryText({ expires_at: "2027-03-21T12:00:00Z" })).toMatch(/^Expires .*2027/);
  });
});
