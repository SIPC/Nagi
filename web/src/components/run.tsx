import { useEffect, useRef, useState, type RefObject } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { errorMessage } from "@/lib/api";
import { isElevationRequired, requireElevation } from "@/components/elevate";
import { useRole } from "@/components/role";
import { Alert, Button, Collapse, LogBox, Notice } from "@/components/ui";
import { t } from "@/i18n";
import { toast } from "sonner";

// 执行一个会输出过程的操作（部署、回滚、快照……），显示输出和结果。

type RunResult = { success: boolean; error: string };
type StreamEvent = { event: { case: string | undefined; value?: unknown } };

export function useRun(projectId: string) {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const canAudit = useRole().can("panel.audit");
  const [lines, setLines] = useState<string[]>([]);
  const [result, setResult] = useState<RunResult>();
  const [busy, setBusy] = useState(false);
  const boxRef = useRef<HTMLDivElement>(null);
  const run = async (start: () => AsyncIterable<StreamEvent>, keep = false) => {
    setBusy(true);
    setResult(undefined);
    if (!keep) setLines([]);
    // 结果显示在输出区；输出区不在视野里时（例如在配置页底部点了部署）才另外弹 Toast。
    const finish = (r: RunResult) => {
      setResult(r);
      if (inView(boxRef.current)) return;
      if (r.success) toast.success(t.common.feedback.done);
      // 失败的详情记在审计里（要「审计日志」权限）。
      else toast.error(r.error || t.common.feedback.failed, canAudit ? { action: { label: t.common.feedback.viewActivity, onClick: () => navigate({ to: "/logs", search: { tab: "audit", failed: true } }) } } : undefined);
    };
    const consume = async () => {
      for await (const ev of start()) {
        if (ev.event.case === "output") setLines((l) => appendLine(l, ev.event.value as string));
        if (ev.event.case === "result") finish(ev.event.value as RunResult);
      }
    };
    try {
      try {
        await consume();
      } catch (err) {
        // 部署特权配置、回滚到特权版本、把容器目录放到项目根目录以外等要先验证身份：面板在开始前就拒绝，验证后重新执行。
        if (!isElevationRequired(err) || !(await requireElevation(t.common.privilegedElevate))) throw err;
        await consume();
      }
    } catch (err) {
      finish({ success: false, error: errorMessage(err) });
    } finally {
      setBusy(false);
      const refresh = () => {
        for (const key of ["project", "deployments", "versions", "snapshots"]) queryClient.invalidateQueries({ queryKey: [key, projectId] });
        queryClient.invalidateQueries({ queryKey: ["projects"] });
      };
      refresh();
      // 节点攒一下事件才上报状态，过一会再取一次，免得显示「已完成」时状态还是旧的。
      setTimeout(refresh, 2000);
    }
  };
  const output = <RunOutput boxRef={boxRef} lines={lines} result={result} />;
  // hasOutput：有没有要显示的输出，调用方据此决定要不要给输出留位置。
  const hasOutput = lines.length > 0 || result !== undefined;
  return { run, busy, output, hasOutput, setLines };
}

// 拉取镜像时每一层的进度（"1fdd0614a47e Downloading 11.5MB"）原地更新，不是每次都加一行。
const layerLine = /^\s*([0-9a-f]{12}) (Waiting|Pulling fs layer|Downloading|Download complete|Verifying Checksum|Extracting|Pull complete|Already exists)\b/;

function appendLine(lines: string[], text: string): string[] {
  // 一次输出可能有好几行。
  const parts = text.split(/\r?\n/);
  if (parts.length > 1) return parts.filter((l) => l !== "").reduce(appendLine, lines);
  const m = layerLine.exec(text);
  if (m) {
    for (let i = lines.length - 1; i >= 0 && i >= lines.length - 50; i--) {
      if (layerLine.exec(lines[i])?.[1] === m[1]) {
        const next = lines.slice();
        next[i] = text;
        return next;
      }
    }
  }
  return [...lines, text];
}

// 需要用户注意的输出（端口没开放、自动加了映射）：单独列在结果上面，免得淹没在日志里。
// 匹配的是面板和节点输出的文字，两种语言都要认得。节点的提醒（匿名卷、健康检查程序不存在）以「注意：」开头。
// 改了这几条的文字或译文（internal/pkg/i18n/en.go）时要跟着改。
const noteLine = /^注意：|^Note: |未开放|isn't exposed|已按配置中的端口添加端口映射|Added a port mapping from the configuration/; // i18n-ignore
const warnLine = /^注意：|^Note: |未开放|isn't exposed/; // i18n-ignore

function inView(el: HTMLElement | null) {
  if (!el) return false;
  const r = el.getBoundingClientRect();
  return r.height > 0 && r.bottom > 0 && r.top < window.innerHeight;
}

function RunOutput({ boxRef, lines, result }: { boxRef: RefObject<HTMLDivElement | null>; lines: string[]; result?: RunResult }) {
  const outRef = useRef<HTMLPreElement>(null);
  const [showNotes, setShowNotes] = useState(false);
  useEffect(() => {
    outRef.current?.scrollTo({ top: outRef.current.scrollHeight });
  }, [lines.length]);
  if (lines.length === 0 && !result) return null;
  const f = t.common.feedback;
  const notes = lines.filter((l) => noteLine.test(l));
  const warn = notes.some((l) => warnLine.test(l));
  // 同一处只放一条提示：失败时只写原因（需要注意的几行在下面的输出里）；
  // 否则结果作标题、需要注意的行作说明，多于一行时合并成「需要注意 N 项」，点开看。
  return (
    <div ref={boxRef} className="grid gap-2">
      {result && !result.success ? (
        <Alert>{result.error || f.failed}</Alert>
      ) : (
        (result || notes.length > 0) && (
          <div>
          <Notice
            tone={warn ? "warning" : result ? "success" : "neutral"}
            title={result && notes.length > 0 ? f.done : undefined}
            actions={
              notes.length > 1 && (
                <Button variant="outline" readOnlyOk aria-expanded={showNotes} onClick={() => setShowNotes(!showNotes)}>
                  {showNotes ? f.hideNotes : f.showNotes}
                </Button>
              )
            }
          >
            {notes.length === 0 ? f.done : notes.length === 1 ? notes[0] : f.notes(notes.length)}
          </Notice>
          {/* 展开的几行缩进到提示文字的起点（点 6 加间距 8，共 14），和状态的第二行同一种对齐。间距放在里面，收起后不留空。 */}
          <Collapse open={showNotes && notes.length > 1}>
            <ul className="grid gap-1 pt-2 pl-3.5 text-muted-foreground">
              {notes.map((l, i) => (
                <li key={i}>{l}</li>
              ))}
            </ul>
          </Collapse>
          </div>
        )
      )}
      {lines.length > 0 && (
        <LogBox ref={outRef} className="max-h-72">
          {lines.join("\n")}
        </LogBox>
      )}
    </div>
  );
}
