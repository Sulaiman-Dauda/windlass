import { useEffect } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { TERMINAL_STATUSES, useDeployments, type Deployment } from "./deployments";

/**
 * Whether the newest finished deployment's stamp moved since the last one
 * seen. `seen` is undefined until the deployment list first loads, and the
 * stamp at that point is not a change: the query already loads on mount,
 * and reading it again then would run the check twice on every page load.
 * Once loaded, "" (nothing finished yet) to a stamp is a change, so a
 * project's first deploy is rechecked too.
 */
export function shouldRecheck(seen: string | undefined, stamp: string): boolean {
  return seen !== undefined && stamp !== "" && stamp !== seen;
}

/**
 * The stamp of the newest deployment that has finished (succeeded, failed
 * or cancelled), newest first as the API lists them. A deploy that is only
 * queued or running leaves it alone, so the check does not rerun Compose
 * on every step.
 */
export function finishedStamp(list: Pick<Deployment, "id" | "status">[] | undefined): string {
  const done = list?.find((d) => TERMINAL_STATUSES.includes(d.status));
  return done ? String(done.id) : "";
}

/**
 * Reads the project query named by `what` again whenever a deployment
 * finishes after the stamp was first seen, since a finished deploy is when
 * the project's files and containers change.
 */
export function useRecheckOnDeploy(project: string, what: string) {
  const qc = useQueryClient();
  const list = useDeployments(project).data;
  const loaded = list !== undefined;
  const stamp = finishedStamp(list);
  useEffect(() => {
    if (!loaded) return;
    const key = `${project}/${what}`;
    if (shouldRecheck(seenStamps.get(key), stamp)) {
      void qc.invalidateQueries({ queryKey: ["projects", project, what] });
    }
    seenStamps.set(key, stamp);
  }, [qc, project, what, stamp, loaded]);
}

// The last stamp each card saw, kept past unmounting: a deploy that
// finishes while the reader is on another tab still counts as a change when
// they come back, as the cached answer may predate it.
const seenStamps = new Map<string, string>();
