import { mount } from "@cloudflare/nimbus-docs/client";
import type { SearchProvider, SearchResult } from "@cloudflare/nimbus-docs/types";
import type { ZhSearchItem } from "../../../lib/zh-search/romanized-search.js";
import { provider } from "./providers/pagefind";

const isEnglishPage =
  location.pathname === "/en" || location.pathname.startsWith("/en/");
const messages = {
  buildOnly: isEnglishPage
    ? "Search is available after a production build."
    : "搜索在正式构建后可用。",
  searching: isEnglishPage ? "Searching…" : "搜索中…",
  noResults: isEnglishPage ? "No results found." : "没有找到结果。",
  unavailable: isEnglishPage ? "Search is temporarily unavailable." : "搜索暂时不可用。",
  hint: isEnglishPage ? "Type to search…" : "输入以搜索…",
};

interface ZhHeadingEntry {
  t: string;
  s: string;
}

interface ZhPageEntry {
  u: string;
  t: string;
  h: ZhHeadingEntry[];
}

type ZhSearchModule = typeof import("../../../lib/zh-search/romanized-search.js");

interface ZhState {
  module: ZhSearchModule;
  index: Awaited<ReturnType<ZhSearchModule["buildSearchIndex"]>>;
  pageTitles: Map<string, string>;
}

let zhStatePromise: Promise<ZhState> | null = null;

function loadZhState(): Promise<ZhState> {
  if (!zhStatePromise) {
    zhStatePromise = (async (): Promise<ZhState> => {
      const [module, response] = await Promise.all([
        import("../../../lib/zh-search/romanized-search.js"),
        fetch("/search-zh.json"),
      ]);
      if (!response.ok) throw new Error(`Failed to load zh search index: ${response.status}`);
      const pages: ZhPageEntry[] = await response.json();
      const items: ZhSearchItem[] = [];
      const pageTitles = new Map<string, string>();
      for (const page of pages) {
        pageTitles.set(page.u, page.t);
        items.push({ title: page.t, id: page.u });
        for (const heading of page.h) {
          items.push({ title: heading.t, id: `${page.u}#${heading.s}`, group: page.t });
        }
      }
      const index = await module.buildSearchIndex(items);
      return { module, index, pageTitles };
    })().catch((error: unknown) => {
      zhStatePromise = null;
      throw error;
    });
  }
  return zhStatePromise;
}

async function zhSearch(query: string): Promise<SearchResult[]> {
  if (isEnglishPage || !query.trim()) return [];
  try {
    const { module, index, pageTitles } = await loadZhState();
    const matches = module.searchIndexSync(index, query, 16);
    const byUrl = new Map<string, SearchResult>();
    const entryFor = (baseUrl: string, fallbackTitle: string): SearchResult => {
      let entry = byUrl.get(baseUrl);
      if (!entry) {
        entry = {
          title: pageTitles.get(baseUrl) ?? fallbackTitle,
          url: baseUrl,
          subResults: [],
        };
        byUrl.set(baseUrl, entry);
      }
      return entry;
    };
    for (const match of matches) {
      if (!match.id.includes("#")) entryFor(match.id, match.title);
    }
    for (const match of matches) {
      if (!match.id.includes("#")) continue;
      const [baseUrl = ""] = match.id.split("#");
      entryFor(baseUrl, match.title).subResults?.push({ title: match.title, url: match.id });
    }
    return [...byUrl.values()].slice(0, 6);
  } catch {
    return [];
  }
}

export interface SearchConfig {
  input: HTMLInputElement;
  resultsContainer: HTMLElement;
  emptyState: HTMLElement;
  provider: SearchProvider;
  onNavigate?: () => void;
}

export interface SearchInstance {
  reset(): Promise<void>;
  destroy(): void;
}

