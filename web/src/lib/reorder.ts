// 项目页、节点页「调整顺序」的布局计算，不依赖界面，方便测试（scripts/reorder.test.mjs）。
// 一段（section）是页面上的一个分组或整张列表：key 是 "g:分组名"、未分组的 "-"，不分段时是 "*"；ids 是其中按显示顺序的项目（节点）。

export type Section = { key: string; ids: string[] };

export const sectionKey = (group: string) => (group ? `g:${group}` : "-");

// groupOfKey：段对应的分组名，未分组是 ""；"*" 不是分组，返回 undefined。
export const groupOfKey = (key: string) => (key.startsWith("g:") ? key.slice(2) : key === "-" ? "" : undefined);

export const sectionOf = (layout: Section[], id: string) => layout.find((s) => s.ids.includes(id))?.key;

// moveWithin：同一段里把 id 移到 over 的位置。
export function moveWithin(layout: Section[], id: string, over: string): Section[] {
  return layout.map((s) => {
    const from = s.ids.indexOf(id);
    const to = s.ids.indexOf(over);
    if (from < 0 || to < 0 || from === to) return s;
    const ids = s.ids.slice();
    ids.splice(to, 0, ...ids.splice(from, 1));
    return { ...s, ids };
  });
}

// moveTo：把 id 移进另一段 to，放在 over 前面（after 为真时放在后面）；over 不在那一段（例如落在分组标题或空的分组上）时放到最后。
export function moveTo(layout: Section[], id: string, to: string, over: string | undefined, after: boolean): Section[] {
  return layout.map((s) => {
    if (s.key === to) {
      const ids = s.ids.filter((x) => x !== id);
      const i = over === undefined ? -1 : ids.indexOf(over);
      ids.splice(i < 0 ? ids.length : i + (after ? 1 : 0), 0, id);
      return { ...s, ids };
    }
    return s.ids.includes(id) ? { ...s, ids: s.ids.filter((x) => x !== id) } : s;
  });
}

// moveSection：调整分组的顺序。
export function moveSection(layout: Section[], key: string, over: string): Section[] {
  const from = layout.findIndex((s) => s.key === key);
  const to = layout.findIndex((s) => s.key === over);
  if (from < 0 || to < 0 || from === to) return layout;
  const next = layout.slice();
  next.splice(to, 0, ...next.splice(from, 1));
  return next;
}

// reslot：all 是全部的顺序，next 是其中显示出来的那些的新顺序。只调换它们在 all 里占的位置，
// 其余的（被筛选掉的、别的页面才有的）保持原位；all 里没有的忽略。
export function reslot(all: string[], next: string[]): string[] {
  const known = new Set(all);
  const shown = next.filter((x) => known.has(x));
  const moved = new Set(shown);
  let i = 0;
  return all.map((x) => (moved.has(x) ? shown[i++] : x));
}

// layoutOrder：松手后的布局换算成要保存的顺序：项目（节点）的全局顺序和分组的顺序。
export function layoutOrder(allIds: string[], allGroups: string[], layout: Section[]) {
  return {
    items: reslot(allIds, layout.flatMap((s) => s.ids)),
    groups: reslot(allGroups, layout.map((s) => groupOfKey(s.key)).filter((g): g is string => !!g)),
  };
}

export const sameLayout = (a: Section[], b: Section[]) =>
  a.length === b.length && a.every((s, i) => s.key === b[i].key && s.ids.length === b[i].ids.length && s.ids.every((x, j) => x === b[i].ids[j]));
