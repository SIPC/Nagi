import { useState } from "react";
import { useQueries } from "@tanstack/react-query";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { QueryError } from "@/components/ui";
import { fmtBytes, fmtMs, fmtRate } from "@/components/metrics";
import { errorMessage, logClient, toDate } from "@/lib/api";
import { formatDateTime } from "@/lib/utils";
import { t } from "@/i18n";
import { pathLabel } from "@/pages/mesh";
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
  if (kind === "snapshot") {
    if (e.kind !== "mesh.peer" || e.object !== peer || !path) return;
    parts = [pathLabel[path] ?? path, str(data.via), data.quic === true ? k.observedQuic : ""];
  } else if (kind === "decision" || kind === "candidate" || kind === "traffic") {
    if (e.kind !== "program" || data.mesh_peer !== peer) return;
    const event = str(data.route_event);
    if (kind === "decision") {
      if (!event) return;
      const via = (v: unknown) => str(v).slice(0, 12) || k.noPerformanceRelay;
      parts = [(k.routeEvent as Record<string, string>)[event] ?? event, str(data.reason),
        typeof data.previous_via === "string" ? `${via(data.previous_via)} → ${via(data.current_via)}` : "",
        data.sufficient === true ? k.suggested(via(data.suggested_via)) : ""];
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
      parts = data.route_tx.map((p: Record<string, unknown>) => [
        (k.txPath as Record<string, string>)[str(p.path)] ?? str(p.path), p.mixed_via ? k.mixedVia : str(p.via).slice(0, 12), fmtBytes(Number(p.bytes)),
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
  return { time, id: `${kind}:${e.seq}`, text: parts.filter(Boolean).join(" · ") };
}

export function MeshHistory({ node, other, peer, from, to }: { node: HistoryEndpoint; other: HistoryEndpoint; peer: string; from: number; to: number }) {
  const [picked, setPicked] = useState<string>();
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

  return (
    <div className="grid gap-2 border-t pt-3 text-sm">
      <div className="flex flex-wrap items-baseline justify-between gap-1">
        <strong>{k.direction(node.name, other.name)}</strong>
        <span className="text-xs text-muted-foreground">{node.panel ? k.panelLocal : recentCopy ? k.recentCopy : k.original}</span>
      </div>
      {!peer && <p className="text-xs text-muted-foreground">{k.unknownKey}</p>}
      {lanes.map((kind) => {
        const bucket = kind === "decision" || kind === "candidate" || kind === "traffic" ? "runtime" : kind;
        if (!available(bucket)) return null;
        const q = queries[buckets.indexOf(bucket)];
        const data = q.data;
        const events = (data?.entries ?? []).flatMap((e) => readEvent(e, kind, peer, other.id) ?? []).sort((a, b) => a.time.getTime() - b.time.getTime());
        // Colliding points share a marker; expanding it preserves every retry and decision.
        const slots = new Map<number, typeof events>();
        for (const event of events) {
          const slot = Math.floor((event.time.getTime() / 1000 - from) / (to - from) * 100);
          const group = slots.get(slot);
          if (group) group.push(event); else slots.set(slot, [event]);
        }
        const detail = [...slots.values()].find((group) => group.at(-1)?.id === picked) ?? events.slice(-1);
        const partial = data && (data.more || data.pruned.length > 0 || data.sourcePruned.length > 0 || data.writeErrors > 0n);
        return (
          <div key={kind} className="grid gap-1">
            <span className="text-xs font-medium">{k[kind]}</span>
            {q.error ? <QueryError error={errorMessage(q.error)} onRetry={() => q.refetch()} /> : (
              <>
                <div className="relative h-4 rounded bg-muted/40">
                  {[...slots.values()].map((group) => {
                    const event = group[group.length - 1];
                    const label = group.length > 1 ? `${formatDateTime(event.time)} · ${k.grouped(group.length)}` : `${formatDateTime(event.time)} · ${event.text}`;
                    return <button key={event.id} type="button" aria-label={label} aria-pressed={picked === event.id} title={label}
                      className="absolute top-1/2 size-2 -translate-x-1/2 -translate-y-1/2 rounded-full bg-muted-foreground hover:bg-foreground focus-visible:bg-foreground aria-pressed:bg-foreground"
                      style={{ left: `${(event.time.getTime() / 1000 - from) / (to - from) * 100}%` }} onClick={() => setPicked(event.id)} />;
                  })}
                </div>
                {!q.isPending && <div className="max-h-36 overflow-auto break-words text-xs text-muted-foreground">
                  {detail.length ? detail.map((event) => <p key={event.id}>{formatDateTime(event.time)} · {event.text}</p>) : k.noEvents}
                </div>}
                {partial && <p className="text-xs text-muted-foreground">{k.historyLimited}</p>}
              </>
            )}
          </div>
        );
      })}
    </div>
  );
}
