import { useRole } from "@/components/role";
import { Fragment, useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link, useNavigate, useSearch } from "@tanstack/react-router";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { errorMessage, logClient, orOther, nodeClient, projectClient } from "@/lib/api";
import { PageHeader } from "@/pages/layout";
import { DiskIOValue, fmtBytes, fmtCount, fmtCpuShort, fmtErrorRate, fmtRate, metricRanges, RangePicker, rateParts, spanOf, type MetricRange } from "@/components/metrics";
import { Legend, TimeChart, type ChartSeries, type Pt } from "@/components/chart";
import { stateOf } from "@/components/status";
import { lacksLogService } from "@/pages/update";
import { diskIOCell } from "@/lib/disk-io";
import { ButtonLink, Empty, EmptyRow, HelpTip, Notice, QueryError, RowsSkeleton, layoutMotionCurve, layoutMotionMs, Roll, Section, Segmented, Status, Table, Td, Th } from "@/components/ui";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import { cn } from "@/lib/utils";
import { t } from "@/i18n";
import type { MetricSeries } from "@/gen/nagi/v1/common_pb";
import { NodeColumnPicker, nodeColumnLabel, useNodeColumns, useNodeNetwork, NetworkValue, type NodeColumn } from "@/components/node-columns";

const o = t.overview;

// 全局概览（docs/ui.md「全局概览」、docs/monitoring.md#全局概览）。数据都是节点存的监控序列：
// 网卡速率 node:net_rx、node:net_tx；和每个 mesh 成员之间的速率 m:<公钥>:rx、:tx，节点之间只取发送方的数；
// 对外 = 网卡 − 所有成员的速率（不小于 0），是估算值。

const refresh = 10_000;
const ago = (seconds: number) => timestampFromDate(new Date(Date.now() - seconds * 1000));

// ---- 格式 ----

// 已用 / 总量，两边都带单位：2.0 GB / 15.5 GB、86 GB / 1.0 TB。
const fmtUsed = (used: number, total: number) => `${fmtBytes(used)} / ${fmtBytes(total)}`;
const fmtTotal = fmtBytes;

// ---- 节点之间的流量 ----

// 一组速率。pairs 是 "发送节点|接收节点" → 字节/秒（只取发送方的数），rx、tx 是节点和所有成员（含面板）之间的合计。
type MeshRates = { pairs: Map<string, number>; rx: Map<string, number>; tx: Map<string, number> };

const newRates = (): MeshRates => ({ pairs: new Map(), rx: new Map(), tx: new Map() });
const inc = <K,>(m: Map<K, number>, k: K, v: number) => m.set(k, (m.get(k) ?? 0) + v);
const toHex = (b: Uint8Array) => Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");

// 面板没有自带节点时，节点和面板之间的流量单独算一行。
const panelRow = "__panel";

// MeshKeys：成员公钥 → 节点 ID。panel 是面板自己的 mesh 公钥，对应到面板自带的节点（同一台机器），没有自带节点时对应到 panelRow。
// relayed 是经面板中转的 "节点|节点"（两个方向都有）。
type MeshKeys = { peers: Map<string, string>; panel?: string; relayed?: Set<string> };

// addRate：把节点 node 上的一条 m: 序列的值记进 rates。
// 节点之间只取发送方的数。面板自己不存指标，面板发出的（例如经面板下载节点上的文件）用节点这一端的接收量算；
// 面板在自带节点那台机器上时，这部分也计入那台机器的收发，从它的对外流量里扣掉。
// m:relay 是面板替节点中转的量（只有自带节点记）：经过这台机器的网卡，不是对外流量；节点之间的那条已经由发送方记了。
function addRate(rates: MeshRates, node: string, name: string, value: number, keys: MeshKeys) {
  const relay = /^m:relay:(rx|tx)$/.exec(name);
  if (relay) {
    inc(rates[relay[1] as "rx" | "tx"], node, value);
    return;
  }
  // m:other 是到看不到的节点的流量合在一起（见 docs/panel.md#访问范围）：只从对外流量里扣，不画到哪个节点。
  const m = /^m:([0-9a-f]+|other):(rx|tx)$/.exec(name);
  if (!m) return;
  const dir = m[2] as "rx" | "tx";
  const peer = keys.peers.get(m[1]);
  // 自带节点和面板之间走本机回环，不经过网卡：既不算节点之间，也不从对外流量里扣。
  if (m[1] === keys.panel && peer === node) return;
  inc(rates[dir], node, value);
  if (!peer || peer === node) return;
  if (m[1] === keys.panel) {
    inc(rates.pairs, dir === "tx" ? `${node}|${peer}` : `${peer}|${node}`, value);
    if (peer !== panelRow) inc(rates[dir === "tx" ? "rx" : "tx"], peer, value);
    return;
  }
  if (dir === "tx") inc(rates.pairs, `${node}|${peer}`, value);
}

// ---- 桑基图 ----

const external = "__external";
const other = "__other";
// 节点超过这个数时只留流量最大的几个，其余合并成「其他」。
const sankeyMaxNodes = 8;

// relay：经面板中转的节点之间的流量，画成虚线。
type Flow = { from: string; to: string; rate: number; kind: "ext" | "mesh"; relay?: boolean };
type FlowView = "all" | "ext" | "mesh";

function useWidth() {
  const ref = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(0);
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    setWidth(el.clientWidth);
    const ro = new ResizeObserver(() => setWidth(el.clientWidth));
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  return { ref, width };
}

// 线宽只表示大致大小，准确数字看标注（docs/ui.md「流量桑基图」）。
const strokeOf = (rate: number) => Math.max(2, Math.sqrt(rate / 1024) * 0.24);

// 名称放不下时截短，完整名称在 title 里。汉字按 1em，其余按 0.58em 估算。
function fit(text: string, px: number, size: number) {
  let used = 0;
  for (let i = 0; i < text.length; i++) {
    used += (text.charCodeAt(i) > 255 ? 1 : 0.58) * size;
    if (used > px) return text.slice(0, Math.max(i - 1, 1)) + "…";
  }
  return text;
}

// mergeSmall：节点太多时，流量小的节点合并成「其他」。
type SankeyRow = { id: string; name: string; offline?: boolean };

function mergeSmall(rows: SankeyRow[], flows: Flow[]) {
  const nodes = rows.filter((r) => r.id !== external);
  if (nodes.length <= sankeyMaxNodes) return { rows, flows };
  const total = new Map<string, number>();
  for (const f of flows) {
    inc(total, f.from, f.rate);
    inc(total, f.to, f.rate);
  }
  const keep = new Set(
    [...nodes]
      .sort((a, b) => (total.get(b.id) ?? 0) - (total.get(a.id) ?? 0))
      .slice(0, sankeyMaxNodes - 1)
      .map((n) => n.id),
  );
  const pick = (id: string) => (id === external || keep.has(id) ? id : other);
  const merged = new Map<string, Flow>();
  for (const f of flows) {
    const key = `${pick(f.from)}|${pick(f.to)}|${f.kind}`;
    const old = merged.get(key);
    if (old) old.rate += f.rate;
    else merged.set(key, { ...f, from: pick(f.from), to: pick(f.to) });
  }
  return { rows: [...rows.filter((r) => r.id === external || keep.has(r.id)), { id: other, name: o.flow.other(nodes.length - keep.size) }], flows: [...merged.values()] };
}

