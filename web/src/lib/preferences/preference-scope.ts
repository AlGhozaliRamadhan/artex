/**
 * Account-scoped preference keys.
 *
 * The UI preferences (theme mode, preset, font, layout, ...) belong to the person
 * sitting in front of the app, not to the browser. The auth token is the only
 * identity available on the client, so every preference is stored under the
 * token's `sub` claim: `artex_pref:<subject>:<key>`.
 *
 * Kept dependency-free so the exact same rules can be mirrored by the inline
 * pre-hydration boot script and exercised by scripts/preferences.test.mjs.
 */

export const PREFERENCE_STORAGE_PREFIX = "artex_pref";
export const ANONYMOUS_PREFERENCE_SCOPE = "anonymous";
export const AUTH_TOKEN_KEY = "artex_token";

type StorageLike = {
  getItem(key: string): string | null;
};

export type PreferenceSource = "account" | "browser" | "cookie" | "default";

export type ResolvedPreference = {
  value: string | null;
  source: PreferenceSource;
};

/** Decode the `sub` claim of a JWT payload. Returns null for anything malformed. */
export function decodeJwtSubject(token: string | null | undefined): string | null {
  if (!token) return null;
  const parts = token.split(".");
  if (parts.length !== 3) return null;

  try {
    const base64 = parts[1].replace(/-/g, "+").replace(/_/g, "/");
    const padded = base64 + "=".repeat((4 - (base64.length % 4)) % 4);
    const payload: unknown = JSON.parse(atob(padded));
    if (!payload || typeof payload !== "object") return null;
    const sub = (payload as { sub?: unknown }).sub;
    return typeof sub === "string" && sub.trim() ? sub : null;
  } catch {
    return null;
  }
}

/** Stable scope for a token; anonymous when there is no usable identity. */
export function preferenceScope(token: string | null | undefined): string {
  return decodeJwtSubject(token) ?? ANONYMOUS_PREFERENCE_SCOPE;
}

export function scopedPreferenceKey(scope: string, key: string): string {
  return `${PREFERENCE_STORAGE_PREFIX}:${scope}:${key}`;
}

/** Read one cookie out of a `document.cookie` string. */
export function readCookieValue(cookieSource: string, name: string): string | null {
  if (!cookieSource) return null;
  for (const part of cookieSource.split(";")) {
    const trimmed = part.trim();
    if (!trimmed) continue;
    const separator = trimmed.indexOf("=");
    if (separator <= 0) continue;
    if (trimmed.slice(0, separator) !== name) continue;
    const raw = trimmed.slice(separator + 1);
    try {
      return decodeURIComponent(raw);
    } catch {
      return raw;
    }
  }
  return null;
}

export function readStoredAuthToken(storage: StorageLike | null, cookieSource: string): string | null {
  const fromStorage = storage?.getItem(AUTH_TOKEN_KEY) ?? null;
  if (fromStorage) return fromStorage;
  return readCookieValue(cookieSource, AUTH_TOKEN_KEY);
}

function nonEmpty(value: string | null | undefined): string | null {
  return typeof value === "string" && value.length > 0 ? value : null;
}

/**
 * Resolve a preference with a fixed precedence:
 *
 *   1. the signed-in account's own value (never expires, survives cookie purges)
 *   2. the browser-wide value written before scoping existed (migration + guests)
 *   3. the legacy cookie
 *   4. the caller's fallback
 *
 * Reading more than one place matters: cookies are dropped by privacy settings,
 * by "clear cookies on exit", and after their expiry date, which is what made
 * the theme fall back to light on every reload.
 */
export function resolvePreference(args: {
  key: string;
  token: string | null;
  storage: StorageLike | null;
  cookieSource: string;
}): ResolvedPreference {
  const { key, token, storage, cookieSource } = args;
  const scope = preferenceScope(token);

  const accountValue = nonEmpty(storage?.getItem(scopedPreferenceKey(scope, key)));
  if (accountValue) return { value: accountValue, source: "account" };

  const browserValue = nonEmpty(storage?.getItem(key));
  if (browserValue) return { value: browserValue, source: "browser" };

  const cookieValue = nonEmpty(readCookieValue(cookieSource, key));
  if (cookieValue) return { value: cookieValue, source: "cookie" };

  return { value: null, source: "default" };
}

/**
 * The value a preference should be adopted into an account scope with.
 * Only used to seed an account that has never saved anything, so an upgrade (or
 * a brand-new second account) inherits the theme the browser already shows
 * instead of snapping back to the default.
 */
export function adoptionCandidate(resolved: ResolvedPreference): string | null {
  if (resolved.source === "account" || resolved.source === "default") return null;
  return resolved.value;
}
