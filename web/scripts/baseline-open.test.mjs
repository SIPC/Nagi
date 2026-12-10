// node --test scripts/*.test.mjs（Node 22.18+ 直接加载 .ts）。
import { test } from "node:test";
import assert from "node:assert/strict";
import { baselineOpen } from "../src/lib/baseline-open.ts";

test("只有建立中时默认收起，有要处理的基线时自动展开", () => {
  assert.equal(baselineOpen("", null), false);
  assert.equal(baselineOpen("n1/surge/p/web", null), true);
});

test("要处理的几项没变时照用户的选择", () => {
  assert.equal(baselineOpen("", { open: true, issues: "" }), true);
  assert.equal(baselineOpen("n1/surge/p/web", { open: false, issues: "n1/surge/p/web" }), false);
});

test("出现新的问题时重新展开，问题都解决后回到收起", () => {
  assert.equal(baselineOpen("n1/surge/p/web\nn2/surge/p/db", { open: false, issues: "n1/surge/p/web" }), true);
  assert.equal(baselineOpen("", { open: true, issues: "n1/surge/p/web" }), false);
});
