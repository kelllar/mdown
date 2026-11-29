/* Decodes a saved file and finds its key and tempo in a worker. Loaded only
   when a file is analysed, so the page itself carries none of this. */
import { engine, type MusicResult } from "./engine";

const RATE = 22050;
let worker: Worker | null = null;
let seq = 0;
const waiting = new Map<number, (r: MusicResult | null) => void>();

function getWorker(): Worker | null {
  if (worker) return worker;
  try {
    // the engine is one closed function: its source is the whole worker
    const src = `const analyze=(${engine.toString()})();onmessage=(e)=>{const d=e.data;let r=null;try{r=analyze(d.x,d.rate)}catch(_){}postMessage({id:d.id,r})};`;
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
        const p = ctx.decodeAudioData(data.slice(0), resolve, reject) as Promise<AudioBuffer> | undefined;
        p?.catch(reject);
      });
    } catch {
      return null;
    }
  }
  return null;
}

/** null when the file cannot be decoded here or holds no music to read */
export async function analyzeBlob(blob: Blob): Promise<MusicResult | null> {
  const w = getWorker();
  if (!w) return null;
  const buffer = await decode(await blob.arrayBuffer());
  if (!buffer || buffer.duration < 8) return null;
  const n = buffer.length;
  const x = new Float32Array(n);
  for (let c = 0; c < buffer.numberOfChannels; c++) {
    const ch = buffer.getChannelData(c);
    for (let i = 0; i < n; i++) x[i] = x[i]! + ch[i]! / buffer.numberOfChannels;
  }
  const id = ++seq;
  return new Promise((resolve) => {
    waiting.set(id, resolve);
    w.postMessage({ id, x, rate: buffer.sampleRate }, [x.buffer]);
  });
}
