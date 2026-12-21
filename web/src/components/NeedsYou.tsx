import { useState } from "react";
import { Link } from "react-router";
import { useAttention, type AttentionItem } from "../api/system";
import { Card } from "../ui/Card";
import { Icon, type IconName } from "../ui/Icon";
import { Button, btn } from "../ui/Button";
import { cn } from "../ui/cn";
import { CopyField } from "../ui/Copy";
import { Skeleton } from "../ui/Skeleton";
import { formatStamp, timeAgo } from "../ui/format";

const kindIcon: Record<string, IconName> = {
  deploy_failed: "xCircle",
  disk: "disk",
  no_backup: "database",
  backup_failed: "database",
  backup_unverified: "database",
  backup_key_changed: "lock",
  proxy: "warning",
  update: "download",
  caddy_resume: "server",
  binary_owner: "server",
  drift: "layers",
};

const toneClass: Record<AttentionItem["tone"], string> = {
  error: "bg-err-soft text-err",
  warn: "bg-warn-soft text-warn",
  info: "bg-sunken text-fg2",
};

/** Rows shown before "Show all". Errors and warnings always show. */
const NEEDS_YOU_ROWS = 5;

/**
 * How many rows the card shows before it is expanded: every error and
 * warning, then info rows up to NEEDS_YOU_ROWS. The list comes sorted error,
 * warn, info.
 */
export function needsYouVisible(items: AttentionItem[]): number {
  const urgent = items.filter((i) => i.tone !== "info").length;
  return Math.min(items.length, Math.max(NEEDS_YOU_ROWS, urgent));
}

/**
 * What needs a person on this server, from /system/attention. The card is
 * absent when the list is empty or cannot be read: an empty card would be
 * noise, and the dashboard below still shows the state. While the list is
 * on its way it holds the space of a one-row card, so the dashboard below
 * can draw without waiting for it.
 */
export default function NeedsYou() {
  const attention = useAttention();
  const [all, setAll] = useState(false);
  if (attention.isPending) return <NeedsYouPending />;
  const items = attention.data?.items ?? [];
  if (items.length === 0) return null;
  const shown = all ? items : items.slice(0, needsYouVisible(items));
  const checked = attention.data?.checked_at;

  return (
    <Card aria-labelledby="needs-you-title">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 px-[18px] py-3.5">
        <h2 id="needs-you-title" className="text-md font-semibold tracking-[-0.01em] text-fg">
          Needs you
        </h2>
        <span className="rounded-full bg-sunken px-[7px] text-xs font-semibold tabular-nums text-fg2">{items.length}</span>
        {checked && (
          <p className="hidden text-xs text-fg3 sm:block" title={formatStamp(checked)}>
            Checked {timeAgo(checked)}
          </p>
        )}
      </div>
      <ul>
        {shown.map((item, i) => (
          <li
            key={`${item.kind}-${item.project ?? ""}-${i}`}
            className="grid grid-cols-[auto_minmax(0,1fr)] items-center gap-3 border-t border-hairline px-4 py-3 sm:grid-cols-[auto_minmax(0,1fr)_auto] sm:px-[18px]"
          >
            <span className={cn("grid h-7 w-7 place-items-center self-start rounded-sm sm:self-center", toneClass[item.tone] ?? toneClass.info)}>
              <Icon name={kindIcon[item.kind] ?? "warning"} size={15} />
            </span>
            <div className="grid min-w-0 gap-px">
              <span className="text-sm font-semibold text-fg">{item.title}</span>
              {item.detail && <span className="text-xs text-fg3">{item.detail}</span>}
              {item.group && (
                <span className="flex flex-wrap gap-x-3 gap-y-0.5 text-xs">
                  {item.group.map((g) => (
                    <Link key={g.project} to={g.link ?? `/projects/${g.project}`} className="font-semibold text-accent hover:underline">
                      {g.project}
                    </Link>
                  ))}
                </span>
              )}
              {item.command && <CopyField value={item.command} className="mt-1.5" />}
            </div>
            {item.link && (
              <Link to={item.link} className={btn("secondary", "sm", "col-start-2 justify-self-start sm:col-start-3")}>
                {item.action || "Open"}
              </Link>
            )}
          </li>
        ))}
      </ul>
      {shown.length < items.length && (
        <div className="border-t border-hairline px-4 py-2 sm:px-[18px]">
          <Button size="xs" variant="ghost" onClick={() => setAll(true)}>
            Show all {items.length}
          </Button>
        </div>
      )}
    </Card>
  );
}

/**
 * The header and one row of the card with its title and detail line, at
 * their real heights: each bar sits on a line of the real text size (the
 * zero-width space is a strut).
 */
function NeedsYouPending() {
  return (
    <Card aria-hidden="true">
      <div className="flex items-center px-[18px] py-3.5 text-md">
        {"\u200b"}
        <Skeleton className="h-4 w-24" />
      </div>
      <div className="grid grid-cols-[auto_minmax(0,1fr)] items-center gap-3 border-t border-hairline px-4 py-3 sm:px-[18px]">
        <Skeleton className="h-7 w-7 self-start sm:self-center" />
        {/* Every row has a title and a detail line. */}
        <div className="grid min-w-0 gap-px">
          <span className="flex items-center text-sm">
            {"\u200b"}
            <Skeleton className="h-3.5 w-1/2" />
          </span>
          <span className="flex items-center text-xs">
            {"\u200b"}
            <Skeleton className="h-3 w-3/4" />
          </span>
        </div>
      </div>
    </Card>
  );
}
