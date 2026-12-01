// Theme / preference persistence regressions.
//
// Two things used to break here:
//   - preferences were stored in a cookie only, so clearing cookies (or the
//     7-day expiry) silently dropped the theme back to light on refresh;
//   - preferences were browser-wide, so signing into another account inherited
//     (and overwrote) the previous account's theme.
//
// The tests load the real TypeScript sources through vm, the same way
// scripts/upload.test.mjs does, and assert the precedence chain used by both the
// pre-hydration boot script and the client store.

import ts from "typescript";

import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import vm from "node:vm";

const web = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

function transpile(file, jsx = false) {
  return ts.transpileModule(fs.readFileSync(path.join(web, file), "utf8"), {
    compilerOptions: {
      module: ts.ModuleKind.CommonJS,
      target: ts.ScriptTarget.ES2022,
      jsx: jsx ? ts.JsxEmit.ReactJSX : undefined,
    },
  }).outputText;
}

/** A browser-shaped sandbox: localStorage, document.cookie, window events. */
function createBrowser(seed = {}) {
  const local = new Map(Object.entries(seed.localStorage ?? {}));
  const cookies = new Map(Object.entries(seed.cookies ?? {}));
  const cookieWrites = [];

  const localStorage = {
    getItem: (key) => (local.has(key) ? local.get(key) : null),
    setItem: (key, value) => local.set(key, String(value)),
    removeItem: (key) => local.delete(key),
  };

  const document = {
    get cookie() {
      return [...cookies.entries()].map(([k, v]) => `${k}=${v}`).join("; ");
    },
    set cookie(value) {
      cookieWrites.push(String(value));
      const [pair, ...attributes] = String(value).split(";");
      const separator = pair.indexOf("=");
      if (separator <= 0) return;
      const name = pair.slice(0, separator).trim();
      const raw = pair.slice(separator + 1).trim();
      const expired = attributes.some((attr) => attr.trim().toLowerCase().startsWith("expires=thu, 01 jan 1970"));
      if (!raw || expired) cookies.delete(name);
      else cookies.set(name, raw);
    },
  };

  const listeners = new Map();
  const window = {
    localStorage,
    addEventListener: (type, handler) => {
      if (!listeners.has(type)) listeners.set(type, new Set());
      listeners.get(type).add(handler);
    },
    removeEventListener: (type, handler) => listeners.get(type)?.delete(handler),
    dispatchEvent: (event) => {
      for (const handler of listeners.get(event.type) ?? []) handler(event);
      return true;
    },
    matchMedia: () => ({
      matches: false,
      addEventListener() {
        /* no system-theme changes in the sandbox */
      },
      removeEventListener() {
        /* no system-theme changes in the sandbox */
      },
    }),
  };

  class CustomEvent {
    constructor(type, init) {
      this.type = type;
      this.detail = init?.detail;
    }
  }

  return { local, cookies, cookieWrites, localStorage, document, window, CustomEvent, listeners };
}

