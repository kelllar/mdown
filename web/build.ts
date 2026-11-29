/* Builds the site into web/dist: one hashed, minified bundle for the app, the
   local tools split into their own chunk, and the static pages copied as is.

     bun run build.ts          # once
     bun run build.ts --watch  # rebuild on change */
import { cpSync, existsSync, mkdirSync, readFileSync, rmSync, statSync, watch, writeFileSync } from "node:fs";
import { join, resolve } from "node:path";

const WEB = import.meta.dir;
const ROOT = resolve(WEB, "..");
const DIST = join(WEB, "dist");
const DONATE_TITLE = "Support mdown.cc · tip jar";
const DONATE_DESC = "Leave a tip to keep mdown.cc free, ad-free and account-free. One-off, any amount, no sign-up.";

async function build(): Promise<void> {
  const started = performance.now();
  rmSync(DIST, { recursive: true, force: true });
  mkdirSync(join(DIST, "assets"), { recursive: true });

  // React's API, Preact's runtime: the same components at a tenth of the
  // weight. MDOWN_REACT=1 ships real React instead.
  const usePreact = process.env.MDOWN_REACT !== "1";
  const alias: Record<string, string> = {
    react: "preact/compat",
    "react-dom": "preact/compat",
    "react-dom/client": "preact/compat/client",
    "react/jsx-runtime": "preact/jsx-runtime",
    "react/jsx-dev-runtime": "preact/jsx-runtime",
  };
  const preactPlugin: import("bun").BunPlugin = {
    name: "react-to-preact",
    setup(b) {
      // every compat import (ours and preact's own) lands on one file, so
      // compat is bundled once, not twice
      const compat = join(WEB, "node_modules/preact/compat/dist/compat.module.js");
      b.onResolve({ filter: /^preact\/compat$/ }, () => ({ path: compat }));
      b.onResolve({ filter: /^react(-dom)?(\/.*)?$/ }, (args) => {
        const to = alias[args.path];
        if (to === "preact/compat") return { path: compat };
        return to ? { path: Bun.resolveSync(to, WEB) } : undefined;
      });
    },
  };

  const result = await Bun.build({
    plugins: usePreact ? [preactPlugin] : [],
    entrypoints: [join(WEB, "src/main.tsx")],
    // the fonts are plain files in assets/fonts, served as they are
    external: ["/assets/fonts/*"],
    outdir: join(DIST, "assets"),
    target: "browser",
    format: "esm",
    splitting: true,
    minify: true,
    sourcemap: "none",
    naming: { entry: "app-[hash].[ext]", chunk: "chunk-[hash].[ext]", asset: "[name]-[hash].[ext]" },
    define: { "process.env.NODE_ENV": '"production"' },
  });
  if (!result.success) {
    for (const log of result.logs) console.error(log);
    throw new Error("build failed");
  }
  const files = result.outputs.map((o) => o.path.slice(join(DIST, "assets").length + 1));
  const js = files.find((f) => /^app-.*\.js$/.test(f));
  const css = files.find((f) => f.endsWith(".css"));
  if (!js || !css) throw new Error("missing entry output: " + files.join(", "));

  const template = readFileSync(join(WEB, "index.html"), "utf8");
  const shell = (extraHead = "") =>
    template
      .replace("<!--CSS-->", `<link rel="stylesheet" href="assets/${css}">`)
      .replace("<!--PRELOAD-->", `<link rel="modulepreload" href="assets/${js}">${extraHead}`)
      .replace("<!--JS-->", `<script type="module" src="assets/${js}"></script>`);
  writeFileSync(join(DIST, "index.html"), tidyHtml(shell()));
  // the tip page is the same app, opened on the donate view; a <base> keeps
  // relative asset paths right if a host serves it as /donate/
  writeFileSync(
    join(DIST, "donate.html"),
    tidyHtml(shell())
      .replace(/<title>[^<]*<\/title>/, `<title>${DONATE_TITLE}</title>`)
      .replace(/<link rel="canonical" href="[^"]*">/, '<link rel="canonical" href="https://mdown.cc/donate">')
      .replace(/<meta property="og:url" content="[^"]*">/, '<meta property="og:url" content="https://mdown.cc/donate">')
      .replace(/<meta property="og:title" content="[^"]*">/, `<meta property="og:title" content="${DONATE_TITLE}">`)
      .replace(/<meta name="twitter:title" content="[^"]*">/, `<meta name="twitter:title" content="${DONATE_TITLE}">`)
      .replace(/<meta name="description" content="[^"]*">/, `<meta name="description" content="${DONATE_DESC}">`)
      .replace(/<meta property="og:description" content="[^"]*">/, `<meta property="og:description" content="${DONATE_DESC}">`)
      .replace(/<meta name="twitter:description" content="[^"]*">/, `<meta name="twitter:description" content="${DONATE_DESC}">`)
      // the homepage FAQ belongs to the homepage only
      .replace(/<script type="application\/ld\+json">[\s\S]*?<\/script>\n?/, ""),
  );

  // static pages and the files they use
  for (const page of ["404.html", "terms.html", "status.html", "updates.html", "api.html", "sources.html"]) {
    if (existsSync(join(ROOT, page))) writeFileSync(join(DIST, page), tidyHtml(readFileSync(join(ROOT, page), "utf8")));
  }
  for (const file of ["robots.txt", "sitemap.xml", "llms.txt", "manifest.webmanifest", "favicon.ico", "_headers"]) {
    if (existsSync(join(ROOT, file))) cpSync(join(ROOT, file), join(DIST, file));
  }
  // the static pages' stylesheet and script, minified like the app
  const extra = await Bun.build({
    entrypoints: [join(ROOT, "assets/app.css"), join(ROOT, "assets/nav.js")],
    external: ["/assets/fonts/*"],
    outdir: join(DIST, "assets"),
    minify: true,
    naming: "[name].[ext]",
  });
  if (!extra.success) throw new Error("static asset build failed");
  for (const asset of ["favicon.svg", "apple-touch-icon.png", "icon-180.png", "icon-192.png",
    "icon-512.png", "og-card.png", "api-policy.pdf", "vendor", "fonts"]) {
    const from = join(ROOT, "assets", asset);
    if (existsSync(from)) cpSync(from, join(DIST, "assets", asset), { recursive: true });
  }
  const size = (f: string) => (statSync(join(DIST, "assets", f)).size / 1024).toFixed(1) + " KB";
  console.log(`built in ${Math.round(performance.now() - started)} ms: ${js} ${size(js)}, ${css} ${size(css)}, ${files.length} files`);
}

