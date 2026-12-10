// 日志页「基线建立进度」是否展开（见 docs/monitoring.md#基线）。
// 默认收成一行；有要人处理的基线（数据中断、请升级节点）时自动展开。
// 用户手动展开、收起后记在浏览器里，连同当时要处理的是哪几项：这几项没变就照用户的选择，出现新的问题或问题都解决了再按默认来。

export type BaselineChoice = { open: boolean; issues: string };

const key = "nagi.logs.baselinesOpen";

// issues：要处理的几项的标识，排好序连起来，没有时为空。
export function baselineOpen(issues: string, saved: BaselineChoice | null): boolean {
  if (saved && saved.issues === issues) return saved.open;
  return issues !== "";
}

export function readBaselineChoice(): BaselineChoice | null {
  try {
    const v = JSON.parse(localStorage.getItem(key) ?? "null");
    return v && typeof v.open === "boolean" && typeof v.issues === "string" ? v : null;
  } catch {
    return null;
  }
}

export function saveBaselineChoice(choice: BaselineChoice) {
  try {
    localStorage.setItem(key, JSON.stringify(choice));
  } catch {
    // 存不了就只在这次有效。
  }
}
