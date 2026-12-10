// node --test scripts/*.test.mjs（Node 22.18+ 直接加载 .ts）。
import { test } from "node:test";
import assert from "node:assert/strict";
import { shellUserFor, validShellUser } from "../src/lib/node-shell-user.ts";

test("节点不支持选用户时，记住的用户也不用，退回 root", () => {
  assert.equal(shellUserFor("ink", false), "root");
  assert.equal(shellUserFor("ink", true), "ink");
  assert.equal(shellUserFor(null, true), "root");
});

test("记住的值被改坏时退回 root，不会把它发给面板", () => {
  for (const bad of ["-froot", ".x", "a b", "ink;id", "a\nb", "x".repeat(33), ""]) {
    assert.equal(validShellUser(bad), false, bad);
    assert.equal(shellUserFor(bad, true), "root", bad);
  }
  for (const ok of ["ink", "ink-to", "_svc", "a.b", "x".repeat(32)]) assert.equal(validShellUser(ok), true, ok);
});
