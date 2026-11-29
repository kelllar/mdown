/* Key and tempo from decoded audio, in the browser, nothing uploaded.

   Everything the worker runs lives inside engine(): the worker is built from
   engine.toString(), so this function may not reach anything outside itself.

   tempo: a spectral-flux onset curve (11025 Hz, 5.8 ms hop), its
   autocorrelation, and a comb over 60-190 BPM with a prior near 125 that
   settles half/double-time; refined to 0.01 BPM, then rounded.
   key: spectral peaks folded into a tuned 12-bin chroma (HPCP style), then
   the best of 24 rotated major/minor profiles. */

export interface MusicResult {
  bpm: number;
  /** 0..1, how strongly the beat repeats; under ~0.15 the BPM is a guess */
  bpmConfidence: number;
  /** pitch class 0 = C .. 11 = B */
  tonic: number;
  minor: boolean;
  /** 0..1, margin of the chosen key over the next best one */
  keyConfidence: number;
  /** -1..1, how well the chroma fits the chosen key's profile: music lands
   *  near 0.6-0.9, speech and noise near 0.4-0.5 */
  keyStrength: number;
  /** analysed span, seconds */
  seconds: number;
}

export function engine() {
  // ---------------------------------------------------------------- fft --
  const plans: Record<number, { rev: Uint32Array; cos: Float64Array; sin: Float64Array; win: Float64Array }> = {};
  function plan(n: number) {
    let p = plans[n];
    if (p) return p;
    const bits = Math.log2(n) | 0;
    const rev = new Uint32Array(n);
    for (let i = 0; i < n; i++) {
      let r = 0;
      for (let b = 0; b < bits; b++) r |= ((i >> b) & 1) << (bits - 1 - b);
      rev[i] = r;
    }
    const cos = new Float64Array(n / 2);
    const sin = new Float64Array(n / 2);
    for (let i = 0; i < n / 2; i++) {
      cos[i] = Math.cos((2 * Math.PI * i) / n);
      sin[i] = -Math.sin((2 * Math.PI * i) / n);
    }
    const win = new Float64Array(n);
    for (let i = 0; i < n; i++) win[i] = 0.5 - 0.5 * Math.cos((2 * Math.PI * i) / n);
    p = plans[n] = { rev, cos, sin, win };
    return p;
  }

  /** magnitudes of the windowed frame x[at .. at+n) into out (n/2 + 1 bins) */
  function spectrum(x: Float32Array, at: number, n: number, re: Float64Array, im: Float64Array, out: Float64Array) {
    const { rev, cos, sin, win } = plan(n);
    for (let i = 0; i < n; i++) {
      const j = rev[i]!;
      const k = at + i;
      re[j] = (k < x.length ? x[k]! : 0) * win[i]!;
      im[j] = 0;
    }
    for (let size = 2; size <= n; size <<= 1) {
      const half = size >> 1;
      const step = n / size;
      for (let start = 0; start < n; start += size) {
        for (let k = 0; k < half; k++) {
          const c = cos[k * step]!;
          const s = sin[k * step]!;
          const a = start + k;
          const b = a + half;
          const tr = re[b]! * c - im[b]! * s;
          const ti = re[b]! * s + im[b]! * c;
          re[b] = re[a]! - tr;
          im[b] = im[a]! - ti;
          re[a] = re[a]! + tr;
          im[a] = im[a]! + ti;
        }
      }
    }
    for (let k = 0; k <= n / 2; k++) out[k] = Math.hypot(re[k]!, im[k]!);
  }

  // -------------------------------------------------------------- tempo --
  function tempo(x: Float32Array, sr: number): { bpm: number; confidence: number } {
    const n = 512;
    const hop = 64;
    const fps = sr / hop;
    const frames = Math.floor((x.length - n) / hop);
    if (frames < fps * 8) return { bpm: 0, confidence: 0 };
    const re = new Float64Array(n);
    const im = new Float64Array(n);
    const mag = new Float64Array(n / 2 + 1);
    let prev = new Float64Array(n / 2 + 1);
    let cur = new Float64Array(n / 2 + 1);
    const top = Math.min(n / 2, Math.round((8000 / sr) * n));
    const flux = new Float64Array(frames);
    for (let t = 0; t < frames; t++) {
      spectrum(x, t * hop, n, re, im, mag);
      let sum = 0;
      for (let k = 1; k <= top; k++) {
        cur[k] = Math.log1p(1000 * mag[k]!);
        const d = cur[k]! - prev[k]!;
        if (d > 0 && t > 0) sum += d;
      }
      flux[t] = sum;
      const swap = prev;
      prev = cur;
      cur = swap;
    }
    // remove the slow loudness drift (one-second running mean), keep the hits
    const w = Math.round(fps / 2);
    const onset = new Float64Array(frames);
    let acc = 0;
    for (let t = 0; t < Math.min(frames, w); t++) acc += flux[t]!;
    for (let t = 0; t < frames; t++) {
      if (t + w < frames) acc += flux[t + w]!;
      if (t - w - 1 >= 0) acc -= flux[t - w - 1]!;
      const span = Math.min(frames - 1, t + w) - Math.max(0, t - w) + 1;
      onset[t] = Math.max(0, flux[t]! - acc / span);
    }
    let mean = 0;
    for (let t = 0; t < frames; t++) mean += onset[t]!;
    mean /= frames;
    for (let t = 0; t < frames; t++) onset[t] = onset[t]! - mean;

    const maxLag = Math.min(frames - 1, Math.ceil(fps * 8.2));
    const ac = new Float64Array(maxLag + 2);
    for (let lag = 0; lag <= maxLag; lag++) {
      let s = 0;
      for (let t = 0; t + lag < frames; t++) s += onset[t]! * onset[t + lag]!;
      ac[lag] = s / (frames - lag);
    }
    const zero = ac[0]! || 1;
    const at = (lag: number) => {
      if (lag < 0 || lag > maxLag) return 0;
      const i = Math.floor(lag);
      const f = lag - i;
      return ((1 - f) * ac[i]! + f * ac[Math.min(maxLag, i + 1)]!) / zero;
    };
    // a comb over the beat and the 2-, 4- and 8-beat lags: loop-based music
    // repeats by the bar, which a 2/3 or 4/3 (triplet hat) lag does not
    const comb = (bpm: number, ks: number[]) => {
      const p = (60 * fps) / bpm;
      let s = 0;
      let used = 0;
      for (const k of ks) {
        if (k * p > maxLag) break;
        s += Math.max(0, at(k * p));
        used++;
      }
      return used ? s / used : 0;
    };
    // the onset curve's own spectrum at the beat rate: it peaks at the tempo
    // and its multiples, never at a 2/3 or 1/2 of it, which is exactly where
    // the autocorrelation is fooled, so the product keeps only the true beat
    const dft = (bpm: number) => {
      const w = (2 * Math.PI * bpm) / 60 / fps;
      const cw = Math.cos(w);
      const sw = Math.sin(w);
      let c = 1;
      let s = 0;
      let re = 0;
      let im = 0;
      for (let t = 0; t < frames; t++) {
        re += onset[t]! * c;
        im += onset[t]! * s;
        const nc = c * cw - s * sw;
        s = c * sw + s * cw;
        c = nc;
      }
      return Math.hypot(re, im);
    };
    const bins: number[] = [];
    let peak = 0;
    for (let bpm = 60; bpm <= 190.001; bpm += 0.1) {
      const v = dft(bpm);
      bins.push(v);
      if (v > peak) peak = v;
    }
    const near = (bpm: number) => {
      const i = Math.round((bpm - 60) * 10);
      let v = 0;
      for (let j = Math.max(0, i - 3); j <= Math.min(bins.length - 1, i + 3); j++) v = Math.max(v, bins[j]!);
      return peak ? v / peak : 0;
    };
    let best = 0;
    let bestScore = -1;
    const score = (bpm: number) =>
      comb(bpm, [1, 2, 4, 8]) * Math.sqrt(near(bpm)) * Math.exp(-0.5 * Math.pow(Math.log2(bpm / 125) / 0.9, 2));
    for (let bpm = 60; bpm <= 190; bpm += 0.1) {
      const s = score(bpm);
      if (s > bestScore) {
        bestScore = s;
        best = bpm;
      }
    }
    // half or double time: the scores of the two are often within a hair, so
    // a slightly different encode of the same beat could flip it. One reading
    // in 85-175 BPM wins outright; with both in it, the better score does
    const octaves = [best / 2, best, best * 2].filter((b) => b >= 85 && b < 175);
    if (octaves.length && !octaves.includes(best)) best = octaves.reduce((a, b) => (score(b) > score(a) ? b : a));
    let fine = best;
    let fineScore = -1;
    for (let bpm = best - 0.3; bpm <= best + 0.3; bpm += 0.01) {
      const s = comb(bpm, [1, 2, 3, 4, 6, 8, 12, 16]);
      if (s > fineScore) {
        fineScore = s;
        fine = bpm;
      }
    }
    return { bpm: Math.round(fine * 100) / 100, confidence: Math.max(0, Math.min(1, comb(fine, [1, 2, 4]))) };
  }

  // ---------------------------------------------------------------- key --
  // Sha'ath's profiles (KeyFinder), tuned on pop and electronic music
  const MAJOR = [7.24, 3.5, 3.58, 2.85, 5.82, 4.56, 2.45, 6.99, 3.39, 4.56, 4.07, 4.46];
  const MINOR = [7.0, 3.14, 4.36, 5.4, 3.67, 4.09, 4.09, 6.2, 5.15, 3.53, 3.92, 3.59];

  function key(x: Float32Array, sr: number): { tonic: number; minor: boolean; confidence: number; strength: number } {
    const n = 8192;
    const hop = 4096;
    const frames = Math.floor((x.length - n) / hop);
    const re = new Float64Array(n);
    const im = new Float64Array(n);
    const mag = new Float64Array(n / 2 + 1);
    const lo = Math.max(2, Math.floor((55 / sr) * n));
    const hi = Math.min(n / 2 - 1, Math.ceil((2100 / sr) * n));
    const peaks: number[] = []; // midi, weight pairs
    for (let t = 0; t < frames; t++) {
      spectrum(x, t * hop, n, re, im, mag);
      // a peak counts only above the local floor (a third of an octave around it)
      for (let k = lo; k <= hi; k++) {
        const m = mag[k]!;
        if (!(m > mag[k - 1]! && m >= mag[k + 1]!)) continue;
        const span = Math.max(2, Math.round(k * 0.12));
        let floor = 0;
        let cnt = 0;
        for (let j = Math.max(1, k - span); j <= Math.min(n / 2, k + span); j++) {
          floor += mag[j]!;
          cnt++;
        }
        floor /= cnt;
        if (m < floor * 2) continue;
        const a = mag[k - 1]!;
        const c = mag[k + 1]!;
        const den = a - 2 * m + c;
        const shift = den ? (0.5 * (a - c)) / den : 0;
        const f = ((k + shift) * sr) / n;
        // the bass (an 808, a bass line) names the tonic in most beats
        peaks.push(69 + 12 * Math.log2(f / 440), (m - floor) * (f < 260 ? 2 : 1));
      }
    }
    if (peaks.length < 200) return { tonic: 0, minor: false, confidence: 0, strength: 0 };
    // tuning: the weighted circular mean of every peak's distance from a semitone
    let cs = 0;
    let sn = 0;
    for (let i = 0; i < peaks.length; i += 2) {
      const d = peaks[i]! - Math.round(peaks[i]!);
      cs += peaks[i + 1]! * Math.cos(2 * Math.PI * d);
      sn += peaks[i + 1]! * Math.sin(2 * Math.PI * d);
    }
    const tune = Math.atan2(sn, cs) / (2 * Math.PI);
    const chroma = new Float64Array(12);
    for (let i = 0; i < peaks.length; i += 2) {
      const m = peaks[i]! - tune;
      const r = Math.round(m);
      const d = m - r;
      chroma[((r % 12) + 12) % 12] += peaks[i + 1]! * Math.pow(Math.cos(Math.PI * d), 2);
    }
    const corr = (profile: number[], rot: number) => {
      let mx = 0;
      let my = 0;
      for (let i = 0; i < 12; i++) {
        mx += chroma[i]!;
        my += profile[i]!;
      }
      mx /= 12;
      my /= 12;
      let sxy = 0;
      let sxx = 0;
      let syy = 0;
      for (let i = 0; i < 12; i++) {
        const a = chroma[(i + rot) % 12]! - mx;
        const b = profile[i]! - my;
        sxy += a * b;
        sxx += a * a;
        syy += b * b;
      }
      return sxx && syy ? sxy / Math.sqrt(sxx * syy) : 0;
    };
    const scores: { tonic: number; minor: boolean; r: number }[] = [];
    for (let t = 0; t < 12; t++) {
      scores.push({ tonic: t, minor: false, r: corr(MAJOR, t) });
      scores.push({ tonic: t, minor: true, r: corr(MINOR, t) });
    }
    scores.sort((a, b) => b.r - a.r);
    const first = scores[0]!;
    const second = scores[1]!;
    return { tonic: first.tonic, minor: first.minor, confidence: Math.max(0, Math.min(1, (first.r - second.r) * 5 + first.r * 0.3)), strength: first.r };
  }

  /** mono samples at any rate from 16 kHz up; analyses at most 150 s from
   *  past the intro, which is plenty for a loop-based beat */
  return function analyze(input: Float32Array, rate: number): MusicResult {
    // to 11025 Hz: a short low-pass and a decimation by the nearest integer
    const factor = Math.max(1, Math.round(rate / 11025));
    const sr = rate / factor;
    const len = Math.floor(input.length / factor);
    const total = len / sr;
    const start = Math.floor(Math.min(30, total * 0.12) * sr);
    const end = Math.min(len, start + Math.floor(150 * sr));
    const x = new Float32Array(Math.max(0, end - start));
    for (let i = 0; i < x.length; i++) {
      let s = 0;
      const base = (start + i) * factor;
      for (let j = 0; j < factor; j++) s += input[base + j] || 0;
      x[i] = s / factor;
    }
    const t = tempo(x, sr);
    const k = key(x, sr);
    return { bpm: t.bpm, bpmConfidence: t.confidence, tonic: k.tonic, minor: k.minor, keyConfidence: k.confidence, keyStrength: k.strength, seconds: x.length / sr };
  };
}

const MINOR_NAMES = ["C", "C♯", "D", "E♭", "E", "F", "F♯", "G", "G♯", "A", "B♭", "B"];
const MAJOR_NAMES = ["C", "D♭", "D", "E♭", "E", "F", "F♯", "G", "A♭", "A", "B♭", "B"];

export function keyName(tonic: number, minor: boolean): string {
  return (minor ? MINOR_NAMES : MAJOR_NAMES)[((tonic % 12) + 12) % 12] + (minor ? " minor" : " major");
}

/** the Camelot wheel: 8B is C major, 8A is A minor; one step clockwise is a fifth up */
export function camelot(tonic: number, minor: boolean): string {
  const major = minor ? (tonic + 3) % 12 : tonic;
  return ((major * 7 + 7) % 12) + 1 + (minor ? "A" : "B");
}
