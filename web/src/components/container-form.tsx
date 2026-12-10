import { useState, type ReactNode } from "react";
import type { MessageInitShape } from "@bufbuild/protobuf";
import { ChevronRight, Terminal } from "lucide-react";
import { Button, Collapse, Dialog, DialogActions, Field, FormRow, Input, Notice, oneLineTextarea, Segmented, Select, Textarea } from "@/components/ui";
import { DockerRunError, parseDockerRun, type ComposePaste, type DockerRun, type DockerRunNote } from "@/lib/docker-run";
import { cn } from "@/lib/utils";
import { checkEnv, checkPorts, envToText, lines, portsToText, textToEnv, textToPorts } from "@/lib/config";
import { t } from "@/i18n";
import { argsToText, parseArgs } from "@/lib/args";
import { keepLegacyHealth } from "@/lib/health-form";
import { HealthMode } from "@/gen/nagi/v1/common_pb";
import type { ImageForm, ImageFormSchema, ContainerConfigSchema } from "@/gen/nagi/v1/common_pb";
import { EnvEditor } from "@/components/env-editor";

const monoInput = "font-mono text-[13px] max-md:text-base";


const exampleCompose = `services:
  web:
    image: nginx:alpine
    ports:
      - "8080:80"
`;

export type ContainerConfigInit = MessageInitShape<typeof ContainerConfigSchema>;
export type ImageFormInit = MessageInitShape<typeof ImageFormSchema>;

// 健康检查方式（见 docs/agent.md#健康检查）。默认继承镜像自带的 HEALTHCHECK。
export const healthModeKeys = ["inherit", "cmd", "cmd-shell", "disabled"] as const;
export type HealthModeKey = (typeof healthModeKeys)[number];
const healthModeValue: Record<HealthModeKey, HealthMode> = {
  inherit: HealthMode.INHERIT,
  cmd: HealthMode.CMD,
  "cmd-shell": HealthMode.CMD_SHELL,
  disabled: HealthMode.DISABLED,
};

// healthModeKey：表单实际的方式。没有 health_mode 的旧配置有命令时是 CMD-SHELL（原来就用 sh -c 执行），没有时是继承。
export function healthModeKey(f?: Pick<ImageFormInit, "healthMode" | "healthCommand">): HealthModeKey {
  switch (f?.healthMode) {
    case HealthMode.INHERIT:
      return "inherit";
    case HealthMode.CMD:
      return "cmd";
    case HealthMode.CMD_SHELL:
      return "cmd-shell";
    case HealthMode.DISABLED:
      return "disabled";
  }
  return f?.healthCommand?.trim() ? "cmd-shell" : "inherit";
}

export function textToArgs(text: string): string[] {
  return parseArgs(text) ?? [];
}

function checkArgs(text: string): string {
  const args = parseArgs(text);
  if (args === null) return t.containerForm.healthArgsQuote;
  if (args.length === 0 || !args[0].trim()) return t.containerForm.healthArgsRequired;
  return "";
}

// MoreSettings：折叠的「更多设置」，没有框。有值时默认展开。高度用 Collapse 过渡，内容从上方滑入，箭头旋转 240ms。
// 按钮和内容包在一层里：收起时不在父级的网格里多留一道间距。
// open、onOpenChange：由外面控制展开（例如提交时里面的字段有错，自动展开）。
export function MoreSettings({
  label,
  labelOpen,
  labelPhone,
  defaultOpen,
  open: controlled,
  onOpenChange,
  children,
}: {
  label: string;
  labelOpen: string;
  labelPhone?: string;
  defaultOpen?: boolean;
  open?: boolean;
  onOpenChange?: (open: boolean) => void;
  children: ReactNode;
}) {
  const [own, setOwn] = useState(!!defaultOpen);
  const open = controlled ?? own;
  const setOpen = (v: boolean) => (onOpenChange ? onOpenChange(v) : setOwn(v));
  return (
    <div className="grid">
      <button type="button" aria-expanded={open} onClick={() => setOpen(!open)} className="-ml-1 inline-flex cursor-pointer items-start gap-1 justify-self-start rounded-sm text-left text-muted-foreground outline-none hover:text-foreground focus-visible:text-foreground focus-ring">
        <ChevronRight className={cn("mt-0.5 size-4 shrink-0 transition-transform duration-240", open && "rotate-90")} />
        {open ? labelOpen : <span className={cn(labelPhone && "max-md:hidden")}>{label}</span>}
        {!open && labelPhone && <span className="md:hidden">{labelPhone}</span>}
      </button>
      <Collapse open={open}>
        <div className="grid gap-4 pt-4 motion-safe:animate-slide-from-above">{children}</div>
      </Collapse>
    </div>
  );
}