// layoutEase：和 AutoHeight 同一条曲线，CSS 的 cubic-bezier 在 JS 里的算法。
function layoutEase(p: number) {
  const [x1, y1, x2, y2] = layoutMotionCurve;
  const at = (t: number, a: number, b: number) => 3 * (1 - t) ** 2 * t * a + 3 * (1 - t) * t ** 2 * b + t ** 3;
  let lo = 0;
  let hi = 1;
  for (let i = 0; i < 16; i++) {
    const mid = (lo + hi) / 2;
    if (at(mid, x1, x2) < p) lo = mid;
    else hi = mid;
  }
  return at((lo + hi) / 2, y1, y2);
}

// useTween：一组数值变化时平滑过渡，中途又变了就从当前值接着走。
// 新出现的值从 seeds 里的起点开始，没有起点时线宽和透明度（:w、:op）从 0 开始，其他从目标值开始。
// 透明度错开：淡出在前半段走完，淡入在后半段才开始，新旧路径不会混在一起。
function useTween(target: Record<string, number>, seeds: Record<string, number>) {
  const signature = JSON.stringify(target);
  const [current, setCurrent] = useState(target);
  const latest = useRef(target);
  useEffect(() => {
    const to: Record<string, number> = JSON.parse(signature);
    const from = latest.current;
    const show = (next: Record<string, number>) => {
      latest.current = next;
      setCurrent(next);
    };
    if (matchMedia("(prefers-reduced-motion: reduce)").matches) return show(to);
    const start = performance.now();
    let frame = 0;
    const tick = (now: number) => {
      const p = Math.min(1, (now - start) / layoutMotionMs);
      const next: Record<string, number> = {};
      for (const k of Object.keys(to)) {
        const fade = k.endsWith(":op");
        const a = from[k] ?? seeds[k] ?? (fade || k.endsWith(":w") ? 0 : to[k]);
        const local = !fade || a === to[k] ? p : to[k] < a ? Math.min(1, p / 0.5) : Math.max(0, (p - 0.3) / 0.7);
        next[k] = a + (to[k] - a) * layoutEase(local);
      }
      show(next);
      if (p < 1) frame = requestAnimationFrame(tick);
    };
    frame = requestAnimationFrame(tick);
    return () => cancelAnimationFrame(frame);
    // seeds 只在这一轮新出现的值上用，和 signature 同时变。
  }, [signature]);
  return current;
}

const flowKey = (f: Flow) => `${f.from}|${f.to}|${f.kind}`;

// 路径断流后留一会儿（显示 0 B/s）再收起：流量小的路径时有时无，否则整张图隔几秒就换一次布局。
const flowHoldMs = 30000;

function useHeldFlows(flows: Flow[]) {
  const seen = useRef(new Map<string, { flow: Flow; at: number }>());
  const now = Date.now();
  for (const f of flows) seen.current.set(flowKey(f), { flow: f, at: now });
  const live = new Set(flows.map(flowKey));
  const held: Flow[] = [];
  for (const [k, v] of seen.current) {
    if (live.has(k)) continue;
    if (now - v.at > flowHoldMs) seen.current.delete(k);
    else held.push({ ...v.flow, rate: 0 });
  }
  return [...flows, ...held];
}

