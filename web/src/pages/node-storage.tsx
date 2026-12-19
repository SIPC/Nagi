import { useMutation, useQuery } from "@tanstack/react-query";
import { confirmAction } from "@/components/confirm";
import { fmtBytes, UsageCell } from "@/components/metrics";
import { Button, List, Notice, QueryError, Row, RowMenu, RowsSkeleton, Section, Spinner } from "@/components/ui";
import type { ContainerDirUsage } from "@/gen/nagi/v1/agent_pb";
import { t } from "@/i18n";
import { nodeClient } from "@/lib/api";

const m = t.nodes.storage;
const size = (n: bigint) => fmtBytes(Number(n));
const total = (d: ContainerDirUsage) => d.dataBytes + d.volumesBytes + d.backupsBytes;

function Directories({ dirs, openDir, remove }: { dirs: ContainerDirUsage[]; openDir?: (path: string) => void; remove?: (dir: ContainerDirUsage) => void }) {
  return (
    <List>
      {dirs.map((d) => (
        <Row
          key={d.dir}
          center
          title={<span className="truncate font-medium">{d.projectName || d.projectId} / {d.container}</span>}
          sub={<span className="font-mono break-all" title={d.dir}>{d.dir}</span>}
          cols={[
            { content: `${m.data} ${size(d.dataBytes)}`, num: true, width: "w-28" },
            { content: `${m.volumes} ${size(d.volumesBytes)}`, num: true, width: "w-28" },
            { content: `${m.snapshots} ${size(d.backupsBytes)}`, num: true, width: "w-36" },
            { content: <span className="font-medium tabular-nums text-foreground">{d.partial && `${m.incomplete} · `}{size(total(d))}</span>, num: true, phone: true, width: d.partial ? "w-36" : "w-20" },
          ]}
          actionsWidth="w-auto"
          actions={openDir && <>
            <Button readOnlyOk variant="outline" onClick={() => openDir(d.dir)}>{m.open}</Button>
            {remove && d.retainedIdentity && !d.partial && <RowMenu items={[{ label: m.remove, danger: true, onSelect: () => remove(d) }]} />}
          </>}
        />
      ))}
    </List>
  );
}

