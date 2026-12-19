const BASE64 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
const DIGITS = new Int8Array(128).fill(-1);
for (let i = 0; i < BASE64.length; i += 1) DIGITS[BASE64.charCodeAt(i)] = i;

const CJK_FIRST = 0x4e00;
const VARIANT_LIMIT = 16;
const ASCII_RE = /^[\x00-\x7f]*$/;
const ASCII_ALNUM_RE = /^[A-Za-z0-9]+$/;
const titleCollator = new Intl.Collator("zh-Hans");

let tablesPromise;
let loadedTables = null;
let dpCap = 64;
let dpRow0 = new Uint16Array(dpCap);
let dpRow1 = new Uint16Array(dpCap);
let dpRow2 = new Uint16Array(dpCap);

function ensureDpCapacity(needed) {
  if (needed <= dpCap) return;
  while (dpCap < needed) dpCap *= 2;
  dpRow0 = new Uint16Array(dpCap);
  dpRow1 = new Uint16Array(dpCap);
  dpRow2 = new Uint16Array(dpCap);
}

function forEachDecoded(encoded, accumulate, visit) {
  let running = 0;
  let value = 0;
  let shift = 0;
  for (let i = 0; i < encoded.length; i += 1) {
    const code = encoded.charCodeAt(i);
    const digit = code < 128 ? DIGITS[code] : -1;
    if (digit < 0) continue;
    value |= (digit & 31) << shift;
    if (digit & 32) {
      shift += 5;
      continue;
    }
    running = accumulate ? running + value : value;
    visit(running);
    value = 0;
    shift = 0;
  }
}

function decodeValues(encoded, accumulate) {
  const values = [];
  forEachDecoded(encoded, accumulate, (v) => values.push(v));
  return values;
}

function invert(source) {
  const table = new Map();
  for (const [reading, encoded] of Object.entries(source)) {
    forEachDecoded(encoded, true, (code) => {
      const existing = table.get(code);
      if (existing) existing.push(reading);
      else table.set(code, [reading]);
    });
  }
  return table;
}

function tables() {
  if (!tablesPromise) {
    tablesPromise = import("../data/romanize.js").then(({ PINYIN, JYUTPING, SIMPLIFY }) => {
      const codes = decodeValues(SIMPLIFY[0], true);
      const targets = decodeValues(SIMPLIFY[1], false);
      const simplify = new Map();
      for (let i = 0; i < codes.length; i += 1) simplify.set(codes[i], targets[i] + CJK_FIRST);
      loadedTables = { pinyin: invert(PINYIN), jyutping: invert(JYUTPING), simplify };
      return loadedTables;
    });
  }
  return tablesPromise;
}

export function normalizeSearch(value) {
  const str = String(value ?? "");
  if (ASCII_RE.test(str)) return str.toLowerCase().replace(/[^a-z0-9]+/g, " ").trim();
  return str
    .normalize("NFKC")
    .toLocaleLowerCase("zh-Hans")
    .replace(/[̀-ͯ]/g, "")
    .replace(/[^\p{L}\p{N}]+/gu, " ")
    .trim();
}

function countNonAscii(value) {
  let count = 0;
  for (let i = 0; i < value.length; i += 1) if (value.charCodeAt(i) >= 128) count += 1;
  return count;
}

function uniqueInitials(readings) {
  if (readings.length <= 1) return readings[0]?.[0] ? [readings[0][0]] : [];
  const out = [];
  for (let i = 0; i < readings.length; i += 1) {
    const ch = readings[i][0];
    if (ch && !out.includes(ch)) out.push(ch);
  }
  return out;
}

function uniqueStrings(...lists) {
  const seen = new Set();
  const out = [];
  for (let i = 0; i < lists.length; i += 1) {
    const list = lists[i];
    for (let j = 0; j < list.length; j += 1) {
      const value = list[j];
      if (value && !seen.has(value)) {
        seen.add(value);
        out.push(value);
      }
    }
  }
  return out;
}

