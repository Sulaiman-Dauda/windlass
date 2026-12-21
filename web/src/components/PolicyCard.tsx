import { useRecheckOnDeploy } from "../api/recheck";
import { orderFindings, policySummary, useProjectPolicy } from "../api/policy";
import { Card } from "../ui/Card";
import { Icon } from "../ui/Icon";
import { Skeleton } from "../ui/Skeleton";

// The empty card's height (header plus two lines of text), held while the
// check runs so the cards above and the page below do not move.
const RESERVED = "min-h-[118px]";

/**
 * The compose policy check on the project Overview: what the compose files
 * let a container do to the server. Advice only; deploys go ahead.
 */
export default function PolicyCard({ project }: { project: string }) {
  const policy = useProjectPolicy(project);
  // A finished deploy may come from changed files, so check again.
  useRecheckOnDeploy(project, "policy");

  const p = policy.data;
  return (
    <Card className={RESERVED}>
      <div className="border-b border-hairline px-4 py-3">
        <h3 className="text-sm font-semibold text-fg">Policy check</h3>
      </div>
      <div className="px-4 py-3.5 text-sm">
        {policy.isPending ? (
          <div aria-hidden="true" className="space-y-2">
            <Skeleton className="h-4 w-full" />
            <Skeleton className="h-4 w-2/3" />
          </div>
        ) : !p ? (
          <p className="text-fg3">The check could not read the compose files. The Compose note on this page says why.</p>
        ) : (
          <>
            <p className="text-fg3">{policySummary(p)}</p>
            {p.findings.length > 0 && (
              <ul className="mt-2.5 space-y-2">
                {orderFindings(p.findings).map((f) => (
                  <li key={`${f.key}-${f.message}`} className="flex gap-2">
                    <Icon
                      name={f.level === "suggestion" ? "info" : "warning"}
                      size={15}
                      className={f.level === "suggestion" ? "mt-0.5 flex-none text-fg3" : "mt-0.5 flex-none text-warn"}
                    />
                    <span className="min-w-0 break-words text-fg2">
                      {f.service && <span className="font-mono text-xs text-fg">{f.service} </span>}
                      {f.message}
                      <span className="mt-0.5 block font-mono text-xs text-fg3">{f.key}</span>
                    </span>
                  </li>
                ))}
              </ul>
            )}
            {p.notes.map((n) => (
              <p key={n} className="mt-2.5 text-xs text-fg3">
                {n}
              </p>
            ))}
            {p.silenced.length > 0 && (
              <p className="mt-2.5 text-xs text-fg3">
                {p.silenced.length} silenced in <code className="font-mono">.windlass.json</code>.
              </p>
            )}
          </>
        )}
      </div>
    </Card>
  );
}
