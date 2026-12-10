// 节点列表、概览节点表的「网络」一格的数据：各节点分别查网卡指标，一个节点查询失败只影响它自己那一行。

type Series = { name: string; values: number[] };

// NodeNetwork：一个节点的当前网速。error 是这个节点的查询失败（接口返回的原因），和没有采样（rx、tx 为空）分开。
export type NodeNetwork = { rx?: number; tx?: number; error?: string };

// networkByNode 把各节点的查询结果（Promise.allSettled 的结果，顺序和 ids 相同）换成按节点 ID 的网速。
export function networkByNode(ids: string[], results: PromiseSettledResult<{ series: Series[] }>[], describe: (err: unknown) => string) {
  return new Map(
    ids.map((id, i): [string, NodeNetwork] => {
      const r = results[i];
      if (r.status === "rejected") return [id, { error: describe(r.reason) }];
      const last = (name: string) => r.value.series.find((s) => s.name === name)?.values.at(-1);
      return [id, { rx: last("node:net_rx"), tx: last("node:net_tx") }];
    }),
  );
}
