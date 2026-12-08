// node --test scripts/*.test.mjs（Node 22.18+ 直接加载 .ts）。
import { test } from "node:test";
import assert from "node:assert/strict";
import { argsToText, parseArgs } from "../src/lib/args.ts";
import { keepLegacyHealth } from "../src/lib/health-form.ts";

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

test("旧配置没改健康检查时保留旧写法和原来的间隔，改了时用新写法", () => {
  const same = { timeout: 0, retries: 0, start: 0 };
  // v0.37.6 只填了间隔、没有命令：继承镜像，间隔不生效；只改别的字段保存时不能变成继承并写进 7 秒。
  const noCmd = { healthIntervalSeconds: 7 };
  assert.deepEqual(keepLegacyHealth(noCmd, { mode: "inherit", command: "", interval: 7, ...same }), { healthCommand: "", healthIntervalSeconds: 7 });
  assert.equal(keepLegacyHealth(noCmd, { mode: "inherit", command: "", interval: 10, ...same }), null);
  assert.equal(keepLegacyHealth({}, { mode: "inherit", command: "", interval: 5, ...same }), null);
  assert.equal(keepLegacyHealth(noCmd, { mode: "inherit", command: "", interval: 7, ...same, retries: 2 }), null);
  // 有命令：CMD-SHELL，改命令、间隔仍是旧写法（旧节点认识）；改方式或新的时间参数用新写法。
  const cmd = { healthCommand: "curl -f localhost", healthIntervalSeconds: 5 };
  assert.deepEqual(keepLegacyHealth(cmd, { mode: "cmd-shell", command: " wget -q localhost ", interval: 9, ...same }), { healthCommand: "wget -q localhost", healthIntervalSeconds: 9 });
  assert.equal(keepLegacyHealth(cmd, { mode: "cmd-shell", command: "x", interval: 5, ...same, timeout: 3 }), null);
  assert.equal(keepLegacyHealth(cmd, { mode: "inherit", command: "", interval: 5, ...same }), null);
  // 已经是新写法的配置不走旧写法。
  assert.equal(keepLegacyHealth({ healthMode: 1, healthIntervalSeconds: 7 }, { mode: "inherit", command: "", interval: 7, ...same }), null);
});
