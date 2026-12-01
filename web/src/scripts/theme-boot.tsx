/**
 * Boot script that reads user preference values (theme mode, theme preset,
 * content layout, navbar style) from the account-scoped localStorage entry, the
 * browser-wide entry, or a legacy cookie, based on the configured persistence
 * mode.
 *
 * Runs early in <head> to apply the correct data attributes before hydration,
 * preventing layout or theme flicker and keeping RootLayout fully static.
 */
import {
  ANONYMOUS_PREFERENCE_SCOPE,
  AUTH_TOKEN_KEY,
  PREFERENCE_STORAGE_PREFIX,
} from "@/lib/preferences/preference-scope";
import { PREFERENCE_DEFAULTS, PREFERENCE_PERSISTENCE } from "@/lib/preferences/preferences-config";

export function ThemeBootScript() {
  const persistence = JSON.stringify({
    theme_mode: PREFERENCE_PERSISTENCE.theme_mode,
    theme_preset: PREFERENCE_PERSISTENCE.theme_preset,
    font: PREFERENCE_PERSISTENCE.font,
    content_layout: PREFERENCE_PERSISTENCE.content_layout,
    navbar_style: PREFERENCE_PERSISTENCE.navbar_style,
    sidebar_variant: PREFERENCE_PERSISTENCE.sidebar_variant,
    sidebar_collapsible: PREFERENCE_PERSISTENCE.sidebar_collapsible,
  });

  const defaults = JSON.stringify({
    theme_mode: PREFERENCE_DEFAULTS.theme_mode,
    theme_preset: PREFERENCE_DEFAULTS.theme_preset,
    font: PREFERENCE_DEFAULTS.font,
    content_layout: PREFERENCE_DEFAULTS.content_layout,
    navbar_style: PREFERENCE_DEFAULTS.navbar_style,
    sidebar_variant: PREFERENCE_DEFAULTS.sidebar_variant,
    sidebar_collapsible: PREFERENCE_DEFAULTS.sidebar_collapsible,
  });

  const scope = JSON.stringify({
    prefix: PREFERENCE_STORAGE_PREFIX,
    tokenKey: AUTH_TOKEN_KEY,
    anonymous: ANONYMOUS_PREFERENCE_SCOPE,
  });

  const code = `
    (function () {
      try {
        var root = document.documentElement;
        var PERSISTENCE = ${persistence};
        var DEFAULTS = ${defaults};
        var SCOPE = ${scope};

        function readCookie(name) {
          var source = "";
          try {
            source = document.cookie || "";
          } catch (e) {
            return null;
          }
          var parts = source ? source.split(";") : [];
          for (var i = 0; i < parts.length; i++) {
            var part = parts[i].trim();
            var at = part.indexOf("=");
            if (at <= 0) continue;
            if (part.slice(0, at) !== name) continue;
            var raw = part.slice(at + 1);
            try {
              return decodeURIComponent(raw);
            } catch (e) {
              return raw;
            }
          }
          return null;
        }

        function readLocal(name) {
          try {
            return window.localStorage.getItem(name);
          } catch (e) {
            return null;
          }
        }

        function decodeSubject(token) {
          if (!token) return null;
          var parts = token.split(".");
          if (parts.length !== 3) return null;
          try {
            var base64 = parts[1].replace(/-/g, "+").replace(/_/g, "/");
            while (base64.length % 4) base64 += "=";
            var payload = JSON.parse(atob(base64));
            return payload && typeof payload.sub === "string" && payload.sub ? payload.sub : null;
          } catch (e) {
            return null;
          }
        }

        function currentScope() {
          var token = readLocal(SCOPE.tokenKey) || readCookie(SCOPE.tokenKey);
          return decodeSubject(token) || SCOPE.anonymous;
        }

        // Precedence: this account's saved value, then the browser-wide value,
        // then the legacy cookie, then the default. Matches
        // lib/preferences/preference-scope.ts, which the client store uses.
        function readPreference(key, fallback) {
          var mode = PERSISTENCE[key];
          if (mode === "none") return fallback;

          var accountValue = readLocal(SCOPE.prefix + ":" + currentScope() + ":" + key);
          if (accountValue) return accountValue;

          var browserValue = readLocal(key);
          if (browserValue) return browserValue;

          if (mode !== "localStorage") {
            var cookieValue = readCookie(key);
            if (cookieValue) return cookieValue;
          }

          return fallback;
        }

        var rawMode = readPreference("theme_mode", DEFAULTS.theme_mode);
        var rawPreset = readPreference("theme_preset", DEFAULTS.theme_preset);
        var rawFont = readPreference("font", DEFAULTS.font);
        var rawContentLayout = readPreference("content_layout", DEFAULTS.content_layout);
        var rawNavbarStyle = readPreference("navbar_style", DEFAULTS.navbar_style);
        var rawSidebarVariant = readPreference("sidebar_variant", DEFAULTS.sidebar_variant);
        var rawSidebarCollapsible = readPreference("sidebar_collapsible", DEFAULTS.sidebar_collapsible);

        var isValidMode = rawMode === "dark" || rawMode === "light" || rawMode === "system";
        var mode = isValidMode ? rawMode : DEFAULTS.theme_mode;
        var resolvedMode =
          mode === "system" && window.matchMedia
            ? (window.matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light")
            : mode;
        var preset = rawPreset || DEFAULTS.theme_preset;
        var font = rawFont || DEFAULTS.font;
        var contentLayout = rawContentLayout || DEFAULTS.content_layout;
        var navbarStyle = rawNavbarStyle || DEFAULTS.navbar_style;
        var sidebarVariant = rawSidebarVariant || DEFAULTS.sidebar_variant;
        var sidebarCollapsible = rawSidebarCollapsible || DEFAULTS.sidebar_collapsible;

        root.classList.toggle("dark", resolvedMode === "dark");
        root.setAttribute("data-theme-mode", mode);
        root.setAttribute("data-theme-preset", preset);
        root.setAttribute("data-font", font);
        root.setAttribute("data-content-layout", contentLayout);
        root.setAttribute("data-navbar-style", navbarStyle);
        root.setAttribute("data-sidebar-variant", sidebarVariant);
        root.setAttribute("data-sidebar-collapsible", sidebarCollapsible);

        root.style.colorScheme = resolvedMode === "dark" ? "dark" : "light";

      } catch (e) {
        console.warn("ThemeBootScript error:", e);
      }
    })();
  `;

  /* biome-ignore lint/security/noDangerouslySetInnerHtml: required for pre-hydration boot script */
  return <script dangerouslySetInnerHTML={{ __html: code }} />;
}
