/* Decodes a saved file and finds its key and tempo in a worker. Loaded only
   when a file is analysed, so the page itself carries none of this. */
import { engine, type MusicResult } from "./engine";

const RATE = 22050;
// the page only cuts and mixes the samples; the closures cost nothing until used
const { prepare } = engine();
let worker: Worker | null = null;
let seq = 0;
const waiting = new Map<number, (r: MusicResult | null) => void>();

function getWorker(): Worker | null {
  if (worker) return worker;
  try {
    // the engine is one closed function: its source is the whole worker
    const src = `const run=(${engine.toString()})();onmessage=(e)=>{const d=e.data;let r=null;try{r=run.measure(d.x,d.sr)}catch(_){}postMessage({id:d.id,r})};`;
    const url = URL.createObjectURL(new Blob([src], { type: "text/javascript" }));
    worker = new Worker(url);
    URL.revokeObjectURL(url);
    worker.onmessage = (e: MessageEvent<{ id: number; r: MusicResult | null }>) => {
      waiting.get(e.data.id)?.(e.data.r);
      waiting.delete(e.data.id);
    };
    worker.onerror = () => {
      for (const done of waiting.values()) done(null);
      waiting.clear();
      worker?.terminate();
      worker = null;
    };
  } catch {
    worker = null;
  }
  return worker;
}

type OfflineCtor = new (channels: number, length: number, rate: number) => OfflineAudioContext;

async function decode(data: ArrayBuffer): Promise<AudioBuffer | null> {
  const Ctx = (window.OfflineAudioContext || (window as unknown as { webkitOfflineAudioContext?: OfflineCtor }).webkitOfflineAudioContext) as
    | OfflineCtor
    | undefined;
  if (!Ctx) return null;
  // decodeAudioData resamples to the context's rate: 22050 keeps memory low;
  // an engine that refuses that rate decodes at 44100 instead
  for (const rate of [RATE, 44100]) {
    let ctx: OfflineAudioContext;
    try {
      ctx = new Ctx(1, 1, rate);
    } catch {
      continue;
    }
    try {
      return await new Promise<AudioBuffer>((resolve, reject) => {
        // Safari before 14.1 has only the callback form
        // the one decode: data is handed over, not copied
        const p = ctx.decodeAudioData(data, resolve, reject) as Promise<AudioBuffer> | undefined;
        p?.catch(reject);
      });
    } catch {
      return null;
    }
  }
  return null;
}

/** the whole file has to fit in one float32 per channel per sample while it is
 *  decoded, so the length — not the byte size — is what a phone runs out of */
const MAX_SECONDS = 20 * 60;
const MAX_BYTES = 120 * 1024 * 1024;

export type AnalyzeOutcome =
  | { kind: "ok"; result: MusicResult }
  | { kind: "absent" }   // decoded, and held no clear key or beat
  | { kind: "failed" };  // could not be read here: no worker, no decoder, too big

/** null keeps its old meaning for callers that only care about "a reading or
 *  nothing"; analyzeOutcome is the one that can tell the two apart */
export async function analyzeBlob(blob: Blob): Promise<MusicResult | null> {
  const out = await analyzeOutcome(blob);
  return out.kind === "ok" ? out.result : null;
}

export async function analyzeOutcome(blob: Blob): Promise<AnalyzeOutcome> {
  // refused before a byte is copied: a 90 MB, two-hour file would decode to
  // well over a gigabyte of floats, which is the tab gone on a phone
  if (blob.size > MAX_BYTES) return { kind: "failed" };
  const w = getWorker();
  if (!w) return { kind: "failed" };
  let buffer = await decode(await blob.arrayBuffer());
  if (!buffer) return { kind: "failed" };
  if (buffer.duration > MAX_SECONDS) {
    buffer = null as unknown as AudioBuffer;
    return { kind: "failed" };
  }
  if (buffer.duration < 8) return { kind: "absent" };
  // only the analysed span goes to the worker, already mono and at about
  // 11025 Hz: a few MB at most, whatever the file's length and channels
  const channels: Float32Array[] = [];
  for (let c = 0; c < buffer.numberOfChannels; c++) channels.push(buffer.getChannelData(c));
  const { x, sr } = prepare(channels, buffer.sampleRate);
  channels.length = 0;
  buffer = null; // the decoded file can go before the worker is done
  const id = ++seq;
  const result = await new Promise<MusicResult | null>((resolve) => {
    waiting.set(id, resolve);
    w.postMessage({ id, x, sr }, [x.buffer]);
  });
  return result ? { kind: "ok", result } : { kind: "absent" };
}