// useImageForm 是单个容器的镜像表单：新建容器和修改容器共用，所以所有字段建好以后都能改。
// 例外是对外端口：它只在第一次部署时导入成端口映射，之后以"端口映射"为准，所以修改时（传了 initial）不显示。
// prefix 加在输入框的 id 前面：同一个页面上可能同时有"添加容器"和"修改容器"两个表单。
// top：镜像下面的一行（名称和节点）；moreTop：更多设置开头的字段（容器目录、依赖）。常用的字段直接显示，其余收进更多设置。
// parts：配置页把字段分进几个区块，单独取用；添加容器用排好的 fields。
// hasDeps：更多设置里有没有「依赖」（项目里第一个容器没有），折叠时的标签按它列出字段。
export function useImageForm(initial?: ImageForm, prefix = "", top?: ReactNode, moreTop?: ReactNode, hasDeps = false) {
  const editing = !!initial;
  const [image, setImage] = useState(initial?.image ?? "");
  // 提交过一次以后才显示必填的错误（不靠浏览器的气泡）。validate 在提交时调用，返回能不能提交。
  const [checked, setChecked] = useState(false);
  const imageError = checked && !image.trim() ? t.containerForm.imageRequired : undefined;
  const validate = () => {
    setChecked(true);
    return !!image.trim();
  };
  const [command, setCommand] = useState(initial?.command ?? "");
  const [ports, setPorts] = useState(portsToText(initial?.ports));
  const [volumes, setVolumes] = useState((initial?.volumes ?? []).join("\n"));
  const [workdir, setWorkdir] = useState(initial?.workdir ?? "");
  const [env, setEnv] = useState(envToText(initial?.env));
  const [memory, setMemory] = useState(initial?.memoryMb ? String(initial.memoryMb) : "");
  const [cpus, setCpus] = useState(initial?.cpus ? String(initial.cpus) : "");
  // 健康检查：没有 health_mode 的旧配置按命令判断（有命令是 CMD-SHELL，没有是继承），没改时原样保留旧写法，见 keepLegacyHealth。
  const [healthMode, setHealthMode] = useState<HealthModeKey>(healthModeKey(initial));
  const [health, setHealth] = useState(initial?.healthCommand ?? "");
  const [healthArgs, setHealthArgs] = useState(argsToText(initial?.healthArgs ?? []));
  const [healthInterval, setHealthInterval] = useState(initial?.healthIntervalSeconds ? String(initial.healthIntervalSeconds) : "");
  const [healthTimeout, setHealthTimeout] = useState(initial?.healthTimeoutSeconds ? String(initial.healthTimeoutSeconds) : "");
  const [healthRetries, setHealthRetries] = useState(initial?.healthRetries ? String(initial.healthRetries) : "");
  const [healthStart, setHealthStart] = useState(initial?.healthStartPeriodSeconds ? String(initial.healthStartPeriodSeconds) : "");
  const healthArgsError = healthMode === "cmd" ? checkArgs(healthArgs) : "";
  // 从 docker run 填入时整个替换表单（名称由调用方填）。环境变量编辑器按行编辑时自己存着各行，换 key 让它重新读。
  const [envKey, setEnvKey] = useState(0);
  const [moreOpen, setMoreOpen] = useState(!!(initial?.command || initial?.workdir || initial?.memoryMb || initial?.cpus || initial?.healthCommand || initial?.healthMode));
  const fill = (r: DockerRun) => {
    setImage(r.image);
    setCommand(r.command);
    setPorts(r.ports.join(" "));
    setVolumes(r.volumes.join("\n"));
    setWorkdir("");
    setEnv(r.env.map(([k, v]) => `${k}=${v}`).join("\n"));
    setEnvKey((k) => k + 1);
    setMemory(r.memoryMb ? String(r.memoryMb) : "");
    setCpus(r.cpus ? String(r.cpus) : "");
    const h = r.health;
    setHealthMode(h.mode);
    setHealth(h.command);
    setHealthArgs("");
    setHealthInterval(h.interval ? String(h.interval) : "");
    setHealthTimeout(h.timeout ? String(h.timeout) : "");
    setHealthRetries(h.retries ? String(h.retries) : "");
    setHealthStart(h.start ? String(h.start) : "");
    if (r.command || r.memoryMb || r.cpus || h.mode !== "inherit" || h.interval || h.timeout || h.retries || h.start) setMoreOpen(true);
  };
  const volumesField = (
    <Field label={t.containerForm.volumes} htmlFor={prefix + "volumes"} help={`${t.containerForm.volumesHint}${t.common.sentenceEnd}${t.containerForm.volumesHelp}`}>
      <Textarea id={prefix + "volumes"} rows={Math.max(1, volumes.split("\n").length)} value={volumes} onChange={(e) => setVolumes(e.target.value)} className={cn(oneLineTextarea, monoInput)} placeholder="/data" spellCheck={false} />
    </Field>
  );
  const imageField = (
    <Field label={t.containerForm.image} htmlFor={prefix + "image"} error={imageError}>
      <Input id={prefix + "image"} value={image} onChange={(e) => setImage(e.target.value)} placeholder={t.containerForm.imagePlaceholder} className={monoInput} autoComplete="off" spellCheck={false} />
    </Field>
  );
  const commandField = (
    <Field label={t.containerForm.command} htmlFor={prefix + "command"}>
      <Input id={prefix + "command"} value={command} onChange={(e) => setCommand(e.target.value)} placeholder={t.containerForm.commandHint} className={monoInput} autoComplete="off" spellCheck={false} />
    </Field>
  );
  const workdirField = (
    <Field label={t.containerForm.workdir} htmlFor={prefix + "workdir"} help={t.containerForm.workdirHelp}>
      <Input id={prefix + "workdir"} value={workdir} onChange={(e) => setWorkdir(e.target.value)} placeholder="/app" className={monoInput} autoComplete="off" spellCheck={false} />
    </Field>
  );
  const limits = (
    <>
      <Field label={t.containerForm.memory} htmlFor={prefix + "memory"}>
        <Input id={prefix + "memory"} value={memory} onChange={(e) => setMemory(e.target.value)} inputMode="numeric" placeholder={t.containerForm.noLimitHint} autoComplete="off" />
      </Field>
      <Field label={t.containerForm.cpus} htmlFor={prefix + "cpus"}>
        <Input id={prefix + "cpus"} value={cpus} onChange={(e) => setCpus(e.target.value)} inputMode="decimal" placeholder={t.containerForm.cpusHint} autoComplete="off" />
      </Field>
    </>
  );
  // 时间参数：继承时留空表示沿用镜像的，其余方式留空用 Nagi 的默认值。
  const inherit = healthMode === "inherit";
  const timing = (key: string, label: string, value: string, set: (v: string) => void, hint: string) => (
    <Field label={label} htmlFor={prefix + key}>
      <Input id={prefix + key} value={value} onChange={(e) => set(e.target.value)} inputMode="numeric" placeholder={inherit ? t.containerForm.healthFromImage : hint} autoComplete="off" />
    </Field>
  );
  const healthFields = (
    <>
      <Field label={t.containerForm.healthMode} htmlFor={prefix + "health-mode"} help={t.containerForm.healthModeHelp[healthMode]} className="col-span-full">
        <Select id={prefix + "health-mode"} value={healthMode} onChange={(e) => setHealthMode(e.target.value as HealthModeKey)} className="md:w-80">
          {healthModeKeys.map((k) => (
            <option key={k} value={k}>
              {t.containerForm.healthModes[k]}
            </option>
          ))}
        </Select>
      </Field>
      {healthMode === "cmd" && (
        <Field label={t.containerForm.healthArgs} htmlFor={prefix + "health-args"} help={t.containerForm.healthArgsHelp} error={healthArgsError} className="col-span-full">
          <Input
            id={prefix + "health-args"}
            value={healthArgs}
            onChange={(e) => {
              setHealthArgs(e.target.value);
              e.target.setCustomValidity(checkArgs(e.target.value));
            }}
            placeholder='/app/healthcheck --port 8080'
            className={monoInput}
            autoComplete="off"
            spellCheck={false}
          />
        </Field>
      )}
      {healthMode === "cmd-shell" && (
        <Field label={t.containerForm.health} htmlFor={prefix + "health"} help={t.containerForm.healthHelp} className="col-span-full">
          <Input id={prefix + "health"} value={health} onChange={(e) => setHealth(e.target.value)} required placeholder="wget -qO- http://localhost/ || exit 1" className={monoInput} autoComplete="off" spellCheck={false} />
        </Field>
      )}
      {healthMode !== "disabled" && (
        <>
          {timing("health-interval", t.containerForm.healthInterval, healthInterval, setHealthInterval, "30")}
          {timing("health-timeout", t.containerForm.healthTimeout, healthTimeout, setHealthTimeout, t.containerForm.healthTimeoutHint)}
          {timing("health-retries", t.containerForm.healthRetries, healthRetries, setHealthRetries, "3")}
          {timing("health-start", t.containerForm.healthStart, healthStart, setHealthStart, t.containerForm.healthStartHint)}
        </>
      )}
    </>
  );

  const buildHealth = (): ImageFormInit => {
    const timeout = Number(healthTimeout) || 0;
    const retries = Number(healthRetries) || 0;
    const start = Number(healthStart) || 0;
    const interval = Number(healthInterval) || 0;
    const legacy = keepLegacyHealth(initial, { mode: healthMode, command: health, interval, timeout, retries, start });
    if (legacy) return legacy;
    const disabled = healthMode === "disabled";
    return {
      healthMode: healthModeValue[healthMode],
      healthCommand: healthMode === "cmd-shell" ? health.trim() : "",
      healthArgs: healthMode === "cmd" ? textToArgs(healthArgs) : [],
      healthIntervalSeconds: disabled ? 0 : interval,
      healthTimeoutSeconds: disabled ? 0 : timeout,
      healthRetries: disabled ? 0 : retries,
      healthStartPeriodSeconds: disabled ? 0 : start,
    };
  };

  const build = (): ImageFormInit => ({
    image: image.trim(),
    command,
    ports: textToPorts(ports),
    volumes: lines(volumes),
    workdir: workdir.trim(),
    env: textToEnv(env),
    memoryMb: Number(memory) || 0,
    cpus: Number(cpus) || 0,
    ...buildHealth(),
  });

  const fields = (
    <>
      {imageField}
      {top}
      <FormRow>
        {!editing && (
          <Field label={t.containerForm.ports} htmlFor={prefix + "ports"} error={checkPorts(ports)} help={`${t.containerForm.portsHint}${t.common.sentenceEnd}${t.containerForm.portsHelp}`}>
            <Input
              id={prefix + "ports"}
              value={ports}
              onChange={(e) => {
                setPorts(e.target.value);
                // 有问题时阻止提交（浏览器自带的表单校验）。
                e.target.setCustomValidity(checkPorts(e.target.value));
              }}
              placeholder="8080:80"
              autoComplete="off"
              spellCheck={false}
            />
          </Field>
        )}
        {volumesField}
      </FormRow>
      <Field label={t.containerForm.env} htmlFor={prefix + "env"} error={checkEnv(env)}>
        <EnvEditor key={envKey} id={prefix + "env"} value={env} onChange={setEnv} />
      </Field>
      <MoreSettings label={t.containerForm.moreImage(hasDeps)} labelOpen={t.containerForm.more} labelPhone={t.containerForm.more} open={moreOpen} onOpenChange={setMoreOpen}>
        <FormRow>
          {commandField}
          {workdirField}
          {moreTop}
          {limits}
          {healthFields}
        </FormRow>
      </MoreSettings>
    </>
  );
  const parts = { image: imageField, command: commandField, volumes: volumesField, workdir: workdirField, limits, health: healthFields };
  return { fields, build, parts, env, setEnv, validate, fill };
}

