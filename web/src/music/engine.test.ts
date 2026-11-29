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
  });
  test("noise has no key and no beat", () => {
    let seed = 7;
    const x = new Float32Array(SR * 30).map(() => ((seed = (seed * 16807) % 2147483647) / 2147483647 - 0.5) * 0.4);
    const r = analyze(x, SR);
    expect(r.keyStrength).toBeLessThan(0.55);
    expect(r.bpmConfidence).toBeLessThan(0.15);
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
