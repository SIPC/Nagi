// node --test scripts/*.test.mjs（Node 22.18+ 直接加载 .ts）。
import { test } from "node:test";
import assert from "node:assert/strict";
import { volumeCrumbs } from "../src/lib/volume-crumbs.ts";

test("容器内路径做卷名时去掉开头的斜杠，分隔符不重复", () => {
  assert.deepEqual(volumeCrumbs("/data", []), [{ label: "data", path: "" }]);
  assert.deepEqual(volumeCrumbs("/var/lib/mysql", []), [{ label: "var/lib/mysql", path: "" }]);
});

test("多级目录每一级都回到自己的目录，名字里的空格和特殊字符原样保留", () => {
  assert.deepEqual(volumeCrumbs("/data", ["attachments", "a b", "100%#?&"]), [
    { label: "data", path: "" },
    { label: "attachments", path: "attachments" },
    { label: "a b", path: "attachments/a b" },
    { label: "100%#?&", path: "attachments/a b/100%#?&" },
  ]);
});

test("命名卷、应用文件和根目录挂载", () => {
  assert.deepEqual(volumeCrumbs("pgdata", ["base"]), [
    { label: "pgdata", path: "" },
    { label: "base", path: "base" },
  ]);
  assert.deepEqual(volumeCrumbs("应用文件", []), [{ label: "应用文件", path: "" }]);
  assert.deepEqual(volumeCrumbs("/", []), [{ label: "/", path: "" }]);
});