// DockerRunImport：「从 docker run 填入」的按钮和对话框。命令只在浏览器里解析（lib/docker-run），不发给面板。
// 粘贴的是 compose 片段或 docker compose 命令时交给 onCompose（切到容器组）。
export function DockerRunImport({ onFill, onCompose }: { onFill: (r: DockerRun) => void; onCompose: (c: ComposePaste) => void }) {
  const m = t.containerForm.dockerRun;
  const [open, setOpen] = useState(false);
  const [text, setText] = useState("");
  const [error, setError] = useState("");
  const submit = () => {
    try {
      const r = parseDockerRun(text);
      if (r.kind === "compose") onCompose(r);
      else onFill(r);
      setOpen(false);
      setText("");
      setError("");
    } catch (err) {
      if (!(err instanceof DockerRunError)) throw err;
      setError(m.errors[err.code]);
    }
  };
  return (
    <>
      <Button variant="ghost" className="-mr-3 max-md:-ml-3 max-md:mr-0 max-md:self-start" onClick={() => setOpen(true)}>
        <Terminal />
        {m.button}
      </Button>
      <Dialog open={open} onClose={() => setOpen(false)} title={m.title} description={m.description} className="max-w-[560px]">
        <form
          className="grid gap-4"
          noValidate
          onSubmit={(e) => {
            e.preventDefault();
            submit();
          }}
        >
          <Field label={m.label} htmlFor="docker-run" error={error}>
            <Textarea
              id="docker-run"
              value={text}
              onChange={(e) => {
                setText(e.target.value);
                setError("");
              }}
              onKeyDown={(e) => {
                if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
                  e.preventDefault();
                  submit();
                }
              }}
              placeholder={"docker run -d --name web \\\n  -p 8080:80 \\\n  nginx:alpine"}
              spellCheck={false}
              className={cn(composeInputClass, "h-48 max-md:h-48")}
            />
          </Field>
          <DialogActions>
            <Button variant="outline" onClick={() => setOpen(false)}>
              {t.common.actions.cancel}
            </Button>
            <Button type="submit">{m.fill}</Button>
          </DialogActions>
        </form>
      </Dialog>
    </>
  );
}

