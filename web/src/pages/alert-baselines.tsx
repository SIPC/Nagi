import { useQuery } from "@tanstack/react-query";
import { ChevronRight } from "lucide-react";
import { useState } from "react";
import { Collapse, List, Row, Status } from "@/components/ui";
import { useRole } from "@/components/role";
import type { AlertBaselineState } from "@/gen/nagi/v1/alert_state_pb";
import { alertClient, toDate } from "@/lib/api";
import { baselineOpen, readBaselineChoice, saveBaselineChoice } from "@/lib/baseline-open";
import { cn, formatDateTime } from "@/lib/utils";
import { t } from "@/i18n";

// AlertBaselines：日志页「当前告警」下面的基线建立进度（见 docs/monitoring.md#基线）。
// 突增类规则要先积累一段历史才能判断，这里按规则和对象列出要多久、积累了多少、预计什么时候可用。
// 只在有未就绪的基线时显示（建立中、数据中断、请升级节点）；全部可用或没有用到基线的规则时整块不显示，不占日志页的位置。
// 默认收成一行「x / N 项可用」；数据中断、请升级节点要人处理，这时自动展开。手动展开、收起记在浏览器里（lib/baseline-open.ts）。
// 面板按告警权限和访问范围过滤（ListAlertBaselines）。
const m = t.alerts.policy.baselines;

const hours = (s: number) => m.hours(Math.round((s / 3600) * 10) / 10);

function state(b: AlertBaselineState): "building" | "ready" | "stalled" | "idle" | "unsupported" {
  if (b.unsupported) return "unsupported";
  const s = b.baseline?.status;
  return s === "ready" || s === "stalled" || s === "idle" ? s : "building";
}

const rowKey = (b: AlertBaselineState) => `${b.nodeId}/${b.baseline?.rule}/${b.baseline?.projectId}/${b.baseline?.subject}`;

const tone = { building: "info", ready: "success", stalled: "warning", idle: "neutral", unsupported: "neutral" } as const;

export function AlertBaselines() {
  const { can } = useRole();
  const allowed = can("panel.audit") || can("project.alerts");
  const query = useQuery({ queryKey: ["alert-baselines"], queryFn: () => alertClient.listAlertBaselines({}), enabled: allowed, refetchInterval: 60_000 });
  const [saved, setSaved] = useState(readBaselineChoice);
  const rows = query.data?.baselines ?? [];
  // 一直没有连接的映射没什么要处理的，不算未就绪。
  const pending = rows.filter((b) => state(b) !== "ready" && state(b) !== "idle").length;
  // 建立中只要等，不用处理；数据中断、请升级节点要人看。
  const issues = rows
    .filter((b) => state(b) === "stalled" || state(b) === "unsupported")
    .map(rowKey)
    .sort()
    .join("\n");
  const open = baselineOpen(issues, saved);
  if (!allowed || pending === 0) return null;
  const ready = rows.filter((b) => state(b) === "ready").length;
  const toggle = () => {
    const next = { open: !open, issues };
    setSaved(next);
    saveBaselineChoice(next);
  };
  return (
    <section className="mb-6 grid gap-4" aria-label={m.title}>
      <h2 className="text-base font-semibold">
        {/* 箭头放在摘要后面，标题和上面「当前告警」左对齐。 */}
        <button type="button" aria-expanded={open} aria-controls="alert-baselines" onClick={toggle} className="inline-flex cursor-pointer items-center rounded-sm text-left outline-none focus-ring">
          {m.title}
          <span className="ml-2 text-sm font-normal text-muted-foreground">{issues ? m.attention(issues.split("\n").length) : m.summary(ready, rows.length)}</span>
          <ChevronRight aria-hidden className={cn("ml-1 size-4 shrink-0 text-muted-foreground transition-transform duration-240 motion-reduce:transition-none", open && "rotate-90")} />
        </button>
      </h2>
      <Collapse open={open} gap={4}>
        <div id="alert-baselines" className="grid gap-4">
          <p className="text-sm text-muted-foreground">{m.help}</p>
          <List>
            {rows.map((b) => (
              <BaselineRow key={rowKey(b)} b={b} />
            ))}
          </List>
        </div>
      </Collapse>
    </section>
  );
}

function BaselineRow({ b }: { b: AlertBaselineState }) {
  const s = state(b);
  const need = b.baseline?.requiredSeconds ?? 0;
  const have = Math.min(b.baseline?.collectedSeconds ?? 0, need);
  const pct = need > 0 ? (have / need) * 100 : 0;
  const rule = t.alerts.policy.rule[b.baseline?.rule ?? ""] ?? b.baseline?.rule;
  const object = [b.project || b.node, b.baseline?.subject].filter(Boolean).join(" / ");
  // 预计可用：还差的时长加到现在；数据中断时不估计。
  const eta = s === "building" ? m.eta(formatDateTime(new Date(Date.now() + (need - have) * 1000)) ?? "") : undefined;
  const sub =
    s === "unsupported" ? (
      m.unsupportedHelp
    ) : (
      <span className="flex flex-col gap-1">
        <span className="block h-1 max-w-80 overflow-hidden rounded-full bg-muted" role="progressbar" aria-valuemin={0} aria-valuemax={100} aria-valuenow={Math.round(pct)} aria-label={`${rule} ${object}`}>
          <span className={s === "stalled" ? "block h-full rounded-full bg-warning" : "block h-full rounded-full bg-primary"} style={{ width: `${pct}%` }} />
        </span>
        <span>
          {[m.progress(hours(have), hours(need)), eta, s === "stalled" ? m.stalledHelp + (b.baseline?.lastSample ? ` ${m.lastSample(formatDateTime(toDate(b.baseline.lastSample)) ?? "")}` : "") : s === "idle" ? m.idleHelp : undefined].filter(Boolean).join(" · ")}
        </span>
      </span>
    );
  return (
    <Row
      title={
        <>
          <span className="truncate">{rule}</span>
          <span className="truncate text-muted-foreground">{object}</span>
        </>
      }
      sub={sub}
      cols={[{ content: <Status tone={tone[s]}>{m[s]}</Status>, phone: true }]}
    />
  );
}