function romanize(text, table, simplify) {
  const groups = [];
  let latin = "";
  const flush = () => {
    if (!latin) return;
    const raw = latin;
    latin = "";
    const clean = ASCII_ALNUM_RE.test(raw) ? raw.toLowerCase() : normalizeSearch(raw);
    if (!clean) return;
    const joined = clean.includes(" ") ? clean.replaceAll(" ", "") : clean;
    groups.push({ spaced: [clean], joined: [joined], initials: [joined[0]], han: false });
  };
  for (const character of text) {
    const code = character.charCodeAt(0);
    if (code >= 128) {
      const cp = character.codePointAt(0);
      const readings = table.get(cp) ?? table.get(simplify.get(cp) ?? -1) ?? null;
      if (readings) {
        flush();
        groups.push({ spaced: readings, joined: readings, initials: uniqueInitials(readings), han: true });
        continue;
      }
    }
    if (code <= 32 ? (code === 32 || (code >= 9 && code <= 13)) : /\s/u.test(character)) {
      flush();
      continue;
    }
    latin += character;
  }
  flush();
  return groups;
}

function expand(groups, key, separator) {
  if (groups.length === 0) return [];
  let variants = [""];
  for (let g = 0; g < groups.length; g += 1) {
    const choices = groups[g][key];
    const next = [];
    for (let i = 0; i < variants.length && next.length < VARIANT_LIMIT; i += 1) {
      const prefix = variants[i];
      for (let j = 0; j < choices.length && next.length < VARIANT_LIMIT; j += 1) {
        next.push(prefix && separator ? `${prefix}${separator}${choices[j]}` : `${prefix}${choices[j]}`);
      }
    }
    variants = next;
  }
  return variants;
}

function simplifyText(text, simplify) {
  if (ASCII_RE.test(text)) return text;
  let out = "";
  let changed = false;
  for (const character of text) {
    const mapped = simplify.get(character.codePointAt(0));
    if (mapped === undefined) out += character;
    else {
      out += String.fromCodePoint(mapped);
      changed = true;
    }
  }
  return changed ? out : text;
}

function romanizedForms(text, table, simplify) {
  const groups = romanize(text, table, simplify);
  if (groups.length === 0) return { spaced: [], joined: [], initials: [] };
  const han = groups.filter((group) => group.han);
  const partialHan = han.length > 0 && han.length < groups.length;
  return {
    spaced: expand(groups, "spaced", " "),
    joined: partialHan ? uniqueStrings(expand(groups, "joined", ""), expand(han, "joined", "")) : expand(groups, "joined", ""),
    initials: partialHan ? uniqueStrings(expand(groups, "initials", ""), expand(han, "initials", "")) : expand(groups, "initials", ""),
  };
}

export async function buildSearchIndex(items) {
  const { pinyin, jyutping, simplify } = await tables();
  return items.map((item) => {
    const source = [item.title, item.id, item.group, ...(item.search_aliases ?? [])].filter(Boolean).join(" ");
    const text = normalizeSearch(source);
    const simplifiedSource = simplifyText(source, simplify);
    const simplified = simplifiedSource === source ? text : normalizeSearch(simplifiedSource);
    const compact = text.includes(" ") ? text.replaceAll(" ", "") : text;
    const simplifiedCompact = simplified === text ? compact : simplified.replaceAll(" ", "");
    const hasNonAscii = !ASCII_RE.test(source);
    const py = hasNonAscii ? romanizedForms(source, pinyin, simplify) : { spaced: text ? [text] : [], joined: compact ? [compact] : [], initials: [] };
    const jy = hasNonAscii ? romanizedForms(source, jyutping, simplify) : { spaced: [], joined: [], initials: [] };
    const initials = hasNonAscii ? uniqueStrings(py.initials, jy.initials) : romanizedForms(source, pinyin, simplify).initials;
    const spaced = uniqueStrings(py.spaced, jy.spaced);
    const joined = uniqueStrings(py.joined, jy.joined);
    const fields = uniqueStrings([text, simplified], spaced);
    const compactFields = uniqueStrings([compact, simplifiedCompact], joined);
    const tokens = uniqueStrings(...fields.map((field) => field.split(" ")));
    const fuzzyTokens = uniqueStrings(tokens, compactFields);
    const fuzzyNonAscii = Uint16Array.from(fuzzyTokens, countNonAscii);
    return { item, text, simplified, compact, simplifiedCompact, spaced, joined, initials, fields, compactFields, tokens, fuzzyTokens, fuzzyNonAscii };
  });
}

