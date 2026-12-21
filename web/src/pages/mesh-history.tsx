import { useState, type ReactNode } from "react";
import { useQueries } from "@tanstack/react-query";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { QueryError } from "@/components/ui";
import { fmtTime, TimeChart, type ChartSeries } from "@/components/chart";
import { fmtBytes, fmtMs, fmtRate } from "@/components/metrics";
import { errorMessage, logClient, toDate } from "@/lib/api";
import { cn, formatDateTime } from "@/lib/utils";
import { t } from "@/i18n";
import { fmtLoss, pathLabel } from "@/pages/mesh";
import type { Node } from "@/gen/nagi/v1/api_pb";
import type { LogEntry } from "@/gen/nagi/v1/logs_pb";

const k = t.nodes.latency;
const decoder = new TextDecoder();
const str = (v: unknown) => typeof v === "string" ? v : "";
const num = (v: unknown) => typeof v === "number" && Number.isFinite(v) ? v : undefined;

const buckets = ["snapshot", "probe", "transfer", "receive", "runtime"] as const;
const lanes = ["snapshot", "candidate", "decision", "traffic", "probe", "transfer", "receive"] as const;
type Kind = typeof lanes[number];
export type HistoryEndpoint = Pick<Node, "id" | "name" | "online"> & { panel?: boolean };

function readEvent(e: LogEntry, kind: Kind, peer: string, target: string) {
  const time = toDate(e.time);
  if (!time) return;
  let data: Record<string, unknown>;
  try { data = JSON.parse(decoder.decode(e.dataJson)); } catch { return; }
  if (!data || typeof data !== "object") return;
  const path = str(data.path);
  let parts: string[];
  let label = "";
  let relay = false;
  let sent = false;
  let change = false;
  let window: [number, number] | undefined;
  if (kind === "snapshot") {
    if (e.kind !== "mesh.peer" || e.object !== peer || !path) return;
    const tx = num(data.tx_loss_ppm), rx = num(data.rx_loss_ppm);
    parts = [pathLabel[path] ?? path, str(data.via), data.quic === true ? k.observedQuic : "", k.snapshotLoss(
      data.tx_loss_known === true && tx !== undefined ? fmtLoss(tx) : k.lossUnknown,
      data.rx_loss_known === true && rx !== undefined ? fmtLoss(rx) : k.lossUnknown,
    )];
    label = parts[0];
    relay = path !== "direct" && path !== "none";
  } else if (kind === "decision" || kind === "candidate" || kind === "traffic") {
    if (e.kind !== "program" || data.mesh_peer !== peer) return;
    const event = str(data.route_event);
    if (kind === "decision") {
      if (!event) return;
      const via = (v: unknown) => str(v).slice(0, 12) || k.noPerformanceRelay;
      parts = [(k.routeEvent as Record<string, string>)[event] ?? event, str(data.reason),
        typeof data.previous_via === "string" ? `${via(data.previous_via)} → ${via(data.current_via)}` : "",
        data.sufficient === true ? k.suggested(via(data.suggested_via)) : ""];
      change = typeof data.previous_via === "string" && str(data.previous_via) !== str(data.current_via);
      label = parts[0];
    } else if (kind === "candidate") {
      if (!event || !Array.isArray(data.probes) || !data.probes.length) return;
      parts = data.probes.map((p: Record<string, unknown>) => {
        const rtt = num(p.p50_ms), tail = num(p.p90_ms);
        return [str(p.via).slice(0, 12) || pathLabel.direct, `${p.payload_bytes} B`,
          k.probeCounts(Number(p.failed), Number(p.measured), Number(p.skipped)),
          rtt !== undefined && tail !== undefined ? `p50 ${fmtMs(rtt)} / p90 ${fmtMs(tail)}` : "", str(p.rejection)].filter(Boolean).join(" · ");
      });
    } else {
      if (!Array.isArray(data.route_tx) || !data.route_tx.length) return;
      const paths: Record<string, unknown>[] = data.route_tx;
      const title = (p: Record<string, unknown>) => (k.txPath as Record<string, string>)[str(p.path)] ?? str(p.path);
      const ok = paths.filter((p) => (num(p.bytes) ?? 0) > 0);
      sent = ok.length > 0;
      label = ok.map(title).join(" + ") || k.failedSend;
      relay = ok.some((p) => p.path !== "direct" && p.path !== "quic");
      const start = Date.parse(str(data.traffic_from)) / 1000, end = Date.parse(str(data.traffic_to)) / 1000;
      if (Number.isFinite(start) && end > start) window = [start, end];
      parts = paths.map((p) => [
        title(p), p.mixed_via ? k.mixedVia : str(p.via).slice(0, 12), fmtBytes(Number(p.bytes)),
        Number(p.errors) > 0 ? k.sendErrors(Number(p.errors)) : "",
      ].filter(Boolean).join(" · "));
    }
  } else if (kind === "probe") {
    if (e.kind !== "mesh.diagnostic" || data.peer !== peer || data.peer_bytes !== 32) return;
    const rtt = num(data.rtt_ms), up = num(data.upload_bytes_per_second), down = num(data.download_bytes_per_second);
    parts = [str(data.method), str(data.mode), rtt !== undefined ? fmtMs(rtt) : "",
      up !== undefined && down !== undefined ? k.testRate(fmtRate(up), fmtRate(down)) : "", str(data.error) || str(data.result)];
  } else if (kind === "receive") {
    if ((e.kind !== "replica.receive" && e.kind !== "replica.commit") || data.source_peer !== peer) return;
    const phase = str(data.phase), received = num(data.received_bytes);
    parts = [e.kind === "replica.commit" ? k.commit : (k.phase as Record<string, string>)[phase] ?? phase, e.object,
      received === undefined ? "" : k.received(fmtBytes(received)), str(data.error) || str(data.result)];
  } else {
    if (e.kind !== "replica.transfer" || data.target_node !== target) return;
    const phase = str(data.phase), done = num(data.bytes_done), attempt = num(data.attempt);
    const transport = str(data.transport), dial = num(data.dial_ms);
    parts = [(k.phase as Record<string, string>)[phase] ?? phase, e.object, str(data.task_id),
      attempt === undefined ? "" : `#${attempt}`, done === undefined ? "" : k.done(fmtBytes(done)), str(data.error) || str(data.result),
      transport === "quic" ? "QUIC" : transport === "wireguard" ? "WireGuard" : "", dial !== undefined ? fmtMs(dial) : "",
      str(data.connection_id), k.pendingPathEvidence];
  }
  return { time, id: `${kind}:${e.seq}`, kind, label, relay, sent, change, window, text: parts.filter(Boolean).join(" · ") };
}

