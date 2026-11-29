import { useEffect } from "react";
import { toast } from "../store";

/* The three local tools run ffmpeg.wasm in the tab. Their markup, their code
   (and the 31 MB engine) load only when a tool is first opened or pointed at,
   never for the downloader. */

export type ToolName = "remux" | "subs" | "clean";

let loading: Promise<unknown> | null = null;

export function loadTools(): Promise<unknown> {
  if (!loading) {
    loading = import("../tools/markup")
      .then((m) => {
        // the markup goes in before the tool modules, which bind to it on load;
        // React renders these <main>s empty and never touches their contents
        const markup: Record<ToolName, string> = { remux: m.REMUX_HTML, subs: m.SUBS_HTML, clean: m.CLEAN_HTML };
        for (const name of Object.keys(markup) as ToolName[]) {
          const main = document.querySelector<HTMLElement>(`main[data-view-panel="${name}"]`);
          if (main && !main.firstChild) main.innerHTML = markup[name];
        }
      })
      .then(() => import("../tools/remux"))
      .then(() => import("../tools/tools"))
      .catch((err) => {
        loading = null;
        throw err;
      });
  }
  return loading;
}

export function ToolView({ name, hidden }: { name: ToolName; hidden: boolean }) {
  useEffect(() => {
    // said only when a tool is open: a warm-up on hover fails quietly
    if (!hidden) void loadTools().catch(() => toast("The local tools did not load. Check the connection and reload.", "err"));
  }, [hidden]);
  return <main className="wrap" data-view-panel={name} id={name === "remux" ? "remux-view" : undefined} hidden={hidden} />;
}
