"use client";

import { setClientCookie } from "../cookie.client";
import {
  adoptionCandidate,
  PREFERENCE_STORAGE_PREFIX,
  preferenceScope,
  readStoredAuthToken,
  resolvePreference,
  scopedPreferenceKey,
} from "./preference-scope";
import {
  PREFERENCE_KEYS,
  PREFERENCE_PERSISTENCE,
  type PreferenceKey,
  type PreferenceValueMap,
} from "./preferences-config";

/** Fired on `window` after a preference is written, so open views re-render at once. */
export const PREFERENCE_EVENT = "artex:preference";

export type StoredPreferences = Partial<Record<PreferenceKey, string>>;

function safeStorage(): Storage | null {
  try {
    return typeof window === "undefined" ? null : window.localStorage;
  } catch {
    return null;
  }
}

function cookieSource(): string {
  try {
    return typeof document === "undefined" ? "" : document.cookie;
  } catch {
    return "";
  }
}

function currentToken(storage: Storage | null): string | null {
  return readStoredAuthToken(storage, cookieSource());
}

function writeAccountValue(key: PreferenceKey, value: string, storage: Storage | null, token: string | null) {
  if (!storage) return;
  try {
    storage.setItem(scopedPreferenceKey(preferenceScope(token), key), value);
  } catch {
    // Storage unavailable (private mode, quota): the cookie below still carries the value.
  }
}

function writeBrowserValue(key: PreferenceKey, value: string, storage: Storage | null) {
  if (!storage) return;
  try {
    storage.setItem(key, value);
  } catch {
    // Same as above.
  }
}

/**
 * Every preference for the current account, resolving account → browser →
 * cookie. An account that has never stored anything adopts whatever value the
 * browser already shows, so upgrading from the old browser-wide cookie does not
 * look like a reset.
 */
export function readStoredPreferences({ adopt = true }: { adopt?: boolean } = {}): StoredPreferences {
  const storage = safeStorage();
  const cookie = cookieSource();
  const token = readStoredAuthToken(storage, cookie);
  const scope = preferenceScope(token);
  const values: StoredPreferences = {};

  for (const key of PREFERENCE_KEYS) {
    const resolved = resolvePreference({ key, token, storage, cookieSource: cookie });
    if (!resolved.value) continue;

    const seed = adopt ? adoptionCandidate(resolved) : null;
    if (seed) {
      try {
        storage?.setItem(scopedPreferenceKey(scope, key), seed);
      } catch {
        // Non-fatal: the fallback reads keep working.
      }
    }

    values[key] = resolved.value;
  }

  return values;
}

/** Pure read (no migration write), safe to call while rendering. */
export function readPreference(key: PreferenceKey): string | null {
  const storage = safeStorage();
  const cookie = cookieSource();
  return resolvePreference({ key, token: readStoredAuthToken(storage, cookie), storage, cookieSource: cookie }).value;
}

/**
 * Persist one preference for the signed-in account.
 *
 * The value is written to the account-scoped localStorage entry (the durable
 * record, which survives cookie purges and never expires), to the browser-wide
 * entry (guests / pre-login pages), and to the cookie the pre-hydration boot
 * script reads. Persisting in more than one place is deliberate: cookie-only
 * storage was what made the theme drop back to light after a reload.
 */
export function persistPreference(key: PreferenceKey, value: PreferenceValueMap[PreferenceKey]): void {
  const mode = PREFERENCE_PERSISTENCE[key];
  if (mode === "none") return;

  const storage = safeStorage();
  const encoded = String(value);

  writeAccountValue(key, encoded, storage, currentToken(storage));
  writeBrowserValue(key, encoded, storage);

  if (mode !== "localStorage") {
    setClientCookie(key, encoded);
  }

  try {
    window.dispatchEvent(new CustomEvent(PREFERENCE_EVENT, { detail: { key, value: encoded } }));
  } catch {
    // Older browsers without CustomEvent: the storage event still fires in other tabs.
  }
}

/**
 * Re-read + re-apply preferences in other tabs, and whenever this tab writes one.
 * `onChange` receives the freshly resolved values.
 */
export function subscribeToPreferenceChanges(onChange: () => void): () => void {
  if (typeof window === "undefined") return () => undefined;

  const onCustom = () => onChange();
  const onStorage = (event: StorageEvent) => {
    const key = event.key;
    if (!key || key === "artex_token" || PREFERENCE_KEYS.includes(key as PreferenceKey)) return onChange();
    if (key.startsWith(`${PREFERENCE_STORAGE_PREFIX}:`)) onChange();
  };

  window.addEventListener(PREFERENCE_EVENT, onCustom as EventListener);
  window.addEventListener("storage", onStorage);

  return () => {
    window.removeEventListener(PREFERENCE_EVENT, onCustom as EventListener);
    window.removeEventListener("storage", onStorage);
  };
}
