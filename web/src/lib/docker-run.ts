// 把一条 docker run 命令解析成镜像表单的字段（添加容器的「从 docker run 填入」）。只在浏览器里解析，不执行。
// 表单没有对应字段、或含义和 docker run 不同的参数记进 notes，填入后列给用户看，不悄悄丢掉。

export type DockerRunNote = {
  // 原样的参数，例如 --privileged、-p 127.0.0.1:8000:80。
  arg: string;
  // unsupported：表单不支持；其余是填入了但含义有变化或需要用户处理的情况。
  reason:
    | "unsupported"
    | "network"
    | "restart"
    | "workdir"
    | "rm"
    | "bindIp"
    | "noHostPort"
    | "portRange"
    | "bindMount"
    | "mountOption"
    | "envFile"
    | "envHost"
    | "shellVar"
    | "badValue"
    | "extra"
    | "name";
};

export type DockerRun = {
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

export class DockerRunError extends Error {
  readonly code: "empty" | "notDockerRun" | "quote" | "noImage" | "missingValue";
  readonly arg: string;
  constructor(code: DockerRunError["code"], arg = "") {
    super(code);
    this.code = code;
    this.arg = arg;
  }
}

// tokenize 按 POSIX shell 的规则切分：反斜杠加换行是续行；单引号里原样；双引号里反斜杠只转义 $ ` " \ 和换行；
// 不展开变量、不执行命令替换。没有转义的换行、;、&、| 结束这条命令，后面的内容放进 rest。
// dollar：参数里有没有引号外或双引号里的 $（shell 本来会展开它）。
function tokenize(text: string): { words: { text: string; dollar: boolean }[]; rest: string } {
  const words: { text: string; dollar: boolean }[] = [];
  let cur = "";
  let has = false;
  let dollar = false;
  const end = () => {
    if (has) words.push({ text: cur, dollar });
    cur = "";
    has = false;
    dollar = false;
  };
  let i = 0;
  for (; i < text.length; i++) {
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
      const close = text.indexOf("'", i + 1);
      if (close < 0) throw new DockerRunError("quote");
      cur += text.slice(i + 1, close);
      has = true;
      i = close;
    } else if (ch === '"') {
      has = true;
      for (i++; ; i++) {
        if (i >= text.length) throw new DockerRunError("quote");
        const c = text[i];
        if (c === '"') break;
        if (c === "\\" && i + 1 < text.length && '$`"\\\n'.includes(text[i + 1])) {
          if (text[i + 1] !== "\n") cur += text[i + 1];
          i++;
        } else {
          if (c === "$") dollar = true;
          cur += c;
        }
      }
    } else if (ch === "#" && !has) {
      // 注释到行尾。
      while (i + 1 < text.length && text[i + 1] !== "\n") i++;
    } else if (ch === "\n" || ch === ";" || ch === "&" || ch === "|") {
      end();
      if (words.length > 0) break;
    } else if (/\s/.test(ch)) {
      end();
    } else {
      if (ch === "$") dollar = true;
      cur += ch;
      has = true;
    }
  }
  end();
  return { words, rest: text.slice(i + 1).replace(/^[\s;&|]+/, "").trim() };
}

// docker run 不带值的参数（docker run --help）。其余参数都带一个值。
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
]);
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
const ignored = new Set(["detach", "interactive", "tty", "attach", "sig-proxy", "quiet", "help", "disable-content-trust", "pull"]);

// seconds 把 Go 的时长（30s、1m30s、1h、500ms）换成整秒，不足一秒进成一秒；写错时返回 null。
function seconds(v: string): number | null {
  const m = v.trim().match(/^(?:\d+(?:\.\d+)?(?:h|m|s|ms|us|µs|ns))+$/);
  if (!m) return null;
  const unit: Record<string, number> = { h: 3600, m: 60, s: 1, ms: 1e-3, us: 1e-6, µs: 1e-6, ns: 1e-9 };
  let total = 0;
  for (const [, n, u] of v.trim().matchAll(/(\d+(?:\.\d+)?)(h|ms|m|s|us|µs|ns)/g)) total += Number(n) * unit[u];
  return Math.ceil(total - 1e-9);
}

