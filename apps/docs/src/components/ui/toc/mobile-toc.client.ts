import { mount } from "@cloudflare/nimbus-docs/client";

const BAND_TOP = 0.1;
const ROOT_MARGIN = "-10% 0px -70% 0px";
const SUPPRESS_MS = 1000;

interface Heading {
  slug: string;
  el: HTMLElement;
}

function prefersReducedMotion(): boolean {
  return window.matchMedia("(prefers-reduced-motion: reduce)").matches;
}

function initMobileToc(root: HTMLElement): () => void {
  const select = root.querySelector<HTMLSelectElement>(
    "[data-nb-mobile-toc-select]",
  );
  if (!select) return (): void => {};
  const selectEl = select;

  const headings: Heading[] = Array.from(selectEl.options)
    .map((option): string => option.value)
    .filter((value): boolean => value !== "_top")
    .map((slug) => ({ slug, el: document.getElementById(slug) }))
    .filter((heading): heading is Heading => heading.el !== null);

  const controller = new AbortController();
  let suppress = false;
  let suppressTimer: ReturnType<typeof setTimeout> | undefined;

  function setActive(slug: string): void {
    if (selectEl.value !== slug) selectEl.value = slug;
  }

  selectEl.addEventListener(
    "change",
    (): void => {
      const slug = selectEl.value;
      suppress = true;
      clearTimeout(suppressTimer);
      suppressTimer = setTimeout((): void => {
        suppress = false;
      }, SUPPRESS_MS);

      const behavior: ScrollBehavior = prefersReducedMotion()
        ? "auto"
        : "smooth";
      if (slug === "_top") {
        window.scrollTo({ top: 0, behavior });
        return;
      }
      document.getElementById(slug)?.scrollIntoView({ behavior });
    },
    { signal: controller.signal },
  );

  if (headings.length === 0) {
    return (): void => {
      controller.abort();
      clearTimeout(suppressTimer);
    };
  }

  const indexOfEl = new Map<Element, number>(
    headings.map((heading, index): [Element, number] => [heading.el, index]),
  );
  const inBand = new Set<number>();

  function resolve(): void {
    if (suppress) return;

    if (inBand.size > 0) {
      const topmost = headings[Math.min(...inBand)];
      if (topmost) setActive(topmost.slug);
      return;
    }

    const first = headings[0];
    const last = headings[headings.length - 1];
    if (!first || !last) return;

    const bandTop = window.innerHeight * BAND_TOP;
    const firstTop = first.el.getBoundingClientRect().top;
    const lastTop = last.el.getBoundingClientRect().top;
    if (firstTop > bandTop) {
      setActive("_top");
    } else if (lastTop < bandTop) {
      setActive(last.slug);
    }
  }

  const observer = new IntersectionObserver(
    (entries): void => {
      for (const entry of entries) {
        const i = indexOfEl.get(entry.target);
        if (i === undefined) continue;
        if (entry.isIntersecting) inBand.add(i);
        else inBand.delete(i);
      }
      resolve();
    },
    { rootMargin: ROOT_MARGIN, threshold: 0 },
  );

  for (const { el } of headings) observer.observe(el);
  resolve();

  return (): void => {
    controller.abort();
    observer.disconnect();
    clearTimeout(suppressTimer);
  };
}

mount("[data-nb-mobile-toc]", initMobileToc);
