import { useQuery } from "@tanstack/react-query";
import { api } from "./client";

export interface PolicyFinding {
  /** Empty for a finding about a file rather than a service. */
  service?: string;
  rule: string;
  /** A suggestion is a hint, never shown in warning colour. */
  level: "warning" | "suggestion";
  message: string;
  /** The .windlass.json policy.allow entry that silences this finding. */
  key: string;
}

export interface ProjectPolicy {
  project: string;
  findings: PolicyFinding[];
  silenced: PolicyFinding[];
  /** What the check could not read, such as a compose file over 1 MiB. */
  notes: string[];
  blocking: boolean;
}

/**
 * The compose policy check, from /projects/{name}/policy. It changes only
 * when the files do, so it does not poll; PolicyCard reads it again when a
 * deploy finishes.
 */
export function useProjectPolicy(name: string) {
  return useQuery<ProjectPolicy>({
    queryKey: ["projects", name, "policy"],
    queryFn: async () => normalisePolicy(await api<Partial<ProjectPolicy>>(`/projects/${name}/policy`)),
    staleTime: 60_000,
    retry: false,
  });
}

/**
 * Fills in the lists an answer leaves out, so a card on one project cannot
 * take the whole page down over a body it did not expect (an older panel,
 * a proxy, a test server's catch-all).
 */
export function normalisePolicy(p: Partial<ProjectPolicy>): ProjectPolicy {
  return {
    project: p.project ?? "",
    findings: p.findings ?? [],
    silenced: p.silenced ?? [],
    notes: p.notes ?? [],
    blocking: p.blocking ?? false,
  };
}

/** Warnings first, then suggestions, each in the order the check gave. */
export function orderFindings(findings: PolicyFinding[]): PolicyFinding[] {
  return [...findings.filter((f) => f.level !== "suggestion"), ...findings.filter((f) => f.level === "suggestion")];
}

/** The card's one-line summary. */
export function policySummary(p: ProjectPolicy): string {
  const warnings = p.findings.filter((f) => f.level !== "suggestion").length;
  const suggestions = p.findings.length - warnings;
  const parts: string[] = [];
  if (warnings) parts.push(`${warnings} ${warnings === 1 ? "warning" : "warnings"}`);
  if (suggestions) parts.push(`${suggestions} ${suggestions === 1 ? "suggestion" : "suggestions"}`);
  const incomplete = p.notes.length > 0;
  if (!parts.length) {
    return incomplete
      ? "The check could not finish, so it cannot say the compose files are clean."
      : "Nothing in the compose files gives a container more than it needs.";
  }
  const unfinished = incomplete ? ", and the check could not finish" : "";
  return `${parts.join(" and ")}${unfinished}. Deploys go ahead regardless.`;
}