export function initSearch(config: SearchConfig): SearchInstance {
  const { input, resultsContainer, emptyState, provider, onNavigate } = config;

  let initialized = false;
  let activeIndex = -1;
  let resultIdCounter = 0;
  let debounceTimer: ReturnType<typeof setTimeout> | undefined;
  let activeController: AbortController | undefined;

  function getOptions(): HTMLElement[] {
    return Array.from(resultsContainer.querySelectorAll<HTMLElement>("[role='option']"));
  }

  function updateActive(newIndex: number): void {
    const options = getOptions();
    if (options.length === 0) {
      activeIndex = -1;
      input.removeAttribute("aria-activedescendant");
      return;
    }
    activeIndex = Math.max(-1, Math.min(newIndex, options.length - 1));
    options.forEach((option, index): void => {
      if (index === activeIndex) {
        option.setAttribute("data-highlighted", "");
        option.scrollIntoView({ block: "nearest" });
        input.setAttribute("aria-activedescendant", option.id);
      } else {
        option.removeAttribute("data-highlighted");
      }
    });
    if (activeIndex < 0) input.removeAttribute("aria-activedescendant");
  }

  function clearResults(): void {
    resultsContainer.replaceChildren();
    input.setAttribute("aria-expanded", "false");
    input.removeAttribute("aria-activedescendant");
  }

  function resultLink(title: string, href: string, className: string): HTMLAnchorElement {
    const link = document.createElement("a");
    link.href = href;
    link.className = className;
    link.textContent = title;
    link.addEventListener("click", (): void => {
      onNavigate?.();
    });
    return link;
  }

  function buildResult(result: SearchResult): HTMLElement {
    const option = document.createElement("div");
    option.id = `search-result-${resultIdCounter++}`;
    option.setAttribute("role", "option");
    option.className = "rounded-lg px-2 py-2 transition-colors cursor-pointer hover:bg-accent focus-within:bg-accent data-[highlighted]:bg-accent";

    const link = resultLink(result.title, result.url, "block truncate text-sm font-medium text-foreground no-underline focus-visible:outline-none");
    option.appendChild(link);

    if (result.snippet) {
      const snippet = document.createElement("p");
      snippet.className = "mt-1 line-clamp-2 text-xs leading-relaxed text-muted-foreground";
      snippet.innerHTML = result.snippet;
      option.appendChild(snippet);
    }

    if (result.subResults?.length) {
      const subList = document.createElement("div");
      subList.className = "mt-2 border-l border-border pl-3";
      for (const sub of result.subResults.slice(0, 3)) {
        subList.appendChild(resultLink(sub.title, sub.url, "block truncate py-0.5 text-xs text-muted-foreground no-underline hover:text-foreground"));
      }
      option.appendChild(subList);
    }

    option.addEventListener("click", (event: MouseEvent): void => {
      if (event.target instanceof Element && event.target.closest("a")) return;
      link.click();
    });

    return option;
  }

  async function ensureInitialized(): Promise<boolean> {
    if (initialized) return true;
    try {
      await provider.init?.();
      initialized = true;
      return true;
    } catch {
      emptyState.textContent = messages.buildOnly;
      return false;
    }
  }

  async function runSearch(query: string): Promise<void> {
    activeController?.abort();
    activeController = new AbortController();
    const signal = activeController.signal;

    emptyState.style.display = "";
    emptyState.textContent = messages.searching;
    clearResults();

    if (!(await ensureInitialized()) || signal.aborted) return;

    try {
      const [zhResults, providerResults] = await Promise.all([
        zhSearch(query),
        provider.search(query, { signal }),
      ]);
      if (signal.aborted) return;

      const seen = new Set(zhResults.map((result): string => result.url));
      const results = [
        ...zhResults,
        ...providerResults.filter((result): boolean => !seen.has(result.url.split("#")[0] ?? "")),
      ];

      clearResults();
      activeIndex = -1;

      if (results.length === 0) {
        emptyState.style.display = "";
        emptyState.textContent = messages.noResults;
        return;
      }

      emptyState.style.display = "none";
      input.setAttribute("aria-expanded", "true");
      const fragment = document.createDocumentFragment();
      for (const result of results) fragment.appendChild(buildResult(result));
      resultsContainer.appendChild(fragment);
    } catch {
      if (signal.aborted) return;
      clearResults();
      emptyState.style.display = "";
      emptyState.textContent = messages.unavailable;
    }
  }

  function handleInput(): void {
    if (debounceTimer) clearTimeout(debounceTimer);
    debounceTimer = setTimeout((): void => {
      const query = input.value.trim();
      if (!query) {
        activeController?.abort();
        clearResults();
        emptyState.style.display = "";
        emptyState.textContent = messages.hint;
        return;
      }
      void runSearch(query);
    }, 150);
  }

  function handleKeydown(event: KeyboardEvent): void {
    const options = getOptions();
    if (event.key === "ArrowDown") {
      event.preventDefault();
      updateActive(activeIndex + 1);
    } else if (event.key === "ArrowUp") {
      event.preventDefault();
      updateActive(activeIndex - 1);
    } else if (event.key === "Home") {
      event.preventDefault();
      updateActive(0);
    } else if (event.key === "End") {
      event.preventDefault();
      updateActive(options.length - 1);
    } else if (event.key === "Enter" && activeIndex >= 0) {
      event.preventDefault();
      options[activeIndex]?.querySelector<HTMLAnchorElement>("a")?.click();
    }
  }

  input.addEventListener("input", handleInput);
  input.closest("dialog")?.addEventListener("keydown", handleKeydown);

  return {
    async reset(): Promise<void> {
      activeController?.abort();
      if (debounceTimer) clearTimeout(debounceTimer);
      input.value = "";
      input.focus();
      activeIndex = -1;
      clearResults();
      emptyState.style.display = "";
      emptyState.textContent = messages.hint;
      await ensureInitialized();
    },
    destroy(): void {
      activeController?.abort();
      if (debounceTimer) clearTimeout(debounceTimer);
      input.removeEventListener("input", handleInput);
      input.closest("dialog")?.removeEventListener("keydown", handleKeydown);
    },
  };
}

