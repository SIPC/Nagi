// node --test scripts/*.test.mjs（Node 22.18+ 直接加载 .ts）。
import { test } from "node:test";
import assert from "node:assert/strict";
import { pairPanelRelays } from "../src/lib/log-access.ts";

const t0 = Date.parse("2026-12-09T14:33:44Z");
const at = (ms) => new Date(t0 + ms);
const panel = (ms, bytesIn, bytesOut, status = 200) => ({ kind: "panel.http", project: "", time: at(ms), data: { status, bytes_in: bytesIn, bytes_out: bytesOut } });
const relay = (ms, bytesIn, bytesOut, status = 200, project = "nagi-panel") => ({ kind: "proxy.http", project, time: at(ms), data: { status, bytes_in: bytesIn, bytes_out: bytesOut } });

test("同一时刻的几次请求按字节数各自配对，不串", () => {
  // 截图里的情形：同一秒内几次请求，字节数各不相同。
  const p1 = panel(0, 100, 750), p2 = panel(1, 99, 574), p3 = panel(1, 135, 574);
  const r1 = relay(0, 100, 750), r2 = relay(0, 99, 574), r3 = relay(0, 135, 574);
  const pairs = pairPanelRelays([r1, p1, r3, r2, p2, p3]);
  assert.equal(pairs.size, 3);
  assert.equal(pairs.get(p1), r1);
  assert.equal(pairs.get(p2), r2);
  assert.equal(pairs.get(p3), r3);
});

test("字节数相同时取时间最近的，每条只用一次", () => {
  const near = panel(5, 2, 781), far = panel(1500, 2, 781);
  const a = relay(0, 2, 781), b = relay(1490, 2, 781);
  const pairs = pairPanelRelays([a, b, near, far]);
  assert.equal(pairs.get(near), a);
  assert.equal(pairs.get(far), b);
});

test("对不上的不合并：状态码、字节不同，时间超出范围，或者不是面板的入口", () => {
  const p = panel(0, 61, 77, 200);
  assert.equal(pairPanelRelays([p, relay(0, 61, 77, 502)]).size, 0);
  assert.equal(pairPanelRelays([p, relay(0, 61, 78)]).size, 0);
  assert.equal(pairPanelRelays([p, relay(2001, 61, 77)]).size, 0);
  assert.equal(pairPanelRelays([p, relay(0, 61, 77, 200, "shop")]).size, 0);
  // 没有字节数的旧记录不能凭 undefined 相等配上。
  assert.equal(pairPanelRelays([{ ...p, data: { status: 200 } }, { ...relay(0, 0, 0), data: { status: 200 } }]).size, 0);
});
