// 把粘贴进来的 docker run 命令解析成镜像表单的字段（添加容器的「从 docker run 填入」）。只在浏览器里解析，不执行。
// 粘贴的内容常来自 README 或网页：可能带提示符、注释、几条命令、Windows 和 PowerShell 的续行、排版替换过的引号和破折号，
// 所以先整理成 shell 的写法再切分；也可能是 compose 片段或 docker compose 命令，交给容器组。
// 表单没有对应字段、或含义和 docker run 不同的参数记进 notes，填入后列给用户看，不悄悄丢掉；
// 一个参数解析不了只记一条，不让整条命令失败。

export type DockerRunReason =
  | "unsupported"
  | "network"
  | "restart"
  | "workdir"
  | "rm"
  | "bindIp"
  | "sameHostPort"
  | "hostRange"
  | "tooManyPorts"
  | "bindMount"
  | "hostPath"
  | "bindFile"
  | "tmpfs"
  | "mountOption"
  | "envFile"
  | "envHost"
  | "shellVar"
  | "quote"
  | "badValue"
  | "name"
  | "otherRun"
  | "pull"
  | "volumeCreate"
  | "extra";

export type DockerRunNote = {
  // 原样的参数或命令，例如 --privileged、-p 127.0.0.1:8000:80。
  arg: string;
  reason: DockerRunReason;
};

export type DockerRun = {
  kind: "run";
  image: string;
  name: string;
  // 镜像后面的参数，写成一行（compose 的 command 字符串，按引号切分）。
  command: string;
  // 表单的写法：节点端口:容器端口[/udp]。
  ports: string[];
  // 容器内路径。
  volumes: string[];
  env: [string, string][];
  memoryMb: number;
  cpus: number;
  health: { mode: "inherit" | "cmd-shell" | "disabled"; command: string; interval: number; timeout: number; retries: number; start: number };
  notes: DockerRunNote[];
};

// 粘贴的是 compose：compose 是整理好的 compose 文件（docker compose 命令时为空），name 是只有一个服务时的服务名。
export type ComposePaste = { kind: "compose"; compose: string; name: string };

export class DockerRunError extends Error {
  readonly code: "empty" | "notDockerRun" | "noImage";
  constructor(code: DockerRunError["code"]) {
    super(code);
    this.code = code;
  }
}

// ---- docker run 的参数 ----

// 不带值的参数（docker run --help，加上 podman、nerdctl 常见的）。
const boolFlags = new Set([
  "detach",
  "disable-content-trust",
  "help",
  "init",
  "interactive",
  "no-healthcheck",
  "oom-kill-disable",
  "privileged",
  "publish-all",
  "quiet",
  "read-only",
  "rm",
  "sig-proxy",
  "tty",
  "use-api-socket",
  "replace",
  "read-only-tmpfs",
  "no-hosts",
  "http-proxy",
  "env-host",
  "rmi",
]);
// 带值的参数。不认识的参数按不带值处理（除非写成 --x=v），不会把后面的镜像当成它的值吃掉。
const valueFlags = new Set(
  `add-host annotation attach blkio-weight blkio-weight-device cap-add cap-drop cgroup-parent cgroupns cidfile cpu-count cpu-percent
  cpu-period cpu-quota cpu-rt-period cpu-rt-runtime cpu-shares cpus cpuset-cpus cpuset-mems detach-keys device device-cgroup-rule
  device-read-bps device-read-iops device-write-bps device-write-iops dns dns-opt dns-option dns-search domainname entrypoint env env-file
  expose gpus group-add health-cmd health-interval health-retries health-start-interval health-start-period health-timeout hostname
  io-maxbandwidth io-maxiops ip ip6 ipc isolation kernel-memory label label-file link link-local-ip log-driver log-opt mac-address memory
  memory-reservation memory-swap memory-swappiness mount name net net-alias network network-alias oom-score-adj pid pids-limit platform
  publish pull restart runtime security-opt shm-size stop-signal stop-timeout storage-opt sysctl tmpfs ulimit user userns uts volume
  volume-driver volumes-from workdir pod secret uidmap gidmap arch os variant authfile cgroups creds pidfile requires retry retry-delay
  sdnotify seccomp-policy systemd timeout tz umask unsetenv health-on-failure health-startup-cmd health-startup-interval
  health-startup-retries health-startup-success health-startup-timeout hosts-file chrootdirs image-volume init-path passwd-entry
  group-entry personality preserve-fds rdt-class cpu-rt-runtime namespace`.split(/\s+/),
);
const shortFlags: Record<string, string> = {
  d: "detach",
  i: "interactive",
  t: "tty",
  P: "publish-all",
  q: "quiet",
  a: "attach",
  c: "cpu-shares",
  e: "env",
  h: "hostname",
  l: "label",
  m: "memory",
  p: "publish",
  u: "user",
  v: "volume",
  w: "workdir",
};
// 只影响 docker run 怎么运行这条命令，Nagi 里没有意义，不提示。
const ignored = new Set(["detach", "interactive", "tty", "attach", "sig-proxy", "quiet", "help", "disable-content-trust", "pull", "detach-keys", "cidfile", "replace"]);
// 和项目内网冲突、由 Nagi 管的网络参数。
const networkFlags = new Set(["network", "net", "link", "network-alias", "net-alias", "ip", "ip6", "link-local-ip"]);

