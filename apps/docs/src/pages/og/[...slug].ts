import type { APIRoute, GetStaticPaths } from "astro";
import { getOgImagePages } from "@cloudflare/nimbus-docs/runtime";
import { assertOgCovered, eyebrowFor, renderOgCard, type OgCard } from "./_og-card";

export const getStaticPaths: GetStaticPaths = async () => {
  const pages = await getOgImagePages();
  return Object.entries(pages).map(([slug, page]) => ({
    params: { slug },
    props: {
      card: {
        eyebrow: eyebrowFor(page.entry.id),
        title: page.title,
        description: page.description ?? "",
      },
      context: page.entry.id,
    },
  }));
};

export const GET: APIRoute<{ card: OgCard; context: string }> = async ({ props }) => {
  const { card, context } = props;
  assertOgCovered(`${card.eyebrow ?? ""}${card.title}${card.description ?? ""}`, context);
  return new Response(await renderOgCard(card), {
    headers: { "Content-Type": "image/png" },
  });
};
