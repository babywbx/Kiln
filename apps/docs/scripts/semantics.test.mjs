import assert from "node:assert/strict";
import { open, readFile, readdir } from "node:fs/promises";
import test from "node:test";
import worker from "../worker/index.js";

const distUrl = new URL("../dist/", import.meta.url);
const sourceUrl = new URL("../src/content/docs/", import.meta.url);
const PNG_SIGNATURE = Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);

const pageCache = new Map();
let sourceDocsPromise = null;

function readPage(path) {
  let pending = pageCache.get(path);
  if (!pending) {
    pending = readFile(new URL(path, distUrl), "utf8");
    pageCache.set(path, pending);
  }
  return pending;
}

async function readPngHeader(path) {
  const handle = await open(new URL(path, distUrl), "r");
  try {
    const header = Buffer.allocUnsafe(8);
    const { bytesRead } = await handle.read(header, 0, 8, 0);
    return header.subarray(0, bytesRead);
  } finally {
    await handle.close();
  }
}

function sourceDocuments() {
  sourceDocsPromise ??= (async () => {
    const paths = await readdir(sourceUrl, { recursive: true });
    return Promise.all(
      paths
        .filter((path) => path.endsWith(".mdx"))
        .map(async (path) => [path, await readFile(new URL(path, sourceUrl), "utf8")]),
    );
  })();
  return sourceDocsPromise;
}

function tags(html, name) {
  return html.match(new RegExp(`<${name}\\b[^>]*>`, "gi")) ?? [];
}

function attrs(tag) {
  return Object.fromEntries(
    [...tag.matchAll(/([:\w-]+)=(?:"([^"]*)"|'([^']*)')/g)].map((match) => [
      match[1],
      match[2] ?? match[3],
    ]),
  );
}

function metaContent(html, attribute, value) {
  return tags(html, "meta")
    .map(attrs)
    .find((attributes) => attributes[attribute] === value)?.content;
}

function links(html, rel) {
  return tags(html, "link")
    .map(attrs)
    .filter((attributes) => attributes.rel === rel);
}

function jsonLd(html) {
  return [...html.matchAll(/<script\b[^>]*type="application\/ld\+json"[^>]*>([\s\S]*?)<\/script>/gi)]
    .map((match) => JSON.parse(match[1]));
}

test("landing and 404 pages expose the skip-link target", async () => {
  await Promise.all(
    ["index.html", "en/index.html", "404.html"].map(async (page) => {
      const html = await readPage(page);
      assert.match(html, /<a\b[^>]*href="#main-content"/);
      assert.match(html, /<main\b[^>]*id="main-content"/);
    }),
  );
});

test("the Worker respects explicit language choices and keeps redirects private", async () => {
  const env = { ASSETS: { fetch: () => new Response("page") } };
  const home = (headers) => worker.fetch(new Request("https://kiln.test/", { headers }), env);
  const english = { "accept-language": "en-US,zh-CN;q=0.5" };
  const redirect = await home(english);
  assert.equal(redirect.status, 302);
  assert.equal(redirect.headers.get("location"), "/en/");
  assert.equal(redirect.headers.get("cache-control"), "no-store");
  assert.match(redirect.headers.get("vary"), /Cookie/i);
  for (const headers of [{ cookie: "lang=zh" }, { "sec-fetch-site": "same-origin" }]) {
    const response = await home({ ...english, ...headers });
    assert.equal(response.status, 200);
    assert.match(response.headers.get("set-cookie"), /^lang=zh;/);
    assert.equal(await response.text(), "page");
  }
});

test("English pages emit English social and structured metadata", async () => {
  await Promise.all(
    ["en/index.html", "en/guide/variants/index.html"].map(async (page) => {
      const html = await readPage(page);
      const ld = jsonLd(html);
      assert.equal(attrs(tags(html, "html")[0]).lang, "en");
      assert.equal(metaContent(html, "property", "og:locale"), "en_US");
      assert.equal(metaContent(html, "property", "og:image:alt"), "Kiln documentation preview");
      assert.equal(metaContent(html, "name", "twitter:image:alt"), "Kiln documentation preview");
      assert.ok(ld.length > 0);
      assert.ok(ld.every((entry) => entry.inLanguage === "en"));
    }),
  );
});

