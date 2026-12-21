import { describe, expect, it } from "vitest";
import { normalisePolicy, orderFindings, policySummary, type PolicyFinding, type ProjectPolicy } from "./policy";

const f = (key: string, level: PolicyFinding["level"]): PolicyFinding => ({ key, rule: key, level, message: "" });
const report = (findings: PolicyFinding[]): ProjectPolicy => ({ project: "app", findings, silenced: [], notes: [], blocking: false });

describe("policySummary", () => {
  it("counts warnings and suggestions apart", () => {
    expect(policySummary(report([f("a", "warning"), f("b", "suggestion"), f("c", "warning")]))).toBe(
      "2 warnings and 1 suggestion. Deploys go ahead regardless.",
    );
  });

  it("says so when there is nothing", () => {
    expect(policySummary(report([]))).toMatch(/^Nothing/);
  });

  it("does not call an incomplete check clean", () => {
    const notes = ["big.yaml is over 1 MiB, so it was not checked for keys."];
    expect(policySummary({ ...report([]), notes })).toBe(
      "The check could not finish, so it cannot say the compose files are clean.",
    );
    expect(policySummary({ ...report([f("a", "warning")]), notes })).toBe(
      "1 warning, and the check could not finish. Deploys go ahead regardless.",
    );
  });
});

describe("orderFindings", () => {
  it("puts warnings before suggestions", () => {
    expect(orderFindings([f("egress", "suggestion"), f("privileged", "warning")]).map((x) => x.key)).toEqual([
      "privileged",
      "egress",
    ]);
  });
});

describe("normalisePolicy", () => {
  it("gives an empty answer the lists the card reads", () => {
    const p = normalisePolicy({});
    expect([p.findings, p.silenced, p.notes, p.blocking]).toEqual([[], [], [], false]);
    expect(policySummary(p)).toMatch(/^Nothing/);
  });
});
