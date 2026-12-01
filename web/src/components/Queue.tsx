import { memo, useEffect } from "react";
import { ICONS } from "../status-icons";
import { loadMarks, markFor, marksStore } from "../service-marks";
import {
  cancelAll, cancelItem, clearFinished, progressOf, FINISHED, modalStore, openSource, queueStore, queueSummary, removeItem, reportable,
  retryFailed, retryItem, saveAllReady, saveBlob, shareItem, switchToAlternative, analyzeMusic, canAnalyzeMusic, type QueueItem,
} from "../queue";
import { settingsStore, setPanel, toast, useStore } from "../store";
import { clockTime, copyText, cx, etaText, formatBytes } from "../util";
import {
  IconClose, IconCopy, IconDots, IconFlag, IconOpen, IconRetry, IconSave, IconShare,
} from "../icons";

/** the logo for a service; the logos load when the first one is asked for,
 *  and this re-renders once they have */
export function useMark(service: string | null | undefined): string {
  const marks = useStore(marksStore);
  const wanted = !!service && !marks;
  useEffect(() => {
    if (wanted) void loadMarks();
  }, [wanted]);
  return markFor(marks, service);
}

/** a service logo as an element, so a list can render many */
export function Mark({ service, className }: { service: string | null | undefined; className?: string }) {
  return <span className={className} aria-hidden="true" dangerouslySetInnerHTML={{ __html: useMark(service) }} />;
}

function iconFor(item: QueueItem): string {
  switch (item.status) {
    case "working":
    case "downloading":
      return ICONS.working!;
    case "ready":
    case "done":
      return ICONS.ready!;
    case "error":
    case "cancelled":
      return ICONS.error!;
    case "local":
      return ICONS.local!;
    case "picker":
      return ICONS.picker!;
    default:
      return ICONS.link!;
  }
}

function titleFor(item: QueueItem): string {
  if (item.filename) return item.filename;
  if (item.previewTitle) return item.previewTitle;
  if (item.status === "local") return "Local processing required";
  if (item.status === "picker") return "Multiple items found";
  return item.host || item.url || "Untitled";
}

const MODE_NAMES: Record<string, string> = { auto: "video", audio: "audio", mute: "silent" };

function metaFor(item: QueueItem): { text: string; err: boolean }[] {
  const parts: { text: string; err: boolean }[] = [];
  const add = (text: string, err = false) => text && parts.push({ text, err });
  add(item.service);
  add(MODE_NAMES[item.mode] || item.mode);
  if (item.status === "downloading") {
    if (item.duration) add(clockTime(item.duration));
  } else if (item.status === "queued" && item.waitUntil && item.waitUntil > Date.now()) {
    add("waiting for the server · " + Math.max(1, Math.ceil((item.waitUntil - Date.now()) / 1000)) + "s");
  } else if (item.error) {
    add(item.error, true);
  } else if (item.detail) {
    if (item.size) add(formatBytes(item.size));
    add(item.detail);
    if (item.started && item.status === "working") add(Math.max(1, Math.round((Date.now() - item.started) / 1000)) + "s");
    if (item.estimate?.bytes && !item.size) add((item.estimate.exact ? "~" : "≈") + " " + formatBytes(item.estimate.bytes));
    if (item.duration) add(clockTime(item.duration));
  }
  return parts;
}

/** ♭ and ♯ drawn in the icons' line style: the mono face has neither, and a
 *  fallback font's glyph sits wrong beside it */
function KeyText({ text }: { text: string }) {
  const parts = text.split(/([♭♯])/);
  return (
    <>
      {parts.map((p, i) =>
        p === "♭" ? (
          <svg key={i} className="acc" viewBox="0 0 8 14" aria-label="flat" role="img">
            <path d="M2 1v11.2c2.6-.9 4.4-2.4 4.4-4.2 0-1.7-1.8-2.3-4.4-.5" />
          </svg>
        ) : p === "♯" ? (
          <svg key={i} className="acc" viewBox="0 0 10 14" aria-label="sharp" role="img">
            <path d="M3.6 1.4v11.6M6.6 1v11.6M1.6 5.6l7-1.4M1.6 9.8l7-1.4" />
          </svg>
        ) : (
          p
        ),
      )}
    </>
  );
}

