import { expiryText, type APIToken } from "../api/tokens";
import { Tag } from "../ui/Badge";

/** When a working token runs out. One that never does stands out as a tag. */
export function TokenExpiry({ t }: { t: APIToken }) {
  if (t.expires_at === null) return <Tag tone="warn">{expiryText(t)}</Tag>;
  return <span className="text-xs text-fg3">{expiryText(t)}</span>;
}