// megabytes 把 docker 的内存写法（512m、1g、1.5g，没有单位是字节）换成 MB，不足 1 MB 进成 1 MB。
function megabytes(v: string): number | null {
  const m = v.trim().match(/^(\d+(?:\.\d+)?)\s*([bkmgt]?)i?b?$/i);
  if (!m) return null;
  const pow: Record<string, number> = { "": -2, b: -2, k: -1, m: 0, g: 1, t: 2 };
  return Math.max(1, Math.ceil(Number(m[1]) * 1024 ** pow[m[2].toLowerCase()] - 1e-9));
}

// quote：命令参数写回一行，空的、带空白、引号或反斜杠的加单引号（同 lib/args 的 argsToText）。
function quote(a: string) {
  return a !== "" && /^[^\s'"\\]+$/.test(a) ? a : `'${a.replace(/'/g, `'"'"'`)}'`;
}

export function parseDockerRun(text: string): DockerRun {
  const { words, rest } = tokenize(text.replace(/\r\n?/g, "\n"));
  if (words.length === 0) throw new DockerRunError("empty");
  let i = 0;
  // 文档里常带着提示符 $，以及 sudo。
  if (words[i]?.text === "$") i++;
  if (words[i]?.text === "sudo") i++;
  if (!["docker", "podman"].includes(words[i]?.text ?? "")) throw new DockerRunError("notDockerRun");
  i++;
  if (words[i]?.text === "container") i++;
  if (words[i]?.text !== "run") throw new DockerRunError("notDockerRun");
  i++;

  const out: DockerRun = {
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
  const note = (arg: string, reason: DockerRunNote["reason"]) => out.notes.push({ arg, reason });

  // 按长参数名处理一个参数。raw 是用户写的样子，用在提示里。
  const apply = (flag: string, value: string | undefined, raw: string) => {
    if (ignored.has(flag)) return;
    if (boolFlags.has(flag)) {
      if (value !== undefined && /^(false|0)$/i.test(value)) return;
      if (flag === "no-healthcheck") out.health.mode = "disabled";
      else note(raw, flag === "rm" ? "rm" : "unsupported");
      return;
    }
    const v = value ?? "";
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
        note(raw, "envFile");
        return;
      case "publish":
        return publish(v, raw);
      case "volume":
        return volume(v, raw);
      case "mount":
        return mount(v, raw);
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
        // Nagi 固定用 unless-stopped（见 docs/agent.md 的 override 默认值）。和它一样的写法不提示。
        if (!["unless-stopped", "always"].includes(v)) note(raw, "restart");
        return;
      case "network":
      case "net":
        // 默认网桥和不写一样；其余（host、自定义网络、container:…）Nagi 都换成项目内网。
        if (!["bridge", "default"].includes(v)) note(raw, "network");
        return;
      case "workdir":
        note(raw, "workdir");
        return;
      default:
        note(raw, "unsupported");
    }
  };

  // -p [IP:][节点端口:]容器端口[/协议]，IPv6 写成 [::1]:8000:80。
  const publish = (v: string, raw: string) => {
    const m = v.match(/^(?:(\[[^\]]*\]|[^:]*):)??(?:([^:]*):)?([^:/]+)(?:\/(\w+))?$/);
    if (!m) return note(raw, "badValue");
    const [, ip, host, target, proto = "tcp"] = m;
    if (!/^(tcp|udp)$/i.test(proto)) return note(raw, "unsupported");
    if ((host ?? "").includes("-") || target.includes("-")) return note(raw, "portRange");
    if (!host) return note(raw, "noHostPort");
    if (!/^\d+$/.test(host) || !/^\d+$/.test(target)) return note(raw, "badValue");
    out.ports.push(`${host}:${target}${proto.toLowerCase() === "udp" ? "/udp" : ""}`);
    if (ip && !/^(0\.0\.0\.0|\[::\]|)$/.test(ip)) note(raw, "bindIp");
  };

  const addVolume = (target: string) => {
    const t = target.length > 1 ? target.replace(/\/+$/, "") : target;
    if (!out.volumes.includes(t)) out.volumes.push(t);
  };
  // -v [来源:]容器路径[:选项]。来源以 / 或 . 开头是主机目录，否则是命名卷。
  const volume = (v: string, raw: string) => {
    const parts = v.split(":");
    if (parts.length === 1) {
      if (!v.startsWith("/")) return note(raw, "badValue");
      return addVolume(v);
    }
    const [source, target, opts] = parts.length === 2 ? [parts[0], parts[1], ""] : [parts[0], parts[1], parts.slice(2).join(":")];
    if (!target.startsWith("/")) return note(raw, "badValue");
    addVolume(target);
    // 命名卷的名字只有字母、数字和 _.-，其余（/srv/x、./conf、~/x、$PWD/x）都是主机上的路径。
    if (!/^[A-Za-z0-9][A-Za-z0-9_.-]*$/.test(source)) note(raw, "bindMount");
    if (opts) note(raw, "mountOption");
  };
  // --mount type=bind|volume,source=…,target=…[,readonly]。tmpfs 等不支持。
  const mount = (v: string, raw: string) => {
    const kv = new Map<string, string>();
    for (const part of v.split(",")) {
      const eq = part.indexOf("=");
      kv.set((eq < 0 ? part : part.slice(0, eq)).trim(), eq < 0 ? "" : part.slice(eq + 1));
    }
    const type = kv.get("type") ?? "volume";
    const target = kv.get("target") ?? kv.get("destination") ?? kv.get("dst");
    if ((type !== "bind" && type !== "volume") || !target?.startsWith("/")) return note(raw, "unsupported");
    addVolume(target);
    if (type === "bind") note(raw, "bindMount");
    const extra = [...kv.keys()].filter((k) => !["type", "source", "src", "target", "destination", "dst"].includes(k));
    if (extra.length > 0) note(raw, "mountOption");
  };

  for (; i < words.length; i++) {
    const w = words[i].text;
    if (w === "--") {
      i++;
      break;
    }
    if (w.startsWith("--")) {
      const eq = w.indexOf("=");
      const flag = eq < 0 ? w.slice(2) : w.slice(2, eq);
      let value = eq < 0 ? undefined : w.slice(eq + 1);
      let raw = w;
      if (value === undefined && !boolFlags.has(flag)) {
        if (i + 1 >= words.length) throw new DockerRunError("missingValue", w);
        value = words[++i].text;
        raw = `${w} ${quote(value)}`;
      }
      if (words[i].dollar && value !== undefined) note(raw, "shellVar");
      apply(flag, value, raw);
    } else if (w.startsWith("-") && w.length > 1) {
      // 合在一起的短参数：-dit、-dp 8080:80、-p8080:80。不带值的连着写，带值的取这个参数剩下的部分或下一个参数。
      for (let j = 1; j < w.length; j++) {
        const c = w[j];
        const flag = shortFlags[c] ?? c;
        if (boolFlags.has(flag)) {
          apply(flag, undefined, `-${c}`);
          continue;
        }
        let value = w.slice(j + 1);
        let raw = `-${c}${value}`;
        if (!value) {
          if (i + 1 >= words.length) throw new DockerRunError("missingValue", `-${c}`);
          value = words[++i].text;
          raw = `-${c} ${quote(value)}`;
        }
        if (words[i].dollar) note(raw, "shellVar");
        apply(shortFlags[c] ? flag : `-${c}`, value, raw);
        break;
      }
    } else break;
  }

  if (i >= words.length) throw new DockerRunError("noImage");
  out.image = words[i].text;
  const args = words.slice(i + 1);
  out.command = args.map((a) => quote(a.text)).join(" ");
  if (args.some((a) => a.dollar)) note(out.command, "shellVar");
  if (rest) note(rest.split("\n")[0], "extra");
  return out;
}
