// 节点终端的登录用户（见 docs/node-access.md#终端）：默认 root，每个节点记住上次选的，记在浏览器里。
// 节点不支持选用户（旧版本、没有 login、节点进程不是 root）时一律 root。规则以节点的校验为准，这里只挡明显不对的输入。

const key = (nodeId: string) => `nagi.nodeShellUser.${nodeId}`;

// 和节点的 shellUserRe 一样。
const userRe = /^[A-Za-z_][A-Za-z0-9_.-]{0,31}$/;

export function validShellUser(name: string): boolean {
  return userRe.test(name);
}

// shellUserFor：打开终端时用哪个用户。supported 是节点上报的 shell_user。
export function shellUserFor(saved: string | null, supported: boolean): string {
  if (!supported || !saved || !validShellUser(saved)) return "root";
  return saved;
}

export function readShellUser(nodeId: string): string | null {
  try {
    return localStorage.getItem(key(nodeId));
  } catch {
    return null;
  }
}

export function saveShellUser(nodeId: string, user: string) {
  try {
    if (user === "root") localStorage.removeItem(key(nodeId));
    else localStorage.setItem(key(nodeId), user);
  } catch {
    // 存不了就只在这次有效。
  }
}