function useHistory(node: HistoryEndpoint, other: HistoryEndpoint, peer: string, from: number, to: number) {
  const recentCopy = !node.online;
  const available = (kind: typeof buckets[number]) => kind === "transfer" ? !node.panel && !other.panel
    : !!peer && (!node.panel || kind === "runtime") && (kind !== "receive" || !other.panel);
  const queries = useQueries({ queries: buckets.map((kind) => ({
    queryKey: ["mesh-history", node.id, other.id, peer, recentCopy, from, to, kind],
    enabled: available(kind),
    retry: false,
    staleTime: 60_000,
    queryFn: ({ signal }: { signal: AbortSignal }) => logClient.queryNodeLogs({ nodeId: node.panel ? "" : node.id, panelLocal: node.panel, recentCopy, query: {
      category: kind === "snapshot" ? "metrics" : kind === "runtime" ? "runtime" : "task",
      kindPrefix: kind === "snapshot" ? "mesh.peer" : kind === "probe" ? "mesh.diagnostic" : kind === "runtime" ? "program" : kind === "receive" ? "replica." : "replica.transfer",
      object: kind === "snapshot" ? peer : "",
      search: kind === "probe" ? `"peer":"${peer}"` : kind === "transfer" ? `"target_node":${JSON.stringify(other.id)}`
        : kind === "runtime" ? `"mesh_peer":"${peer}"` : kind === "receive" ? `"source_peer":"${peer}"` : "",
      from: timestampFromDate(new Date(from * 1000)), to: timestampFromDate(new Date(to * 1000)),
      newestFirst: true, limit: 100,
    } }, { signal }),
  })) });

  const events = lanes.flatMap((kind) => {
    const bucket = kind === "decision" || kind === "candidate" || kind === "traffic" ? "runtime" : kind;
    return (queries[buckets.indexOf(bucket)].data?.entries ?? []).flatMap((entry) => readEvent(entry, kind, peer, other.id) ?? []);
  }).sort((a, b) => b.time.getTime() - a.time.getTime());
  return { events, source: node.panel ? k.panelLocal : recentCopy ? k.recentCopy : k.original,
    pending: queries.some((q) => q.fetchStatus === "fetching" && q.isPending),
    errors: queries.flatMap((q, i) => q.error ? [{ bucket: buckets[i], error: q.error, retry: q.refetch }] : []),
    partial: queries.some(({ data }) => data && (data.more || data.pruned.length || data.sourcePruned.length || data.writeErrors > 0n)) };
}

