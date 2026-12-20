import type { HandoverBatch, HandoverItem, HandoverItemRef, HandoverValue } from "../gen/nagi/v1/api_pb";

export const handoverKinds = [
  "egress", "node", "project", "container", "project_link", "route", "backup", "failover",
  "witness", "alert_policy", "node_settings", "project_settings",
] as const;

export function handoverKind(kind: string) {
  return handoverKinds.find((known) => known === kind);
}

export function canConfirmHandoverItem(batch: Pick<HandoverBatch, "reviewOnly">, item: HandoverItem) {
  const kind = handoverKind(item.kind);
  return !batch.reviewOnly && !!kind && kind !== "backup" && kind !== "failover"
    && item.action === "confirm" && !!item.revision
    && (item.status === "pending" || item.status === "failed")
    && !(kind === "node" && (item.source?.isolated || item.target?.isolated || item.effective?.isolated));
}

// 提交已审阅的版本。刷新后版本、状态或权限有变时，不能替换版本继续提交。
export function handoverRefs(batch: HandoverBatch, reviewed: ReadonlyMap<string, string>, retry: boolean, failedIds?: ReadonlySet<string>) {
  return batch.items.flatMap((item): Pick<HandoverItemRef, "itemId" | "revision">[] =>
    canConfirmHandoverItem(batch, item) && (item.status === "failed" || !!failedIds?.has(item.id)) === retry && reviewed.get(item.id) === item.revision
      ? [{ itemId: item.id, revision: item.revision }]
      : [],
  );
}

// 缺少字段不能据此判断一致或变更。放行规则不分顺序。
export function compareHandoverValues(a: HandoverValue | undefined, b: HandoverValue | undefined) {
  if (!a || !b) return "unknown";
  const diffs: boolean[] = [];
  if (a.isolated !== undefined && b.isolated !== undefined) diffs.push(a.isolated !== b.isolated);
  const x = a.egress;
  const y = b.egress;
  if (x?.mode && y?.mode) {
    diffs.push(x.mode !== y.mode);
    const left = new Set(x.allow);
    const right = new Set(y.allow);
    diffs.push(left.size !== right.size || [...left].some((value) => !right.has(value)));
  }
  // 有具体字段时，说明文字不参与比较。
  if (!a.egress && !b.egress && a.isolated === undefined && b.isolated === undefined && a.summary && b.summary) {
    diffs.push(a.summary !== b.summary);
  }
  if (diffs.includes(true)) return "different";
  if (!diffs.length || !!x !== !!y || (x && y && (!x.mode || !y.mode)) || (a.isolated === undefined) !== (b.isolated === undefined)) return "unknown";
  return "same";
}
