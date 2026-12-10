// node --test scripts/*.test.mjs（Node 22.18+ 直接加载 .ts）。
import { test } from "node:test";
import assert from "node:assert/strict";
import { layoutOrder, moveSection, moveTo, moveWithin } from "../src/lib/reorder.ts";

const layout = [
  { key: "g:kuke", ids: ["b", "z", "a"] },
  { key: "g:Alpha", ids: ["e", "d"] },
  { key: "-", ids: ["f"] },
];

test("拖到另一个分组：落在某一项前面或后面，原分组去掉它；落在分组上（没有目标项）放到最后", () => {
  assert.deepEqual(moveTo(layout, "b", "g:Alpha", "d", false), [
    { key: "g:kuke", ids: ["z", "a"] },
    { key: "g:Alpha", ids: ["e", "b", "d"] },
    { key: "-", ids: ["f"] },
  ]);
  assert.deepEqual(moveTo(layout, "b", "g:Alpha", "e", true)[1].ids, ["e", "b", "d"]);
  assert.deepEqual(moveTo(layout, "a", "-", undefined, false), [
    { key: "g:kuke", ids: ["b", "z"] },
    { key: "g:Alpha", ids: ["e", "d"] },
    { key: "-", ids: ["f", "a"] },
  ]);
});

test("同一组里移动：往后拖放在目标后面，往前拖放在目标前面，别的组不变", () => {
  assert.deepEqual(moveWithin(layout, "b", "a")[0].ids, ["z", "a", "b"]);
  assert.deepEqual(moveWithin(layout, "a", "b")[0].ids, ["a", "b", "z"]);
  assert.equal(moveWithin(layout, "b", "a")[1], layout[1]);
});

test("保存的顺序：只调换显示出来的项目所占的位置，被筛选掉的留在原位；未分组不算分组", () => {
  // x、y 被筛选掉了（不在页面上），分别夹在 kuke 和 Alpha 的项目之间。
  const all = ["b", "x", "z", "a", "e", "y", "d", "f"];
  const moved = moveSection(moveTo(layout, "b", "g:Alpha", "d", true), "g:Alpha", "g:kuke");
  assert.deepEqual(layoutOrder(all, ["kuke", "Alpha", "old"], moved), {
    items: ["e", "x", "d", "b", "z", "y", "a", "f"],
    groups: ["Alpha", "kuke", "old"],
  });
});
