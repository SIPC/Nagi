// 健康检查 CMD 方式的参数：一行文本和参数数组互相转换。只做切分，不展开变量和通配符：CMD 不经过 Shell，写什么就执行什么。

// parseArgs 按空白分开，单引号、双引号里的空白不分开；引号外和双引号里的反斜杠转义下一个字符。引号没配对时返回 null。
export function parseArgs(text: string): string[] | null {
  const out: string[] = [];
  let cur = "";
  let has = false;
  let quote = "";
  for (let i = 0; i < text.length; i++) {
    const ch = text[i];
    if (quote) {
      if (ch === quote) quote = "";
      else if (ch === "\\" && quote === '"' && i + 1 < text.length) cur += text[++i];
      else cur += ch;
    } else if (ch === "'" || ch === '"') {
      quote = ch;
      has = true;
    } else if (ch === "\\" && i + 1 < text.length) {
      cur += text[++i];
      has = true;
    } else if (/\s/.test(ch)) {
      if (has) out.push(cur);
      cur = "";
      has = false;
    } else {
      cur += ch;
      has = true;
    }
  }
  if (quote) return null;
  if (has) out.push(cur);
  return out;
}

// argsToText 是 parseArgs 的反过来：空的、带空白、引号或反斜杠的参数加单引号（单引号写成 '"'"'）。
export function argsToText(args: string[]): string {
  return args.map((a) => (a !== "" && /^[^\s'"\\]+$/.test(a) ? a : `'${a.replace(/'/g, `'"'"'`)}'`)).join(" ");
}