// Transposition reads row i-2; keep three rows.
export function distanceWithinTwo(a, b) {
  if (!a || !b) return 3;
  const aLen = a.length;
  const bLen = b.length;
  if (Math.abs(aLen - bLen) > 2) return 3;
  if (a === b) return 0;
  ensureDpCapacity(bLen + 1);
  let older = dpRow0;
  let previous = dpRow1;
  let current = dpRow2;
  for (let j = 0; j <= bLen; j += 1) previous[j] = j;
  for (let i = 1; i <= aLen; i += 1) {
    current[0] = i;
    let rowMin = i;
    const aCode = a.charCodeAt(i - 1);
    const aPrev = i > 1 ? a.charCodeAt(i - 2) : -1;
    for (let j = 1; j <= bLen; j += 1) {
      const bCode = b.charCodeAt(j - 1);
      let next = previous[j - 1] + (aCode === bCode ? 0 : 1);
      if (current[j - 1] + 1 < next) next = current[j - 1] + 1;
      if (previous[j] + 1 < next) next = previous[j] + 1;
      if (i > 1 && j > 1 && aCode === b.charCodeAt(j - 2) && aPrev === bCode && older[j - 2] + 1 < next) {
        next = older[j - 2] + 1;
      }
      current[j] = next;
      if (next < rowMin) rowMin = next;
    }
    if (rowMin > 2) return 3;
    const swap = older;
    older = previous;
    previous = current;
    current = swap;
  }
  return previous[bLen] <= 2 ? previous[bLen] : 3;
}

function scoreDocument(doc, query, queryCompact, queryNonAscii, queryRomanized) {
  if (!query) return 1;
  const { fields, compactFields, tokens, initials, fuzzyTokens, fuzzyNonAscii } = doc;
  if (fields.includes(query) || compactFields.includes(queryCompact)) return 100;
  if (fields.some((f) => f.startsWith(query)) || compactFields.some((f) => f.startsWith(queryCompact))) return 82;
  if (tokens.some((t) => t.startsWith(query))) return 72;
  if (compactFields.some((f) => f.includes(queryCompact))) return 60;
  if (initials.some((f) => f.startsWith(queryCompact))) return 56;
  if (queryRomanized.length > 0 && compactFields.some((f) => queryRomanized.some((r) => f.includes(r)))) return 54;
  const qLen = queryCompact.length;
  if (qLen >= 4) {
    let best = 3;
    for (let i = 0; i < fuzzyTokens.length; i += 1) {
      const token = fuzzyTokens[i];
      if (best === 1) {
        if (token === queryCompact) { best = 0; break; }
        continue;
      }
      if (Math.abs(qLen - token.length) >= best || Math.abs(queryNonAscii - fuzzyNonAscii[i]) >= best) continue;
      const dist = distanceWithinTwo(queryCompact, token);
      if (dist < best) {
        best = dist;
        if (best === 0) break;
      }
    }
    if (best <= 2) return 42 - best * 8;
  }
  return 0;
}

function runSearch(index, rawQuery, limit, activeTables) {
  const query = normalizeSearch(rawQuery);
  if (!query) return index.slice(0, limit).map(({ item }) => item);
  const queryCompact = query.includes(" ") ? query.replaceAll(" ", "") : query;
  const queryNonAscii = countNonAscii(queryCompact);
  const queryRomanized = queryNonAscii > 0 && activeTables
    ? uniqueStrings(
        romanizedForms(rawQuery, activeTables.pinyin, activeTables.simplify).joined,
        romanizedForms(rawQuery, activeTables.jyutping, activeTables.simplify).joined,
      ).filter((form) => form !== queryCompact)
    : [];
  const matches = [];
  for (let i = 0; i < index.length; i += 1) {
    const score = scoreDocument(index[i], query, queryCompact, queryNonAscii, queryRomanized);
    if (score > 0) matches.push({ item: index[i].item, score });
  }
  matches.sort((a, b) => b.score - a.score || titleCollator.compare(String(a.item.title), String(b.item.title)));
  return matches.slice(0, limit).map(({ item }) => item);
}

export function searchIndexSync(index, rawQuery, limit = 50) {
  return runSearch(index, rawQuery, limit, loadedTables);
}

export async function searchIndex(index, rawQuery, limit = 50) {
  const query = normalizeSearch(rawQuery);
  if (!query) return index.slice(0, limit).map(({ item }) => item);
  return runSearch(index, rawQuery, limit, loadedTables || await tables());
}