export function MeshHistory({ a, b, peers, from, to, step, series, quiet, coverage }: {
  a: HistoryEndpoint; b: HistoryEndpoint; peers: string[]; from: number; to: number; step: number;
  series: ChartSeries[]; quiet: boolean; coverage: ReactNode;
}) {
  const [picked, setPicked] = useState<number>();
  const first = useHistory(a, b, peers[0], from, to);
  const second = useHistory(b, a, peers[1], from, to);
  const directions = [k.direction(a.name, b.name), k.direction(b.name, a.name)];
  const history = [first, second];
  const span = to - from;
  const size = Math.max(60, step);
  const last = Math.ceil(span / size) - 1;
  const index = (time: number) => Math.min(last, Math.max(0, Math.floor((time - from) / size)));
  const pct = (time: number) => `${Math.min(100, Math.max(0, (time - from) / span * 100))}%`;
  const marker = (time: number) => `clamp(5px, ${pct(time)}, calc(100% - 5px))`;
  const at = (event: ReturnType<typeof useHistory>["events"][number]) => event.time.getTime() / 1000;
  const newest = Math.max(from, ...history.flatMap(({ events }) => events.map((e) => e.window ? Math.min(to, e.window[1]) - 0.001 : at(e))));
  const selected = picked === undefined ? (newest > from ? index(newest) : last) : index(picked);
  const start = from + selected * size, end = Math.min(to, start + size), cursor = (start + end) / 2;
  const select = (time: number) => setPicked(from + index(time) * size);
  const selectedTime = `${fmtTime(start, span > 86400)} – ${fmtTime(end, span > 86400)}`;
  const contains = (time: number) => time >= start && (time < end || end === to && time === to);
  const inWindow = history.map(({ events }) => events.filter((e) => e.window ? e.window[0] < end && e.window[1] > start : contains(at(e))));
  const partial = history.some((h) => h.partial);
  return (
    <div className="grid min-w-0 gap-2">
      <TimeChart series={series} from={from} to={to} step={step} gap={step * 1.5} format={fmtMs} minMax={5} quiet={quiet} cursor={{ time: cursor, select }} />
      {history.map(({ events, pending, errors }, i) => {
        const route = inWindow[i].find((e) => e.kind === "traffic" && e.sent)
          ?? inWindow[i].find((e) => e.kind === "snapshot") ?? inWindow[i].find((e) => e.kind === "traffic");
        const rtt = series[i].points.filter(([time]) => contains(time)).at(-1);
        return <div key={i} className="grid gap-1">
          <div className="flex flex-wrap items-baseline justify-between gap-x-2 text-xs">
            <span className="break-all font-medium">{directions[i]}</span>
            <span className="text-muted-foreground tabular-nums">{rtt ? `${fmtMs(rtt[1])} · RTT` : `RTT · ${t.metrics.noData}`}</span>
          </div>
          <div aria-hidden className="relative flex h-6 cursor-pointer items-center" onClick={(e) => {
            const rect = e.currentTarget.getBoundingClientRect();
            select(from + (e.clientX - rect.left) / rect.width * span);
          }}>
            <div className="relative h-3 w-full overflow-hidden rounded-sm bg-muted/50">
              {events.filter((e) => e.kind === "snapshot" || e.kind === "traffic" && e.sent).map((e) => (
                <span key={e.id} className={cn("absolute inset-y-0.5", e.relay ? "border-warning" : "border-muted-foreground",
                  !e.window && "w-2 -translate-x-1/2", e.kind === "snapshot" ? "z-10 border border-dashed bg-background" : e.relay ? "min-w-0.5 rounded-sm bg-warning" : "min-w-0.5 rounded-sm bg-muted-foreground")}
                  style={e.window ? { left: pct(e.window[0]), right: pct(from + to - e.window[1]) } : { left: marker(at(e)) }} />
              ))}
            </div>
            {events.filter((e) => e.change || e.kind === "probe" || e.kind === "transfer" || e.kind === "receive" || e.kind === "traffic" && !e.sent)
              .map((e) => <span key={e.id} className={cn("absolute top-0 -translate-x-1/2", e.change ? "size-1.5 rotate-45 bg-warning" : "size-1 rounded-full bg-muted-foreground")} style={{ left: marker(at(e)) }} />)}
            <span className="pointer-events-none absolute inset-y-0 border-l border-dashed border-muted-foreground" style={{ left: pct(cursor) }} />
          </div>
          <p className="break-words text-xs text-muted-foreground">{route
            ? [route.label, route.kind === "snapshot" ? k.snapshotOnly : route.sent ? k.sentHere : "", fmtTime(route.window?.[1] ?? at(route), span > 86400, true)].filter(Boolean).join(" · ")
            : pending ? t.common.feedback.loading : errors.length ? k.historyUnavailable : k.noRoute}</p>
        </div>;
      })}
      <label className="grid gap-1 text-center text-xs tabular-nums">
        <input type="range" className="h-9 w-full accent-foreground" min={0} max={last} value={selected}
          onChange={(e) => select(from + Number(e.target.value) * size)} aria-label={k.timeCursor} aria-valuetext={selectedTime} />
        <span>{selectedTime}</span>
      </label>
      <p className="text-xs text-muted-foreground">{k.trackKey}</p>
      <details className="border-t pt-1 text-xs">
        <summary className="cursor-pointer py-3 font-medium">{k.selectedEvidence}</summary>
        <div className="grid gap-3 pb-2">
          {inWindow.map((events, i) => events.length > 0 && <div key={i} className="grid gap-1 break-words">
            <strong className="font-medium">{directions[i]} · {history[i].source}</strong>
            {events.map((e) => <p key={e.id} className="text-muted-foreground">
              {e.window ? `${fmtTime(e.window[0], span > 86400, true)} – ${fmtTime(e.window[1], span > 86400, true)}` : formatDateTime(e.time)} · {k[e.kind]} · {e.text}
            </p>)}
          </div>)}
          {inWindow.every((events) => !events.length) && <p className="text-muted-foreground">{k.noEvents}</p>}
          <p className="text-muted-foreground">{k.historyHelp}</p>
        </div>
      </details>
      <details className="border-t pt-1 text-xs">
        <summary className="cursor-pointer py-3 font-medium">{k.historyCoverage}{(partial || history.some((h) => h.errors.length)) && ` · ${k.incomplete}`}</summary>
        <div className="grid gap-2 pb-2 text-muted-foreground">
          {coverage}
          {history.map((h, i) => <div key={i}>
            {directions[i]} · {h.source}
            {h.errors.map(({ bucket, error, retry }) => <QueryError key={bucket} error={errorMessage(error)} onRetry={() => retry()} />)}
          </div>)}
          {partial && <p>{k.historyLimited}</p>}
        </div>
      </details>
    </div>
  );
}
