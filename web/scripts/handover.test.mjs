import { test } from "node:test";
import assert from "node:assert/strict";
import { compareHandoverValues, handoverRefs } from "../src/lib/handover.ts";

const row = (kind, id, fields = {}) => ({ kind, id, revision: `revision:${id}`, status: "pending", action: "confirm", ...fields });

test("bulk recovery submits only reviewed, server-authorized items and never writes settings", () => {
  const items = [
    row("egress", "keep-blocking", { source: { egress: { mode: "block", allow: ["192.168.1.20:5432"] } } }),
    row("node", "eligible-node", { source: { isolated: false } }),
    row("node", "isolated-node", { target: { isolated: true } }),
    row("egress", "loosen-egress", { action: "open", status: "manual" }),
    row("project_link", "peer-missing", { status: "waiting" }),
    row("project_link", "peer-conflict", { status: "conflict" }),
    row("project_link", "peer-arrived"),
    row("egress", "legacy", { status: "unknown" }),
    row("backup", "backup-dir"),
    row("failover", "takeover"),
    row("new_kind", "unsupported"),
  ];
  const reviewed = new Map(items.map(({ id, revision }) => [id, revision]));
  const batch = { reviewOnly: false, items };
  assert.deepEqual(handoverRefs(batch, reviewed, false), [
    { itemId: "keep-blocking", revision: "revision:keep-blocking" },
    { itemId: "eligible-node", revision: "revision:eligible-node" },
    { itemId: "peer-arrived", revision: "revision:peer-arrived" },
  ]);
  assert.deepEqual(handoverRefs({ ...batch, reviewOnly: true }, reviewed, false), []);
});

test("retry submits only the failed row at its reviewed current revision", () => {
  const batch = { reviewOnly: false, items: [
    row("project", "done", { status: "saved" }),
    row("route", "retry-me", { status: "failed", revision: "new" }),
    row("route", "unselected-failure", { status: "failed" }),
    row("project_link", "newly-ready"),
  ] };
  const reviewed = new Map([["done", "revision:done"], ["retry-me", "old"], ["newly-ready", "revision:newly-ready"]]);
  assert.deepEqual(handoverRefs(batch, reviewed, true), []);
  reviewed.set("retry-me", "new");
  assert.deepEqual(handoverRefs(batch, reviewed, true), [{ itemId: "retry-me", revision: "new" }]);
  assert.deepEqual(handoverRefs(batch, reviewed, false), [{ itemId: "newly-ready", revision: "revision:newly-ready" }]);
  batch.items[1].status = "pending"; // The last confirmation can fail while the current diff is still eligible.
  const failures = new Set(["retry-me"]);
  assert.deepEqual(handoverRefs(batch, reviewed, true, failures), [{ itemId: "retry-me", revision: "new" }]);
  assert.deepEqual(handoverRefs(batch, reviewed, false, failures), [{ itemId: "newly-ready", revision: "revision:newly-ready" }]);
});

test("comparisons preserve missing evidence and distinguish rule changes from order", () => {
  const egress = (mode, allow) => ({ egress: { mode, allow } });
  const original = egress("block", ["192.168.1.20:5432", "10.0.0.5:443"]);
  assert.equal(compareHandoverValues(original, undefined), "unknown");
  assert.equal(compareHandoverValues({ isolated: false }, {}), "unknown");
  assert.equal(compareHandoverValues({ isolated: false }, { isolated: true }), "different");
  assert.equal(compareHandoverValues(original, egress("block", ["10.0.0.5:443", "192.168.1.20:5432"])), "same");
  assert.equal(compareHandoverValues(original, egress("block", ["10.0.0.6:443", "192.168.1.20:5432"])), "different");
  assert.equal(compareHandoverValues(egress("block", []), egress("log", [])), "different");
});
