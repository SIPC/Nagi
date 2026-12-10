// node --test scripts/*.test.mjs（Node 22.18+ 直接加载 .ts）。
import { test } from "node:test";
import assert from "node:assert/strict";
import { networkByNode } from "../src/lib/node-network.ts";

const ok = (tx, rx) => ({ status: "fulfilled", value: { series: [{ name: "node:net_tx", values: [1, tx] }, { name: "node:net_rx", values: [2, rx] }] } });

test("一个节点查询失败只影响它自己，其他节点照常显示最新的值", () => {
  const m = networkByNode(["a", "b", "c"], [ok(10, 20), { status: "rejected", reason: new Error("节点 b 查询超时") }, ok(30, 40)], (e) => e.message);
  assert.deepEqual(m.get("a"), { tx: 10, rx: 20 });
  assert.deepEqual(m.get("b"), { error: "节点 b 查询超时" });
  assert.deepEqual(m.get("c"), { tx: 30, rx: 40 });
});

test("查询成功但没有采样：没有数据，不是失败，也不当成 0", () => {
  const m = networkByNode(["a"], [{ status: "fulfilled", value: { series: [] } }], String);
  assert.deepEqual(m.get("a"), { tx: undefined, rx: undefined });
  assert.equal("error" in m.get("a"), false);
});
