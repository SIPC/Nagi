// node --test scripts/*.test.mjs（Node 22.18+ 直接加载 .ts）。
import { test } from "node:test";
import assert from "node:assert/strict";
import { isCopyShortcut } from "../src/lib/terminal-keys.ts";

const key = (code, mods = {}, type = "keydown") => ({ type, code, ctrlKey: false, shiftKey: false, altKey: false, metaKey: false, ...mods });

test("只有 Ctrl+Shift+C 复制，Ctrl+C 仍是中断、粘贴不归它管", () => {
  assert.equal(isCopyShortcut(key("KeyC", { ctrlKey: true, shiftKey: true })), true);
  assert.equal(isCopyShortcut(key("KeyC", { ctrlKey: true })), false); // 中断
  assert.equal(isCopyShortcut(key("KeyV", { ctrlKey: true, shiftKey: true })), false); // 粘贴由浏览器处理
  assert.equal(isCopyShortcut(key("KeyV", { ctrlKey: true })), false); // 照旧发 ^V
  assert.equal(isCopyShortcut(key("KeyC", { shiftKey: true })), false); // 大写 C
});

test("带 Alt、Meta 的组合和松开按键不算", () => {
  assert.equal(isCopyShortcut(key("KeyC", { ctrlKey: true, shiftKey: true, altKey: true })), false);
  assert.equal(isCopyShortcut(key("KeyC", { ctrlKey: true, shiftKey: true, metaKey: true })), false);
  assert.equal(isCopyShortcut(key("KeyC", { ctrlKey: true, shiftKey: true }, "keyup")), false);
  assert.equal(isCopyShortcut(key("KeyC", { ctrlKey: true, shiftKey: true }, "keypress")), false);
});
