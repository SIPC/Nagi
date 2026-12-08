// isCopyShortcut：终端里的 Ctrl+Shift+C（复制选中的文字）。Ctrl+C 留给中断，粘贴照旧用 Ctrl+Shift+V（浏览器自带）。
// 按物理键位（code）判断，换了键盘布局、开着大写锁定也一样；带 Alt、Meta 的组合不算。
export function isCopyShortcut(e: Pick<KeyboardEvent, "type" | "code" | "ctrlKey" | "shiftKey" | "altKey" | "metaKey">) {
  return e.type === "keydown" && e.code === "KeyC" && e.ctrlKey && e.shiftKey && !e.altKey && !e.metaKey;
}
