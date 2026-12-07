// node --test scripts/*.test.mjs（Node 22.18+ 直接加载 .ts）。
import { test } from "node:test";
import assert from "node:assert/strict";
import { argsToText, parseArgs } from "../src/lib/args.ts";

test("CMD 参数按空白切分，引号里的空白保留，不展开变量", () => {
  assert.deepEqual(parseArgs("/app/probe --url 'http://localhost:8080/a b' \"x y\" $HOME"), ["/app/probe", "--url", "http://localhost:8080/a b", "x y", "$HOME"]);
  assert.deepEqual(parseArgs("  a\\ b  ''  "), ["a b", ""]);
  assert.deepEqual(parseArgs(`"say \\"hi\\"" 'it\\s'`), ['say "hi"', "it\\s"]);
  assert.equal(parseArgs("/probe 'open"), null);
  assert.deepEqual(parseArgs("   "), []);
});

test("参数数组写回一行再切开，得到同样的数组", () => {
  for (const args of [["/probe"], ["/bin/x", "a b", "", "it's", 'q"x', "back\\slash", "$V"]]) {
    assert.deepEqual(parseArgs(argsToText(args)), args);
  }
});