const dialogOpeners = new WeakMap<HTMLDialogElement, () => void>();

function primaryDialog(): HTMLDialogElement | null {
  return document.querySelector<HTMLDialogElement>("[data-search-dialog][data-search-ready]");
}

// Module flag survives ClientRouter <html> swaps without duplicate listeners.
let globalsBound = false;

function bindGlobals(): void {
  if (globalsBound) return;
  globalsBound = true;

  document.addEventListener("click", (event: MouseEvent): void => {
    const trigger = event.target instanceof Element ? event.target.closest("[data-search-trigger]") : null;
    if (!trigger) return;
    const dialog = primaryDialog();
    if (dialog) dialogOpeners.get(dialog)?.();
  });

  document.addEventListener("keydown", (event: KeyboardEvent): void => {
    if (!(event.metaKey || event.ctrlKey) || event.key.toLowerCase() !== "k") return;
    const dialog = primaryDialog();
    if (!dialog) return;
    event.preventDefault();
    if (dialog.open) dialog.close();
    else dialogOpeners.get(dialog)?.();
  });
}

mount("[data-search-dialog]", (root: HTMLElement): (() => void) => {
  if (!(root instanceof HTMLDialogElement)) return (): void => {};
  const dialog = root;
  dialog.setAttribute("data-search-ready", "true");

  const input = dialog.querySelector<HTMLInputElement>("[data-search-input]");
  const resultsContainer = dialog.querySelector<HTMLElement>("[data-search-results]");
  const emptyState = dialog.querySelector<HTMLElement>("[data-search-empty]");
  if (!input || !resultsContainer || !emptyState) return (): void => {};

  const search = initSearch({
    input,
    resultsContainer,
    emptyState,
    provider,
    onNavigate: (): void => dialog.close(),
  });

  dialogOpeners.set(dialog, (): void => {
    if (!dialog.open) dialog.showModal();
    void search.reset();
  });

  return (): void => {
    dialogOpeners.delete(dialog);
    search.destroy();
  };
});

bindGlobals();
