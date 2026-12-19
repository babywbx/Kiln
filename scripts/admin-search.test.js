import assert from "node:assert/strict";
import test from "node:test";

import {
  buildSearchIndex,
  distanceWithinTwo,
  normalizeSearch,
  searchIndex,
  searchIndexSync,
} from "../modules/httpserver/admin/assets/core/search.js";

const refBuf = new Uint16Array(32 * 32);

function referenceDistance(a, b) {
  const aLen = a.length;
  const bLen = b.length;
  const stride = bLen + 1;
  for (let i = 0; i <= aLen; i += 1) refBuf[i * stride] = i;
  for (let j = 0; j <= bLen; j += 1) refBuf[j] = j;
  for (let i = 1; i <= aLen; i += 1) {
    const aCode = a.charCodeAt(i - 1);
    const aPrev = i > 1 ? a.charCodeAt(i - 2) : -1;
    const row = i * stride;
    const prevRow = (i - 1) * stride;
    const oldRow = (i - 2) * stride;
    for (let j = 1; j <= bLen; j += 1) {
      const bCode = b.charCodeAt(j - 1);
      const cost = aCode === bCode ? 0 : 1;
      let value = Math.min(refBuf[prevRow + j] + 1, refBuf[row + j - 1] + 1, refBuf[prevRow + j - 1] + cost);
      if (i > 1 && j > 1 && aCode === b.charCodeAt(j - 2) && aPrev === bCode) {
        value = Math.min(value, refBuf[oldRow + j - 2] + 1);
      }
      refBuf[row + j] = value;
    }
  }
  return refBuf[aLen * stride + bLen];
}

function createSeededRandom(seed) {
  let state = seed >>> 0;
  return () => {
    state = (state + 0x6d2b79f5) >>> 0;
    let z = Math.imul(state ^ (state >>> 15), 1 | state);
    z = (z + Math.imul(z ^ (z >>> 7), 61 | z)) ^ z;
    return ((z ^ (z >>> 14)) >>> 0) / 4294967296;
  };
}

const channels = [
  { id: "channel-uhd", title: "翡翠臺 4K", group: "Entertainment" },
  { id: "channel-news", title: "新聞台", group: "News" },
  { id: "chongqing", title: "重庆卫视", group: "Regional" },
  { id: "xiamen", title: "厦门综合", group: "Regional" },
  { id: "plain", title: "Sports HD", group: "Sports" },
];

const index = await buildSearchIndex(channels);

async function ids(query) {
  return (await searchIndex(index, query)).map((item) => item.id);
}

test("matches Mandarin pinyin regardless of separators", async () => {
  for (const query of ["feicuitai", "fei cui tai", "fei'cui'tai", "FEI-CUI-TAI", "fei.cui.tai"]) {
    assert.equal((await ids(query))[0], "channel-uhd", `query ${query} should reach the channel`);
  }
});

test("matches pinyin initials", async () => {
  assert.equal((await ids("fct"))[0], "channel-uhd");
  assert.equal((await ids("cqws"))[0], "chongqing");
});

test("matches Cantonese jyutping", async () => {
  assert.equal((await ids("feiceoitoi"))[0], "channel-uhd");
  assert.equal((await ids("fei ceoi toi"))[0], "channel-uhd");
});

test("bridges simplified and traditional forms", async () => {
  assert.equal((await ids("翡翠台"))[0], "channel-uhd");
  assert.equal((await ids("翡翠臺"))[0], "channel-uhd");
  assert.equal((await ids("新闻台"))[0], "channel-news");
});

test("resolves heteronyms to every common reading", async () => {
  assert.equal((await ids("chongqing"))[0], "chongqing");
  assert.equal((await ids("zhongqing"))[0], "chongqing");
  assert.equal((await ids("xiamen"))[0], "xiamen");
  assert.equal((await ids("shamen"))[0], "xiamen");
});

test("tolerates a transposed or dropped letter", async () => {
  assert.equal((await ids("feicuitia"))[0], "channel-uhd");
  assert.equal((await ids("feicutai"))[0], "channel-uhd");
});

test("still matches plain latin titles and ids", async () => {
  assert.equal((await ids("sports"))[0], "plain");
  assert.equal((await ids("channel-news"))[0], "channel-news");
});

test("returns every channel for an empty query", async () => {
  assert.equal((await ids("")).length, channels.length);
  assert.equal((await ids("   ")).length, channels.length);
});

test("drops results that match nothing", async () => {
  assert.deepEqual(await ids("zzzzzqqqqq"), []);
});

test("counts an adjacent transposition as one edit", () => {
  assert.equal(distanceWithinTwo("feicuitia", "feicuitai"), 1);
  assert.equal(distanceWithinTwo("zhongqing", "zhonqging"), 1);
  assert.equal(distanceWithinTwo("abcdef", "abdcef"), 1);
});

test("agrees with a full-matrix Damerau-Levenshtein and never exceeds the sentinel", () => {
  const edgePairs = [
    ["", ""],
    ["", "a"],
    ["a", ""],
    ["a", "a"],
    ["a", "b"],
    ["ab", "ba"],
    ["abcd", "badc"],
    ["abcd", "abcdefg"],
    ["翡翠台", "翡翠臺"],
    ["翡翠台4k", "翡翠4k台"],
  ];
  for (const [a, b] of edgePairs) {
    const got = distanceWithinTwo(a, b);
    if (!a || !b) {
      assert.equal(got, 3);
      continue;
    }
    const want = referenceDistance(a, b);
    assert.ok(got <= 3);
    assert.equal(got, want <= 2 ? want : 3, `${a} vs ${b}`);
  }

  const rand = createSeededRandom(0x4b696c6e);
  const alphabets = ["abcde", "ab翡翠台"];
  for (let round = 0; round < 4000; round += 1) {
    const alphabet = alphabets[round & 1];
    const aLen = 1 + Math.floor(rand() * 10);
    const bLen = 1 + Math.floor(rand() * 10);
    let a = "";
    let b = "";
    for (let i = 0; i < aLen; i += 1) a += alphabet[Math.floor(rand() * alphabet.length)];
    for (let j = 0; j < bLen; j += 1) b += alphabet[Math.floor(rand() * alphabet.length)];
    const got = distanceWithinTwo(a, b);
    const want = referenceDistance(a, b);
    assert.ok(got <= 3, `${a} vs ${b} returned ${got}, breaking the sentinel contract`);
    assert.equal(got, want <= 2 ? want : 3, `${a} vs ${b}`);
  }
});

test("normalizes punctuation and width to a single form", () => {
  assert.equal(normalizeSearch("  Fei'Cui  Tai! "), "fei cui tai");
  assert.equal(normalizeSearch("ＴＶ－４Ｋ"), "tv 4k");
});

test("synchronous search matches async search once index tables are loaded", async () => {
  for (const query of ["feicuitai", "fct", "重庆", "新聞台", "feicuitia", ""]) {
    const syncIDs = searchIndexSync(index, query).map((item) => item.id);
    assert.deepEqual(syncIDs, await ids(query), `sync parity failed for ${query}`);
  }
});
