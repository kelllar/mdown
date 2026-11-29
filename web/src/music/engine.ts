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
  // A real signal of n samples is packed into n/2 complex ones (even samples
  // real, odd imaginary), transformed at half the size and then unpacked:
  // about half the work of a complex FFT. Tables and buffers live per size.
  type Plan = {
    n: number;
    rev: Uint32Array; // bit reversal for the n/2 point complex transform
    cos: Float64Array; // e^-2πik/n, k = 0 .. n/2: half-size twiddles at even k
    sin: Float64Array;
    win: Float64Array | null; // Hann window of n, made on first use
    buf: Float64Array; // windowed input frame
    zr: Float64Array; // the half-size transform
    zi: Float64Array;
    re: Float64Array; // the spectrum, n/2 + 1 bins
    im: Float64Array;
  };
  const plans: Record<number, Plan> = {};
  function plan(n: number): Plan {
    let p = plans[n];
    if (p) return p;
    const m = n >> 1;
    const bits = Math.log2(m) | 0;
    const rev = new Uint32Array(m);
    for (let i = 0; i < m; i++) {
      let r = 0;
      for (let b = 0; b < bits; b++) r |= ((i >> b) & 1) << (bits - 1 - b);
      rev[i] = r;
    }
    const cos = new Float64Array(m + 1);
    const sin = new Float64Array(m + 1);
    for (let i = 0; i <= m; i++) {
      cos[i] = Math.cos((2 * Math.PI * i) / n);
      sin[i] = Math.sin((2 * Math.PI * i) / n);
    }
    p = plans[n] = {
      n,
      rev,
      cos,
      sin,
      win: null,
      buf: new Float64Array(n),
      zr: new Float64Array(m),
      zi: new Float64Array(m),
      re: new Float64Array(m + 1),
      im: new Float64Array(m + 1),
    };
    return p;
  }

  /** the spectrum of the real p.buf into p.re and p.im (bins 0 .. n/2) */
  function rfft(p: Plan) {
    const { n, rev, cos, sin, buf, zr, zi, re, im } = p;
    const m = n >> 1;
    for (let i = 0; i < m; i++) {
      const j = rev[i]!;
      zr[j] = buf[2 * i]!;
      zi[j] = buf[2 * i + 1]!;
    }
    // radix-2 butterflies, X = A + wB and Y = A - wB with w = e^-2πik/size,
    // whose cosine and sine are the table's entries at k * n / size. The
    // first stage has w = 1; after it the stages go two at a time, which
    // keeps four values in registers instead of storing and reloading them
    let done = 1;
    if (m >= 2) {
      for (let a = 0; a < m; a += 2) {
        const tr = zr[a + 1]!;
        const ti = zi[a + 1]!;
        zr[a + 1] = zr[a]! - tr;
        zi[a + 1] = zi[a]! - ti;
        zr[a] = zr[a]! + tr;
        zi[a] = zi[a]! + ti;
      }
      done = 2;
    }
    if (done < m && (Math.log2(m / done) | 0) % 2 === 1) {
      // an odd count left: one stage alone
      const size = done * 2;
      const step = n / size;
      for (let k = 0; k < done; k++) {
        const c = cos[k * step]!;
        const s = sin[k * step]!;
        for (let a = k; a < m; a += size) {
          const b = a + done;
          const tr = zr[b]! * c + zi[b]! * s;
          const ti = zi[b]! * c - zr[b]! * s;
          zr[b] = zr[a]! - tr;
          zi[b] = zi[a]! - ti;
          zr[a] = zr[a]! + tr;
          zi[a] = zi[a]! + ti;
        }
      }
      done = size;
    }
    for (; done < m; done *= 4) {
      // stages of size 2q and 4q (q = done) on the quartet a, a+q, a+2q, a+3q
      const q = done;
      const size = 4 * q;
      const step1 = n / (2 * q);
      const step2 = n / size;
      for (let k = 0; k < q; k++) {
        const c1 = cos[k * step1]!;
        const s1 = sin[k * step1]!;
        const c2 = cos[k * step2]!;
        const s2 = sin[k * step2]!;
        for (let a0 = k; a0 < m; a0 += size) {
          const a1 = a0 + q;
          const a2 = a1 + q;
          const a3 = a2 + q;
          // size 2q: (a0, a1) and (a2, a3), twiddle w1
          let tr = zr[a1]! * c1 + zi[a1]! * s1;
          let ti = zi[a1]! * c1 - zr[a1]! * s1;
          const y0r = zr[a0]! + tr;
          const y0i = zi[a0]! + ti;
          const y1r = zr[a0]! - tr;
          const y1i = zi[a0]! - ti;
          tr = zr[a3]! * c1 + zi[a3]! * s1;
          ti = zi[a3]! * c1 - zr[a3]! * s1;
          const y2r = zr[a2]! + tr;
          const y2i = zi[a2]! + ti;
          const y3r = zr[a2]! - tr;
          const y3i = zi[a2]! - ti;
          // size 4q: (y0, y2) with twiddle w2, (y1, y3) with w2 times -i
          tr = y2r * c2 + y2i * s2;
          ti = y2i * c2 - y2r * s2;
          zr[a0] = y0r + tr;
          zi[a0] = y0i + ti;
          zr[a2] = y0r - tr;
          zi[a2] = y0i - ti;
          const ur = y3r * c2 + y3i * s2;
          const ui = y3i * c2 - y3r * s2;
          zr[a1] = y1r + ui;
          zi[a1] = y1i - ur;
          zr[a3] = y1r - ui;
          zi[a3] = y1i + ur;
        }
      }
    }
    // unpack: E and O are the spectra of the even and odd samples, and
    // X[k] = E[k] + e^-2πik/n O[k]; bins 0 and n/2 are real
    re[0] = zr[0]! + zi[0]!;
    im[0] = 0;
    re[m] = zr[0]! - zi[0]!;
    im[m] = 0;
    for (let k = 1; k < m; k++) {
      const j = m - k;
      const ar = zr[k]!;
      const ai = zi[k]!;
      const br = zr[j]!;
      const bi = -zi[j]!;
      const er = 0.5 * (ar + br);
      const ei = 0.5 * (ai + bi);
      const or = 0.5 * (ai - bi);
      const oi = -0.5 * (ar - br);
      const c = cos[k]!;
      const s = sin[k]!;
      re[k] = er + c * or + s * oi;
      im[k] = ei + c * oi - s * or;
    }
  }

  /** magnitudes of the Hann-windowed frame x[at .. at+n) into out, bins 0 .. top */
  function spectrum(x: Float32Array, at: number, n: number, out: Float64Array, top = n >> 1) {
    const p = plan(n);
    const { buf, re, im } = p;
    let win = p.win;
    if (!win) {
      win = p.win = new Float64Array(n);
      for (let i = 0; i < n; i++) win[i] = 0.5 - 0.5 * Math.cos((2 * Math.PI * i) / n);
    }
    const stop = Math.min(n, x.length - at);
    for (let i = 0; i < stop; i++) buf[i] = x[at + i]! * win[i]!;
    for (let i = Math.max(0, stop); i < n; i++) buf[i] = 0;
    rfft(p);
    for (let k = 0; k <= top; k++) out[k] = Math.sqrt(re[k]! * re[k]! + im[k]! * im[k]!);
  }

  // -------------------------------------------------------------- tempo --
  function tempo(x: Float32Array, sr: number): { bpm: number; confidence: number } {
    const n = 512;
    const hop = 64;
    const fps = sr / hop;
    const frames = Math.floor((x.length - n) / hop);
    if (frames < fps * 8) return { bpm: 0, confidence: 0 };
    const mag = new Float64Array(n / 2 + 1);
    // the flux is the summed rise of log(1 + 1000 |X|) over the bins; a sum
    // of logs is the log of a product, so the rises are multiplied as ratios
    // and logged once per frame (or whenever the product grows large)
    const prev = new Float64Array(n / 2 + 1).fill(1); // last frame's 1 + 1000 |X|
    const top = Math.min(n / 2, Math.round((8000 / sr) * n));
    const flux = new Float64Array(frames);
    for (let t = 0; t < frames; t++) {
      spectrum(x, t * hop, n, mag);
      let sum = 0;
      let prod = 1;
      for (let k = 1; k <= top; k++) {
        const v = 1 + 1000 * mag[k]!;
        const r = v / prev[k]!;
        prev[k] = v;
        prod *= r > 1 ? r : 1;
        if ((k & 7) === 0 && prod > 1e100) {
          sum += Math.log(prod);
          prod = 1;
        }
      }
      flux[t] = t > 0 ? sum + Math.log(prod) : 0;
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

    // one long transform of the onset curve, zero padded to 4 times its
    // length or more, gives both its spectrum at the beat rates (four or more
    // bins across each peak, read between bins) and, transformed back as a
    // power spectrum, its autocorrelation: far cheaper than either directly
    const maxLag = Math.min(frames - 1, Math.ceil(fps * 8.2));
    let size = 2;
    while (size < 4 * frames) size <<= 1;
    const big = plan(size);
    big.buf.fill(0);
    big.buf.set(onset);
    rfft(big);
    const half = size >> 1;
    const amp = new Float64Array(half + 1);
    for (let k = 0; k <= half; k++) {
      const p = big.re[k]! * big.re[k]! + big.im[k]! * big.im[k]!;
      amp[k] = Math.sqrt(p);
      // the power spectrum is real and even, so its forward transform is its
      // inverse times size: the circular autocorrelation, linear here thanks
      // to the padding
      big.buf[k] = p;
      if (k > 0 && k < half) big.buf[size - k] = p;
    }
    rfft(big);
    const ac = new Float64Array(maxLag + 2);
    for (let lag = 0; lag <= maxLag; lag++) ac[lag] = big.re[lag]! / size / (frames - lag);
    delete plans[size]; // megabytes, and the next file has another length
    // silence, or a constant level: no onsets, no beat
    if (!(ac[0]! > 0)) return { bpm: 0, confidence: 0 };
    const zero = ac[0]!;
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
      const at = (bpm / 60 / fps) * size;
      const i = Math.floor(at);
      const f = at - i;
      return i < half ? (1 - f) * amp[i]! + f * amp[i + 1]! : 0;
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
    const mag = new Float64Array(n / 2 + 1);
    const lo = Math.max(2, Math.floor((55 / sr) * n));
    const hi = Math.min(n / 2 - 1, Math.ceil((2100 / sr) * n));
    const top = Math.min(n / 2, hi + Math.max(2, Math.round(hi * 0.12)));
    const sum = new Float64Array(top + 2); // sum[j] = mag[0] + .. + mag[j - 1]
    const peaks: number[] = []; // midi, weight pairs
    for (let t = 0; t < frames; t++) {
      spectrum(x, t * hop, n, mag, top);
      let loudest = 0;
      for (let k = 0; k <= top; k++) {
        sum[k + 1] = sum[k]! + mag[k]!;
        if (mag[k]! > loudest) loudest = mag[k]!;
      }
      // a peak counts only above the local floor (the mean magnitude over a
      // third of an octave around it) and above -80 dB of the frame's
      // loudest bin, where only rounding noise lives
      for (let k = lo; k <= hi; k++) {
        const m = mag[k]!;
        if (!(m > mag[k - 1]! && m >= mag[k + 1]!)) continue;
        const span = Math.max(2, Math.round(k * 0.12));
        const from = Math.max(1, k - span);
        const to = Math.min(top, k + span);
        const floor = (sum[to + 1]! - sum[from]!) / (to - from + 1);
        if (m < floor * 2 || m < loudest * 1e-4) continue;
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

  /** The samples the analysis reads, from one or more channels at any rate
   *  from 16 kHz up: mixed to mono, low-passed and decimated by an integer to
   *  about 11025 Hz, cut to at most 150 s from past the intro (plenty for a
   *  loop-based beat). Digital silence at either end is not counted as the
   *  track, and samples that are not finite numbers read as silence. */
  function prepare(channels: Float32Array[], rate: number): { x: Float32Array; sr: number } {
    const count = channels.length;
    const length = count ? Math.min(...channels.map((c) => c.length)) : 0;
    if (!(rate >= 4000) || !length) return { x: new Float32Array(0), sr: rate >= 4000 ? rate : 11025 };
    const factor = Math.max(1, Math.round(rate / 11025));
    const sr = rate / factor;
    const quiet = 1 / 4096; // about -72 dB
    const loud = (i: number) => {
      for (let c = 0; c < count; c++) {
        const v = channels[c]![i]!;
        if (v > quiet || v < -quiet) return true;
      }
      return false;
    };
    let lead = 0;
    while (lead < length && !loud(lead)) lead++;
    let tail = length;
    while (tail > lead && !loud(tail - 1)) tail--;
    const len = Math.floor((tail - lead) / factor);
    const total = len / sr;
    const start = Math.floor(Math.min(30, total * 0.12) * sr);
    const end = Math.min(len, start + Math.floor(150 * sr));
    const x = new Float32Array(Math.max(0, end - start));
    // a box filter over each decimation step: a short low-pass, enough for
    // onsets and for pitches up to 2.1 kHz
    const scale = 1 / (factor * count);
    for (let i = 0; i < x.length; i++) {
      let s = 0;
      const base = lead + (start + i) * factor;
      for (let c = 0; c < count; c++) {
        const ch = channels[c]!;
        for (let j = 0; j < factor; j++) {
          const v = ch[base + j]!;
          // NaN fails both tests; a broken decode must not poison the sums
          s += v > 8 ? 8 : v < -8 ? -8 : v === v ? v : 0;
        }
      }
      x[i] = s * scale;
    }
    return { x, sr };
  }

  /** key and tempo of samples from prepare() */
  function measure(x: Float32Array, sr: number): MusicResult {
    const t = tempo(x, sr);
    const k = key(x, sr);
    return { bpm: t.bpm, bpmConfidence: t.confidence, tonic: k.tonic, minor: k.minor, keyConfidence: k.confidence, keyStrength: k.strength, seconds: x.length / sr };
  }

  /** mono samples at any rate from 16 kHz up */
  function analyze(input: Float32Array, rate: number): MusicResult {
    const p = prepare([input], rate);
    return measure(p.x, p.sr);
  }
  // the page prepares the samples (one small copy instead of the whole
  // decoded file) and the worker measures them
  return Object.assign(analyze, { prepare, measure });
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