// ---- 整理粘贴的内容 ----

const knownLong = new Set([...boolFlags, ...valueFlags]);

function normalize(text: string): string {
  let s = text.replace(/\r\n?/g, "\n");
  // 网页里的不可见字符和各种空格。
  s = s.replace(/[\u200B-\u200D\u2060\uFEFF]/g, "").replace(/[\u00A0\u1680\u2000-\u200A\u202F\u205F\u3000]/g, " ");
  // 排版替换过的引号。
  s = s.replace(/[“”„‟＂]/g, '"').replace(/[‘’‚‛＇]/g, "'"); // i18n-ignore
  // 排版替换过的破折号：—name、–name 是 --name，–d 是 -d。按后面的名字是不是认识的长参数判断。
  s = s.replace(/(^|[\s=])([—–―−‐‑－]+-*|-[—–―−‐‑－]+)([A-Za-z][\w-]*)/g, (_, pre: string, _d: string, word: string) => // i18n-ignore
    pre + (knownLong.has(word) || word.length > 2 ? "--" : "-") + word,
  );
  // Windows 路径（C:\data、D:\media）里的反斜杠不是转义，换成 /，后面按主机目录处理。
  s = s.replace(/(^|[\s="'])([A-Za-z]:)((?:\\[^\s\\:"']+)+\\?)/g, (_, pre: string, drive: string, path: string) => pre + drive + path.replace(/\\/g, "/"));
  // 输入法打出来的全角冒号（8080：80）。
  s = s.replace(/(\d)：(\d)/g, "$1:$2"); // i18n-ignore
  // Markdown 代码块的围栏。
  s = s.replace(/^[ \t]*(```|~~~).*$/gm, "");
  // 续行：反斜杠后面多了空格，或者跟着注释（Jellyfin 文档里的 \ # Alternatively …，在 shell 里其实会断开）；Windows cmd 的 ^；PowerShell 的 `。
  s = s.replace(/\\[ \t]+(?:#[^\n]*)?\n/g, "\\\n").replace(/[ \t]\^[ \t]*\n/g, " ").replace(/[ \t]`[ \t]*\n/g, " ");
  // 行首的提示符：$、#、%、>、user@host:~$、[user@host ~]#、PS C:\>，后面紧跟命令时去掉。
  s = s.replace(/^[ \t]*(?:PS [^>\n]*>|\[[^\]\n]*\][$#]|[\w.-]+@[\w.-]+:\S*[ \t]*[$#]|[^\s$#%>]*[$#%>])[ \t]+(?=(?:sudo[ \t]+)?(?:docker|podman|nerdctl)\b)/gm, "");
  // 网页上丢了反斜杠的折行：docker run 那一行之后、比它缩进更多的行接到上一行（不是另一条命令或注释时）。
  const out: string[] = [];
  let inRun = false;
  let runIndent = 0;
  let cont = false;
  for (const line of s.split("\n")) {
    const indent = line.match(/^[ \t]*/)![0].length;
    const body = line.trim();
    if (!cont && inRun && body && indent > runIndent && !body.startsWith("#") && !commandWord.test(body)) {
      out[out.length - 1] += " " + body;
      cont = body.endsWith("\\");
      continue;
    }
    if (!cont) {
      inRun = runStart.test(line);
      runIndent = indent;
    }
    cont = body.endsWith("\\");
    out.push(line);
  }
  return out.join("\n");
}
const runStart = /^\s*(?:sudo\s+)?(?:docker|podman|nerdctl)(?:\.exe)?\s+(?:container\s+)?(?:run|create)\b/;
const commandWord = /^(?:sudo|docker|podman|nerdctl|docker-compose|cd|mkdir|curl|wget|git|echo|export|chmod|chown|cp|mv|rm|ls|cat)(?:\s|$)/;

// ---- 按 shell 的规则切分 ----

type Word = { text: string; dollar: boolean; unclosed: boolean };
type Cmd = { words: Word[]; raw: string };

// tokenize 按 POSIX shell 切分：反斜杠加换行是续行；单引号里原样；双引号里反斜杠只转义 $ ` " \ 和换行；
// $(…) 和 `…` 原样保留；不展开变量。没有转义的换行、;、&、| 分开命令。引号没配对时去掉这个引号，记下来提示。
// dollar：参数里有没有 shell 本来会展开的东西（引号外或双引号里的 $、命令替换、cmd 的 %VAR%）。
function tokenize(text: string): Cmd[] {
  const cmds: Cmd[] = [];
  let words: Word[] = [];
  let start = 0;
  let cur = "";
  let has = false;
  let dollar = false;
  let unclosed = false;
  const endWord = () => {
    if (has) words.push({ text: cur, dollar: dollar || /%[A-Za-z_]\w*%/.test(cur), unclosed });
    cur = "";
    has = false;
    dollar = false;
    unclosed = false;
  };
  const endCmd = (end: number) => {
    endWord();
    if (words.length > 0) cmds.push({ words, raw: text.slice(start, end) });
    words = [];
    start = end + 1;
  };
  // closing 找和 i 处配对的引号。引号不跨过没有续行的换行：粘贴的说明文字里的 it's 不会把后面的命令吞进引号。
  const closing = (i: number, q: string) => {
    for (let j = i + 1; j < text.length; j++) {
      if (text[j] === "\\" && q === '"') j++;
      else if (text[j] === q) return j;
      else if (text[j] === "\n" && text[j - 1] !== "\\") return -1;
    }
    return -1;
  };
  // 从 i（指向 $( 的 $）读到配对的 )，返回 ) 的位置；没有配对时返回 -1。
  const subst = (i: number) => {
    let depth = 0;
    for (let j = i + 1; j < text.length; j++) {
      if (text[j] === "(") depth++;
      else if (text[j] === ")" && --depth === 0) return j;
    }
    return -1;
  };
  for (let i = 0; i < text.length; i++) {
    const ch = text[i];
    if (ch === "\\") {
      const next = text[i + 1];
      if (next === "\n") i++;
      else if (next !== undefined) {
        cur += next;
        has = true;
        i++;
      }
    } else if (ch === "'") {
      const close = closing(i, "'");
      if (close < 0) unclosed = true;
      else {
        cur += text.slice(i + 1, close);
        i = close;
      }
      has = true;
    } else if (ch === '"') {
      const close = closing(i, '"');
      has = true;
      if (close < 0) {
        unclosed = true;
        continue;
      }
      for (let j = i + 1; j < close; j++) {
        const c = text[j];
        if (c === "\\" && '$`"\\\n'.includes(text[j + 1])) {
          if (text[j + 1] !== "\n") cur += text[j + 1];
          j++;
        } else {
          if (c === "$" || c === "`") dollar = true;
          cur += c;
        }
      }
      i = close;
    } else if (ch === "$" && text[i + 1] === "(" && subst(i) > 0) {
      const close = subst(i);
      cur += text.slice(i, close + 1);
      has = true;
      dollar = true;
      i = close;
    } else if (ch === "`" && text.indexOf("`", i + 1) > 0) {
      const close = text.indexOf("`", i + 1);
      cur += text.slice(i, close + 1);
      has = true;
      dollar = true;
      i = close;
    } else if (ch === "#" && !has) {
      // 注释到行尾。
      while (i + 1 < text.length && text[i + 1] !== "\n") i++;
    } else if (ch === "\n" || ch === ";" || ch === "&" || ch === "|") {
      endCmd(i);
    } else if (/\s/.test(ch)) {
      endWord();
    } else {
      if (ch === "$") dollar = true;
      cur += ch;
      has = true;
    }
  }
  endCmd(text.length);
  return cmds;
}

// short：提示里显示的命令，合成一行，太长时截断。
function short(raw: string) {
  const s = raw.replace(/\\\n/g, " ").replace(/\s+/g, " ").trim();
  return s.length > 80 ? s.slice(0, 79) + "…" : s;
}

// classify 认出一条命令是什么，run 时返回参数开始的位置。
function classify(words: string[]): { type: "run"; at: number } | { type: "compose" | "pull" | "volumeCreate" | "other" } {
  let i = 0;
  while (i < words.length && /^[A-Za-z_]\w*=/.test(words[i])) i++;
  if (words[i] === "sudo") for (i++; i < words.length && words[i].startsWith("-"); i++);
  const prog = (words[i] ?? "").replace(/^.*[\\/]/, "").replace(/\.exe$/i, "");
  if (prog === "docker-compose" || prog === "podman-compose") return { type: "compose" };
  if (!["docker", "podman", "nerdctl"].includes(prog)) return { type: "other" };
  // 子命令前的全局参数，例如 docker --context x、nerdctl -n k8s.io。
  for (i++; i < words.length && words[i].startsWith("-"); i++) {
    if (!words[i].includes("=") && /^(-H|--host|--context|-c|--config|-n|--namespace|--log-level|-l|--connection|--url|--identity|--address)$/.test(words[i])) i++;
  }
  if (words[i] === "container") i++;
  const sub = words[i];
  if (sub === "run" || sub === "create") return { type: "run", at: i + 1 };
  if (sub === "compose") return { type: "compose" };
  if (sub === "pull" || (sub === "image" && words[i + 1] === "pull")) return { type: "pull" };
  if (sub === "volume" && words[i + 1] === "create") return { type: "volumeCreate" };
  return { type: "other" };
}

// ---- compose 片段 ----

// composeFromYaml：像 compose 的文本整理成完整的 compose 文件；不像时返回 null。
// 有 services: 的原样用；只有一个服务（web:\n  image: …）的包进 services:；只有服务内容（image: …）的再起一个服务名。
function composeFromYaml(text: string): { compose: string; name: string } | null {
  const lines = text.split("\n");
  while (lines.length && !lines[0].trim()) lines.shift();
  while (lines.length && !lines[lines.length - 1].trim()) lines.pop();
  if (lines.length === 0) return null;
  const indent = Math.min(...lines.filter((l) => l.trim()).map((l) => l.match(/^ */)![0].length));
  const body = lines.map((l) => l.slice(indent).replace(/\s+$/, ""));
  const content = body.filter((l) => l && !l.startsWith("#"));
  const serviceNames = (ls: string[], depth: number) =>
    ls.filter((l) => new RegExp(`^ {${depth}}[\\w.-]+:\\s*$`).test(l) && !/^\s*(volumes|networks|secrets|configs):/.test(l)).map((l) => l.trim().slice(0, -1));
  const single = (names: string[]) => (names.length === 1 ? names[0].toLowerCase().replace(/[^a-z0-9-]+/g, "-").replace(/^-+|-+$/g, "") : "");
  if (content.some((l) => /^services:\s*$/.test(l))) {
    const after = body.slice(body.findIndex((l) => /^services:\s*$/.test(l)) + 1);
    const end = after.findIndex((l) => /^\S/.test(l));
    const svc = end < 0 ? after : after.slice(0, end);
    const depth = Math.min(...svc.filter((l) => l.trim()).map((l) => l.match(/^ */)![0].length));
    return { compose: body.join("\n") + "\n", name: single(serviceNames(svc, depth)) };
  }
  if (/^[\w.-]+:\s*$/.test(content[0] ?? "") && content.some((l) => /^\s+image:\s*\S/.test(l))) {
    return { compose: "services:\n" + body.map((l) => (l ? "  " + l : l)).join("\n") + "\n", name: single(serviceNames(body, 0)) };
  }
  const image = content.map((l) => l.match(/^image:\s*["']?([^"'\s]+)/)?.[1]).find(Boolean);
  if (image && content.every((l) => /^([\w.-]+:|\s|-)/.test(l))) {
    const name = image.split("@")[0].split("/").pop()!.split(":")[0].toLowerCase().replace(/[^a-z0-9-]+/g, "-").replace(/^-+|-+$/g, "") || "app";
    return { compose: `services:\n  ${name}:\n` + body.map((l) => (l ? "    " + l : l)).join("\n") + "\n", name };
  }
  return null;
}

// ---- 数值 ----

// seconds 把 Go 的时长（30s、1m30s、1h、500ms）换成整秒，不足一秒进成一秒；写错时返回 null。
function seconds(v: string): number | null {
  const s = v.trim();
  if (!/^(?:\d+(?:\.\d+)?(?:h|m|s|ms|us|µs|ns))+$/.test(s)) return null;
  const unit: Record<string, number> = { h: 3600, m: 60, s: 1, ms: 1e-3, us: 1e-6, µs: 1e-6, ns: 1e-9 };
  let total = 0;
  for (const [, n, u] of s.matchAll(/(\d+(?:\.\d+)?)(h|ms|m|s|us|µs|ns)/g)) total += Number(n) * unit[u];
  return Math.ceil(total - 1e-9);
}

// megabytes 把 docker 的内存写法（512m、1g、1.5g、512MB、1GiB，没有单位是字节）换成 MB，不足 1 MB 进成 1 MB。
function megabytes(v: string): number | null {
  const m = v.trim().match(/^(\d+(?:\.\d+)?)\s*([bkmgt]?)i?b?$/i);
  if (!m) return null;
  const pow: Record<string, number> = { "": -2, b: -2, k: -1, m: 0, g: 1, t: 2 };
  return Math.max(1, Math.ceil(Number(m[1]) * 1024 ** pow[m[2].toLowerCase()] - 1e-9));
}

// range 读 8080 或 8080-8090，返回起止；写错或越界时返回 null。
function range(s: string): [number, number] | null {
  const m = s.match(/^(\d+)(?:-(\d+))?$/);
  if (!m) return null;
  const a = Number(m[1]);
  const b = Number(m[2] ?? m[1]);
  return a >= 1 && b <= 65535 && a <= b ? [a, b] : null;
}

// quote：参数写回一行，空的、带空白、引号或反斜杠的加单引号（同 lib/args 的 argsToText）。
function quote(a: string) {
  return a !== "" && /^[^\s'"\\]+$/.test(a) ? a : `'${a.replace(/'/g, `'"'"'`)}'`;
}

// 挂载节点系统文件的来源（不是数据目录，例如 docker.sock、/etc/localtime、/dev/dri），不变成卷。
const hostSystem = /^(\/etc|\/run|\/var\/run|\/dev|\/sys|\/proc|\/lib|\/usr|\/boot|\/var\/lib\/docker|\/tmp\/\.X11-unix)(\/|$)|\.sock$/;
// 挂载单个文件的容器路径（按扩展名猜），变成卷会是一个同名目录，程序读不到文件。
const fileTarget = /\/[^/]+\.(ya?ml|json|conf|cfg|ini|toml|env|txt|sh|js|mjs|xml|properties|pem|key|crt|db|sqlite|php|lua|py|htpasswd)$/i;

// ---- 解析 ----

export function parseDockerRun(text: string): DockerRun | ComposePaste {
  const norm = normalize(text);
  if (!norm.trim()) throw new DockerRunError("empty");
  const cmds = tokenize(norm);
  const kinds = cmds.map((c) => classify(c.words.map((w) => w.text)));
  const first = kinds.findIndex((k) => k.type === "run");
  if (first < 0) {
    const yaml = composeFromYaml(norm);
    if (yaml) return { kind: "compose", ...yaml };
    if (kinds.some((k) => k.type === "compose")) return { kind: "compose", compose: "", name: "" };
    throw new DockerRunError("notDockerRun");
  }

  const out: DockerRun = {
    kind: "run",
    image: "",
    name: "",
    command: "",
    ports: [],
    volumes: [],
    env: [],
    memoryMb: 0,
    cpus: 0,
    health: { mode: "inherit", command: "", interval: 0, timeout: 0, retries: 0, start: 0 },
    notes: [],
  };
  const note = (arg: string, reason: DockerRunReason) => out.notes.push({ arg, reason });

  const addVolume = (target: string) => {
    const t = target.length > 1 ? target.replace(/\/+$/, "") : target;
    if (!out.volumes.includes(t)) out.volumes.push(t);
  };
  // 一个挂载：type 是 volume（命名卷或匿名卷）、bind（主机路径）或 tmpfs。
  const addMount = (type: string, source: string, target: string, options: boolean, raw: string) => {
    if (type === "tmpfs") return note(raw, "tmpfs");
    if (!target.startsWith("/") || (type !== "bind" && type !== "volume")) return note(raw, type === "bind" || type === "volume" ? "badValue" : "unsupported");
    if (type === "bind" && hostSystem.test(source)) return note(raw, "hostPath");
    if (fileTarget.test(target)) return note(raw, "bindFile");
    addVolume(target);
    if (type === "bind") note(raw, "bindMount");
    if (options) note(raw, "mountOption");
  };
  // -v [来源:]容器路径[:选项]。来源是名字（字母、数字和 _.-）时是命名卷，否则是主机路径（含 Windows 的 C:\data）。
  const volume = (v: string, raw: string) => {
    const parts = v.split(":");
    if (/^[A-Za-z]$/.test(parts[0]) && /^[\\/]/.test(parts[1] ?? "")) parts.splice(0, 2, parts[0] + ":" + parts[1]);
    if (parts.length === 1) return addMount("volume", "", v, false, raw);
    const [source, target, ...opts] = parts;
    addMount(/^[A-Za-z0-9][A-Za-z0-9_.-]*$/.test(source) ? "volume" : "bind", source, target, opts.join(":") !== "", raw);
  };
  // --mount type=bind|volume|tmpfs,source=…,target=…[,readonly]。
  const mount = (v: string, raw: string) => {
    const kv = new Map<string, string>();
    for (const part of v.split(",")) {
      const eq = part.indexOf("=");
      kv.set((eq < 0 ? part : part.slice(0, eq)).trim(), eq < 0 ? "" : part.slice(eq + 1).replace(/^"(.*)"$/, "$1"));
    }
    const type = kv.get("type") ?? "volume";
    const source = kv.get("source") ?? kv.get("src") ?? "";
    const target = kv.get("target") ?? kv.get("destination") ?? kv.get("dst") ?? "";
    const options = [...kv.keys()].some((k) => !["type", "source", "src", "target", "destination", "dst"].includes(k));
    addMount(type, source, target, options, raw);
  };
  // -p [IP:][节点端口:]容器端口[/协议]，端口可以是范围（8080-8090:80-90），IPv6 写成 [::1]:8000:80。
  const publish = (v: string, raw: string) => {
    const m = v.match(/^(?:(\[[^\]]*\]|[^:]*):)??(?:([^:]*):)?([^:/]+)(?:\/(\w+))?$/);
    if (!m) return note(raw, "badValue");
    const [, ip, host, target, proto = "tcp"] = m;
    if (!/^(tcp|udp)$/i.test(proto)) return note(raw, "unsupported");
    const tr = range(target);
    const hr = host ? range(host) : tr;
    if (!tr || !hr) return note(raw, "badValue");
    const n = tr[1] - tr[0] + 1;
    const hn = hr[1] - hr[0] + 1;
    if (n > 1 && hn !== n) return note(raw, "badValue");
    if (n > 100) return note(raw, "tooManyPorts");
    const suffix = proto.toLowerCase() === "udp" ? "/udp" : "";
    for (let k = 0; k < n; k++) out.ports.push(`${hr[0] + k}:${tr[0] + k}${suffix}`);
    if (!host) note(raw, "sameHostPort");
    else if (hn > 1 && n === 1) note(raw, "hostRange");
    if (ip && !/^(0\.0\.0\.0|\[::\]|)$/.test(ip)) note(raw, "bindIp");
  };

  // 按长参数名处理一个参数。raw 是用户写的样子，用在提示里。
  const apply = (flag: string, value: string | undefined, raw: string) => {
    if (ignored.has(flag)) return;
    if (value === undefined) {
      if (flag === "no-healthcheck") out.health.mode = "disabled";
      else note(raw, flag === "rm" ? "rm" : "unsupported");
      return;
    }
    if (boolFlags.has(flag)) {
      if (/^(false|0)$/i.test(value)) return;
      return apply(flag, undefined, raw);
    }
    const v = value;
    if (networkFlags.has(flag)) {
      // 默认网桥和不写一样；其余（host、自定义网络、container:…、--link）Nagi 都换成项目内网。
      if (!((flag === "network" || flag === "net") && ["bridge", "default"].includes(v))) note(raw, "network");
      return;
    }
    switch (flag) {
      case "name": {
        // Docker 的名称可以有大写和 _.，Nagi 的容器名只能用小写字母、数字和 -（同 lib/config 的 checkName）。
        const fixed = v.toLowerCase().replace(/[^a-z0-9-]+/g, "-").replace(/^-+|-+$/g, "").slice(0, 32).replace(/-+$/, "");
        out.name = fixed;
        if (fixed !== v) note(raw, "name");
        return;
      }
      case "env": {
        const eq = v.indexOf("=");
        if (eq < 0) {
          out.env.push([v, ""]);
          note(raw, "envHost");
        } else out.env.push([v.slice(0, eq), v.slice(eq + 1)]);
        return;
      }
      case "env-file":
        return note(raw, "envFile");
      case "publish":
        return publish(v, raw);
      case "volume":
        return volume(v, raw);
      case "mount":
        return mount(v, raw);
      case "tmpfs":
        return note(raw, "tmpfs");
      case "memory": {
        const mb = megabytes(v);
        if (mb === null) note(raw, "badValue");
        else out.memoryMb = mb;
        return;
      }
      case "cpus": {
        const n = Number(v);
        if (!v.trim() || !Number.isFinite(n) || n <= 0) note(raw, "badValue");
        else out.cpus = n;
        return;
      }
      case "health-cmd":
        if (out.health.mode !== "disabled") out.health.mode = "cmd-shell";
        out.health.command = v;
        return;
      case "health-interval":
      case "health-timeout":
      case "health-start-period": {
        const s = seconds(v);
        if (s === null) return note(raw, "badValue");
        if (flag === "health-interval") out.health.interval = s;
        else if (flag === "health-timeout") out.health.timeout = s;
        else out.health.start = s;
        return;
      }
      case "health-retries": {
        const n = Number(v);
        if (!/^\d+$/.test(v.trim()) || n <= 0) note(raw, "badValue");
        else out.health.retries = n;
        return;
      }
      case "restart":
        // Nagi 固定用 unless-stopped（见 docs/agent.md 的 override 默认值）。always 只差在手动停止后 Docker 重启时，不提示。
        if (!["unless-stopped", "always"].includes(v)) note(raw, "restart");
        return;
      case "workdir":
        return note(raw, "workdir");
      default:
        note(raw, "unsupported");
    }
  };

  const k = kinds[first] as { at: number };
  const words = cmds[first].words;
  let i = k.at;
  for (; i < words.length; i++) {
    const word = words[i];
    const w = word.text;
    if (w === "--") {
      i++;
      break;
    }
    if (w.startsWith("--")) {
      const eq = w.indexOf("=");
      const flag = eq < 0 ? w.slice(2) : w.slice(2, eq);
      let value = eq < 0 ? undefined : w.slice(eq + 1);
      let raw = w;
      let last = word;
      if (value === undefined && valueFlags.has(flag)) {
        // 缺值（参数写在最后）时记一条，不让整条命令失败。
        if (i + 1 >= words.length) {
          note(w, "badValue");
          continue;
        }
        last = words[++i];
        value = last.text;
        raw = `${w} ${quote(value)}`;
      }
      if ((word.dollar || last.dollar) && value !== undefined) note(raw, "shellVar");
      if (word.unclosed || last.unclosed) note(raw, "quote");
      apply(flag, value, raw);
    } else if (w.startsWith("-") && w.length > 1) {
      // 合在一起的短参数：-dit、-dp 8080:80、-p8080:80。不带值的连着写，带值的取这个参数剩下的部分或下一个参数。
      for (let j = 1; j < w.length; j++) {
        const c = w[j];
        const flag = shortFlags[c];
        if (!flag || boolFlags.has(flag)) {
          apply(flag ?? `-${c}`, undefined, `-${c}`);
          continue;
        }
        let value = w.slice(j + 1);
        let raw = `-${c}${value}`;
        let last = word;
        if (!value) {
          if (i + 1 >= words.length) {
            note(`-${c}`, "badValue");
            break;
          }
          last = words[++i];
          value = last.text;
          raw = `-${c} ${quote(value)}`;
        }
        if (word.dollar || last.dollar) note(raw, "shellVar");
        if (word.unclosed || last.unclosed) note(raw, "quote");
        apply(flag, value, raw);
        break;
      }
    } else break;
  }

  if (i >= words.length) throw new DockerRunError("noImage");
  out.image = words[i].text;
  const args = words.slice(i + 1);
  out.command = args.map((a) => quote(a.text)).join(" ");
  if (args.some((a) => a.dollar)) note(out.command, "shellVar");
  if (words[i].unclosed || args.some((a) => a.unclosed)) note([out.image, out.command].filter(Boolean).join(" "), "quote");

  // 同一次粘贴里的其他命令：多条 docker run 只取第一条，其余和别的命令一起列出。
  kinds.forEach((kind, n) => {
    if (n === first) return;
    // 说明文字（Run the following:）不是命令，不列。
    const w0 = cmds[n].words[0].text;
    if (kind.type === "other" && (!/^(?:[a-z][\w.-]*|\.?\/\S+)$/.test(w0) || /:$/.test(cmds[n].words[cmds[n].words.length - 1].text))) return;
    const reason: DockerRunReason = kind.type === "run" ? "otherRun" : kind.type === "pull" ? "pull" : kind.type === "volumeCreate" ? "volumeCreate" : "extra";
    note(short(cmds[n].raw), reason);
  });
  return out;
}