// DockerRunNotes：填入后列出没有按原样填进表单的参数。
export function DockerRunNotes({ notes, onClose }: { notes: DockerRunNote[]; onClose: () => void }) {
  const m = t.containerForm.dockerRun;
  // 同一个参数的几条原因合成一行（例如 -v /srv/a:/a:ro 既是主机目录又带选项）。
  const rows = new Map<string, string[]>();
  for (const n of notes) rows.set(n.arg, [...(rows.get(n.arg) ?? []), m.reasons[n.reason]]);
  return (
    <div className="grid gap-2">
      <Notice
        tone="warning"
        title={m.notesTitle(rows.size)}
        actions={
          <Button variant="ghost" onClick={onClose}>
            {t.common.actions.close}
          </Button>
        }
      />
      <ul className="grid gap-1 pl-3.5">
        {[...rows].map(([arg, reasons]) => (
          <li key={arg} className="grid gap-x-2 leading-5 md:grid-cols-[minmax(0,auto)_1fr] md:items-baseline">
            <code className="truncate font-mono text-[13px]" title={arg}>
              {arg}
            </code>
            <span className="text-muted-foreground">{reasons.join(t.common.sentenceEnd)}</span>
          </li>
        ))}
      </ul>
    </div>
  );
}

// composeInputClass：compose 编辑框的样式（添加容器组和配置页共用）。
export const composeInputClass = "h-80 resize-y border-transparent bg-muted p-3 font-mono text-[13px] leading-5 max-md:h-70 max-md:text-base max-md:leading-6";