/** no comments, no indentation, inline scripts minified: the page is for browsers */
function tidyHtml(html: string): string {
  const js = new Bun.Transpiler({ loader: "js", minifyWhitespace: true });
  return html
    // the tip page lives at /donate (GitHub Pages serves donate.html there)
    .replace(/href="donate\.html"/g, 'href="donate"')
    .replace(/<!--(?!CSS|JS|PRELOAD)[\s\S]*?-->/g, "")
    .replace(/(<script(?![^>]*\bsrc=)(?![^>]*application\/ld\+json)[^>]*>)([\s\S]*?)(<\/script>)/g, (_m, open, body, close) => {
      try {
        return open + js.transformSync(body).trim() + close;
      } catch {
        return open + body + close;
      }
    })
    .replace(/(<script[^>]*application\/ld\+json[^>]*>)([\s\S]*?)(<\/script>)/g, (_m, open, body, close) => {
      try {
        return open + JSON.stringify(JSON.parse(body)) + close;
      } catch {
        return open + body + close;
      }
    })
    .replace(/(<style[^>]*>)([\s\S]*?)(<\/style>)/g, (_m, open, body, close) =>
      open + body.replace(/\/\*[\s\S]*?\*\//g, "").replace(/\s+/g, " ").trim() + close)
    .replace(/^\s+/gm, "")
    .replace(/\n{2,}/g, "\n");
}

await build();
if (process.argv.includes("--watch")) {
  let timer: ReturnType<typeof setTimeout> | undefined;
  watch(join(WEB, "src"), { recursive: true }, () => {
    clearTimeout(timer);
    timer = setTimeout(() => build().catch((e) => console.error(e)), 120);
  });
  console.log("watching src/ …");
}