/** Load preference-scope.ts + cookie.client.ts + preferences-storage.ts. */
function loadStorageModule(browser) {
  const modules = {};
  const sandbox = {
    exports: {},
    window: browser.window,
    document: browser.document,
    CustomEvent: browser.CustomEvent,
    console,
    atob,
    require(name) {
      if (name === "./preference-scope") return modules.scope;
      if (name === "../cookie.client") return modules.cookie;
      throw new Error(`Unexpected import: ${name}`);
    },
  };
  sandbox.globalThis = sandbox;

  modules.scope = {};
  vm.runInNewContext(transpile("src/lib/preferences/preference-scope.ts"), sandbox, {
    filename: "preference-scope.ts",
  });
  modules.scope = sandbox.exports;

  const cookieSandbox = {
    exports: {},
    document: browser.document,
    require: (name) => {
      if (name === "./preferences/preference-scope") return modules.scope;
      throw new Error(`Unexpected import: ${name}`);
    },
  };
  vm.runInNewContext(transpile("src/lib/cookie.client.ts"), cookieSandbox, { filename: "cookie.client.ts" });
  modules.cookie = cookieSandbox.exports;

  const storageSandbox = {
    exports: {},
    window: browser.window,
    document: browser.document,
    CustomEvent: browser.CustomEvent,
    console,
    atob,
    require(name) {
      if (name === "../cookie.client") return modules.cookie;
      if (name === "./preference-scope") return modules.scope;
      if (name === "./preferences-config") return modules.config;
      throw new Error(`Unexpected import: ${name}`);
    },
  };
  modules.config = {};
  const configSandbox = { exports: {}, require: () => ({}) };
  vm.runInNewContext(transpile("src/lib/preferences/preferences-config.ts"), configSandbox, {
    filename: "preferences-config.ts",
  });
  modules.config = configSandbox.exports;

  vm.runInNewContext(transpile("src/lib/preferences/preferences-storage.ts"), storageSandbox, {
    filename: "preferences-storage.ts",
  });

  return { storage: storageSandbox.exports, config: modules.config };
}

function jwt(sub) {
  const payload = Buffer.from(JSON.stringify({ sub, exp: 4102444800 })).toString("base64url");
  return `eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.${payload}.signature`;
}

test("theme persists for the account after a reload (cookie cleared)", () => {
  const browser = createBrowser();
  const { storage } = loadStorageModule(browser);

  browser.local.set("artex_token", jwt("alice"));
  storage.persistPreference("theme_mode", "dark");

  // The reload case that lost the theme: cookies wiped, localStorage intact.
  browser.cookies.clear();

  const resolved = storage.readPreference("theme_mode");
  assert.equal(resolved, "dark", "account-scoped localStorage must survive a cookie purge");
});

test("each account keeps its own theme", () => {
  const browser = createBrowser();
  const { storage } = loadStorageModule(browser);

  browser.local.set("artex_token", jwt("alice"));
  storage.persistPreference("theme_mode", "dark");

  browser.local.set("artex_token", jwt("bob"));
  storage.persistPreference("theme_mode", "light");

  browser.local.set("artex_token", jwt("alice"));
  assert.equal(storage.readPreference("theme_mode"), "dark", "alice must get her own theme back");

  browser.local.set("artex_token", jwt("bob"));
  assert.equal(storage.readPreference("theme_mode"), "light", "bob must not inherit alice's theme");
});

test("a new account adopts the theme already on screen instead of resetting", () => {
  const browser = createBrowser({ cookies: { theme_mode: "dark" } });
  const { storage } = loadStorageModule(browser);

  browser.local.set("artex_token", jwt("carol"));
  assert.equal(storage.readStoredPreferences().theme_mode, "dark");
  assert.equal(
    browser.local.get("artex_pref:carol:theme_mode"),
    "dark",
    "the legacy browser-wide value is adopted once so the first load does not flash light",
  );
});

function loadBootElement() {
  const scopeSandbox = { exports: {}, console, atob };
  vm.runInNewContext(transpile("src/lib/preferences/preference-scope.ts"), scopeSandbox, {
    filename: "preference-scope.ts",
  });

  const configSandbox = { exports: {}, require: () => ({}) };
  vm.runInNewContext(transpile("src/lib/preferences/preferences-config.ts"), configSandbox, {
    filename: "preferences-config.ts",
  });

  const bootSandbox = {
    exports: {},
    require(name) {
      if (name === "react/jsx-runtime") {
        return { jsx: (type, props) => ({ type, props }), jsxs: (type, props) => ({ type, props }) };
      }
      if (name === "@/lib/preferences/preference-scope") return scopeSandbox.exports;
      if (name === "@/lib/preferences/preferences-config") return configSandbox.exports;
      throw new Error(`Unexpected import: ${name}`);
    },
  };
  vm.runInNewContext(transpile("src/scripts/theme-boot.tsx", true), bootSandbox, { filename: "theme-boot.tsx" });
  return bootSandbox.exports.ThemeBootScript();
}