export function NodeStorage({ nodeId, openDir }: { nodeId: string; openDir?: (path: string) => void }) {
  // This walks project directories and calls Docker disk usage. Never poll it.
  const q = useQuery({
    queryKey: ["node-storage", nodeId],
    queryFn: ({ signal }) => nodeClient.getNodeStorage({ nodeId }, { signal }),
    retry: false, refetchOnWindowFocus: false, refetchOnReconnect: false, refetchInterval: false,
  });
  const cleanup = useMutation({
    mutationFn: (d: ContainerDirUsage) => nodeClient.deleteNodeFile({ nodeId, path: d.dir, confirmName: d.dir, retainedIdentity: d.retainedIdentity }),
    retry: false,
    onSettled: async () => { await q.refetch(); },
  });
  const remove = async (d: ContainerDirUsage) => {
    if (await confirmAction(m.removeConfirm, {
      action: m.remove, danger: true, checkDefault: true,
      typeToConfirm: { label: m.typePath, value: d.dir },
      details: [[m.path, <span className="font-mono break-all">{d.dir}</span>], [m.data, size(d.dataBytes)], [m.volumes, size(d.volumesBytes)], [m.snapshots, size(d.backupsBytes)]],
    })) cleanup.mutate(d);
  };
  const s = q.data;
  if (q.isPending) return <Section title={m.title} description={m.scanning}><RowsSkeleton /></Section>;
  if (!s) return <QueryError error={q.error} onRetry={() => q.refetch()} />;
  const legacy = s.scanPartial === undefined;
  const other = s.historyBytes - s.journalBytes - s.metricsBytes;
  const docker = [[t.nodes.tabs.images, s.images], [m.layers, s.containers], [m.dockerVolumes, s.volumes], [m.cache, s.buildCache]] as const;
  return (
    <>
      <Section title={m.title} actions={
        <Button variant="outline" readOnlyOk disabled={q.isFetching || cleanup.isPending} onClick={() => { cleanup.reset(); q.refetch(); }}>
          {(q.isFetching || cleanup.isPending) && <Spinner />}{t.common.actions.refresh}
        </Button>
      }>
        {q.error && <QueryError error={q.error} />}
        {cleanup.error && <QueryError error={cleanup.error} />}
        {!s.disks.length && <Notice>{m.noDisk}</Notice>}
        {s.disks.map((disk) => {
          const free = disk.totalBytes - disk.usedBytes;
          const pct = disk.totalBytes ? Number(disk.usedBytes) / Number(disk.totalBytes) * 100 : 0;
          const critical = free < 2147483648n || pct > 95;
          return (
            <div key={disk.mount} className="grid gap-2">
              <div className="flex items-baseline justify-between gap-3">
                <span className="truncate font-mono" title={disk.mount}>{disk.mount}</span>
                <span className="shrink-0 tabular-nums">{pct.toFixed(1)}% · {m.free(size(free))}</span>
              </div>
              <UsageCell title={disk.mount} percent={pct} value={size(disk.usedBytes)} limit={size(disk.totalBytes)} />
              {(critical || pct >= 75) && <Notice tone={critical ? "danger" : "warning"} title={critical ? m.critical : !legacy && pct > 90 ? m.limited : m.low} />}
            </div>
          );
        })}
        <p className="text-muted-foreground">{legacy ? m.legacy : m.protection}</p>
        {s.scanPartial && <Notice tone="warning">{m.partial}</Notice>}
      </Section>

      {!!s.retainedDirs.length && (
        <Section title={m.retained} description={m.retainedHint}>
          <Directories dirs={s.retainedDirs} openDir={openDir} remove={s.scanPartial === false && !q.error && !q.isFetching && !cleanup.isPending ? remove : undefined} />
        </Section>
      )}
      <Section title={m.managed} description={legacy ? undefined : m.sizes}>
        {s.containerDirs.length ? <Directories dirs={s.containerDirs} /> : <Notice>{m.noContainers}</Notice>}
        {s.replicasBytes > 0n && <span>{m.replicas} · {size(s.replicasBytes)}</span>}
        {!legacy && !s.scanPartial && !s.retainedDirs.length && <p className="text-muted-foreground">{m.none}</p>}
      </Section>

      {!legacy && (
        <Section title={m.history}>
          {s.historyBudgetBytes > 0n ? (
            <>
              <UsageCell title={m.history} percent={100 * Number(s.historyBytes) / Number(s.historyBudgetBytes)} value={size(s.historyBytes)} limit={`${size(s.historyBudgetBytes)} · ${s.historyAutomatic ? m.automatic : m.fixed}`} />
              <List>
                <Row title={m.journal} sub={m.reusable(size(s.journalReusableBytes))} cols={[{ content: size(s.journalBytes), phone: true, num: true }]} />
                <Row title={m.metrics} cols={[{ content: size(s.metricsBytes), phone: true, num: true }]} />
                {other > 0n && <Row title={m.other} cols={[{ content: size(other), phone: true, num: true }]} />}
              </List>
            </>
          ) : <Notice>{m.unavailable}</Notice>}
        </Section>
      )}
      <Section title="Docker">
        {s.dockerError ? <Notice tone="warning">{s.dockerError}</Notice> : (
          <List>
            {docker.map(([label, item]) => item && (
              <Row key={label} title={label} cols={[
                { content: m.reclaimable(size(item.reclaimableBytes)), width: "w-64", num: true },
                { content: size(item.bytes), num: true, phone: true },
              ]} />
            ))}
          </List>
        )}
      </Section>
    </>
  );
}