/** key, Camelot and tempo under a finished row; a tap copies all three */
function MusicLine({ item }: { item: QueueItem }) {
  const m = item.music;
  const finished = item.status === "ready" || item.status === "done";
  if (!finished) return null;
  if (m?.state === "busy") {
    return <div className="q-music is-busy" role="status"><span className="q-music-pulse" aria-hidden="true" />reading key and bpm</div>;
  }
  if (m?.state === "done") {
    const text = [m.key, m.camelot, m.bpm ? m.bpm + " BPM" : ""].filter(Boolean).join(" · ");
    const title = "copy key and BPM" + (m.alt ? " (half or double time: " + m.alt + " BPM)" : "");
    return (
      <div className="q-music">
        <button type="button" className="q-music-tag" title={title} aria-label={"copy: " + text}
          onClick={() => void copyText(text).then((ok) => toast(ok ? "Copied " + text : "Couldn't copy", ok ? "info" : "warn"))}>
          {m.key && <span className="q-music-key"><span className="kt"><KeyText text={m.key} /></span></span>}
          {m.camelot && <span className="q-music-cam">{m.camelot}</span>}
          {m.bpm ? <span className="q-music-bpm">{m.bpm}<small>bpm</small></span> : null}
        </button>
      </div>
    );
  }
  // said once, quietly, so a tap on "find key and bpm" never just vanishes
  if (m?.state === "none") return <div className="q-music">no clear key or beat</div>;
  // a reading that never ran is not a song without a key: on a phone this is
  // usually memory, and the row says so and offers the tap again
  if (m?.state === "failed") {
    return (
      <div className="q-music">
        <button type="button" className="q-music-ask" onClick={() => void analyzeMusic(item)}>
          couldn't read this one · try again
        </button>
      </div>
    );
  }
  if (!canAnalyzeMusic(item)) return null;
  return (
    <div className="q-music">
      <button type="button" className="q-music-ask" onClick={() => void analyzeMusic(item)}>find key and bpm</button>
    </div>
  );
}

function Btn({ label, onClick, children, className }: { label: string; onClick: () => void; children: React.ReactNode; className?: string }) {
  return (
    <button type="button" className={cx("icon-btn", className)} title={label} aria-label={label} onClick={onClick}>
      {children}
    </button>
  );
}