// formToCompose：把镜像表单写成 compose 的样子，只用来预览（真正的转换在节点上，见 internal/pkg/spec）。环境变量不写进 compose。
export function formToCompose(service: string, f: ImageFormInit) {
  const out = ["services:", `  ${service}:`, `    image: ${f.image ?? ""}`];
  if (f.command) out.push(`    command: ${f.command}`);
  if (f.workdir) out.push(`    working_dir: ${f.workdir}`);
  const mounts = [...(f.volumes ?? []).map((v) => `${v.split("/").filter(Boolean).join("-") || "data"}:${v}`), ...(f.workdir ? [`./:${f.workdir}`] : [])];
  if (mounts.length > 0) out.push("    volumes:", ...mounts.map((m) => `      - ${m}`));
  if (f.memoryMb) out.push(`    mem_limit: ${f.memoryMb}m`);
  if (f.cpus) out.push(`    cpus: ${f.cpus}`);
  out.push(...healthPreview(f));
  return out.join("\n");
}

// healthPreview：健康检查在 compose 里的样子（规则同 internal/pkg/spec 的 formHealthcheck，只列填了的时间参数）。
function healthPreview(f: ImageFormInit): string[] {
  const mode = healthModeKey(f);
  if (mode === "disabled") return ["    healthcheck:", "      disable: true"];
  if (!f.healthMode && mode === "inherit") return [];
  const out: string[] = [];
  if (mode === "cmd") out.push(`      test: ${JSON.stringify(["CMD", ...(f.healthArgs ?? [])])}`);
  if (mode === "cmd-shell") out.push(`      test: ["CMD-SHELL", ${JSON.stringify(f.healthCommand ?? "")}]`);
  const times: [string, number | undefined, string][] = [
    ["interval", f.healthIntervalSeconds, "s"],
    ["timeout", f.healthTimeoutSeconds, "s"],
    ["retries", f.healthRetries, ""],
    ["start_period", f.healthStartPeriodSeconds, "s"],
  ];
  for (const [k, v, unit] of times) if (v) out.push(`      ${k}: ${v}${unit}`);
  return out.length > 0 ? ["    healthcheck:", ...out] : [];
}

