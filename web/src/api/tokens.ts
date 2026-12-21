import { queryOptions, useQuery } from "@tanstack/react-query";
import { formatDate } from "../ui/format";
import { api } from "./client";

export interface APIToken {
  id: number;
  name: string;
  prefix: string;
  scope: "read" | "deploy" | "write" | "admin";
  can_read_secrets: boolean;
  /** null for a token that never expires. */
  expires_at: string | null;
  expired: boolean;
  last_used_at: string | null;
  last_used_ip: string | null;
  created_at: string;
  revoked_at: string | null;
}

export type CreatedToken = APIToken & { token: string };

export const SCOPE_LABEL: Record<APIToken["scope"], string> = {
  read: "Read only",
  deploy: "Deploy only",
  write: "Deploy and edit",
  admin: "Admin",
};

/** What the expiry list holds: a number of days, or no expiry at all. */
export type Expiry = number | "never";

/** The expiry part of a create request. "Never" is its own field, not a number of days. */
export const expiryBody = (expiry: Expiry) => (expiry === "never" ? { never_expires: true } : { expires_in_days: expiry });

export const expiryText = (t: Pick<APIToken, "expires_at">) =>
  t.expires_at === null ? "Never expires" : `Expires ${formatDate(t.expires_at)}`;

export interface TokenSettings {
  allow_never_expires: boolean;
}

/** Admins only: whether tokens that never expire can be created. */
export const tokenSettingsQuery = (admin: boolean) =>
  queryOptions<TokenSettings>({
    queryKey: ["token-settings"],
    queryFn: () => api("/auth/tokens/settings"),
    retry: false,
    // Another admin may have changed it while this tab was in the background.
    refetchOnWindowFocus: true,
    enabled: admin,
  });

export const tokensQuery = queryOptions<APIToken[]>({ queryKey: ["tokens"], queryFn: () => api("/auth/tokens") });

/** The signed-in user's own tokens, newest first. */
export function useTokens() {
  return useQuery(tokensQuery);
}