const Row = memo(function Row({ item }: { item: QueueItem; sig: string }) {
  const progress = progressOf(item);
  const pct = progress ?? 0;
  const pctText = progress == null ? "" : Math.min(100, Math.floor(progress)) + "%";
  let bytesText = "";
  let rateText = "";
  if (item.status === "downloading") {
    if (item.size) {
      bytesText = formatBytes(item.received) + " of " + formatBytes(item.size);
      const left = item.speed && item.size > item.received ? etaText((item.size - item.received) / item.speed) : "";
      rateText = [item.speed ? formatBytes(item.speed) + "/s" : "", left].filter(Boolean).join(" · ");
    } else if (!item.received) {
      bytesText = "preparing the file";
      rateText = item.started ? Math.max(1, Math.round((Date.now() - item.started) / 1000)) + "s" : "";
    } else {
      bytesText = formatBytes(item.received) + " so far";
      rateText = item.speed ? formatBytes(item.speed) + "/s" : "";
    }
  } else if (item.status === "working") {
    bytesText = item.detail === "requesting" || !item.detail ? "preparing the file" : item.detail;
    rateText = item.started ? Math.max(1, Math.round((Date.now() - item.started) / 1000)) + "s" : "";
  }
  const meta = metaFor(item);
  const finished = item.status === "ready" || item.status === "done";
  const canShare = typeof navigator !== "undefined" && !!navigator.share;
  return (
    <div className={cx("qitem", Date.now() - item.fresh < 400 && "is-new")} data-status={item.status}
      /* the API's reference code for this failure: kept out of the sentence so
         the line stays plain, still there to quote when reporting it */
      title={item.ref ? "ref " + item.ref : undefined}
      data-indeterminate={progress == null ? "true" : "false"} id={item.id}>
      <div className="q-icon" aria-hidden="true" hidden={!!item.thumb} dangerouslySetInnerHTML={{ __html: iconFor(item) }} />
      <div className="q-thumb" aria-hidden="true" hidden={!item.thumb}
        style={item.thumb ? { backgroundImage: "url(" + JSON.stringify(item.thumb) + ")" } : undefined} />
      <div className="q-body">
        <div className="q-title">{titleFor(item)}</div>
        {/* every part carries the dot before it; the first part of each line
            has its dot clipped off, so a wrapped line never starts or ends on one */}
        <div className="q-meta">
          <div className="q-meta-in">
            {meta.map((p, i) => (
              <span key={i} className={cx("q-part", p.err && "q-err")}>
                <span className="sep" aria-hidden="true" />
                <span className="q-text">{p.text}</span>
              </span>
            ))}
          </div>
        </div>
        <MusicLine item={item} />
      </div>
      <div className="q-actions">
        {["working", "downloading", "queued"].includes(item.status) && (
          <Btn label="Cancel" onClick={() => cancelItem(item)}><IconClose /></Btn>
        )}
        {(item.status === "error" || item.status === "cancelled") && (
          item.alt ? (
            <button type="button" className="q-save q-alt" onClick={() => switchToAlternative(item)}
              title={"Download from YouTube: " + item.alt.title + (item.alt.channel ? " · " + item.alt.channel : "")}>
              <IconRetry /><span>download from YouTube</span>
            </button>
          ) : item.altSearch ? (
            <a className="q-save q-alt" href={item.altSearch} target="_blank" rel="noopener noreferrer" title="search YouTube for this song">
              <IconOpen /><span>find on YouTube</span>
            </a>
          ) : <Btn label="Retry" onClick={() => retryItem(item)}><IconRetry /></Btn>
        )}
        {reportable(item) && (
          <Btn label="Report this service" onClick={() => modalStore.set({ kind: "report", service: item.service })}><IconFlag /></Btn>
        )}
        {finished && item.blob && canShare && (
          <Btn label="Share" onClick={() => void shareItem(item)}><IconShare /></Btn>
        )}
        {finished && !item.blob && item.sourceUrl && (
          <Btn label="Open file link" onClick={() => openSource(item)}><IconOpen /></Btn>
        )}
        {(item.status === "local" || item.status === "picker") && (
          <Btn label="Details" onClick={() => modalStore.set({ kind: item.status === "local" ? "local" : "picker", itemId: item.id })}><IconDots /></Btn>
        )}
        {item.sourceUrl && finished && (
          <Btn label="Copy link" onClick={() => void copyText(item.sourceUrl).then((ok) => ok && toast("Link copied", "info"))}><IconCopy /></Btn>
        )}
        {(item.status === "done" || item.status === "error" || item.status === "cancelled") && (
          <Btn label="Remove" onClick={() => removeItem(item)}><IconClose /></Btn>
        )}
        {finished && item.blob && (
          <button type="button" className="q-save" title={"Download " + (item.filename || "file")} aria-label={"Download " + (item.filename || "file")}
            onClick={() => saveBlob(item)}>
            <IconSave /><span>download</span>
          </button>
        )}
      </div>
      <div className="q-progress">
        <div className="q-progress-track">
          <div className="q-progress-fill" style={{ transform: `scaleX(${(pct / 100).toFixed(4)})` }} />
        </div>
        <span className="q-progress-pct">{pctText}</span>
        <div className="q-progress-line">
          <span className="q-bytes">{bytesText}</span>
          <span className="q-rate">{rateText}</span>
        </div>
      </div>
    </div>
  );
}, (a, b) => a.item === b.item && a.sig === b.sig);

/** what a row shows, as one string: a row in flight changes every tick (its
 *  bar, its clock), a finished one only when something on it does, so a long
 *  list of finished rows is not drawn again for every byte of the one running */
function rowSig(item: QueueItem, v: number): string {
  if (item.status === "queued" || item.status === "working" || item.status === "downloading") return "live " + v;
  const m = item.music;
  return [
    item.status, item.detail, item.error, item.ref, item.filename, item.previewTitle, item.thumb, item.size, item.sourceUrl,
    item.blob ? 1 : 0, item.alt?.url, item.altSearch, item.service, item.mode, item.host, item.duration,
    item.estimate?.bytes, item.estimate?.exact ? 1 : 0, reportable(item) ? 1 : 0,
    m?.state, m?.key, m?.camelot, m?.bpm, m?.alt,
  ].join("\u0001");
}

export function QueueList() {
  const { items, v } = useStore(queueStore);
  return (
    <>
      <div className="queue-list" id="queue-list">
        {items.map((item) => <Row key={item.id} item={item} sig={rowSig(item, v)} />)}
      </div>
      <p className="empty" id="empty-state" hidden={items.length > 0}>Nothing here yet.</p>
    </>
  );
}

