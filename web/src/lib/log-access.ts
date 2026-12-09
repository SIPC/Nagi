// 经域名访问面板时，一次请求在面板本机日志里有两条：自带节点的 Caddy 入口记 proxy.http（项目 nagi-panel），
// 面板自己记 panel.http。日志页把入口那条并进面板那条显示（见 pages/log-entries.tsx），详情里两份正文都在。

export type AccessEntry = { kind: string; project: string; time: Date | undefined; data: Record<string, unknown> };

// 两条记录的时间都是请求开始，Caddy 先收到，相差通常不到 1 毫秒；留足余量。
export const relayWindowMs = 2000;

const same = (a: unknown, b: unknown) => a !== undefined && a !== null && Number(a) === Number(b);

// pairPanelRelays 返回 面板记录 → 入口记录。只配对状态码、读取字节、写出字节都相同、时间相差不超过 relayWindowMs 的，
// 每条只用一次，取时间最近的；对不上的两边都照常显示。
export function pairPanelRelays<T extends AccessEntry>(entries: T[]): Map<T, T> {
  const panels = entries.filter((e) => e.kind === "panel.http" && e.time);
  const pairs = new Map<T, T>();
  for (const relay of entries) {
    if (relay.kind !== "proxy.http" || relay.project !== "nagi-panel" || !relay.time) continue;
    let best: T | undefined;
    let bestGap = Infinity;
    for (const p of panels) {
      if (pairs.has(p)) continue;
      const gap = Math.abs(p.time!.getTime() - relay.time.getTime());
      if (gap > relayWindowMs || gap >= bestGap) continue;
      if (!same(p.data.status, relay.data.status) || !same(p.data.bytes_in, relay.data.bytes_in) || !same(p.data.bytes_out, relay.data.bytes_out)) continue;
      best = p;
      bestGap = gap;
    }
    if (best) pairs.set(best, relay);
  }
  return pairs;
}