/** Minimal DOM: only the attributes the boot script touches. */
function createRoot() {
  const attributes = new Map();
  const classes = new Set();
  const root = {
    classList: {
      toggle(name, on) {
        if (on) classes.add(name);
        else classes.delete(name);
      },
      contains: (name) => classes.has(name),
    },
    setAttribute: (name, value) => attributes.set(name, value),
    getAttribute: (name) => attributes.get(name) ?? null,
    style: {},
  };
  return { root, attributes, classes };
}

function runBoot(element, { root, localStorage, cookie }) {
  const document = { documentElement: root };
  Object.defineProperty(document, "cookie", { get: cookie, configurable: true });
  vm.runInNewContext(
    element.props.dangerouslySetInnerHTML.__html,
    { document, window: { localStorage, matchMedia: () => ({ matches: false }) }, console, atob },
    { filename: "theme-boot.inline.js" },
  );
}

test("the boot script paints the signed-in account's theme before hydration", () => {
  const { root, attributes, classes } = createRoot();
  const browser = createBrowser({ cookies: { theme_mode: "light" } });
  browser.local.set("artex_token", jwt("alice"));
  browser.local.set("artex_pref:alice:theme_mode", "dark");
  browser.local.set("artex_pref:bob:theme_mode", "light");

  const element = loadBootElement();
  assert.ok(
    element.props.dangerouslySetInnerHTML.__html.includes("artex_pref"),
    "boot script must read the account-scoped key",
  );

  runBoot(element, { root, localStorage: browser.localStorage, cookie: () => browser.document.cookie });

  assert.equal(attributes.get("data-theme-mode"), "dark", "the boot script must apply alice's saved mode");
  assert.equal(attributes.get("data-theme-preset"), "default");
  assert.equal(root.style.colorScheme, "dark");
  assert.equal(classes.has("dark"), true);

  // Same origin, different account signed in: the boot must follow the token.
  browser.local.set("artex_token", jwt("bob"));
  runBoot(loadBootElement(), { root, localStorage: browser.localStorage, cookie: () => browser.document.cookie });
  assert.equal(attributes.get("data-theme-mode"), "light", "bob's own preference must win");
  assert.equal(classes.has("dark"), false);
});

test("the boot script still paints when cookies are blocked", () => {
  const { root, attributes } = createRoot();
  const browser = createBrowser();
  browser.local.set("artex_token", jwt("alice"));
  browser.local.set("artex_pref:alice:theme_mode", "dark");

  runBoot(loadBootElement(), {
    root,
    localStorage: browser.localStorage,
    cookie: () => {
      throw new Error("cookies are blocked by the browser");
    },
  });

  assert.equal(attributes.get("data-theme-mode"), "dark", "localStorage must carry the theme when cookies fail");
});

test("the persisted cookie is long-lived and same-site", () => {
  const browser = createBrowser();
  const { storage } = loadStorageModule(browser);

  browser.local.set("artex_token", jwt("alice"));
  storage.persistPreference("theme_mode", "dark");

  assert.equal(browser.cookies.get("theme_mode"), "dark");
  assert.equal(
    browser.local.get("artex_pref:alice:theme_mode"),
    "dark",
    "the account entry is the durable record, the cookie is only the fast path",
  );

  const write = browser.cookieWrites.find((raw) => raw.startsWith("theme_mode=dark"));
  assert.ok(write, "the theme must be written as a cookie for the pre-hydration boot script");
  assert.match(write, /SameSite=Lax/i, "the cookie must survive normal top-level navigation");
  assert.doesNotMatch(write, /max-age/i, "the cookie is dated, not a short session cookie");

  const expires = /expires=([^;]+)/i.exec(write);
  assert.ok(expires, "the cookie must carry an explicit expiry");
  const days = (new Date(expires[1]).getTime() - Date.now()) / 86_400_000;
  assert.ok(days > 360, `the cookie must outlive a 7-day gap (got ${days.toFixed(1)} days)`);
});