export function QueuePanelHead() {
  const { items } = useStore(queueStore);
  const { stats, activeCount, readyCount, failed } = queueSummary(items);
  const canClear = items.some((i) => FINISHED.includes(i.status));
  const batch = readyCount > 1 || failed > 0 || activeCount > 1;
  return (
    <>
    <div className="dock-head">
      <span className="section-label">
        downloads <span className="count" id="queue-count" hidden={!items.length}>{items.length}</span>
      </span>
      <span className="section-actions">
        <span className="qstats" id="queue-stats">{stats}</span>
        <button type="button" className="ghost-btn small" id="clear-finished" hidden={!canClear} onClick={() => {
          clearFinished();
          // this button hides with the rows it cleared: focus stays in the panel
          document.getElementById("queue-close")?.focus();
        }} title="clear finished downloads">clear</button>
        <button type="button" className="icon-btn" id="queue-close" aria-label="close downloads" title="close" onClick={() => setPanel("none")}>
          <IconClose />
        </button>
      </span>
    </div>
    {batch && (
      <div className="dock-batch" role="group" aria-label="the whole list">
        {readyCount > 1 && <button type="button" className="ghost-btn small" onClick={() => void saveAllReady()} title="save every finished file"><IconSave /><span>save all {readyCount}</span></button>}
        {failed > 0 && <button type="button" className="ghost-btn small" onClick={retryFailed} title="retry every failed download"><IconRetry /><span>retry {failed} failed</span></button>}
        {activeCount > 1 && <button type="button" className="ghost-btn small" onClick={cancelAll} title="stop every download in the list"><IconClose /><span>stop all {activeCount}</span></button>}
      </div>
    )}
    </>
  );
}

/** the phone's one-line summary of the download in flight */
export function MiniDock({ hidden }: { hidden: boolean }) {
  const { items } = useStore(queueStore);
  const { live, focus, activeCount, readyCount } = queueSummary(items);
  if (!focus || hidden) return null;
  const title = focus.filename || focus.previewTitle || focus.host || "download";
  const progress = live ? progressOf(live) : null;
  const pct = progress == null ? 0 : Math.min(100, Math.floor(progress));
  let meta = "";
  let eta = "";
  if (live) {
    meta = live.size ? formatBytes(live.received) + " of " + formatBytes(live.size)
      : live.status === "working" || !live.received ? "preparing the file"
      : live.received ? formatBytes(live.received) : live.detail || "starting";
    if (activeCount > 1) meta += " · " + activeCount + " left";
    const done = live.size && live.received >= live.size;
    eta = (!done && live.speed && live.size > live.received ? etaText((live.size - live.received) / live.speed) : "") ||
      (!done && live.speed ? formatBytes(live.speed) + "/s" : "");
  } else {
    meta = readyCount > 1 ? readyCount + " files ready" : formatBytes(focus.size) + " · ready";
    eta = readyCount > 1 ? "tap to save all" : "tap to save";
  }
  const onClick = () => {
    if (focus.status === "ready" && readyCount > 1) return saveAllReady();
    if (focus.status === "ready") {
      if (settingsStore.get().savingMethod === "share" && focus.blob) {
        void shareItem(focus, true).then((shared) => !shared && saveBlob(focus));
      } else if (focus.blob) saveBlob(focus);
      else openSource(focus);
      return;
    }
    setPanel("queue");
  };
  return (
    <button type="button" className="mini-dock" id="mini-dock"
      aria-label={live ? "open downloads" : readyCount > 1 ? "save all " + readyCount + " files" : "save " + title} data-state={live ? "live" : "ready"}
      data-live={live && progress != null ? "true" : "false"} onClick={onClick}>
      <span className="mini-icon" aria-hidden="true">
        <svg className="mini-live" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round"><path d="M12 4v10" /><path d="m7.5 9.5 4.5 4.5 4.5-4.5" /><path d="M5 19h14" /></svg>
        <svg className="mini-ready" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round"><path d="m5 12.5 4.5 4.5L19 7.5" /></svg>
      </span>
      <span className="mini-body">
        <span className="mini-line"><b id="mini-title">{title.length > 32 ? title.slice(0, 31) + "…" : title}</b><span className="mini-pct">{live && progress != null ? pct + "%" : ""}</span></span>
        <span className="mini-track"><span style={{ transform: `scaleX(${live ? (progress != null ? Math.max(0.02, progress / 100) : 1) : 1})` }} /></span>
        <span className="mini-line mini-sub"><span>{meta}</span><span>{eta}</span></span>
      </span>
      <span className="mini-go" aria-hidden="true">
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round"><path d="M5 12h13" /><path d="m12.5 6 6 6-6 6" /></svg>
      </span>
    </button>
  );
}

