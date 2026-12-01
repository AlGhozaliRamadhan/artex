"use client";

import { createContext, useContext, useEffect, useState } from "react";

import { type StoreApi, useStore } from "zustand";

import { type FontKey, fontRegistry } from "@/lib/fonts/registry";
import {
  CONTENT_LAYOUT_VALUES,
  NAVBAR_STYLE_VALUES,
  SIDEBAR_COLLAPSIBLE_VALUES,
  SIDEBAR_VARIANT_VALUES,
} from "@/lib/preferences/layout";
import {
  applyContentLayout,
  applyFont,
  applyNavbarStyle,
  applySidebarCollapsible,
  applySidebarVariant,
} from "@/lib/preferences/layout-utils";
import { readStoredPreferences, subscribeToPreferenceChanges } from "@/lib/preferences/preferences-storage";
import { THEME_MODE_VALUES, THEME_PRESET_VALUES } from "@/lib/preferences/theme";
import { applyThemeMode, applyThemePreset, subscribeToSystemTheme } from "@/lib/preferences/theme-utils";

import { createPreferencesStore, type PreferencesState } from "./preferences-store";

const PreferencesStoreContext = createContext<StoreApi<PreferencesState> | null>(null);

const FONT_VALUES = Object.keys(fontRegistry) as FontKey[];

function getSafeValue<T extends string>(raw: string | null | undefined, allowed: readonly T[]): T | undefined {
  if (!raw) return undefined;
  return allowed.includes(raw as T) ? (raw as T) : undefined;
}

function readDomState(): Partial<PreferencesState> {
  const root = document.documentElement;

  const themeModeAttr = getSafeValue(root.getAttribute("data-theme-mode"), THEME_MODE_VALUES);
  const resolvedMode = root.classList.contains("dark") ? "dark" : "light";

  return {
    themeMode: themeModeAttr ?? resolvedMode,
    resolvedThemeMode: resolvedMode,
    themePreset: getSafeValue(root.getAttribute("data-theme-preset"), THEME_PRESET_VALUES),
    font: getSafeValue(root.getAttribute("data-font"), FONT_VALUES),
    contentLayout: getSafeValue(root.getAttribute("data-content-layout"), CONTENT_LAYOUT_VALUES),
    navbarStyle: getSafeValue(root.getAttribute("data-navbar-style"), NAVBAR_STYLE_VALUES),
    sidebarVariant: getSafeValue(root.getAttribute("data-sidebar-variant"), SIDEBAR_VARIANT_VALUES),
    sidebarCollapsible: getSafeValue(root.getAttribute("data-sidebar-collapsible"), SIDEBAR_COLLAPSIBLE_VALUES),
  };
}

export const PreferencesStoreProvider = ({
  children,
  themeMode,
  themePreset,
  font,
  contentLayout,
  navbarStyle,
}: {
  children: React.ReactNode;
  themeMode: PreferencesState["themeMode"];
  themePreset: PreferencesState["themePreset"];
  font: PreferencesState["font"];
  contentLayout: PreferencesState["contentLayout"];
  navbarStyle: PreferencesState["navbarStyle"];
}) => {
  const [store] = useState<StoreApi<PreferencesState>>(() =>
    createPreferencesStore({
      themeMode,
      themePreset,
      font,
      contentLayout,
      navbarStyle,
    }),
  );

  useEffect(() => {
    let unsubscribeMedia: (() => void) | undefined;

    // Apply a theme mode to the document and keep the store's resolved value in sync.
    const applyMode = (mode: PreferencesState["themeMode"]) => {
      unsubscribeMedia?.();
      const resolved = applyThemeMode(mode);
      store.setState((prev) => ({ ...prev, resolvedThemeMode: resolved }));

      if (mode === "system") {
        unsubscribeMedia = subscribeToSystemTheme(() => {
          const next = applyThemeMode("system");
          store.setState((prev) => ({ ...prev, resolvedThemeMode: next }));
        });
      }
    };

    // Reconcile the DOM with the persisted, account-scoped preferences. The
    // boot script already painted these values; reading storage again here
    // keeps the store correct when that script is blocked (CSP, no JS cache) and
    // when another tab changes a preference.
    const sync = () => {
      const domState = readDomState();
      const stored = readStoredPreferences();

      const nextMode =
        getSafeValue(stored.theme_mode, THEME_MODE_VALUES) ?? domState.themeMode ?? store.getState().themeMode;
      const nextPreset =
        getSafeValue(stored.theme_preset, THEME_PRESET_VALUES) ?? domState.themePreset ?? store.getState().themePreset;
      const nextFont = getSafeValue(stored.font, FONT_VALUES) ?? domState.font ?? store.getState().font;
      const nextContentLayout =
        getSafeValue(stored.content_layout, CONTENT_LAYOUT_VALUES) ??
        domState.contentLayout ??
        store.getState().contentLayout;
      const nextNavbarStyle =
        getSafeValue(stored.navbar_style, NAVBAR_STYLE_VALUES) ?? domState.navbarStyle ?? store.getState().navbarStyle;
      const nextSidebarVariant =
        getSafeValue(stored.sidebar_variant, SIDEBAR_VARIANT_VALUES) ??
        domState.sidebarVariant ??
        store.getState().sidebarVariant;
      const nextSidebarCollapsible =
        getSafeValue(stored.sidebar_collapsible, SIDEBAR_COLLAPSIBLE_VALUES) ??
        domState.sidebarCollapsible ??
        store.getState().sidebarCollapsible;

      applyThemePreset(nextPreset);
      applyFont(nextFont);
      applyContentLayout(nextContentLayout);
      applyNavbarStyle(nextNavbarStyle);
      applySidebarVariant(nextSidebarVariant);
      applySidebarCollapsible(nextSidebarCollapsible);

      store.setState((prev) => ({
        ...prev,
        themeMode: nextMode,
        themePreset: nextPreset,
        font: nextFont,
        contentLayout: nextContentLayout,
        navbarStyle: nextNavbarStyle,
        sidebarVariant: nextSidebarVariant,
        sidebarCollapsible: nextSidebarCollapsible,
        isSynced: true,
      }));

      applyMode(nextMode);
    };

    sync();

    const unsubscribeStore = store.subscribe((s, p) => {
      if (s.themeMode !== p.themeMode) applyMode(s.themeMode);
    });
    const unsubscribePreferences = subscribeToPreferenceChanges(sync);

    return () => {
      unsubscribeMedia?.();
      unsubscribeStore();
      unsubscribePreferences();
    };
  }, [store]);

  return <PreferencesStoreContext.Provider value={store}>{children}</PreferencesStoreContext.Provider>;
};

export const usePreferencesStore = <T,>(selector: (state: PreferencesState) => T): T => {
  const store = useContext(PreferencesStoreContext);
  if (!store) throw new Error("Missing PreferencesStoreProvider");
  return useStore(store, selector);
};