// 添加容器的表单：一个容器（镜像表单）或一个容器组（一份 compose）。
// first 表示项目里的第一个容器（没有别的容器可依赖，不显示"依赖"）。
// top 和 moreTop 由调用方给：名称和节点、容器目录。
// dir 时多一个类型「现有目录」（只给管理员），那时 body 为空，内容由调用方画。
// switcher 是类型切换，body 是镜像表单或 compose 的字段；调用方把三种内容放进同一个 Slide，切换时才有横移。
export function useContainerForm(
  first = false,
  top?: (mode: "compose" | "image") => ReactNode,
  moreTop?: ReactNode,
  dir = false,
  onName?: (name: string) => void,
): { switcher: ReactNode; body: ReactNode; build: () => ContainerConfigInit; validate: () => boolean; mode: "compose" | "image" | "dir"; image: () => string } {
  const [mode, setMode] = useState<"compose" | "image" | "dir">("image");
  const [compose, setCompose] = useState(exampleCompose);
  const [dependsOn, setDependsOn] = useState("");
  const [notes, setNotes] = useState<DockerRunNote[]>([]);
  // 粘贴了 docker compose 命令（没有 compose 内容）：在容器组里提示粘贴 compose 文件。
  const [composeHint, setComposeHint] = useState(false);
  const deps = !first && (
    <Field label={t.containerForm.dependsOn} htmlFor="deps" help={`${t.containerForm.dependsOnHint}${t.common.sentenceEnd}${t.containerForm.dependsOnHelp}`}>
      <Input id="deps" value={dependsOn} onChange={(e) => setDependsOn(e.target.value)} placeholder="db, cache" autoComplete="off" spellCheck={false} />
    </Field>
  );
  const imageForm = useImageForm(
    undefined,
    "",
    top?.("image"),
    <>
      {moreTop}
      {deps}
    </>,
    !first,
  );

  const [composeChecked, setComposeChecked] = useState(false);
  const composeError = composeChecked && !compose.trim() ? t.containerForm.composeRequired : undefined;
  const validate = () => {
    if (mode === "compose") {
      setComposeChecked(true);
      return !!compose.trim();
    }
    return mode === "dir" || imageForm.validate();
  };
  const build = (): ContainerConfigInit => {
    const list = dependsOn.split(/[\s,]+/).filter(Boolean);
    if (mode === "compose") return { compose, dependsOn: list };
    return { dependsOn: list, form: imageForm.build() };
  };

  const switcher = (
    <div className="flex items-center justify-between gap-2 max-md:flex-col max-md:items-stretch">
      <Segmented
        value={mode}
        onChange={setMode}
        items={[
          { value: "image", label: t.containerForm.typeImage },
          { value: "compose", label: t.containerForm.typeCompose },
          ...(dir ? [{ value: "dir" as const, label: t.containerForm.typeDir }] : []),
        ]}
      />
      {mode === "image" && (
        <DockerRunImport
          onFill={(r) => {
            imageForm.fill(r);
            onName?.(r.name);
            setNotes(r.notes);
            setComposeHint(false);
          }}
          onCompose={(c) => {
            setMode("compose");
            setNotes([]);
            setComposeHint(!c.compose);
            if (c.compose) {
              setCompose(c.compose);
              if (c.name) onName?.(c.name);
            }
          }}
        />
      )}
    </div>
  );
  const body =
    mode === "dir" ? null : mode === "compose" ? (
      <>
        {composeHint && (
          <Notice
            tone="warning"
            title={t.containerForm.dockerRun.composeCommand}
            actions={
              <Button variant="ghost" onClick={() => setComposeHint(false)}>
                {t.common.actions.close}
              </Button>
            }
          />
        )}
        {top?.("compose")}
        <Field label={t.containerForm.compose} htmlFor="compose" help={t.containerForm.composeHelp} error={composeError}>
          <Textarea id="compose" value={compose} onChange={(e) => setCompose(e.target.value)} spellCheck={false} className={composeInputClass} />
        </Field>
        <MoreSettings label={t.containerForm.moreCompose(!first)} labelOpen={t.containerForm.more}>
          <FormRow>
            {moreTop}
            {deps}
          </FormRow>
        </MoreSettings>
      </>
    ) : (
      <>
        {notes.length > 0 && <DockerRunNotes notes={notes} onClose={() => setNotes([])} />}
        {imageForm.fields}
      </>
    );
  return { switcher, body, build, validate, mode, image: () => (mode === "image" ? imageForm.build().image ?? "" : "") };
}