test("Chinese pages retain Chinese social and structured metadata", async () => {
  const html = await readPage("index.html");
  const ld = jsonLd(html);
  assert.equal(attrs(tags(html, "html")[0]).lang, "zh-CN");
  assert.equal(metaContent(html, "property", "og:locale"), "zh_CN");
  assert.equal(metaContent(html, "property", "og:image:alt"), "Kiln 文档预览");
  assert.equal(metaContent(html, "name", "twitter:image:alt"), "Kiln 文档预览");
  assert.ok(ld.length > 0);
  assert.ok(ld.every((entry) => entry.inLanguage === "zh-CN"));
});

test("search combobox exposes a name, focus indicator, and live status", async () => {
  const html = await readPage("index.html");
  const combobox = tags(html, "input")
    .map(attrs)
    .find((attributes) => attributes.role === "combobox");
  assert.equal(combobox?.["aria-label"], "搜索文档");
  assert.match(combobox?.class ?? "", /(?:^|\s)focus-visible:outline-2(?:\s|$)/);

  const statusTag = tags(html, "p").find((tag) => /\bdata-search-empty(?:\s|=|>)/.test(tag));
  const status = attrs(statusTag ?? "");
  assert.equal(status?.role, "status");
  assert.equal(status?.["aria-live"], "polite");
  assert.equal(status?.["aria-atomic"], "true");
});

test("404 is noindex without canonical or language alternates", async () => {
  const html = await readPage("404.html");
  assert.equal(metaContent(html, "name", "robots"), "noindex");
  assert.equal(metaContent(html, "property", "og:url"), undefined);
  assert.equal(jsonLd(html).length, 0);
  assert.equal(links(html, "canonical").length, 0);
  assert.equal(links(html, "alternate").filter((link) => "hreflang" in link).length, 0);
});

test("published documentation does not pin a concrete commit", async () => {
  for (const [path, source] of await sourceDocuments()) {
    assert.doesNotMatch(source, /`(?=[0-9a-f]{7,40}`)(?=[0-9a-f]*[a-f])[0-9a-f]{7,40}`/i, path);
  }
});

test("each published page has matching Markdown, source and social image URLs", async () => {
  const [corpus, docs] = await Promise.all([readPage("llms-full.txt"), sourceDocuments()]);
  await Promise.all(
    docs.map(async ([path]) => {
      const slug = path.replace(/(?:^|\/)index\.mdx$|\.mdx$/, "");
      const [html, markdown, mdxSource] = await Promise.all([
        readPage(`${slug}/index.html`),
        readPage(`${slug}/index.md`),
        readPage(`${slug}/index.mdx`),
      ]);
      const alternate = links(html, "alternate").find((link) => link.type === "text/markdown");
      const markdownUrl = new URL(alternate.href);
      const imageUrl = new URL(metaContent(html, "property", "og:image"));
      assert.equal(markdownUrl.pathname, `/${slug}/index.md`);
      assert.equal(imageUrl.pathname, `/og/${slug}.png`);
      assert.ok(corpus.includes(markdownUrl.href), path);
      assert.ok(markdown.includes(new URL("index.mdx", markdownUrl).href), path);
      assert.ok(mdxSource.startsWith("---\n"), path);
      const header = await readPngHeader(`.${imageUrl.pathname}`);
      assert.ok(header.equals(PNG_SIGNATURE), path);
    }),
  );
});

test("agent discovery points to the published index and overview", async () => {
  const [index, indexMd] = await Promise.all([readPage("llms.txt"), readPage("index.md")]);
  await Promise.all([
    ...["guide", "start", "reference", "en"].map(async (section) => {
      assert.ok(index.includes(`/${section}/llms.txt`));
      assert.match(await readPage(`${section}/llms.txt`), /\/index\.md\)/);
    }),
    ...["ard", "ai-catalog"].map(async (doc) => {
      const { entries } = JSON.parse(await readPage(`.well-known/${doc}.json`));
      const urls = entries.map((entry) => new URL(entry.url).pathname);
      assert.ok(urls.includes("/llms.txt"));
      assert.ok(urls.includes("/index.md"));
    }),
  ]);
  assert.equal(indexMd, index);
});
