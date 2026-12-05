import { expect, test } from "bun:test";
import { enqueue, fitsAnalysis, handleApiError, hasUserGesture, MUSIC_LIMITS, planSaveAll } from "./queue";
import { AUDIO_BITRATES, AUDIO_FORMATS, DEFAULT_SETTINGS, SETTINGS_KEY } from "./constants";
import { clampBitrate, clampFormat, loadSettings } from "./store";

test("planSaveAll: desktop staggers, phone shares or saves the first", () => {
  expect(planSaveAll(0, true, true)).toBe("none");
  expect(planSaveAll(3, false, true)).toBe("stagger");
  expect(planSaveAll(3, true, true)).toBe("share");
  expect(planSaveAll(3, true, false)).toBe("first");
});

test("hasUserGesture: missing API counts as active", () => {
  expect(hasUserGesture(undefined)).toBe(true);
  expect(hasUserGesture({ isActive: true })).toBe(true);
  expect(hasUserGesture({ isActive: false })).toBe(false);
});

/* The key-finder ceiling. These are the numbers that decide whether a phone
   survives a download, so they are pinned rather than left to a comment. */
test("fitsAnalysis: the byte ceiling alone cannot express the memory cost", () => {
  const { maxBytes, maxSeconds } = MUSIC_LIMITS;
  // a two-hour MP3 fits the byte budget and would still decode to ~2 GB
  expect(fitsAnalysis(60 * 1024 * 1024, 2 * 60 * 60)).toBe(false);
  // ten minutes of anything is fine
  expect(fitsAnalysis(60 * 1024 * 1024, 10 * 60)).toBe(true);
  // over on bytes alone
  expect(fitsAnalysis(maxBytes + 1, 30)).toBe(false);
  // exactly at both ceilings is still allowed
  expect(fitsAnalysis(maxBytes, maxSeconds)).toBe(true);
});

test("fitsAnalysis: an unknown duration cannot vouch for the file", () => {
  // a streamed download has no probe, so duration stays 0; the byte ceiling
  // is the only thing standing between it and the decoder
  expect(fitsAnalysis(10 * 1024 * 1024, 0)).toBe(true);
  expect(fitsAnalysis(500 * 1024 * 1024, 0)).toBe(false);
});

test("MUSIC_BUDGET_MS is bounded: a stuck reading must not hold the queue", () => {
  expect(MUSIC_LIMITS.budgetMs).toBeGreaterThan(0);
  expect(MUSIC_LIMITS.budgetMs).toBeLessThanOrEqual(60000);
});

/* Failure copy is what a person reads when a download did not work. It has to
   name the server in plain words ("instance" is jargon) and the API's ref code
   belongs in the row tooltip, not glued onto the sentence. */
test("handleApiError: plain wording, ref kept out of the sentence", () => {
  const item = enqueue("https://youtu.be/dQw4w9WgXcQ", "auto", { probe: false });
  handleApiError(item, "api.content.too_long", { limit: 7200 }, "7f3a91");
  expect(item.error).not.toMatch(/instance/i);
  expect(item.error).not.toMatch(/ref/);
  expect(item.ref).toBe("7f3a91");
  expect(item.error).toBe("Longer than the 120-minute limit on this server.");

  handleApiError(item, "api.url.unsupported", undefined, undefined);
  expect(item.error).not.toMatch(/instance/i);
  expect(item.error).toBe("This server doesn't handle that service.");
});

/* Audio quality started at 128 kb/s — rejected by yt-dlp's own ladder and the
   ceiling on the server — so every music download was re-encoded down before
   the file was handed over. These are the numbers that decide what a beat
   sounds like, so they are pinned. */
test("audio defaults: 320 kb/s, not the old 128 floor", () => {
  expect(DEFAULT_SETTINGS.audioFormat).toBe("mp3");
  expect(DEFAULT_SETTINGS.audioBitrate).toBe("320");
  expect(AUDIO_BITRATES).toContain("320");
  expect(AUDIO_FORMATS).toContain("flac");
  expect(AUDIO_FORMATS).not.toContain("opus"); // the same file as ogg
  // a stored 128 from an older build must survive as a valid choice, not clamp
  expect(clampBitrate("128")).toBe("128");
  expect(clampBitrate("320")).toBe("320");
  // anything unknown falls back to the ceiling rather than the floor
  expect(clampBitrate("8")).toBe("320");
  expect(clampBitrate(undefined)).toBe("320");
});

/* A saved 128 is the old default, not a decision, so it is raised once. A 96
   picked from the new list has to survive, and so does anything a first-time
   visitor picks: with no schema in storage the migration must not run at all,
   or every reload undoes their choice. */
test("loadSettings: old defaults are migrated, deliberate picks are not", () => {
  // Bun has no localStorage, and the storage layer swallows that on purpose,
  // so the round trip needs a stand-in to be tested at all
  const mem = new Map<string, string>();
  (globalThis as { localStorage?: unknown }).localStorage = {
    getItem: (k: string) => mem.get(k) ?? null,
    setItem: (k: string, v: string) => void mem.set(k, v),
    removeItem: (k: string) => void mem.delete(k),
  };
  const withSchema = (o: Record<string, unknown>) =>
    mem.set(SETTINGS_KEY, JSON.stringify({ ...DEFAULT_SETTINGS, instance: "https://api.mdown.cc", ...o }));

  // an old build's default, and its data-saver chip
  withSchema({ audioBitrate: "128", audioFormat: "ogg", schema: 6 });
  expect(loadSettings().audioBitrate).toBe("320");
  expect(loadSettings().audioFormat).toBe("ogg");

  withSchema({ audioBitrate: "8", audioFormat: "mp3", schema: 6 });
  expect(loadSettings().audioBitrate).toBe("320");

  // a real choice from an old build survives
  withSchema({ audioBitrate: "64", audioFormat: "mp3", schema: 6 });
  expect(loadSettings().audioBitrate).toBe("64");

  // a legacy opus means the file it always produced, not the mp3 fallback
  expect(clampFormat("opus")).toBe("ogg");
  expect(clampFormat("nonsense")).toBe("mp3");

  // a current build's file is never rewritten
  withSchema({ audioBitrate: "128", audioFormat: "ogg", schema: 7 });
  expect(loadSettings().audioBitrate).toBe("128");

  // a first-time visitor has no schema: their picks must come back untouched
  mem.set(SETTINGS_KEY, JSON.stringify({ ...DEFAULT_SETTINGS, audioBitrate: "128", audioFormat: "ogg" }));
  expect(loadSettings().audioBitrate).toBe("128");
  expect(loadSettings().audioFormat).toBe("ogg");

  delete (globalThis as { localStorage?: unknown }).localStorage;
});