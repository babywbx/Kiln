import { mount } from "@cloudflare/nimbus-docs/client";

const READING_BAND = 0.25;
const BOTTOM_EPSILON = 2;
const REVEAL_PADDING = 12;

interface ObservedHeading {
  el: HTMLElement;
  index: number;
}

interface RailSegment {
  start: number;
  length: number;
}

function initToc(root: HTMLElement): () => void {
  const nav = root.querySelector<HTMLElement>("nav");
  const activePath = root.querySelector<SVGPathElement>("[data-nb-toc-rail-active]");
  const links = root.querySelectorAll<HTMLElement>("[data-nb-toc-link]");
  if (!nav || !activePath || links.length === 0) return (): void => {};

  const navEl = nav;
  const railPath = activePath;
  const scrollHost = root.closest<HTMLElement>("[data-nb-toc-scroll-host]") ?? root;
  const slugs = Array.from(links, (link): string => link.dataset.nbSlug ?? "");
  const observed = slugs
    .map((slug, index) => ({ el: slug ? document.getElementById(slug) : null, index }))
    .filter((item): item is ObservedHeading => item.el !== null);
  if (observed.length === 0) return (): void => {};

  const indexOfEl = new Map<Element, number>(
    observed.map((item): [Element, number] => [item.el, item.index]),
  );

  let segments: RailSegment[] = [];
  let totalLength = 0;
  let currentIndex = -1;
  let currentLink: HTMLElement | null = null;
  let hasApplied = false;
  let lastNavWidth = -1;
  let lastNavHeight = -1;

  function measureCurve(subPath: string): number {
    railPath.setAttribute("d", subPath);
    return railPath.getTotalLength();
  }

  function buildRail(): void {
    const navRect = navEl.getBoundingClientRect();
    lastNavWidth = navRect.width;
    lastNavHeight = navRect.height;

    const metrics = Array.from(links, (link) => {
      const rect = link.getBoundingClientRect();
      return {
        x: rect.left - navRect.left + 1,
        yTop: rect.top - navRect.top,
        yBot: rect.top - navRect.top + rect.height,
      };
    });

    let d = "";
    const newSegments: RailSegment[] = [];
    let cumulative = 0;
    let prevX = 0;
    let prevYBot = 0;

    for (let i = 0; i < metrics.length; i += 1) {
      const cur = metrics[i];
      if (!cur) continue;

      if (i === 0) {
        d += `M ${cur.x} ${cur.yTop} `;
      } else {
        const prev = metrics[i - 1];
        if (prev && Math.abs(cur.x - prev.x) < 0.5) {
          d += `L ${cur.x} ${cur.yTop} `;
          cumulative += Math.hypot(cur.x - prevX, cur.yTop - prevYBot);
        } else if (prev) {
          const midY = (prev.yBot + cur.yTop) / 2;
          const curve = `C ${prev.x} ${midY}, ${cur.x} ${midY}, ${cur.x} ${cur.yTop} `;
          d += curve;
          cumulative += measureCurve(`M ${prevX} ${prevYBot} ${curve}`);
        }
      }

      const start = cumulative;
      const segLength = Math.abs(cur.yBot - cur.yTop);
      d += `L ${cur.x} ${cur.yBot} `;
      cumulative += segLength;
      newSegments.push({ start, length: segLength });

      prevX = cur.x;
      prevYBot = cur.yBot;
    }

    railPath.setAttribute("d", d);
    segments = newSegments;
    totalLength = cumulative;
  }

  function applyActive(index: number, instant: boolean): void {
    const seg = segments[index];
    if (!seg) return;

    if (instant) {
      railPath.setAttribute("data-initial", "true");
      void railPath.getBoundingClientRect();
    }

    railPath.style.strokeDasharray = `${seg.length} ${totalLength + 1}`;
    railPath.style.strokeDashoffset = `${-seg.start}`;

    if (instant) {
      requestAnimationFrame((): void => {
        railPath.setAttribute("data-ready", "true");
        requestAnimationFrame((): void => {
          railPath.removeAttribute("data-initial");
        });
      });
    }
  }

  function revealActiveLink(link: HTMLElement): void {
    const hostRect = scrollHost.getBoundingClientRect();
    const linkRect = link.getBoundingClientRect();

    if (linkRect.top < hostRect.top + REVEAL_PADDING) {
      scrollHost.scrollTop += linkRect.top - hostRect.top - REVEAL_PADDING;
      return;
    }

    if (linkRect.bottom > hostRect.bottom - REVEAL_PADDING) {
      scrollHost.scrollTop += linkRect.bottom - hostRect.bottom + REVEAL_PADDING;
    }
  }

  function setActive(index: number): void {
    if (index === currentIndex) return;
    currentIndex = index;

    currentLink?.removeAttribute("aria-current");
    const activeLink = links[index] ?? null;
    activeLink?.setAttribute("aria-current", "true");
    currentLink = activeLink;
    if (activeLink) revealActiveLink(activeLink);

    applyActive(index, !hasApplied);
    hasApplied = true;
  }

  const inBand = new Set<number>();
  let observedIndex = 0;
  let atBottom = false;
  let pinnedIndex: number | null = null;
  let pinnedEnteredViewport = false;

  function resolve(): void {
    if (pinnedIndex !== null) {
      setActive(pinnedIndex);
      return;
    }
    setActive(atBottom ? links.length - 1 : observedIndex);
  }

  const spy = new IntersectionObserver(
    (entries): void => {
      for (const entry of entries) {
        const i = indexOfEl.get(entry.target);
        if (i === undefined) continue;
        if (entry.isIntersecting) inBand.add(i);
        else inBand.delete(i);
      }
      if (inBand.size > 0) observedIndex = Math.max(...inBand);
      resolve();
    },
    { rootMargin: `0px 0px -${(1 - READING_BAND) * 100}% 0px`, threshold: 0 },
  );
  observed.forEach((item): void => spy.observe(item.el));

  function updateBottom(): void {
    const scrollEl = document.scrollingElement ?? document.documentElement;
    const maxScroll = scrollEl.scrollHeight - window.innerHeight;
    const next =
      maxScroll > BOTTOM_EPSILON &&
      scrollEl.scrollTop >= maxScroll - BOTTOM_EPSILON;
    if (next !== atBottom) {
      atBottom = next;
      resolve();
    }
  }

  function updateObservedIndex(): void {
    const bandBottom = window.innerHeight * READING_BAND;
    let nextIndex = 0;
    for (const item of observed) {
      if (item.el.getBoundingClientRect().top <= bandBottom) nextIndex = item.index;
      else break;
    }
    observedIndex = nextIndex;
  }

  function releaseStalePin(): void {
    if (pinnedIndex === null) return;
    const slug = slugs[pinnedIndex];
    const heading = slug ? document.getElementById(slug) : null;
    if (!heading) {
      pinnedIndex = null;
      pinnedEnteredViewport = false;
      return;
    }

    const rect = heading.getBoundingClientRect();
    const inViewport = rect.bottom >= 0 && rect.top <= window.innerHeight;
    if (inViewport) {
      pinnedEnteredViewport = true;
      return;
    }

    if (pinnedEnteredViewport) {
      pinnedIndex = null;
      pinnedEnteredViewport = false;
    }
  }

  let ticking = false;
  function onScroll(): void {
    if (ticking) return;
    ticking = true;
    requestAnimationFrame((): void => {
      updateObservedIndex();
      updateBottom();
      releaseStalePin();
      resolve();
      ticking = false;
    });
  }

  let layoutRaf = 0;
  let railDirty = false;

  function flushLayoutChange(): void {
    layoutRaf = 0;
    if (railDirty) {
      railDirty = false;
      buildRail();
    }
    updateObservedIndex();
    updateBottom();
    releaseStalePin();
    resolve();
    if (currentIndex >= 0) {
      applyActive(currentIndex, true);
      const activeLink = links[currentIndex];
      if (activeLink) revealActiveLink(activeLink);
    }
  }

  function scheduleLayoutChange(rebuildRail: boolean): void {
    if (rebuildRail) railDirty = true;
    if (layoutRaf !== 0) return;
    layoutRaf = requestAnimationFrame(flushLayoutChange);
  }

  const controller = new AbortController();

  navEl.addEventListener(
    "click",
    (event: MouseEvent): void => {
      if (event.defaultPrevented || event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
      const link = event.target instanceof Element ? event.target.closest<HTMLElement>("[data-nb-toc-link]") : null;
      if (!link) return;
      const slug = link.dataset.nbSlug ?? "";
      const i = slugs.indexOf(slug);
      if (i === -1) return;
      pinnedIndex = i;
      const heading = slug ? document.getElementById(slug) : null;
      const rect = heading?.getBoundingClientRect();
      pinnedEnteredViewport = Boolean(rect && rect.bottom >= 0 && rect.top <= window.innerHeight);
      resolve();
    },
    { signal: controller.signal },
  );

  function releasePin(): void {
    if (pinnedIndex === null) return;
    pinnedIndex = null;
    pinnedEnteredViewport = false;
    resolve();
  }

  const NAV_KEYS = new Set([
    "ArrowUp",
    "ArrowDown",
    "PageUp",
    "PageDown",
    "Home",
    "End",
    " ",
    "Spacebar",
  ]);
  window.addEventListener("wheel", releasePin, {
    passive: true,
    signal: controller.signal,
  });
  window.addEventListener("touchmove", releasePin, {
    passive: true,
    signal: controller.signal,
  });
  window.addEventListener(
    "keydown",
    (event: KeyboardEvent): void => {
      if (NAV_KEYS.has(event.key)) releasePin();
    },
    { signal: controller.signal },
  );

  window.addEventListener("scroll", onScroll, {
    passive: true,
    signal: controller.signal,
  });
  window.addEventListener(
    "resize",
    (): void => {
      scheduleLayoutChange(false);
    },
    {
      passive: true,
      signal: controller.signal,
    },
  );

  buildRail();
  updateObservedIndex();
  updateBottom();
  resolve();

  const ro = new ResizeObserver((entries): void => {
    const box = entries[0]?.contentRect;
    if (box && Math.abs(box.width - lastNavWidth) < 0.5 && Math.abs(box.height - lastNavHeight) < 0.5) {
      return;
    }
    scheduleLayoutChange(true);
  });
  ro.observe(navEl);

  return (): void => {
    if (layoutRaf !== 0) cancelAnimationFrame(layoutRaf);
    controller.abort();
    ro.disconnect();
    spy.disconnect();
  };
}

mount("[data-nb-toc]", initToc);