// Sankey：左边发出，右边接收，每个节点和外部网络单独一行，两边顺序、高度相同。按实际宽度算布局，不整体缩放。
// 切换视图时图不重建：不属于这个视图的路径和行淡出，其余的平滑换位。所以 flows 传全部路径，这里再按视图筛选；
// 断流保留也在筛选之前算，否则切走的路径会被当成断流留下来。
// 离线节点（offline）照常占一行，名称变灰，没有路径。
// 线上不写名称和速率（线多时挤在一起看不清），悬停或点一下线时在旁边显示「发出 → 接收 速率」。
function Sankey({ rows: allRows, flows: allFlows, view }: { rows: SankeyRow[]; flows: Flow[]; view: FlowView }) {
  const { ref, width } = useWidth();
  const held = useHeldFlows(allFlows);
  const merged = mergeSmall(allRows, held.filter((f) => view === "all" || f.kind === view));
  const rows = merged.rows;
  const flows = merged.flows;
  const order = new Map(rows.map((r, i) => [r.id, i]));
  const nameOf = (id: string) => rows.find((r) => r.id === id)?.name ?? orOther(id);
  const isOffline = (id: string) => rows.some((r) => r.id === id && r.offline);
  const top = [...flows].sort((a, b) => b.rate - a.rate)[0];

  const label = Math.min(128, Math.round(width * 0.24));
  const x0 = label;
  const x3 = width - label;
  // 两边的直线段一样长，交叉区在中间。
  const x1 = x0 + Math.min(120, (x3 - x0) * 0.2);
  const x2 = x3 - Math.min(120, (x3 - x0) * 0.2);
  const cx = (x1 + x2) / 2;

  const leftGap = 4;
  const rightGap = 4;
  const groupGap = 42;
  const stackHeight = (list: Flow[], gap: number) => (list.length === 0 ? 2 : list.reduce((sum, f) => sum + strokeOf(f.rate), 0) + (list.length - 1) * gap);
  // 先排每一行，再按行算每条线两端的位置。一行的高度取两边较高的一边。
  let y = 50;
  const groups = rows.map((r) => {
    const out = flows.filter((f) => f.from === r.id).sort((a, b) => order.get(a.to)! - order.get(b.to)!);
    const into = flows.filter((f) => f.to === r.id).sort((a, b) => order.get(a.from)! - order.get(b.from)!);
    const left = stackHeight(out, leftGap);
    const right = stackHeight(into, rightGap);
    const rowHeight = Math.max(left, right);
    const center = y + rowHeight / 2;
    y += rowHeight + groupGap;
    return { id: r.id, out, into, left, right, center };
  });
  const starts = new Map<Flow, number>();
  const ends = new Map<Flow, number>();
  for (const g of groups) {
    // 两边的线都靠近名称那一行，比中心高 7。
    let py = g.center - 7 - g.left / 2;
    for (const f of g.out) {
      starts.set(f, py + strokeOf(f.rate) / 2);
      py += strokeOf(f.rate) + leftGap;
    }
    let ry = g.center - 7 - g.right / 2;
    for (const f of g.into) {
      ends.set(f, ry + strokeOf(f.rate) / 2);
      ry += strokeOf(f.rate) + rightGap;
    }
  }
  const sum = (list: Flow[]) => list.reduce((acc, f) => acc + f.rate, 0);
  // 最后一行可能有多条线，比名称那两行更低，取较低的一边，否则最下面的标注会被裁掉。
  const height = Math.max((groups[groups.length - 1]?.center ?? 0) + 13, y - groupGap + 2);
  const nameMax = Math.max(label - 8, 40);

  // 路径增减时其他线会换位置：位置、线宽都过渡（高度由外层的区块过渡），新路径淡入，消失的路径留到淡出结束。
  const leaving = useRef(new Map<string, { flow: Flow; y1: number; y2: number }>());
  const shown = useRef(new Map<string, { flow: Flow; y1: number; y2: number }>());
  type DrawnRow = { id: string; name: string; offline: boolean; center: number; send: number; receive: number };
  const leavingRows = useRef(new Map<string, DrawnRow>());
  const shownRows = useRef(new Map<string, DrawnRow>());
  const lastNow = useRef<Record<string, number>>({});
  const next = new Map(flows.map((f) => [flowKey(f), { flow: f, y1: starts.get(f)!, y2: ends.get(f)! }]));
  for (const [k, v] of shown.current) if (!next.has(k)) leaving.current.set(k, v);
  for (const k of next.keys()) leaving.current.delete(k);
  shown.current = next;
  const goal: Record<string, number> = {};
  const nextRows = new Map(
    groups.map((g) => [
      g.id,
      { id: g.id, name: nameOf(g.id), offline: isOffline(g.id), center: g.center, send: sum(g.out), receive: sum(g.into) },
    ]),
  );
  for (const [k, v] of shownRows.current) if (!nextRows.has(k)) leavingRows.current.set(k, v);
  for (const k of nextRows.keys()) leavingRows.current.delete(k);
  shownRows.current = nextRows;
  for (const [k, v] of nextRows) Object.assign(goal, { [`row:${k}`]: v.center, [`row:${k}:op`]: 1 });
  for (const [k, v] of leavingRows.current) Object.assign(goal, { [`row:${k}`]: v.center, [`row:${k}:op`]: 0 });
  // 新路径从两端所在的行当前的位置长出来，消失的路径收回所在的行，线和行不脱节。
  const seeds: Record<string, number> = {};
  for (const [k, v] of next) {
    Object.assign(goal, { [`${k}:y1`]: v.y1, [`${k}:y2`]: v.y2, [`${k}:w`]: strokeOf(v.flow.rate), [`${k}:op`]: 1 });
    if (lastNow.current[`row:${v.flow.from}`] !== undefined) seeds[`${k}:y1`] = lastNow.current[`row:${v.flow.from}`];
    if (lastNow.current[`row:${v.flow.to}`] !== undefined) seeds[`${k}:y2`] = lastNow.current[`row:${v.flow.to}`];
  }
  for (const [k, v] of leaving.current) {
    Object.assign(goal, { [`${k}:y1`]: nextRows.get(v.flow.from)?.center ?? v.y1, [`${k}:y2`]: nextRows.get(v.flow.to)?.center ?? v.y2, [`${k}:w`]: 0, [`${k}:op`]: 0 });
  }
  const now = useTween(goal, seeds);
  lastNow.current = now;
  const [, setSettled] = useState(0);
  const allGone =
    leaving.current.size + leavingRows.current.size > 0 &&
    [...leaving.current.keys()].every((k) => (now[`${k}:op`] ?? 0) < 0.01) &&
    [...leavingRows.current.keys()].every((k) => (now[`row:${k}:op`] ?? 0) < 0.01);
  useEffect(() => {
    if (!allGone) return;
    leaving.current.clear();
    leavingRows.current.clear();
    setSettled((n) => n + 1);
  }, [allGone]);
  const drawn = [...next.entries(), ...leaving.current.entries()];

  // hover：悬停（或触屏上点到）的路径和指针在图里的位置。速率跟着刷新；路径没了就不显示。
  const [hover, setHover] = useState<{ key: string; x: number; y: number }>();
  const point = (key: string, e: React.PointerEvent) => {
    const box = ref.current?.getBoundingClientRect();
    if (box) setHover({ key, x: e.clientX - box.left, y: e.clientY - box.top });
  };
  const hovered = hover && next.get(hover.key)?.flow;

  return (
    <div
      ref={ref}
      className="relative min-w-0"
      onPointerLeave={(e) => e.pointerType === "mouse" && setHover(undefined)}
      // 触屏上点到线以外的地方收起提示。
      onPointerDown={(e) => !(e.target as Element).hasAttribute("data-flow") && setHover(undefined)}
    >
      {width > 0 && (
        <svg width={width} height={height} viewBox={`0 0 ${width} ${height}`} className="block overflow-visible" role="img" aria-label={top ? o.flow.aria(nameOf(top.from), nameOf(top.to), fmtRate(top.rate)) : o.flow.empty}>
          <text x={0} y={12} className="fill-muted-foreground text-xs">
            {o.flow.send}
          </text>
          <text x={width} y={12} textAnchor="end" className="fill-muted-foreground text-xs">
            {o.flow.receive}
          </text>
          {drawn.map(([key, { flow: f, y1: toY1, y2: toY2 }]) => {
            const w = now[`${key}:w`] ?? 0;
            const y1 = now[`${key}:y1`] ?? toY1;
            const y2 = now[`${key}:y2`] ?? toY2;
            const d = `M${x0} ${y1} L${x1} ${y1} C ${cx} ${y1}, ${cx} ${y2}, ${x2} ${y2} L${x3} ${y2}`;
            const op = now[`${key}:op`] ?? 0;
            return (
              <g key={key} opacity={op} pointerEvents={op < 0.5 ? "none" : undefined}>
                <path
                  d={d}
                  fill="none"
                  strokeWidth={w}
                  strokeDasharray={f.relay ? `${Math.max(w, 4)} 4` : undefined}
                  className={cn("transition-opacity duration-150", f.kind === "ext" ? "stroke-wave" : "stroke-muted-foreground", hover?.key === key ? "opacity-100" : f.kind === "ext" ? "opacity-60" : "opacity-45")}
                />
                {/* 细线不好对准：叠一条看不见的宽线接鼠标，比线宽两边各多 8，至少 20。 */}
                <path
                  d={d}
                  data-flow=""
                  fill="none"
                  stroke="transparent"
                  strokeWidth={Math.max(w + 16, 20)}
                  pointerEvents="stroke"
                  onPointerEnter={(e) => point(key, e)}
                  onPointerMove={(e) => point(key, e)}
                  onPointerDown={(e) => point(key, e)}
                  onPointerLeave={(e) => e.pointerType === "mouse" && setHover((h) => (h?.key === key ? undefined : h))}
                />
              </g>
            );
          })}
          {[...nextRows.values(), ...leavingRows.current.values()].map((n) => {
            const center = now[`row:${n.id}`] ?? n.center;
            return (
              <g key={n.id} opacity={now[`row:${n.id}:op`] ?? 0}>
                <title>{n.name}</title>
                <text x={0} y={center - 9} className={cn("text-sm", n.offline ? "fill-muted-foreground" : "fill-foreground")}>
                  {fit(n.name, nameMax, 14)}
                </text>
                <text x={width} y={center - 9} textAnchor="end" className={cn("text-sm", n.offline ? "fill-muted-foreground" : "fill-foreground")}>
                  {fit(n.name, nameMax, 14)}
                </text>
              </g>
            );
          })}
        </svg>
      )}
      {/* 数字放在图上面的一层：SVG 文字不能逐位滚动。读屏读下面的表格。 */}
      {width > 0 && (
        <div aria-hidden className="pointer-events-none absolute inset-0">
          {[...nextRows.values(), ...leavingRows.current.values()].map((n) => {
            const top = (now[`row:${n.id}`] ?? n.center) + 8 - 12;
            const opacity = now[`row:${n.id}:op`] ?? 0;
            const cell = "absolute text-xs leading-4 whitespace-nowrap text-muted-foreground";
            return (
              <Fragment key={n.id}>
                <div className={cell} style={{ left: 0, top, opacity }}>
                  <Roll value={n.offline ? t.common.status.offline : n.send > 0 ? fmtRate(n.send) : o.flow.noSend} n={n.send} />
                </div>
                <div className={cell} style={{ right: 0, top, opacity }}>
                  <Roll value={n.offline ? t.common.status.offline : n.receive > 0 ? fmtRate(n.receive) : o.flow.noReceive} n={n.receive} />
                </div>
              </Fragment>
            );
          })}
        </div>
      )}
      {hover && hovered && (
        <div
          aria-hidden
          // 和图表提示同一种表面（chart.tsx）：popover 底色、浮层阴影、rounded-lg，不加边框。
          className="pointer-events-none absolute z-10 grid gap-1.5 rounded-lg bg-popover px-2.5 py-1.5 text-xs leading-4 whitespace-nowrap text-popover-foreground shadow-popover"
          style={{
            // 放在指针右上方；靠右边时放到左边，免得超出图。
            left: hover.x > width - 200 ? undefined : hover.x + 12,
            right: hover.x > width - 200 ? width - hover.x + 12 : undefined,
            top: Math.max(0, hover.y - 44),
          }}
        >
          <div className="text-foreground">{`${nameOf(hovered.from)} → ${nameOf(hovered.to)}`}</div>
          <div className="text-muted-foreground">
            <Roll value={fmtRate(hovered.rate)} n={hovered.rate} />
            {hovered.relay && ` · ${o.flow.relayed}`}
          </div>
        </div>
      )}
      {/* 读屏：图只有一句总结，具体路径在表格里。sr-only 加在外层：表格不受 height 和 overflow 限制，直接加会把页面撑高。 */}
      <div className="sr-only">
        <table>
          <caption>{o.flow.caption}</caption>
          <thead>
            <tr>
              <th>{o.flow.from}</th>
              <th>{o.flow.to}</th>
              <th>{o.flow.rate}</th>
            </tr>
          </thead>
          <tbody>
            {flows.map((f) => (
              <tr key={`${f.from}|${f.to}|${f.kind}`}>
                <td>{nameOf(f.from)}</td>
                <td>{nameOf(f.to)}</td>
                <td>{fmtRate(f.rate)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </div>
  );
}

// ---- 表格和数字 ----

// Stat：一个关键数字。能点的（节点、容器、项目）悬停时名称变成主文字色并加下划线，看得出是链接。
// help：数字的说明放在名称旁的问号里（触屏也能点开），不用原生 title。
function Stat({ label, value, n, unit, to, help }: { label: string; value: string | number; n?: number; unit?: string; to?: "/nodes" | "/projects"; help?: string }) {
  const inner = (
    <>
      <span className="flex items-center gap-1">
        <span className={cn("text-muted-foreground", to && "underline-offset-4 transition-colors group-hover:text-foreground group-hover:underline")}>{label}</span>
        {help && <HelpTip>{help}</HelpTip>}
      </span>
      <span className="text-2xl leading-8 font-medium tracking-tight whitespace-nowrap">
        <Roll value={String(value)} n={n} />
        {unit && (
          <>
            {" "}
            <small className="text-sm leading-8 font-normal tracking-normal text-muted-foreground">
              <Roll value={unit} n={n} />
            </small>
          </>
        )}
      </span>
    </>
  );
  const box = "grid min-w-0 gap-1";
  return to ? (
    <Link to={to} className={cn(box, "group rounded-sm outline-none focus-ring")}>
      {inner}
    </Link>
  ) : (
    <div className={box}>{inner}</div>
  );
}

// 单元格：一行放不下时截断，第一列以外是灰色（ui.md 表格）。
const cell = "truncate whitespace-nowrap text-muted-foreground";

// 列宽跟内容走（width 是除最后一列外的宽度，写在表头上），靠左排，多出来的宽度都留给最后一列。
// 窄屏收起次要列（hide 是对应的类名，表头和单元格一起用），不横向滚动整页；第一列和最后一列一直显示。
type Col = { label: string; width?: number; hide?: string };

function OverviewTable({ cols, children }: { cols: Col[]; children: ReactNode }) {
  return (
    <Table className="md:table-fixed">
      <thead>
        <tr>
          {cols.map((c) => (
            <Th key={c.label} className={c.hide} style={{ width: c.width }}>
              {c.label}
            </Th>
          ))}
        </tr>
      </thead>
      <tbody>{children}</tbody>
    </Table>
  );
}

// 列宽按最长的值定（14 号字、逐位滚动的数字，加左右各 8）：「99.9 GB / 99.9 GB」约 117、「↑ 999 KB/s ↓ 999 KB/s」约 158、
// 「100% / 12800%」约 102、英文表头「Containers」约 69。全选时 1280 宽的屏幕也放得下（共 988，内容区 992）。
const nodeColWidth: Record<NodeColumn, number> = { cpu: 120, memory: 134, disk: 134, network: 176, diskIO: 176, containers: 88 };
// 表格放得下名称（至少 80）、状态和所选的列时才分列；放不下就把同一组数值写在名称下，不截断、不隐藏。
// 所以少选几列，窄一些的屏幕也能分列。
const nodeTableMin = (columns: readonly NodeColumn[]) => columns.reduce((sum, c) => sum + nodeColWidth[c], 80 + 80);
const nodeCols = (columns: readonly NodeColumn[], wide: boolean): Col[] => [
  { label: o.nodes.name },
  { label: o.nodes.status, width: 80 },
  ...(wide ? columns : []).map(c => ({ label: nodeColumnLabel(c), width: nodeColWidth[c] })),
];

// FitsWidth：按容器实际宽度判断能不能放下 min 宽的表格（表格左右各外扩 8）。
function FitsWidth({ min, children }: { min: number; children: (fits: boolean) => ReactNode }) {
  const { ref, width } = useWidth();
  return <div ref={ref}>{children(width + 16 >= min)}</div>;
}

// 端口映射表：请求到 md、错误率和入站到 lg、容器到 xl 才显示。
const hideReq = "max-md:hidden";
const hideRate = "max-lg:hidden";
const hideContainer = "max-xl:hidden";
const routeCols: Col[] = [
  { label: o.routes.mapping, width: 176 },
  { label: o.routes.project, width: 160 },
  { label: o.routes.container, width: 136, hide: hideContainer },
  { label: o.routes.requests, width: 104, hide: hideReq },
  { label: o.routes.errorRate, width: 72, hide: hideRate },
  { label: o.routes.inbound, width: 104, hide: hideRate },
  { label: o.routes.outbound },
];

// 图表：标题、图例，下面是图形和 5 个时间。节点之间的线多时只画最大的几条。图例折行时两张图的图形仍然对齐（subgrid）。
// 图例只占一行，左右两张图才对得齐：只列前两项，其余收成 +N，完整的在悬停提示里。
const trendLegendMax = 2;

// loading：数据还没到，图里先不写「暂无数据」。
function TrendChart({ title, help, series, from, to, step, loading }: { title: string; help: string; series: ChartSeries[]; from: number; to: number; step: number; loading?: boolean }) {
  const rest = series.slice(trendLegendMax);
  return (
    <div className="row-span-2 grid min-w-0 grid-rows-subgrid gap-y-3">
      <div className="flex items-center justify-between gap-x-3">
        <span className="flex shrink-0 items-center gap-1 text-[13px] text-muted-foreground">
          {title}
          <HelpTip>{help}</HelpTip>
        </span>
        <span className="flex min-w-0 items-center gap-4 text-[13px] leading-4 whitespace-nowrap text-muted-foreground">
          <Legend series={series.slice(0, trendLegendMax)} className="min-w-0 flex-nowrap overflow-hidden" />
          {rest.length > 0 && <LegendMore series={rest} />}
        </span>
      </div>
      <TimeChart series={series} from={from} to={to} step={step} format={fmtRate} quiet={loading} />
    </div>
  );
}

// LegendMore：图例放不下的几项收成「+N」，悬停或聚焦时列出来（和 HelpTip 同一种提示，触屏上点一下显示）。
function LegendMore({ series }: { series: ChartSeries[] }) {
  const [open, setOpen] = useState(false);
  return (
    <TooltipProvider delayDuration={100}>
      <Tooltip open={open} onOpenChange={setOpen}>
        <TooltipTrigger
          type="button"
          aria-label={o.trend.more(series.length)}
          className="shrink-0 cursor-help rounded-sm outline-none hover:text-foreground focus-visible:text-foreground focus-ring"
          onClick={(e) => {
            e.preventDefault();
            setOpen(true);
          }}
        >
          +{series.length}
        </TooltipTrigger>
        <TooltipContent>
          <Legend series={series} className="flex-col gap-1.5" />
        </TooltipContent>
      </Tooltip>
    </TooltipProvider>
  );
}

// 节点之间的流量是正常数据，用几档灰区分；品牌色只给对外流量（见 docs/ui.md）。
const pairColors = ["text-foreground", "text-foreground/60", "text-muted-foreground", "text-muted-foreground/50"];

// ---- 页面 ----

// 节点上一条序列最新的值。
const latest = (s: MetricSeries | undefined) => (s && s.values.length > 0 ? s.values[s.values.length - 1] : undefined);

// liveRates：各节点 m: 序列最新的值合成当前速率。公钥对应还没取到时返回 undefined。
function liveRates(ids: string[], parts: ({ series: MetricSeries[] } | null)[] | undefined, keys: MeshKeys | undefined) {
  if (!parts || !keys) return undefined;
  const rates = newRates();
  parts.forEach((part, i) => {
    for (const series of part?.series ?? []) {
      const v = latest(series);
      if (v !== undefined && ids[i]) addRate(rates, ids[i], series.name, v, keys);
    }
  });
  return rates;
}

export function OverviewPage() {
  const search = useSearch({ strict: false }) as { flow?: "ext" | "mesh"; range?: MetricRange };
  const navigate = useNavigate();
  const view: FlowView = search.flow ?? "all";
  const range: MetricRange = search.range ?? "1h";
  const r = metricRanges.find((x) => x.value === range)!;

  // 没有「查看节点」时节点的数据一律不显示：节点数、流量和下面的节点区块（面板也不返回节点）。添加节点只给管理员。
  // 没有「查看」「查看节点」的角色（例如只有「审计日志」）不去查项目和节点，免得每次刷新都被拒绝。
  const { can, isAdmin } = useRole();
  const canNodes = can("node.view");
  const columns = useNodeColumns(canNodes);
  const canProjects = can("project.view");
  const nodes = useQuery({ queryKey: ["nodes"], queryFn: () => nodeClient.listNodes({}), refetchInterval: refresh, enabled: canNodes });
  const projects = useQuery({ queryKey: ["projects"], queryFn: () => projectClient.listProjects({}), refetchInterval: refresh, enabled: canProjects });
  const all = (nodes.data?.nodes ?? []).filter((n) => !n.pending);
  const online = all.filter((n) => n.online);
  // v0.36 及更早的节点没有图表历史接口：不去查，在各区块写明哪些节点未计入、需要升级，不当成 0。
  const readable = online.filter((n) => !lacksLogService(n.info?.version));
  const tooOld = online.filter((n) => lacksLogService(n.info?.version)).map((n) => n.name);
  const onlineKey = readable.map((n) => n.id).join(",");
  const projectList = projects.data?.projects ?? [];

  // 当前的网卡速率：取最近 1 分钟最新的一个点。
  const live = useNodeNetwork(nodes.data?.nodes ?? []);

  // 成员公钥 → 节点 ID，把 m: 序列对应到节点和面板。
  const meshKeys = useQuery({
    queryKey: ["overview-mesh-keys", onlineKey],
    queryFn: async (): Promise<MeshKeys> => {
      const [statuses, panel] = await Promise.all([
        Promise.all(online.map((n) => nodeClient.getNodeMesh({ nodeId: n.id }).catch(() => null))),
        nodeClient.getPanelMesh({}).catch(() => null),
      ]);
      const peers = new Map(statuses.flatMap((s, i) => (s ? [[toHex(s.publicKey), online[i].id] as const] : [])));
      const relayed = new Set<string>();
      statuses.forEach((s, i) => {
        for (const p of s?.peers ?? []) {
          const to = peers.get(toHex(p.publicKey));
          if (to && (p.path === "udp-relay" || p.path === "tls-relay")) relayed.add(`${online[i].id}|${to}`).add(`${to}|${online[i].id}`);
        }
      });
      if (!panel) return { peers, relayed };
      const key = toHex(panel.publicKey);
      peers.set(key, online.find((n) => n.ownEmbedded)?.id ?? panelRow);
      return { peers, panel: key, relayed };
    },
    enabled: online.length > 0,
    refetchInterval: 60_000,
    placeholderData: (prev) => prev,
  });
  const keys = meshKeys.data;

  // 当前的节点之间速率：最近 1 分钟最新的一个点。旧版本的节点没有 m: 序列。
  const liveMesh = useQuery({
    queryKey: ["overview-mesh", onlineKey],
    queryFn: async () => Promise.all(readable.map((n) => nodeClient.queryNodeMetrics({ nodeId: n.id, prefix: "m:", from: ago(60) }))),
    enabled: readable.length > 0,
    refetchInterval: refresh,
    placeholderData: (prev) => prev,
  });

  // 节点之间的历史，和网卡历史同样的时间范围和步长，时刻对齐。
  const meshHistory = useQuery({
    queryKey: ["overview-mesh-history", onlineKey, range],
    queryFn: async () => Promise.all(readable.map((n) => nodeClient.queryNodeMetrics({ nodeId: n.id, prefix: "m:", from: ago(r.seconds), step: BigInt(r.step) }))),
    enabled: readable.length > 0,
    refetchInterval: refresh,
    placeholderData: (prev) => prev,
  });

  // 趋势的网卡历史，按时间范围聚合。
  const history = useQuery({
    queryKey: ["overview-history", onlineKey, range],
    queryFn: async () => {
      const parts = await Promise.all(readable.map((n) => nodeClient.queryNodeMetrics({ nodeId: n.id, prefix: "node:net_", from: ago(r.seconds), step: BigInt(r.step) })));
      return readable.map((n, i) => ({ id: n.id, series: parts[i]?.series ?? [] }));
    },
    enabled: readable.length > 0,
    refetchInterval: refresh,
    placeholderData: (prev) => prev,
  });

  // 端口映射的请求和流量，存在收到请求的节点上。
  const routeStep = 600;
  const routeSeries = useQuery({
    queryKey: ["overview-routes", onlineKey],
    queryFn: async () => {
      const parts = await Promise.all(readable.map((n) => nodeClient.queryNodeMetrics({ nodeId: n.id, prefix: "r:", from: ago(86400), step: BigInt(routeStep) })));
      const totals = new Map<string, number>();
      const end = Date.now() / 1000;
      for (const p of parts) {
        for (const s of p?.series ?? []) {
          inc(totals, s.name, s.values.reduce((sum, v, i) => sum + v * spanOf(Number(s.times[i]), routeStep, end - 86400, end), 0));
        }
      }
      return totals;
    },
    enabled: readable.length > 0,
    refetchInterval: refresh,
    placeholderData: (prev) => prev,
  });

  // ---- 汇总 ----

  // 离线节点上的容器状态未知（docs/ui.md），不算运行中，也不算异常。
  const offlineIds = new Set(all.filter((n) => !n.online).map((n) => n.id));
  const containers = projectList.flatMap((s) =>
    (s.project?.containers ?? []).map((c) => (offlineIds.has(c.nodeId) ? undefined : stateOf((s.status?.services ?? []).filter((v) => v.container === c.name), c.deployedVersion > 0n))),
  );
  const running = containers.filter((c) => c?.tone === "success").length;
  const abnormal = containers.filter((c) => c?.tone === "danger").length;
  const offlineNames = all.filter((n) => !n.online).map((n) => n.name);
  const allOffline = all.length > 0 && online.length === 0;
  // 实时流量里离线节点照常列出（变灰），只有端口映射需要说明。
  const offlineNotice = offlineNames.length > 0 && !allOffline && <Notice tone="warning">{o.offlineExcluded(t.common.list(offlineNames))}</Notice>;
  const oldNotice = tooOld.length > 0 && (
    <Notice tone="warning" actions={<ButtonLink to="/nodes" variant="outline" readOnlyOk>{o.viewNodes}</ButtonLink>}>
      {o.tooOld(tooOld.length, t.common.list(tooOld))}
    </Notice>
  );
  // 查询失败不画成空图或 0：在对应区块显示错误。
  const flowError = live.error || liveMesh.error;
  const trendError = history.error || meshHistory.error;

  const sample = liveRates(readable.map((n) => n.id), liveMesh.data, keys);
  const ready = !!sample && !!live.data;
  // 版本够新、查询成功却没有近期 m: 序列：不是版本问题（版本过旧的节点在 oldNotice 里按版本列出）。
  // 管理员能看到节点的监控历史迁移状态，据此说明是迁移中、迁移失败，还是在等采样。
  const noMesh = readable.filter((_, i) => liveMesh.data?.[i]?.series.length === 0);
  const noMeshKey = noMesh.map((n) => n.id).join(",");
  const meshMigrations = useQuery({
    queryKey: ["overview-mesh-migrations", noMeshKey],
    queryFn: async () => Promise.all(noMesh.map((n) => logClient.queryNodeLogs({ nodeId: n.id, query: { limit: 1, migrationsOnly: true } }).then((r) => r.migrations.find((m) => m.id === "metrics")?.phase ?? "", () => "error"))),
    enabled: isAdmin && noMesh.length > 0,
    refetchInterval: refresh,
  });
  // 非管理员读不到迁移状态，读取失败也一样：只说近期暂无，不猜原因。
  const meshGap = (want: (phase: string) => boolean) => noMesh.filter((_, i) => want(isAdmin && meshMigrations.data ? meshMigrations.data[i] : "unknown")).map((n) => n.name);
  const meshMigrating = meshGap((p) => p === "pending" || p === "copying" || p === "cleanup");
  const meshFailed = meshGap((p) => p === "failed");
  const meshWaiting = meshGap((p) => p === "" || p === "complete");
  const meshUnknown = meshGap((p) => p === "unknown" || p === "error");
  const extRate = (id: string, dir: "rx" | "tx") => Math.max(0, (live.data?.get(id)?.[dir] ?? 0) - (sample?.[dir].get(id) ?? 0));
  const extIn = readable.reduce((sum, n) => sum + extRate(n.id, "rx"), 0);
  const extOut = readable.reduce((sum, n) => sum + extRate(n.id, "tx"), 0);
  const meshTotal = [...(sample?.pairs.values() ?? [])].reduce((sum, v) => sum + v, 0);

  const flows: Flow[] = [];
  if (ready) {
    for (const n of readable) {
      const inRate = extRate(n.id, "rx");
      const outRate = extRate(n.id, "tx");
      if (inRate >= 1) flows.push({ from: external, to: n.id, rate: inRate, kind: "ext" });
      if (outRate >= 1) flows.push({ from: n.id, to: external, rate: outRate, kind: "ext" });
    }
    for (const [key, rate] of sample.pairs) {
      const [from, to] = key.split("|");
      if (rate >= 1) flows.push({ from, to, rate, kind: "mesh", relay: keys?.relayed?.has(key) });
    }
  }
  const panelAlone = keys?.panel !== undefined && keys.peers.get(keys.panel) === panelRow;
  const sankeyRows: SankeyRow[] = [
    ...(view === "mesh" ? [] : [{ id: external, name: o.flow.external }]),
    ...all.map((n) => ({ id: n.id, name: n.name, offline: !n.online })),
    ...(panelAlone ? [{ id: panelRow, name: o.flow.panel }] : []),
  ];

  // ---- 趋势 ----

  const now = Date.now() / 1000;
  const buckets = new Map<number, MeshRates>();
  if (keys) {
    (meshHistory.data ?? []).forEach((part, i) => {
      const id = readable[i]?.id;
      if (!part || !id) return;
      for (const series of part.series) {
        series.values.forEach((v, j) => {
          const at = Number(series.times[j]);
          let b = buckets.get(at);
          if (!b) buckets.set(at, (b = newRates()));
          addRate(b, id, series.name, v, keys);
        });
      }
    });
  }
  const extSeries = (name: string, dir: "rx" | "tx"): Pt[] => {
    const total = new Map<number, number>();
    const count = new Map<number, number>();
    for (const part of history.data ?? []) {
      const s = part.series.find((x) => x.name === name);
      if (!s) continue;
      s.values.forEach((v, i) => {
        const at = Number(s.times[i]);
        const b = buckets.get(at);
        inc(total, at, Math.max(0, v - (b?.[dir].get(part.id) ?? 0)));
        inc(count, at, 1);
      });
    }
    const points = [...total.entries()].sort((a, b) => a[0] - b[0]);
    // 最后一个时段可能只有部分节点上报了，合计会突然变小，当作还没有数据。
    if (points.length > 1 && (count.get(points[points.length - 1][0]) ?? 0) < (count.get(points[points.length - 2][0]) ?? 0)) points.pop();
    return points;
  };
  const nameOf = (id: string) => (id === panelRow ? o.flow.panel : (all.find((n) => n.id === id)?.name ?? orOther(id)));
  const pairTotals = new Map<string, number>();
  for (const b of buckets.values()) for (const [k, v] of b.pairs) inc(pairTotals, k, v);
  const pairKeys = [...pairTotals.entries()].sort((a, b) => b[1] - a[1]).map(([k]) => k);
  const topPairs = pairKeys.slice(0, pairColors.length);
  const pairSeries: ChartSeries[] = topPairs.map((k, i) => {
    const [a, b] = k.split("|");
    return { label: `${nameOf(a)} → ${nameOf(b)}`, className: pairColors[i], points: [...buckets.entries()].sort((x, y) => x[0] - y[0]).map(([at, v]): Pt => [at, v.pairs.get(k) ?? 0]) };
  });
  if (pairKeys.length > topPairs.length) {
    const rest = new Set(pairKeys.slice(topPairs.length));
    pairSeries.push({
      label: o.trend.other(rest.size),
      className: "text-muted-foreground/50",
      points: [...buckets.entries()].sort((x, y) => x[0] - y[0]).map(([at, v]): Pt => [at, [...v.pairs.entries()].reduce((sum, [k, x]) => (rest.has(k) ? sum + x : sum), 0)]),
    });
  }

  // ---- 端口映射 ----

  const totals = routeSeries.data;
  const routeRows = projectList
    .flatMap((s) =>
      (s.project?.routes ?? []).map((route) => {
        const key = (m: string) => totals?.get(`r:${s.project!.id}/${route.name}:${m}`) ?? 0;
        // tcp/udp 的映射没有请求，写连接数和连不上容器的比例。
        const l4 = route.protocol !== "http";
        return { project: s.project!, route, req: key(l4 ? "conn" : "req"), err: key(l4 ? "fail" : "5xx"), in: key("in"), out: key("out") };
      }),
    )
    .filter((x) => x.req > 0 || x.in + x.out > 0)
    .sort((a, b) => b.in + b.out - (a.in + a.out) || b.req - a.req)
    .slice(0, 5);

  const setSearch = (patch: { flow?: "ext" | "mesh"; range?: MetricRange }) => navigate({ to: "/overview", search: (s) => ({ ...s, ...patch }), replace: true });

  const health =
    all.length === 0 ? (
      <Status>{o.health.noNodes}</Status>
    ) : abnormal > 0 ? (
      <Status tone="danger">{o.health.containersAbnormal(abnormal)}</Status>
    ) : offlineNames.length > 0 ? (
      <Status>{t.common.status.nodesOffline(offlineNames)}</Status>
    ) : (
      <Status tone="success">{o.health.ok}</Status>
    );

  const dash = "—";
  const [inValue, inUnit] = rateParts(extIn);
  const [outValue, outUnit] = rateParts(extOut);
  const [meshValue, meshUnit] = rateParts(meshTotal);
  const noNodes = nodes.isSuccess && nodes.data.nodes.length === 0;
  // 节点查询失败（没有旧数据）时，下面的区块都依赖节点，只显示上面的错误，不写「暂无流量」和空表头。
  const nodesFailed = !!nodes.error && !nodes.data;
  // 趋势图的数据还没到：节点列表、网卡历史、节点之间的历史和公钥对应都要有。
  const extLoading = nodes.isPending || history.isLoading || meshHistory.isLoading || meshKeys.isLoading;
  const meshLoading = nodes.isPending || meshHistory.isLoading || meshKeys.isLoading;

  return (
    <>
      <PageHeader
        title={o.title}
        description={
          <span className="flex flex-wrap items-center gap-x-4 gap-y-1">
            {canNodes && nodes.isSuccess && <span className="flex [&>span]:leading-5">{health}</span>}
            <span>{o.updates}</span>
          </span>
        }
      />
      {nodesFailed && <QueryError className="mb-6" error={errorMessage(nodes.error)} onRetry={() => nodes.refetch()} />}
      {projects.error && !projects.data && <QueryError className="mb-6" error={errorMessage(projects.error)} onRetry={() => projects.refetch()} />}
      {/* 列数固定，不留单独掉行的一个：宽屏 6 列，窄一些时 3 列。 */}
      <div className="grid grid-cols-3 gap-4 lg:grid-cols-6 lg:gap-x-8 max-md:grid-cols-2">
        {canNodes && <Stat label={o.stats.nodes} to="/nodes" value={nodes.data ? online.length : dash} unit={nodes.data ? `/ ${all.length}` : undefined} />}
        {canProjects && <Stat label={o.stats.containers} to="/projects" value={projects.data ? running : dash} unit={projects.data ? `/ ${containers.length}` : undefined} />}
        {canProjects && <Stat label={o.stats.projects} to="/projects" value={projects.data ? projectList.length : dash} />}
        {canNodes && (
          <>
            <Stat label={o.stats.extIn} help={o.stats.estimated} value={ready ? inValue : dash} n={extIn} unit={ready ? inUnit : undefined} />
            <Stat label={o.stats.extOut} help={o.stats.estimated} value={ready ? outValue : dash} n={extOut} unit={ready ? outUnit : undefined} />
            <Stat label={o.stats.mesh} help={o.stats.meshTitle} value={sample ? meshValue : dash} n={meshTotal} unit={sample ? meshUnit : undefined} />
          </>
        )}
      </div>

      {!canNodes ? null : noNodes ? (
        <div className="mt-6 border-t pt-6">
          <Empty
            title={o.noNodes.title}
            action={
              isAdmin && <ButtonLink to="/nodes" search={{ add: true }}>{o.noNodes.action}</ButtonLink>
            }
          >
            {o.noNodes.text}
          </Empty>
        </div>
      ) : nodesFailed ? null : (
        <>
          <Section
            title={o.flow.title}
            help={o.flow.help}
            actions={
              <Segmented
                label={o.flow.viewLabel}
                value={view}
                onChange={(v) => setSearch({ flow: v === "all" ? undefined : v })}
                items={[
                  { value: "all", label: o.flow.views.all },
                  { value: "ext", label: o.flow.views.ext },
                  { value: "mesh", label: o.flow.views.mesh },
                ]}
              />
            }
          >
            {oldNotice}
            {flowError && <QueryError error={errorMessage(flowError)} onRetry={() => { live.refetch(); liveMesh.refetch(); }} />}
            {meshMigrating.length > 0 && <Notice>{o.flow.meshMigrating(meshMigrating.length, t.common.list(meshMigrating))}</Notice>}
            {meshFailed.length > 0 && (
              <Notice tone="warning" actions={<ButtonLink to="/logs" search={{ tab: "logs", node: noMesh.find((n) => n.name === meshFailed[0])?.id }} variant="outline" readOnlyOk>{o.flow.viewLogs}</ButtonLink>}>
                {o.flow.meshFailed(meshFailed.length, t.common.list(meshFailed))}
              </Notice>
            )}
            {meshWaiting.length > 0 && <Notice>{o.flow.meshWaiting(meshWaiting.length, t.common.list(meshWaiting))}</Notice>}
            {meshUnknown.length > 0 && <Notice>{o.flow.meshNone(meshUnknown.length, t.common.list(meshUnknown))}</Notice>}
            {nodes.isPending ? (
              <RowsSkeleton />
            ) : allOffline ? (
              <EmptyRow>{o.allOffline}</EmptyRow>
            ) : readable.length === 0 ? (
              tooOld.length > 0 ? null : <EmptyRow>{o.flow.empty}</EmptyRow>
            ) : flowError ? null : !ready ? (
              <RowsSkeleton />
            ) : flows.length === 0 ? (
              <EmptyRow>{o.flow.empty}</EmptyRow>
            ) : (
              <Sankey rows={sankeyRows} flows={flows} view={view} />
            )}
          </Section>

          <Section
            title={o.trend.title}
            actions={
              <RangePicker value={range} onChange={(v) => setSearch({ range: v === "1h" ? undefined : v })} />
            }
          >
            {oldNotice}
            {trendError ? <QueryError error={errorMessage(trendError)} onRetry={() => { history.refetch(); meshHistory.refetch(); }} /> : <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,320px),1fr))] gap-8">
              <TrendChart
                title={o.trend.ext}
                help={o.trend.extHelp}
                from={now - r.seconds}
                to={now}
                step={r.step}
                series={[
                  { label: o.trend.inbound, className: "text-muted-foreground", points: extSeries("node:net_rx", "rx") },
                  { label: o.trend.outbound, className: "text-wave", points: extSeries("node:net_tx", "tx") },
                ]}
                loading={extLoading}
              />
              <TrendChart title={o.trend.mesh} help={o.trend.meshHelp} from={now - r.seconds} to={now} step={r.step} series={pairSeries} loading={meshLoading} />
            </div>}
          </Section>

          <Section
            title={o.nodes.title}
            actions={
              <>
              <NodeColumnPicker columns={columns} />
              <ButtonLink to="/nodes" variant="ghost" className="-mr-3" readOnlyOk>
                {o.nodes.viewAll}
              </ButtonLink>
              </>
            }
          >
            {nodes.isPending || columns.query.isPending ? (
              <RowsSkeleton />
            ) : columns.query.error ? (
              <QueryError error={errorMessage(columns.query.error)} onRetry={() => columns.query.refetch()} />
            ) : (
              <FitsWidth min={nodeTableMin(columns.visible)}>{(wide) => (
              <OverviewTable cols={nodeCols(columns.visible, wide)}>
                {(nodes.data?.nodes ?? []).map((n) => {
                  const u = n.online && !n.pending ? n.usage : undefined;
                  const memTotal = Number(n.info?.memoryBytes ?? 0n);
                  const disks = u?.disks ?? [];
                  const diskTotal = disks.reduce((sum, d) => sum + Number(d.totalBytes), 0) || Number(n.info?.diskBytes ?? 0n);
                  const diskUsed = disks.length > 0 ? disks.reduce((sum, d) => sum + Number(d.usedBytes), 0) : ((u?.disk ?? 0) / 100) * diskTotal;
                  const net = n.online && !n.pending ? live.data?.get(n.id) : undefined;
                  const value = (c: NodeColumn) => {
                    if (c === "network") return <NetworkValue net={net} />;
                    if (c === "diskIO") return <DiskIOValue io={diskIOCell({ online: n.online, pending: n.pending, version: n.info?.version, read: u?.diskRead, write: u?.diskWrite })} />;
                    if (c === "containers") return <Roll value={String(n.containers)} />;
                    if (!u) return dash;
                    if (c === "cpu") return <Roll value={n.info?.cpus ? `${fmtCpuShort(u.cpu)} / ${n.info.cpus * 100}%` : fmtCpuShort(u.cpu)} n={u.cpu} />;
                    if (c === "memory") return <Roll value={memTotal ? fmtUsed((u.memory / 100) * memTotal, memTotal) : fmtCpuShort(u.memory)} n={u.memory} />;
                    return <Roll value={diskTotal ? fmtUsed(diskUsed, diskTotal) : fmtCpuShort(u.disk)} n={u.disk} />;
                  };
                  return (
                    // 整行可点：点哪里都进节点页；名称仍是链接，可以 Ctrl+点击在新标签打开。
                    <tr key={n.id} className="group cursor-pointer" onClick={(e) => !(e.target as HTMLElement).closest("a") && navigate({ to: "/nodes/$nodeId", params: { nodeId: n.id } })}>
                      <Td className="min-w-0 text-foreground">
                        <Link to="/nodes/$nodeId" params={{ nodeId: n.id }} className="block truncate" title={n.name}>
                          {n.name}
                        </Link>
                        {!wide && <div className="flex flex-wrap gap-x-3 text-[13px] text-muted-foreground">
                          {columns.visible.map(c => <span key={c} className="inline-flex min-w-0 items-baseline gap-1 whitespace-nowrap">{nodeColumnLabel(c)} {value(c)}</span>)}
                        </div>}
                      </Td>
                      <Td className={cell}>
                        {n.pending ? (
                          <span className="text-warning-text">
                            <Status tone="warning">{t.common.status.pendingApproval}</Status>
                          </span>
                        ) : n.online ? (
                          <Status tone="success">{t.common.status.online}</Status>
                        ) : (
                          <Status>{t.common.status.offline}</Status>
                        )}
                      </Td>
                      {wide && columns.visible.map(c => <Td key={c} className={cell}>{value(c)}</Td>)}
                    </tr>
                  );
                })}
              </OverviewTable>
              )}</FitsWidth>
            )}
          </Section>

          {/* 节点全部离线时，「节点均离线」已经写在实时流量里，端口映射没有数据来源，整个区块不显示。 */}
          {!allOffline && (
            <Section title={o.routes.title} help={o.routes.help}>
              {offlineNotice}
              {oldNotice}
              {routeSeries.error ? (
                <QueryError error={errorMessage(routeSeries.error)} onRetry={() => routeSeries.refetch()} />
              ) : routeRows.length === 0 ? (
                readable.length > 0 && routeSeries.isPending ? (
                  <RowsSkeleton count={1} />
                ) : (
                  <EmptyRow>{o.routes.empty}</EmptyRow>
                )
              ) : (
                <OverviewTable cols={routeCols}>
                  {routeRows.map((x) => (
                    <tr key={`${x.project.id}/${x.route.name}`} className="group cursor-pointer" onClick={(e) => !(e.target as HTMLElement).closest("a") && navigate({ to: "/projects/$projectId", params: { projectId: x.project.id }, search: { tab: "network" } })}>
                      {/* 有域名时第一列写访问地址（域名），没有时写映射名。 */}
                      <Td className={cn(cell, "font-mono text-[13px] text-foreground")} title={x.route.name}>{x.route.domains[0] || x.route.name}</Td>
                      <Td className={cell}>
                        <Link to="/projects/$projectId" params={{ projectId: x.project.id }}>
                          {x.project.name}
                        </Link>
                      </Td>
                      <Td className={cn(cell, hideContainer)}>{x.route.container}</Td>
                      <Td className={cn(cell, hideReq)}><Roll value={fmtCount(x.req)} n={x.req} /></Td>
                      <Td className={cn(cell, hideRate)}><Roll value={fmtErrorRate(x.err, x.req)} /></Td>
                      <Td className={cn(cell, hideRate)}><Roll value={fmtTotal(x.in)} n={x.in} /></Td>
                      <Td className={cell}><Roll value={fmtTotal(x.out)} n={x.out} /></Td>
                    </tr>
                  ))}
                </OverviewTable>
              )}
            </Section>
          )}
        </>
      )}
    </>
  );
}
