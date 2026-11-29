import { describe, expect, test } from "bun:test";
import { camelot, engine, keyName } from "./engine";

const SR = 22050;

/** a kick on every beat and a held minor or major chord over a bass note */
function beat(bpm: number, root: number, minor: boolean, seconds = 40): Float32Array {
  const x = new Float32Array(SR * seconds);
  const hz = (midi: number) => 440 * Math.pow(2, (midi - 69) / 12);
  const notes = [root - 12, root, root + (minor ? 3 : 4), root + 7];
  for (let i = 0; i < x.length; i++) {
    const t = i / SR;
    let s = 0;
    notes.forEach((m, j) => (s += Math.sin(2 * Math.PI * hz(m) * t) * (j === 0 ? 0.35 : 0.15)));
    x[i] = s;
  }
  const period = (60 / bpm) * SR;
  for (let b = 0; b * period < x.length; b++) {
    const at = Math.round(b * period);
    for (let i = 0; i < 2500 && at + i < x.length; i++) {
      const t = i / SR;
      x[at + i] = x[at + i]! + Math.sin(2 * Math.PI * (60 + 90 * Math.exp(-t * 40)) * t) * Math.exp(-t * 18) * 0.9;
    }
  }
  return x;
}

describe("key and tempo", () => {
  const analyze = engine();
  test("A minor at 128 BPM", () => {
    const r = analyze(beat(128, 57, true), SR);
    expect(Math.abs(r.bpm - 128)).toBeLessThan(1);
    expect(keyName(r.tonic, r.minor)).toBe("A minor");
  });
  test("E♭ major at 96 BPM", () => {
    const r = analyze(beat(96, 51, false), SR);
    expect(Math.abs(r.bpm - 96)).toBeLessThan(1);
    expect(keyName(r.tonic, r.minor)).toBe("E♭ major");
  });
  test("runs from source text alone, as the worker does", () => {
    const rebuilt = new Function("return (" + engine.toString() + ")()")() as ReturnType<typeof engine>;
    expect(Math.round(rebuilt(beat(140, 60, true, 30), SR).bpm)).toBe(140);
    // the page prepares, the worker measures
    const { x, sr } = analyze.prepare([beat(140, 60, true, 30)], SR);
    expect(Math.round(rebuilt.measure(x, sr).bpm)).toBe(140);
  });
  test("44100 Hz reads like 22050 Hz", () => {
    const lo = beat(128, 57, true);
    const hi = new Float32Array(lo.length * 2);
    for (let i = 0; i < hi.length; i++) hi[i] = lo[i >> 1]!;
    const a = analyze(lo, SR);
    const b = analyze(hi, 2 * SR);
    expect(Math.abs(a.bpm - b.bpm)).toBeLessThan(0.5);
    expect(keyName(b.tonic, b.minor)).toBe("A minor");
    expect(Math.abs(a.seconds - b.seconds)).toBeLessThan(0.01);
  });
  test("stereo mixes to the same reading as mono", () => {
    const x = beat(96, 51, false);
    const mono = analyze.prepare([x], SR);
    const stereo = analyze.prepare([x, x], SR);
    expect(stereo.x.length).toBe(mono.x.length);
    expect(stereo.sr).toBe(mono.sr);
    let diff = 0;
    for (let i = 0; i < mono.x.length; i++) diff = Math.max(diff, Math.abs(mono.x[i]! - stereo.x[i]!));
    expect(diff).toBeLessThan(1e-6);
  });
  test("silence at the start and end is not part of the track", () => {
    const music = beat(128, 57, true, 40);
    const padded = new Float32Array(music.length + SR * 90);
    padded.set(music, SR * 60);
    const a = analyze(music, SR);
    const b = analyze(padded, SR);
    expect(b.seconds).toBeCloseTo(a.seconds, 1);
    expect(Math.abs(b.bpm - 128)).toBeLessThan(1);
    expect(keyName(b.tonic, b.minor)).toBe("A minor");
  });
  test("silence, short files and broken samples give no reading and no NaN", () => {
    const empty = (r: ReturnType<typeof analyze>) => {
      for (const v of Object.values(r)) expect(Number.isFinite(v as number) || typeof v === "boolean").toBe(true);
      expect(r.bpmConfidence).toBe(0);
      expect(r.keyStrength).toBeLessThan(0.55);
    };
    empty(analyze(new Float32Array(SR * 30), SR));
    empty(analyze(new Float32Array(0), SR));
    // too short for a tempo; a held chord still has a key
    const short = analyze(beat(128, 57, true, 3), SR);
    expect(short.bpm).toBe(0);
    expect(short.bpmConfidence).toBe(0);
    empty(analyze(new Float32Array(SR * 30).fill(0.5), SR));
    empty(analyze(beat(128, 57, true), 0));
    empty(analyze(beat(128, 57, true), NaN));
    empty(analyze.measure(new Float32Array(0), 11025));
    // a few broken samples in good music change nothing that matters
    const x = beat(128, 57, true);
    for (let i = 0; i < x.length; i += 50000) x[i] = i % 100000 ? NaN : Infinity;
    const r = analyze(x, SR);
    expect(Math.abs(r.bpm - 128)).toBeLessThan(1);
    expect(keyName(r.tonic, r.minor)).toBe("A minor");
    expect(Number.isFinite(r.keyStrength)).toBe(true);
  });
  test("Camelot wheel", () => {
    expect(camelot(0, false)).toBe("8B");
    expect(camelot(9, true)).toBe("8A");
    expect(camelot(8, false)).toBe("4B");
    expect(camelot(7, false)).toBe("9B");
    expect(camelot(5, true)).toBe("4A");
    expect(camelot(11, true)).toBe("10A");
  });
});
