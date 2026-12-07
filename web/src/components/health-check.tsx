// 健康检查详情：Docker 里实际生效的配置（镜像自带的和容器配置合并以后）、最近一次的结果和失败原因。容器页和服务页共用。
import { timestampDate } from "@bufbuild/protobuf/wkt";
import type { ServiceStatus } from "@/gen/nagi/v1/common_pb";
import { KeyValue, Notice, Section } from "@/components/ui";
import { formatDateTime, timeAgo } from "@/lib/utils";
import { t } from "@/i18n";

const mono = "font-mono text-[13px] wrap-anywhere";

// testText 把 Docker 的 test 写成一行：CMD 的参数带空白时加引号。
function testText(test: string[]): string {
  const [kind, ...rest] = test;
  if (kind === "CMD-SHELL") return rest.join(" ");
  return rest.map((a) => (/^[^\s'"]+$/.test(a) ? a : JSON.stringify(a))).join(" ");
}

// HealthChecks 列出有健康检查的服务（多个服务时每个一块）。旧版本的节点不报详情，这时不显示。
export function HealthChecks({ services }: { services: ServiceStatus[] }) {
  const list = services.filter((s) => s.healthCheck);
  if (list.length === 0) return null;
  return (
    <Section title={t.service.healthCheck.title}>
      <div className="grid gap-6">
        {list.map((s) => (
          <HealthCheckDetail key={s.containerId || s.name} service={s} showName={list.length > 1} />
        ))}
      </div>
    </Section>
  );
}

function HealthCheckDetail({ service, showName }: { service: ServiceStatus; showName: boolean }) {
  const h = t.service.healthCheck;
  const hc = service.healthCheck!;
  const kind = hc.test[0];
  const checked = hc.lastChecked ? timestampDate(hc.lastChecked) : undefined;
  const failure = hc.failure as keyof typeof h.failures;
  const items: [React.ReactNode, React.ReactNode][] = [];
  if (showName) items.push([h.service, service.name]);
  if (kind) items.push([h.mode, kind === "CMD" ? h.modeCmd : kind === "CMD-SHELL" ? h.modeShell : kind]);
  if (hc.test.length > 1) items.push([h.command, <span className={mono}>{testText(hc.test)}</span>]);
  items.push([h.timing, h.timingValue(hc.intervalSeconds, hc.timeoutSeconds, hc.retries, hc.startPeriodSeconds)]);
  items.push([
    h.last,
    checked ? (
      <span title={formatDateTime(checked)}>
        {hc.failure === "probe" ? h.cantRun : hc.failure === "timeout" ? h.timedOut : hc.failure ? h.failed(hc.lastExitCode) : h.passed} · {timeAgo(checked)}
        {hc.failingStreak > 0 && ` · ${h.streak(hc.failingStreak, hc.retries)}`}
      </span>
    ) : (
      h.notYet
    ),
  ]);
  if (hc.lastOutput) items.push([h.output, <span className={mono}>{hc.lastOutput}</span>]);
  return (
    <div className="grid gap-3">
      {hc.failure && h.failures[failure] && (
        <Notice tone={failure === "probe" ? "warning" : "danger"} title={h.failures[failure].title}>
          {h.failures[failure].body}
        </Notice>
      )}
      <KeyValue items={items} className="grid-cols-[8rem_1fr] max-md:grid-cols-[6rem_1fr]" />
    </div>
  );
}
