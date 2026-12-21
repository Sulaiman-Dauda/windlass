import { describe, expect, it } from "vitest";
import { finishedStamp, shouldRecheck } from "./recheck";

describe("shouldRecheck", () => {
  it("leaves the stamp seen on first load to the query's own load", () => {
    expect(shouldRecheck(undefined, "7")).toBe(false);
    expect(shouldRecheck(undefined, "")).toBe(false);
  });
  it("reads again when a later deployment finishes", () => {
    expect(shouldRecheck("7", "8")).toBe(true);
  });
  it("reads again when the project's first deployment finishes", () => {
    expect(shouldRecheck("", "1")).toBe(true);
  });
  it("does nothing while the stamp stands", () => {
    expect(shouldRecheck("7", "7")).toBe(false);
    expect(shouldRecheck("", "")).toBe(false);
  });
});

describe("finishedStamp", () => {
  it("names the newest finished deployment", () => {
    expect(finishedStamp([{ id: 9, status: "succeeded" }, { id: 8, status: "failed" }])).toBe("9");
    expect(finishedStamp([{ id: 9, status: "cancelled" }])).toBe("9");
  });
  it("does not move while a deploy is queued or running", () => {
    const before = finishedStamp([{ id: 8, status: "succeeded" }]);
    expect(finishedStamp([{ id: 9, status: "queued" }, { id: 8, status: "succeeded" }])).toBe(before);
    expect(finishedStamp([{ id: 9, status: "running" }, { id: 8, status: "succeeded" }])).toBe(before);
    expect(finishedStamp([{ id: 9, status: "succeeded" }, { id: 8, status: "succeeded" }])).not.toBe(before);
  });
  it("is empty with nothing finished", () => {
    expect(finishedStamp(undefined)).toBe("");
    expect(finishedStamp([{ id: 1, status: "running" }])).toBe("");
  });
});
