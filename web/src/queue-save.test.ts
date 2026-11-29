import { expect, test } from "bun:test";
import { hasUserGesture, planSaveAll } from "./queue";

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
