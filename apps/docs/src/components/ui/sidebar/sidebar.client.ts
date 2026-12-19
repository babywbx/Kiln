import { mount } from "@cloudflare/nimbus-docs/client";

const STORAGE_KEY = "sidebar-state";

interface SidebarState {
  hash: string;
  open: boolean[];
  scroll: number;
}

interface CachedGroup {
  el: HTMLElement;
  labelText: string;
  trigger: HTMLElement | null;
  descendants: HTMLElement[];
}

interface CachedLink {
  el: HTMLElement;
  text: string;
  ancestorGroups: CachedGroup[];
}

interface FilterCache {
  links: CachedLink[];
  groups: CachedGroup[];
}

function initSidebar(root: HTMLElement): () => void {
  const teardowns: Array<() => void> = [];
  const persist = root.hasAttribute("data-nb-sidebar-persist");

  const filterTeardown = initFilter(root);
  if (filterTeardown) teardowns.push(filterTeardown);

  if (persist) {
    const persistTeardown = initPersistence(root);
    if (persistTeardown) teardowns.push(persistTeardown);
  }

  return (): void => {
    for (const teardown of teardowns) teardown();
  };
}

function buildFilterCache(root: HTMLElement): FilterCache {
  const groupByEl = new Map<HTMLElement, CachedGroup>();
  const groups = Array.from(root.querySelectorAll<HTMLElement>("[data-nb-sidebar-group]"), (group): CachedGroup => {
    const label = group.querySelector("[data-nb-sidebar-group-label]");
    const cached: CachedGroup = {
      el: group,
      labelText: label?.textContent?.toLowerCase() ?? "",
      trigger: group.querySelector<HTMLElement>("[data-nb-collapsible-trigger]"),
      descendants: Array.from(group.querySelectorAll<HTMLElement>("[data-nb-sidebar-link], [data-nb-sidebar-group]")),
    };
    groupByEl.set(group, cached);
    return cached;
  });

  const links = Array.from(root.querySelectorAll<HTMLElement>("[data-nb-sidebar-link]"), (link): CachedLink => {
    const ancestorGroups: CachedGroup[] = [];
    let parent: HTMLElement | null = link.parentElement;
    while (parent && parent !== root) {
      const group = groupByEl.get(parent);
      if (group) ancestorGroups.push(group);
      parent = parent.parentElement;
    }
    return {
      el: link,
      text: link.textContent?.toLowerCase() ?? "",
      ancestorGroups,
    };
  });

  return { links, groups };
}

function initFilter(root: HTMLElement): (() => void) | null {
  const inputElement =
    root.querySelector<HTMLInputElement>("[data-nb-sidebar-filter-input]") ??
    root.parentElement?.querySelector<HTMLInputElement>("[data-nb-sidebar-filter-input]") ??
    null;
  if (!inputElement) return null;

  const filterInput = inputElement;
  const cache = buildFilterCache(root);

  function handleInput(): void {
    const query = filterInput.value.trim().toLowerCase();
    if (!query) {
      resetFilter(cache);
      return;
    }
    applyFilter(cache, query);
  }

  function handleKeydown(event: KeyboardEvent): void {
    if (event.key === "Escape") {
      filterInput.value = "";
      handleInput();
      filterInput.blur();
    }
  }

  filterInput.addEventListener("input", handleInput);
  filterInput.addEventListener("keydown", handleKeydown);

  return (): void => {
    filterInput.removeEventListener("input", handleInput);
    filterInput.removeEventListener("keydown", handleKeydown);
    resetFilter(cache);
  };
}

function resetFilter(cache: FilterCache): void {
  for (const link of cache.links) {
    link.el.removeAttribute("data-nb-sidebar-hidden");
  }
  for (const group of cache.groups) {
    group.el.removeAttribute("data-nb-sidebar-hidden");
    if (group.el.hasAttribute("data-nb-opened-by-filter")) {
      group.trigger?.click();
      group.el.removeAttribute("data-nb-opened-by-filter");
    }
  }
}

function applyFilter(cache: FilterCache, query: string): void {
  for (const link of cache.links) link.el.setAttribute("data-nb-sidebar-hidden", "");
  for (const group of cache.groups) group.el.setAttribute("data-nb-sidebar-hidden", "");

  for (const link of cache.links) {
    if (!link.text.includes(query)) continue;
    link.el.removeAttribute("data-nb-sidebar-hidden");
    for (const group of link.ancestorGroups) {
      group.el.removeAttribute("data-nb-sidebar-hidden");
      openGroup(group);
    }
  }

  for (const group of cache.groups) {
    if (!group.labelText.includes(query)) continue;
    group.el.removeAttribute("data-nb-sidebar-hidden");
    openGroup(group);
    for (const child of group.descendants) {
      child.removeAttribute("data-nb-sidebar-hidden");
    }
  }
}

function openGroup(group: CachedGroup): void {
  if (!group.trigger) return;
  if (group.trigger.getAttribute("data-nb-state") === "open") return;
  group.el.setAttribute("data-nb-opened-by-filter", "");
  group.trigger.click();
}

function initPersistence(root: HTMLElement): (() => void) | null {
  const scrollHost: HTMLElement = root.closest("aside") ?? root;
  const hash = root.dataset.nbSidebarHash ?? "";
  const triggers = Array.from(
    root.querySelectorAll<HTMLElement>("[data-nb-sidebar-group]"),
    (group): HTMLElement | null => group.querySelector<HTMLElement>("[data-nb-collapsible-trigger]"),
  );

  function readState(): SidebarState {
    const open = triggers.map((trigger): boolean => trigger?.getAttribute("data-nb-state") === "open");
    return { hash, open, scroll: scrollHost.scrollTop };
  }

  function save(): void {
    try {
      sessionStorage.setItem(STORAGE_KEY, JSON.stringify(readState()));
    } catch {}
  }

  const observer = new MutationObserver(save);
  for (const trigger of triggers) {
    if (!trigger) continue;
    observer.observe(trigger, {
      attributes: true,
      attributeFilter: ["data-nb-state"],
    });
  }

  function handleVisibility(): void {
    if (document.visibilityState === "hidden") save();
  }
  document.addEventListener("visibilitychange", handleVisibility);
  window.addEventListener("pagehide", save);

  let raf = 0;
  function handleScroll(): void {
    cancelAnimationFrame(raf);
    raf = requestAnimationFrame(save);
  }
  scrollHost.addEventListener("scroll", handleScroll);

  return (): void => {
    observer.disconnect();
    document.removeEventListener("visibilitychange", handleVisibility);
    window.removeEventListener("pagehide", save);
    scrollHost.removeEventListener("scroll", handleScroll);
    cancelAnimationFrame(raf);
  };
}

let shortcutBound = false;

function bindFilterShortcut(): void {
  if (shortcutBound) return;
  shortcutBound = true;

  document.addEventListener("keydown", (event: KeyboardEvent): void => {
    if (event.key !== "/") return;
    const active = document.activeElement;
    if (
      active instanceof HTMLElement &&
      (active.tagName === "INPUT" ||
        active.tagName === "TEXTAREA" ||
        active.isContentEditable)
    ) {
      return;
    }
    const desktopInput = document.querySelector<HTMLInputElement>(
      "[data-nb-sidebar-persist] ~ * [data-nb-sidebar-filter-input], [data-nb-desktop-sidebar] [data-nb-sidebar-filter-input]",
    );
    if (!desktopInput) return;
    event.preventDefault();
    desktopInput.focus();
  });
}

bindFilterShortcut();

mount("[data-nb-sidebar]", initSidebar);
