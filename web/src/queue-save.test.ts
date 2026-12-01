import { expect, test } from "bun:test";
import { enqueue, fitsAnalysis, handleApiError, hasUserGesture, MUSIC_LIMITS, planSaveAll } from "./queue";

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
