import { Children, useContext, useEffect, useState } from "react";
import type * as React from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Code, ConnectError } from "@connectrpc/connect";
import { Link, useNavigate, useRouter } from "@tanstack/react-router";
import { ChevronLeft, Plus } from "lucide-react";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { errorMessage, nodeClient, projectClient, settingsClient, toDate } from "@/lib/api";
import { cn, timeAgo } from "@/lib/utils";
import { t } from "@/i18n";
import { Breadcrumb, DetailSplit, PageHeader } from "@/pages/layout";
import { DiskIOValue, NodeUsageRings, RangePicker, UsageCell, fmtBytes, fmtCpuShort, fmtIops, fmtRate, metricRanges, nodeUsage, useRangeSearch } from "@/components/metrics";
import { diskIOCell, lacksDiskIO } from "@/lib/disk-io";
import { TimeChart } from "@/components/chart";
import { HandOver, NodePanels } from "@/pages/panels";
import { NodeDirectDownload, NodeMesh, NodeQUIC, NodeRelay, NodeRelayPool, ratePair } from "@/pages/mesh";
import { NodeMap, type MapLayer } from "@/pages/node-map";
import { verticalListSortingStrategy } from "@dnd-kit/sortable";
import { EditNodeGroup, EditNodeTags, ManageLabels, nodeGroupsOf, TagChip, TagFilter, tagsOf } from "@/components/labels";
import { GroupSection, ReorderBoard, ReorderList, useCollapsed, useNodeOrder, useReorderItem, type ProjectSort } from "@/pages/project-order";
import type { Section as Lane } from "@/lib/reorder";
import {
  ActiveBox,
  Alert,
  Badge,
  Button,
  ButtonLink,
  dotColor,
  Dialog,
  DialogActions,
  Empty,
  EmptyRow,
  Field,
  HelpTip,
  Input,
  List,
  Menu,
  Notice,
  Collapse,
  QueryError,
  Row,
  RowsSkeleton,
  Select,
  AutoHeight,
  Roll,
  Section,
  Segmented,
  SettingRow,
  SettingRows,
  Skeleton,
  Slide,
  SlideKeep,
  Spinner,
  Status,
  Tabs,
  Textarea,
  ReadOnlyContext,
  CodeBlock,
  useActiveBox,
} from "@/components/ui";
import type { Mirrors } from "@/gen/nagi/v1/agent_pb";
import { AlertRulesLink } from "@/pages/alert-rules";
import type { Node, StaleProject, UnknownContainer, UpdateState } from "@/gen/nagi/v1/api_pb";
import type { NodeInfo, NodeUsage } from "@/gen/nagi/v1/common_pb";
import { ask, confirmAction, notify } from "@/components/confirm";
import { requireElevation, withPrivilegedElevation } from "@/components/elevate";
import { cancelable, isPrerelease, lacksLogService, progressText, updateActive, UpdateChannelRow, UpdateProgressBar, upgradeTarget, useUpdateStatus } from "@/pages/update";
import { useRole } from "@/components/role";
import { useRun } from "@/components/run";
import { stateOf } from "@/components/status";
import { NodeFiles, NodeTerminal, nodeAccessBlock } from "@/pages/node-access";
import { NodeImages } from "@/pages/node-images";
import { NodeStorage } from "@/pages/node-storage";
import { NodeConnections } from "@/pages/node-connections";
import { NodeColumnPicker, nodeColumnLabel, useNodeColumns, useNodeNetwork, NetworkValue, type NodeColumn, type NodeNetwork } from "@/components/node-columns";

export type NodeTab = "metrics" | "connections" | "containers" | "terminal" | "files" | "images" | "storage" | "panels" | "mesh" | "settings" | "replicas";

export const nodeTabs: { value: NodeTab; label: string }[] = [
  { value: "metrics", label: t.nodes.tabs.metrics },
  { value: "connections", label: t.nodes.tabs.connections },
  { value: "containers", label: t.nodes.tabs.containers },
  { value: "terminal", label: t.nodes.tabs.terminal },
  { value: "files", label: t.nodes.tabs.files },
  { value: "images", label: t.nodes.tabs.images },
  { value: "storage", label: t.nodes.disk },
  { value: "replicas", label: t.nodes.tabs.replicas },
  { value: "panels", label: t.nodes.tabs.panels },
  { value: "mesh", label: t.nodes.tabs.mesh },
  { value: "settings", label: t.nodes.tabs.settings },
];

function useNodeList() {
  return useQuery({ queryKey: ["nodes"], queryFn: () => nodeClient.listNodes({}), refetchInterval: 5000 });
}

function usePanelVersion() {
  const settings = useQuery({ queryKey: ["settings"], queryFn: () => settingsClient.getSettings({}) });
  return settings.data?.settings?.version ?? "";
}

// 例如 8 GB、1.0 TB：数字和单位之间留空格。
const sizeLabel = fmtBytes;

// 磁盘是所有盘加起来；旧版本的节点不报各盘，用数据目录所在的盘。
const diskTotal = (info?: NodeInfo, usage?: NodeUsage) => usage?.disks.reduce((sum, d) => sum + Number(d.totalBytes), 0) || Number(info?.diskBytes ?? 0);

// nodeSpec：节点的配置，例如「2 核 · 3.8 GB」，磁盘在悬停提示里。旧版本的节点不报配置，返回空串。
function nodeSpec(info?: NodeInfo) {
  if (!info) return "";
  const parts: string[] = [];
  if (info.cpus) parts.push(t.nodes.cores(info.cpus));
  if (info.memoryBytes) parts.push(sizeLabel(Number(info.memoryBytes)));
  return parts.join(" · ");
}

function nodeSpecTitle(info?: NodeInfo, usage?: NodeUsage) {
  const disk = diskTotal(info, usage);
  return disk ? `${t.nodes.disk} ${sizeLabel(disk)}` : undefined;
}

// NodeNotices：节点页顶部的提示。只有一条时直接显示；多条时合并成一行「需要处理 N 项」，展开看每一条。
// 升级进行中时一直展开：进度要一眼看到。
function NodeNotices({ children, open: forceOpen }: { children: React.ReactNode; open?: boolean }) {
  const items = Children.toArray(children).filter(Boolean);
  const [open, setOpen] = useState(false);
  if (items.length === 0) return null;
  if (items.length === 1) return <div className="mb-6">{items}</div>;
  const shown = open || !!forceOpen;
  return (
    <div className="mb-6">
      <Notice
        tone="warning"
        title={t.projects.attention.title(items.length)}
        actions={
          !forceOpen && (
            <Button variant="outline" readOnlyOk aria-expanded={open} onClick={() => setOpen(!open)}>
              {open ? t.common.feedback.hideNotes : t.common.feedback.showNotes}
            </Button>
          )
        }
      />
      <Collapse open={shown}>
        <div className="grid gap-2 pt-2 pl-3.5">{items}</div>
      </Collapse>
    </div>
  );
}

// lastSeenText：离线节点最后在线的时间，从未连上过时写「从未在线」。
const lastSeenText = (n: Node) => (n.lastSeen ? t.nodes.lastSeen(timeAgo(toDate(n.lastSeen))) : t.nodes.neverSeen);

const ago = (seconds: number) => timestampFromDate(new Date(Date.now() - seconds * 1000));
// NodeResources 画的序列。
const nodeChartSeries = ["node:cpu", "node:mem", "node:disk", "node:net_rx", "node:net_tx", "node:disk_read", "node:disk_write", "node:disk_read_ops", "node:disk_write_ops"];
const fmtPercent = fmtCpuShort;

// NodeResources：节点页的监控，4 个数值块：CPU、内存、磁盘、流量，每块一个数字加一条小折线；时间范围在区块标题右侧。
// 下面一排是物理磁盘合计的读写：读取、写入（字节/秒）和读写次数，v0.37.5 以前的节点没有，换成升级提示。
// 内存和磁盘写成「已用 / 总量」；流量是入站、出站两条线，数字写成「↑ 出站 ↓ 入站」，和节点网络的测速一致。
function NodeResources({ n }: { n: Node }) {
  const [range, setRange] = useRangeSearch();
  const r = metricRanges.find((x) => x.value === range)!;
  // 离线节点的数据来自面板近期副本：离线前最多 24 小时，默认每分钟一个点，不再更新（docs/monitoring.md「存储」的离线节点）。
  const offline = !n.online;
  const step = offline ? Math.max(r.step, 60) : r.step;
  const q = useQuery({
    queryKey: ["node-metrics", n.id, range, offline],
    // 只要画出来的几条：node: 下还有各核 CPU、各网卡等几千条细分序列，整个前缀一起读，裸金属这样的节点 15 分钟就要好几秒。
    queryFn: () => nodeClient.queryNodeMetrics({ nodeId: n.id, prefix: "node:", names: nodeChartSeries, from: ago(r.seconds), step: BigInt(step) }),
    refetchInterval: offline ? false : 10_000,
    placeholderData: (prev) => prev,
    // 已知版本过旧的节点没有图表历史，不去查，直接说明需要升级。
    enabled: !lacksLogService(n.info?.version),
  });
  const ofTotal = (total: number) => (total ? (v: number) => `${sizeLabel((v / 100) * total)} / ${sizeLabel(total)}` : fmtPercent);
  const pointsOf = (name: string) => {
    const s = q.data?.series.find((x) => x.name === name);
    return (s?.values ?? []).map((v, i): [number, number] => [Number(s!.times[i]), v]);
  };
  const last = (points: [number, number][]) => (points.length ? points[points.length - 1][1] : undefined);
  const one = (label: string, name: string, format: (v: number) => string, minMax?: number) => {
    const points = pointsOf(name);
    const v = last(points);
    return { label, series: [{ label, points, className: "text-muted-foreground" }], format, minMax, value: v === undefined ? "—" : format(v), n: v, title: undefined as string | undefined };
  };
  const rx = pointsOf("node:net_rx");
  const tx = pointsOf("node:net_tx");
  const lastRx = last(rx);
  const lastTx = last(tx);
  const net = lastRx !== undefined && lastTx !== undefined ? { rx: lastRx, tx: lastTx } : undefined;
  const tiles = [
    one("CPU", "node:cpu", fmtPercent, 1),
    one(t.metrics.memory, "node:mem", ofTotal(Number(n.info?.memoryBytes ?? 0))),
    one(t.metrics.disk, "node:disk", ofTotal(diskTotal(n.info, n.usage))),
    {
      label: t.metrics.traffic,
      // 两条线用深浅两档灰区分，都是正常数据。
      series: [
        { label: t.metrics.netRx, points: rx, className: "text-muted-foreground" },
        { label: t.metrics.netTx, points: tx, className: "text-foreground/60" },
      ],
      format: fmtRate,
      minMax: undefined,
      value: net ? ratePair(net.tx, net.rx) : "—",
      n: net ? net.rx + net.tx : undefined,
      title: net ? `${t.metrics.netTx} ${fmtRate(net.tx)} · ${t.metrics.netRx} ${fmtRate(net.rx)}` : undefined,
    },
  ];
  const diskTiles = [
    one(t.metrics.diskRead, "node:disk_read", fmtRate),
    one(t.metrics.diskWrite, "node:disk_write", fmtRate),
    one(t.metrics.diskReadOps, "node:disk_read_ops", fmtIops),
    one(t.metrics.diskWriteOps, "node:disk_write_ops", fmtIops),
  ];
  const now = Date.now() / 1000;
  const grid = (list: typeof tiles) => (
    <div className={tileGrid}>
      {list.map((it) => (
        <div key={it.label} className="grid min-w-0 content-start gap-1">
          <div className="text-muted-foreground">{it.label}</div>
          <div className="truncate text-xl leading-7 font-medium tracking-tight" title={it.title}>
            <Roll value={it.value} n={it.n} />
          </div>
          <TimeChart className="mt-2" series={it.series} from={now - r.seconds} to={now} step={step} format={it.format} height={40} axis={false} minMax={it.minMax} />
        </div>
      ))}
    </div>
  );
  return (
    <Section title={t.metrics.resourceUsage} actions={<RangePicker value={range} onChange={setRange} />}>
      {lacksLogService(n.info?.version) ? (
        <Notice tone="warning">{t.nodes.tooOldMetrics}</Notice>
      ) : q.isPending ? (
        <TilesSkeleton />
      ) : q.error ? (
        <QueryError error={errorMessage(q.error)} onRetry={() => q.refetch()} />
      ) : (
        <>
          {offline && <Notice className="mb-6">{t.nodes.offlineMetrics(lastSeenText(n))}</Notice>}
          {grid(tiles)}
          {lacksDiskIO(n.info?.version) ? <Notice tone="warning">{t.metrics.diskIOTooOld}</Notice> : grid(diskTiles)}
        </>
      )}
    </Section>
  );
}

// 数值块 4 列，手机 2 列，和容器的监控同一种排法（docs/ui.md「对齐」）。
const tileGrid = "grid grid-cols-2 gap-8 max-md:gap-4 md:grid-cols-4";

// TilesSkeleton：监控加载中，和数值块一样的版面，内容出来时不跳。
function TilesSkeleton() {
  return (
    <div role="status" aria-label={t.common.feedback.loading} className={tileGrid}>
      {Array.from({ length: 4 }, (_, i) => (
        <div key={i} className="grid gap-2">
          <Skeleton className="h-3 w-16" />
          <Skeleton className="h-5 w-20" />
          <Skeleton className="mt-2 h-10 w-full" />
        </div>
      ))}
    </div>
  );
}

function NodeStatus({ n }: { n: Node }) {
  if (n.pending)
    return (
      <span className="text-warning-text">
        <Status tone="warning">{t.common.status.pendingApproval}</Status>
      </span>
    );
  if (n.online) return <Status tone="success">{t.common.status.online}</Status>;
  // 离线和列表、组网图一样是灰色（ui.md：离线、未连接、状态未知都是灰色）。
  return <Status>{t.common.status.offline}</Status>;
}

// NodeContainers：运行在这个节点上的容器。节点离线时状态未知，但列表来自面板，仍然可以看。
function NodeContainers({ nodeId, online }: { nodeId: string; online: boolean }) {
  const projects = useQuery({ queryKey: ["projects"], queryFn: () => projectClient.listProjects({}), refetchInterval: 5000 });
  if (projects.isPending) return <RowsSkeleton />;
  if (projects.error) return <QueryError error={errorMessage(projects.error)} onRetry={() => projects.refetch()} />;
  const rows = projects.data.projects.flatMap((s) =>
    (s.project?.containers ?? [])
      .filter((c) => c.nodeId === nodeId)
      .map((c) => ({ project: s.project!, container: c, services: (s.status?.services ?? []).filter((v) => v.container === c.name) })),
  );
  if (rows.length === 0) return <EmptyRow>{t.nodes.noContainers}</EmptyRow>;
  return (
    <List>
      {rows.map(({ project, container, services }) => {
        const st = online ? stateOf(services, container.deployedVersion > 0n) : { tone: "neutral" as const, label: t.common.status.unknown };
        return (
          <Row
            key={project.id + container.name}
            title={
              <Link to="/projects/$projectId/c/$container" params={{ projectId: project.id, container: container.name }} className="truncate underline-offset-4 hover:underline">
                {container.name}
              </Link>
            }
            sub={project.name}
            cols={[
              { content: container.deployedVersion > 0n ? `v${container.deployedVersion}` : "—", num: true },
              {
                content: <Status tone={st.tone}>{st.label}</Status>,
                phone: true,
              },
            ]}
          />
        );
      })}
    </List>
  );
}

// approve 批准用接入码加入的节点。
async function approve(n: Node) {
  if (!(await confirmAction(t.nodes.approveConfirm(n.name, n.address || n.id), { action: t.nodes.approve }))) return false;
  try {
    await nodeClient.approveNode({ nodeId: n.id });
    return true;
  } catch (err) {
    await notify(errorMessage(err));
    return false;
  }
}

export type NodesView = "cards" | MapLayer;

export function NodesPage({
  view: requestedView,
  onView,
  tags: tagFilter,
  onTags,
  group: requestedGroup,
  onGroup,
  openAdd,
  onAddOpened,
}: {
  view: NodesView;
  onView: (v: NodesView) => void;
  tags: string[];
  onTags: (v: string[]) => void;
  // 只看一个分组；"" 是未分组，undefined 是全部。
  group?: string;
  onGroup: (v: string | undefined) => void;
  openAdd?: boolean;
  onAddOpened?: () => void;
}) {
  const nodes = useNodeList();
  const panelVersion = usePanelVersion();
  const navigate = useNavigate();
  const { isAdmin, can } = useRole();
  // 高可用视图画的是顶替和备份，要相应的权限（面板的回复里也没有）；添加节点、移交只给管理员。
  const canHA = can("project.ha") || can("project.backup");
  const view: NodesView = requestedView === "ha" && !canHA ? "cards" : requestedView;
  const status = useUpdateStatus(isAdmin);
  const [dialog, setDialog] = useState<"add" | "handover" | "tags" | "groups" | null>(openAdd && isAdmin ? "add" : null);
  const order = useNodeOrder();
  const { collapsed, toggle } = useCollapsed("nagi.nodes.collapsed");
  // 调整顺序：同项目页，进入时排序换成「自定义」，点「完成」退出。
  const [arranging, setArranging] = useState(false);
  useEffect(() => {
    if (openAdd) onAddOpened?.();
  }, [openAdd, onAddOpened]);
  const [starting, setStarting] = useState(false);
  const list = nodes.data?.nodes ?? [];
  const columns = useNodeColumns();
  const network = useNodeNetwork(list);
  const states = status.data?.nodes ?? {};
  const running = Object.values(states).filter(updateActive).length;
  const canCancel = Object.entries(states).some(([id, s]) => cancelable(s, list.find((n) => n.id === id)));
  const [canceling, setCanceling] = useState(false);
  // 批量升级的范围：全部或某个渠道的节点。正式版渠道的节点不会升到预发布版，面板另外核对（见 docs/development.md#预发布版本）。
  const [upgradeChannel, setUpgradeChannel] = useState("");
  const behindAll = list.filter((n) => upgradeTarget(n, panelVersion) && !updateActive(states[n.id]));
  const behind = behindAll.filter((n) => !upgradeChannel || (n.updateChannel || "stable") === upgradeChannel).length;
  // 有预发布渠道的节点时才显示渠道筛选。
  const hasPreNodes = list.some((n) => n.updateChannel === "pre");
  const cancelAll = async () => {
    setCanceling(true);
    try {
      await nodeClient.cancelNodeUpgrade({});
      await status.refetch();
    } catch (err) {
      await notify(errorMessage(err));
    } finally {
      setCanceling(false);
    }
  };
  const upgradeAll = async () => {
    if (!(await confirmAction(t.nodes.upgrade.allConfirm(behind, panelVersion), { action: t.nodes.upgrade.all }))) return;
    setStarting(true);
    try {
      await nodeClient.upgradeAllNodes({ channel: upgradeChannel });
      await status.refetch();
    } catch (err) {
      await notify(errorMessage(err));
    } finally {
      setStarting(false);
    }
  };
  const tags = tagsOf(list);
  // 筛选里已经没有的标签（例如被删除）不算。
  const activeTags = tagFilter.filter((x) => tags.some((tag) => tag.name === x));
  const groups = (nodes.data?.groups ?? []).map((name) => ({ name, count: list.filter((n) => n.group === name).length }));
  // 筛选的分组已经没有了（例如被删除）时，当作全部。
  const groupFilter = requestedGroup === "" || groups.some((g) => g.name === requestedGroup) ? requestedGroup : undefined;
  // 服务端已按当前成员的偏好排序，筛选不改变相对顺序。
  const shown = list.filter((n) => (activeTags.length === 0 || n.tags.some((x) => activeTags.includes(x))) && (groupFilter === undefined || n.group === groupFilter));
  const nodeName = (id: string) => list.find((n) => n.id === id)?.name ?? id;
  // 有分组、没有筛选某个分组时按分组分段显示，未分组的放最后（同项目页）；调整顺序时总有「未分组」，可以把节点拖出分组。
  const sections =
    groups.length > 0 && groupFilter === undefined
      ? [
          ...groups.map((g) => ({ key: `g:${g.name}`, name: g.name, items: shown.filter((n) => n.group === g.name) })),
          { key: "-", name: t.labels.ungrouped, items: shown.filter((n) => !n.group) },
        ].filter((s) => s.items.length > 0 || (arranging && s.key === "-"))
      : undefined;
  const layout: Lane[] = sections ? sections.map((s) => ({ key: s.key, ids: s.items.map((n) => n.id) })) : [{ key: "*", ids: shown.map((n) => n.id) }];
  const byId = new Map(list.map((n) => [n.id, n]));
  const sectionName = (key: string) => sections?.find((s) => s.key === key)?.name ?? nodeName(key);
  const rows = (section: Lane) => (
    <ReorderList section={section}>
      {section.ids.map((id) => {
        const n = byId.get(id);
        return n && <SortableNodeRow key={n.id} n={n} columns={columns.visible} net={n.online && !n.pending ? network.data?.get(n.id) : undefined} canUpgrade={upgradeTarget(n, panelVersion) !== ""} upgrade={states[n.id]} onApproved={() => nodes.refetch()} />;
      })}
    </ReorderList>
  );
  const cards = (
    <div className="grid gap-4">
        <div className="flex flex-wrap items-center gap-2">
          {tags.length > 0 && (
            <div className="min-w-0 flex-1">
              <TagFilter tags={tags} value={activeTags} onChange={onTags} />
            </div>
          )}
          <div className="ml-auto flex min-w-0 flex-wrap items-center gap-2 max-md:w-full">
            <NodeColumnPicker columns={columns} />
            {groups.length > 0 && (
              <Select
                value={groupFilter === undefined ? "*" : groupFilter === "" ? "-" : `g:${groupFilter}`}
                onChange={(e) => {
                  const v = e.target.value;
                  onGroup(v === "*" ? undefined : v === "-" ? "" : v.slice(2));
                }}
                aria-label={t.labels.group}
                className="w-auto max-w-40 shrink-0"
              >
                <option value="*">{t.labels.allGroups}</option>
                {groups.map((g) => (
                  <option key={g.name} value={`g:${g.name}`}>
                    {g.name}
                  </option>
                ))}
                <option value="-">{t.labels.ungrouped}</option>
              </Select>
            )}
            <Select
              value={order.sort}
              disabled={!order.loaded}
              onChange={(e) => {
                const v = e.target.value as ProjectSort;
                order.setSort(v);
                if (v !== "custom") setArranging(false);
              }}
              aria-label={t.nodes.sort.label}
              className="w-auto shrink-0"
            >
              <option value="created">{t.nodes.sort.byJoined}</option>
              <option value="name">{t.nodes.sort.byName}</option>
              <option value="custom">{t.nodes.sort.byCustom}</option>
            </Select>
            {list.length > 1 && (
              <Button
                variant={arranging ? "default" : "outline"}
                disabled={!order.loaded}
                onClick={() => {
                  if (!arranging) order.setSort("custom");
                  setArranging(!arranging);
                }}
              >
                {arranging ? t.projects.reorder.done : t.projects.reorder.start}
              </Button>
            )}
          </div>
        </div>
      {arranging && <p className="text-[13px] text-muted-foreground">{t.nodes.sort.reorderHint}</p>}
      {columns.query.isPending ? <RowsSkeleton /> : columns.query.error ? (
        <QueryError error={errorMessage(columns.query.error)} onRetry={() => columns.query.refetch()} />
      ) : shown.length === 0 ? (
        <EmptyRow
          action={
            <Button
              variant="outline"
              onClick={() => {
                onTags([]);
                onGroup(undefined);
              }}
            >
              {t.audit.clearFilters}
            </Button>
          }
        >
          {t.nodes.noMatch}
        </EmptyRow>
      ) : (
        <NodeList columns={columns.visible}>
          <ReorderBoard
            layout={layout}
            name={sectionName}
            enabled={arranging}
            strategy={verticalListSortingStrategy}
            moveGroupBlocked={can("node.manage") ? undefined : t.labels.moveNodeGroupDenied}
            onCommit={(next, moved) => order.commit(list.map((n) => n.id), groups.map((g) => g.name), next, moved)}
          >
            {(shownSections) =>
              sections ? (
                <div className="grid gap-4 pt-1">
                  {shownSections.map((s) => (
                    // 标题和表头对齐，行照常外扩 8。
                    <div key={s.key} className="mx-2 min-w-0">
                      <GroupSection id={s.key} name={sectionName(s.key)} open={!collapsed.includes(s.key)} onToggle={() => toggle(s.key)}>
                        <div className="-mx-2 grid grid-cols-[minmax(0,1fr)]">{rows(s)}</div>
                      </GroupSection>
                    </div>
                  ))}
                </div>
              ) : (
                rows(shownSections[0])
              )
            }
          </ReorderBoard>
        </NodeList>
      )}
    </div>
  );

  return (
    <>
      <PageHeader
        title={t.nodes.title}
        description={t.nodes.description}
        actions={
          <>
            {list.length > 0 && (
              // 窄屏上拓扑图太小，只用卡片。
              <div className="hidden sm:block">
                <Segmented
                  label={t.nodes.views.label}
                  value={view}
                  onChange={onView}
                  items={[
                    { value: "cards", label: t.nodes.views.cards },
                    { value: "network", label: t.nodes.views.network },
                    ...(canHA ? [{ value: "ha" as const, label: t.nodes.views.ha }] : []),
                  ]}
                />
              </div>
            )}
            {/* 有预发布渠道的节点时可以只升级某个渠道的节点。 */}
            {isAdmin && hasPreNodes && running === 0 && behindAll.length > 0 && (
              <Select aria-label={t.nodes.upgrade.channelFilter} value={upgradeChannel} onChange={(e) => setUpgradeChannel(e.target.value)} className="w-36">
                <option value="">{t.nodes.upgrade.allChannels}</option>
                <option value="stable">{t.update.channels.stable}</option>
                <option value="pre">{t.update.channels.pre}</option>
              </Select>
            )}
            {/* 升级进行中、可以取消时只留「取消升级」，进度写在节点列表里。 */}
            {isAdmin && (running > 0 || behind > 0) && !(running > 0 && canCancel) && (
              <Button variant="outline" onClick={upgradeAll} disabled={starting || running > 0}>
                {(starting || running > 0) && <Spinner />}
                {running > 0 ? t.nodes.upgrade.allRunning(running) : t.nodes.upgrade.allCount(behind)}
              </Button>
            )}
            {isAdmin && canCancel && (
              <Button variant="outline" onClick={cancelAll} disabled={canceling}>
                {canceling ? t.nodes.upgrade.canceling : t.nodes.upgrade.cancel}
              </Button>
            )}
            {isAdmin && (
              <Button onClick={() => setDialog("add")}>
                <Plus />
                {t.nodes.addNode}
              </Button>
            )}
            {isAdmin && (
              <Menu
                items={[
                  ...(groups.length > 0 ? [{ label: t.labels.manageGroups, onSelect: () => setDialog("groups") }] : []),
                  ...(tags.length > 0 ? [{ label: t.labels.manageTags, onSelect: () => setDialog("tags") }] : []),
                  ...(list.length > 0 ? [{ label: t.nodes.handover, onSelect: () => setDialog("handover") }] : []),
                  { label: t.handover.title, readOnlyOk: true, onSelect: () => void navigate({ to: "/nodes/handover", search: { batch: undefined } }) },
                ]}
              />
            )}
          </>
        }
      />
      <AutoHeight>
      {nodes.isPending ? (
        <RowsSkeleton count={3} />
      ) : nodes.error ? (
        <QueryError error={errorMessage(nodes.error)} onRetry={() => nodes.refetch()} />
      ) : list.length === 0 ? (
        <Empty
          title={t.nodes.empty}
          action={
            isAdmin && (
              <Button onClick={() => setDialog("add")}>
                <Plus />
                {t.nodes.addNode}
              </Button>
            )
          }
        >
          {isAdmin && t.nodes.addNodeDescription}
        </Empty>
      ) : (
        <Slide id={view} index={["cards", "network", "ha"].indexOf(view)}>
          {view !== "cards" ? (
            <>
              <div className="hidden sm:block">
                <NodeMap nodes={list} layer={view} />
              </div>
              <div className="sm:hidden">{cards}</div>
            </>
          ) : (
            cards
          )}
        </Slide>
      )}
      </AutoHeight>
      <Dialog open={dialog === "add"} onClose={() => setDialog(null)} title={t.nodes.addNode} className="max-w-[520px]">
        <AddNode onClose={() => setDialog(null)} />
      </Dialog>
      <Dialog open={dialog === "tags"} onClose={() => setDialog(null)} title={t.labels.manageTags}>
        <ManageLabels kind="tag" labels={tags} />
      </Dialog>
      <Dialog open={dialog === "groups"} onClose={() => setDialog(null)} title={t.labels.manageGroups} description={t.labels.nodeGroupHint}>
        <ManageLabels kind="nodeGroup" labels={groups} />
      </Dialog>
      <Dialog open={dialog === "handover"} onClose={() => setDialog(null)} title={t.nodes.handover} description={t.nodes.handoverDescription} className="max-w-[520px]">
        <HandOver nodes={list} onClose={() => setDialog(null)} />
      </Dialog>
    </>
  );
}

// 表头和行共用所选列的网格。窄屏不隐藏数据，改成名称下的带标签摘要。
// 内存、磁盘要放下「99.9 GB / 99.9 GB」（14 号字、逐位滚动的数字约 117），所以是 7.5rem。
const nodeCols = "grid grid-cols-[minmax(0,1fr)] items-center gap-x-4 xl:grid-cols-[var(--node-columns)]";
const nodeGrid = (columns: readonly NodeColumn[]) => ({ "--node-columns": ["minmax(10rem,1fr)", ...columns.map(c => c === "containers" ? "4rem" : c === "diskIO" ? "8rem" : c === "memory" || c === "disk" ? "7.5rem" : "7rem")].join(" ") }) as React.CSSProperties;

// NodeList：节点页的列表。字段多、要横向比较，所以有表头；表头线不超出内容区，行左右外扩 8 只为悬停底色。
function NodeList({ children, columns }: { children: React.ReactNode; columns: readonly NodeColumn[] }) {
  return (
    <div className="-mx-2 grid grid-cols-[minmax(0,1fr)] animate-fade-in" style={nodeGrid(columns)}>
      <div className={cn(nodeCols, "mx-2 h-9 content-center border-b text-[13px] text-muted-foreground max-xl:hidden")}>
        <span>{t.nodes.columns.node}</span>
        {columns.map(c => <span key={c} className={c === "containers" ? "text-right" : undefined}>{nodeColumnLabel(c)}</span>)}
      </div>
      <div className="grid grid-cols-[minmax(0,1fr)] pt-1">{children}</div>
    </div>
  );
}

// SortableNodeRow：调整顺序时可以拖动的节点行，整行都能按住拖，加虚线框，点击不打开节点。拖动中的行浮在上面、带阴影。
function SortableNodeRow(props: React.ComponentProps<typeof NodeRow>) {
  const r = useReorderItem(props.n.id);
  return (
    <div
      ref={r.ref}
      style={r.style}
      {...r.handle}
      onClickCapture={r.enabled ? (e) => e.preventDefault() : undefined}
      className={cn(
        "grid min-w-0 rounded-md",
        r.enabled && "cursor-grab touch-manipulation outline-1 -outline-offset-1 outline-border outline-dashed",
        r.dragging && "relative z-10 cursor-grabbing bg-background shadow-lg",
      )}
    >
      <NodeRow {...props} />
    </div>
  );
}

// NodeRow：一个节点一行，整行可点。链接铺满整行，「批准」按钮叠在链接上面，不放进链接里（链接里不能嵌按钮）。
// 状态只用名称前的圆点，在线时不写字；离线和待批准时在名称后面写灰字。
function NodeRow({ n, columns, net, canUpgrade, upgrade, onApproved }: { n: Node; columns: readonly NodeColumn[]; net?: NodeNetwork; canUpgrade: boolean; upgrade?: UpdateState; onApproved: () => void }) {
  const usage = n.online && !n.pending ? nodeUsage(n.usage, n.info) : undefined;
  const io = diskIOCell({ online: n.online, pending: n.pending, version: n.info?.version, read: n.usage?.diskRead, write: n.usage?.diskWrite });
  const tone = n.pending ? "warning" : n.online ? "success" : "neutral";
  const progress = progressText(upgrade, false);
  const publicIPs = n.info?.publicEgressIps ?? [];
  const value = (column: NodeColumn, compact = false) => {
    if (column === "containers") return <Roll value={String(n.containers)} n={n.containers} />;
    if (column === "network") return <NetworkValue net={net} stacked={!compact} />;
    if (column === "diskIO") return <DiskIOValue io={io} stacked={!compact} />;
    const u = usage?.[column === "cpu" ? 0 : column === "memory" ? 1 : 2];
    return u ? compact ? u.value : <UsageCell {...u} /> : "—";
  };
  return (
    <div className={cn(nodeCols, "relative min-h-13 rounded-md px-2 py-1.5 transition-colors hover:bg-accent has-[>a:focus-visible]:ring-2 has-[>a:focus-visible]:ring-ring/40")}>
      <Link to="/nodes/$nodeId" params={{ nodeId: n.id }} aria-label={n.name} className="absolute inset-0 rounded-md outline-none" />
      <div className="min-w-0">
        <div className="flex min-w-0 items-center gap-2 leading-5">
          <span aria-hidden className={cn("size-1.5 shrink-0 rounded-full", dotColor[tone])} />
          <span className="truncate">{n.name}</span>
          {n.info?.embedded && <Badge>{t.nodes.embedded}</Badge>}
          {n.updateChannel === "pre" && <Badge>{t.update.channels.pre}</Badge>}
          {upgrade ? (
            <Badge tone={upgrade.phase === "failed" ? "warning" : "neutral"} title={upgrade.error || undefined}>
              {t.nodes.upgrade.phases[upgrade.phase as keyof typeof t.nodes.upgrade.phases]}
            </Badge>
          ) : (
            canUpgrade && <Badge tone="info">{t.nodes.upgrade.badge}</Badge>
          )}
          {(n.pending || !n.online) && (
            <span className="shrink-0 text-[13px] text-muted-foreground">
              {n.pending ? t.common.status.pendingApproval : <Roll value={`${t.common.status.offline} · ${lastSeenText(n)}`} />}
            </span>
          )}
          {/* 放不下的标签整枚折到下一行藏起来，不挤掉名称和状态。 */}
          {n.tags.length > 0 && (
            <span className="flex h-5 min-w-0 flex-1 flex-wrap gap-1 overflow-hidden" title={n.tags.join(", ")} aria-label={`${t.labels.tags}: ${n.tags.join(", ")}`}>
              {n.tags.map((x) => (
                <TagChip key={x} name={x} />
              ))}
            </span>
          )}
        </div>
        {publicIPs.length > 0 && (
          <div className="flex min-w-0 flex-wrap items-baseline gap-x-2 text-[13px] leading-5 text-muted-foreground">
            {publicIPs.map(ip => <span key={ip} className="min-w-0 max-w-full font-mono wrap-anywhere">{ip}</span>)}
          </div>
        )}
        {progress ? (
          <div className="truncate text-[13px] leading-5 text-muted-foreground tabular-nums">{progress}</div>
        ) : publicIPs.length === 0 && (
          <div className="truncate font-mono text-[13px] leading-5 text-muted-foreground">{n.address || n.id}</div>
        )}
        <div className="flex flex-wrap gap-x-3 text-[13px] leading-5 text-muted-foreground tabular-nums xl:hidden">
          {columns.map(c => <span key={c} className="inline-flex min-w-0 items-baseline gap-1 whitespace-nowrap">{nodeColumnLabel(c)} {value(c, true)}</span>)}
        </div>
      {n.pending && (
        <div className="mt-2">
          <Button
            variant="outline"
            className="relative"
            onClick={async () => {
              if (await approve(n)) onApproved();
            }}
          >
            {t.nodes.approve}
          </Button>
        </div>
      )}
      </div>
      {columns.map(c => <span key={c} className={cn("min-w-0 max-xl:hidden", c === "containers" && "text-right text-muted-foreground tabular-nums")}>{value(c)}</span>)}
    </div>
  );
}

// 宽屏中栏和窄屏全屏导航共用入口。跨节点只保留标签，不带目录、监控范围或筛选。
export function NodeNav({ nodes, nodeId, tab, narrow = false }: { nodes: ReturnType<typeof useNodeList>; nodeId: string; tab?: NodeTab; narrow?: boolean }) {
  const { ref, box } = useActiveBox();
  const item = cn("relative flex items-center gap-2 rounded-md px-2 text-sm transition-colors focus-ring", narrow ? "min-h-11" : "h-8");
  return (
    <nav ref={narrow ? undefined : ref} className="relative grid gap-1" aria-label={t.nodes.title}>
      {!narrow && <ActiveBox box={box} />}
      <Link to="/nodes" className={cn(item, "hover:bg-accent/50")}>
        <ChevronLeft className="size-4 shrink-0" />
        {t.nodes.viewAll}
      </Link>
      {nodes.isPending ? <RowsSkeleton count={3} /> : nodes.error ? (
        <QueryError error={errorMessage(nodes.error)} onRetry={() => nodes.refetch()} />
      ) : nodes.data.nodes.map((n) => {
        const active = n.id === nodeId;
        const tone = n.pending ? "warning" : n.online ? "success" : "neutral";
        const status = n.pending ? t.common.status.pendingApproval : n.online ? t.common.status.online : t.common.status.offline;
        return (
          <Link
            key={n.id}
            to="/nodes/$nodeId"
            params={{ nodeId: n.id }}
            search={active ? true : { tab: tab === "metrics" ? undefined : tab }}
            data-active={active || undefined}
            className={cn(
              narrow ? item : "relative grid gap-1 rounded-md p-2 text-sm transition-colors focus-ring",
              active ? narrow && "bg-accent" : "hover:bg-accent/50",
            )}
            title={n.name}
          >
            <span className="flex min-w-0 items-center gap-2 leading-5">
              <span aria-hidden className={cn("size-1.5 shrink-0 rounded-full", dotColor[tone])} />
              <span className="truncate">{n.name}</span>
              <span className={cn(narrow || (n.online && !n.pending) ? "sr-only" : "shrink-0 text-[13px] text-muted-foreground")}>{status}</span>
            </span>
            {!narrow && n.online && !n.pending && <NodeUsageRings usage={n.usage} info={n.info} className="pl-3.5" />}
          </Link>
        );
      })}
    </nav>
  );
}

type NodePageProps = { nodeId: string; tab: NodeTab; path?: string; onTab: (t: NodeTab) => void; onFilePath: (p: string) => void; onOpenTerminal: (p: string) => void };

export function NodePage(props: NodePageProps) {
  const nodes = useNodeList();
  const { nodeId, tab } = props;
  return (
    <DetailSplit
      column={<NodeNav nodes={nodes} nodeId={nodeId} tab={tab} />}
      id={nodeId}
      index={nodes.data?.nodes.findIndex((n) => n.id === nodeId) ?? -1}
    >
      {/* 换节点时销毁旧详情，终端和操作表单不能跟到新节点。 */}
      <NodeBody key={nodeId} {...props} nodes={nodes} />
    </DetailSplit>
  );
}

function NodeBody({ nodeId, tab, path, onTab, onFilePath, onOpenTerminal, nodes }: NodePageProps & { nodes: ReturnType<typeof useNodeList> }) {
  const readOnlyPanel = useContext(ReadOnlyContext);
  // 终端打开过以后留在页面上，切到别的标签再回来，shell 还在。
  const [shellOpened, setShellOpened] = useState(false);
  useEffect(() => {
    if (tab === "terminal") setShellOpened(true);
  }, [tab]);
  const { isAdmin: canSeeUpgrades, can } = useRole();
  const status = useUpdateStatus(canSeeUpgrades);
  const panelVersion = usePanelVersion();
  const router = useRouter();
  const [renaming, setRenaming] = useState(false);
  const [editingTags, setEditingTags] = useState(false);
  const [editingGroup, setEditingGroup] = useState(false);
  if (nodes.isPending) return <RowsSkeleton />;
  if (nodes.error) return <QueryError error={errorMessage(nodes.error)} onRetry={() => nodes.refetch()} />;
  const n = nodes.data.nodes.find((x) => x.id === nodeId);
  if (!n) {
    return (
      <>
        <Breadcrumb className="md:hidden" items={[{ label: t.nodes.title, to: "/nodes" }]} />
        <Notice
          tone="danger"
          title={t.nodes.notFound}
          actions={
            <ButtonLink to="/nodes" variant="outline" readOnlyOk>
              {t.nodes.viewAll}
            </ButtonLink>
          }
        />
      </>
    );
  }
  // 节点访问要「节点终端和文件」，备用面板上也不能用（见 docs/node-access.md）。
  const showAccess = can("node.root") && !readOnlyPanel;
  // 镜像要「节点镜像」（备用面板上只能查看），旧版本的节点没有这个功能，不显示标签（见 docs/agent.md#节点镜像）。
  const showImages = can("node.images") && !!n.info?.imageOps;
  // 其余标签：副本归「备份」，信任的面板只给管理员，设置要「节点管理」或「查看节点详情」。
  const tabAllowed: Record<NodeTab, boolean> = {
    metrics: true,
    // 网络连接要「查看节点详情」（见 docs/agent.md#网络连接）。旧节点也显示，里面提示升级。
    connections: can("node.details"),
    containers: true,
    mesh: true,
    terminal: showAccess,
    files: showAccess,
    images: showImages,
    storage: can("node.manage"),
    replicas: can("project.backup"),
    panels: canSeeUpgrades,
    settings: can("node.manage") || can("node.details"),
  };
  const tabs = nodeTabs.filter((x) => tabAllowed[x.value]);
  const canManage = can("node.manage");
  const details = can("node.details");
  const accessBlock = nodeAccessBlock(n);
  // 手机上进入文件页后，标题栏换成返回、目录名、更多（docs/ui.md）。
  const browsing = tab === "files" && showAccess && n.online && !accessBlock;
  const target = upgradeTarget(n, panelVersion);
  const upgradeState = status.data?.nodes[n.id];
  const remove = async () => {
    if (!(await confirmAction(t.nodes.removeConfirm(n.name), { action: t.nodes.removeNode, danger: true }))) return;
    try {
      await nodeClient.removeNode({ nodeId: n.id });
      void nodes.refetch();
      const current = router.matchRoute({ to: "/nodes/$nodeId", params: { nodeId: n.id } });
      if (current) void router.navigate({ to: "/nodes" });
    } catch (err) {
      await notify(errorMessage(err));
    }
  };
  return (
    <>
      <Breadcrumb className={cn("md:hidden", browsing && "max-md:hidden")} items={[{ label: t.nodes.title, to: "/nodes" }, { label: n.name }]} />
      <PageHeader
        className={cn(browsing && "max-md:hidden")}
        title={
          <>
            {n.name}
            <NodeStatus n={n} />
            {n.info?.embedded && <Badge>{t.nodes.embedded}</Badge>}
            {n.isolated && <Badge tone="danger">{t.nodes.isolation.badge}</Badge>}
          </>
        }
        meta={
          <>
            {/* 地址只给管理员；系统和版本要「查看节点详情」。 */}
            {n.address && <span>{n.address}</span>}
            {n.info && details && (
              <>
                <span>{`${n.info.os}/${n.info.arch}`}</span>
                {nodeSpec(n.info) && <span title={nodeSpecTitle(n.info, n.usage)}>{nodeSpec(n.info)}</span>}
                {n.info.dockerVersion && <span title={n.info.composeVersion ? `Compose ${n.info.composeVersion}` : undefined}>{`Docker ${n.info.dockerVersion}`}</span>}
                {n.info.version && <span>{`Nagi ${n.info.version}`}</span>}
              </>
            )}
            <button type="button" className="cursor-pointer rounded-sm underline-offset-4 outline-none hover:text-foreground hover:underline focus-ring" onClick={() => onTab("containers")}>
              <Roll value={t.nodes.containers(n.containers)} n={n.containers} />
            </button>
            {!n.online && !n.pending && <Roll value={lastSeenText(n)} />}
            {n.group && <span title={t.labels.group}>{n.group}</span>}
            {n.tags.length > 0 && (
              <span className="flex flex-wrap gap-1" aria-label={`${t.labels.tags}: ${n.tags.join(", ")}`}>
                {n.tags.map((x) => (
                  <TagChip key={x} name={x} />
                ))}
              </span>
            )}
          </>
        }
        actions={
          (canManage || can("panel.members")) && (
            <Menu
              items={[
                ...(canManage ? [{ label: t.nodes.rename.action, onSelect: () => setRenaming(true) }] : []),
                ...(canManage ? [{ label: t.labels.editGroup, onSelect: () => setEditingGroup(true) }] : []),
                ...(can("panel.members") ? [{ label: t.labels.editTags, onSelect: () => setEditingTags(true) }] : []),
                ...(canManage ? [{ label: n.isolated ? t.nodes.isolation.unisolate : t.nodes.isolation.isolate, onSelect: () => toggleIsolation(n, () => nodes.refetch()), danger: !n.isolated }] : []),
                ...(canManage ? [{ label: t.nodes.removeNode, onSelect: remove, danger: true }] : []),
              ]}
            />
          )
        }
      />
      <Dialog open={renaming} onClose={() => setRenaming(false)} title={t.nodes.rename.title} description={t.nodes.rename.description}>
        <RenameNode n={n} onDone={() => setRenaming(false)} />
      </Dialog>
      <Dialog open={editingTags} onClose={() => setEditingTags(false)} title={t.labels.editTags} description={t.labels.editTagsDescription}>
        <EditNodeTags node={n} allTags={tagsOf(nodes.data.nodes).map((x) => x.name)} onDone={() => setEditingTags(false)} />
      </Dialog>
      <Dialog open={editingGroup} onClose={() => setEditingGroup(false)} title={t.labels.editGroup} description={t.labels.nodeGroupHint}>
        <EditNodeGroup node={n} groups={nodeGroupsOf(nodes.data.nodes).map((x) => x.name)} onDone={() => setEditingGroup(false)} />
      </Dialog>
      {/* 同一处只放一条提示：多于一条时合并成「需要处理 N 项」，点开看（ui.md 提示）。 */}
      <NodeNotices open={!!upgradeState}>

          {(target || upgradeState) && <NodeUpgrade key={target} n={n} target={target} state={upgradeState} onDone={() => status.refetch()} />}
          {n.staleProjects.length > 0 && <StaleProjects nodeId={n.id} list={n.staleProjects} onDone={() => nodes.refetch()} />}
          {n.unknownContainers.length > 0 && <UnknownContainers nodeId={n.id} list={n.unknownContainers} onDone={() => nodes.refetch()} />}
          {n.isolated && (
            <Notice tone="danger" title={t.nodes.isolation.notice}>
              {t.nodes.isolation.noticeHint}
            </Notice>
          )}
          {/* 不能限制容器出站时（例如没有 nftables），这台节点上的项目按「关闭」处理（见 docs/agent.md#出站限制）。 */}
          {n.online && lacksLogService(n.info?.version) && (
            <Notice tone="warning" title={t.nodes.tooOld}>
              {t.nodes.tooOldHint(n.info!.version)}
            </Notice>
          )}
          {n.info?.egressError && (
            <Notice tone="warning" title={t.nodes.egressUnavailable}>
              {n.info.egressError}
            </Notice>
          )}
          {n.pending && (
            <Notice
              tone="warning"
              title={t.common.status.pendingApproval}
              actions={
                canManage && <Button
                  onClick={async () => {
                    if (await approve(n)) nodes.refetch();
                  }}
                >
                  {t.nodes.approve}
                </Button>
              }
            >
              {t.nodes.pendingNotice}
              {/* 节点 ID 和来源地址：同名的待批准节点靠它们分清哪台是自己的机器。 */}
              <dl className="mt-2 grid grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-0.5">
                <dt>{t.nodes.pendingId}</dt>
                <dd className="break-all font-mono text-[13px]">{n.id}</dd>
                {n.address && (
                  <>
                    <dt>{t.nodes.pendingAddress}</dt>
                    <dd className="break-all font-mono text-[13px]">{n.address}</dd>
                  </>
                )}
              </dl>
            </Notice>
          )}
              </NodeNotices>
      {!n.pending && (
        <>
          <Tabs value={tab} onChange={onTab} items={tabs} className={cn("mb-6", browsing && "max-md:hidden")} />
          {/* 终端和标签内容叠在同一格：切到终端时标签内容的高度从旧值过渡到 0，终端放在下面会被它从下往上推。 */}
          <div className="grid grid-cols-[minmax(0,1fr)] *:col-start-1 *:row-start-1">
            {/* 这一层不能省：区块靠 first: 去掉第一个的分隔线。 */}
            <Slide id={tab} index={tabs.findIndex((x) => x.value === tab)}>
              {tab === "containers" ? (
                <NodeContainers nodeId={n.id} online={n.online} />
              ) : !tabAllowed[tab] ? (
                <Notice title={t.nodeAccess.gate.adminOnly} />
              ) : !n.online && tab === "metrics" ? (
                <NodeResources n={n} />
              ) : !n.online ? (
                <Notice title={t.nodes.offlineTitle}>{t.nodes.offlineNotice}</Notice>
              ) : tab === "terminal" || tab === "files" ? (
                accessBlock ?? (tab === "files" ? <NodeFiles node={n} path={path || "/"} onPath={onFilePath} onTerminal={onOpenTerminal} onExit={() => onTab("metrics")} /> : null)
              ) : tab === "metrics" ? (
                <NodeResources n={n} />
              ) : tab === "connections" ? (
                <NodeConnections node={n} />
              ) : tab === "mesh" ? (
                <NodeMesh nodeId={n.id} />
              ) : tab === "images" ? (
                <NodeImages node={n} />
              ) : tab === "storage" ? (
                <NodeStorage nodeId={n.id} openDir={showAccess && !accessBlock ? onFilePath : undefined} />
              ) : tab === "replicas" ? (
                <NodeReplicas nodeId={n.id} nodes={nodes.data.nodes} />
              ) : tab === "settings" ? (
                <NodeSettings n={n} />
              ) : (
                <NodePanels nodeId={n.id} />
              )}
            </Slide>
            {/* 终端不卸载：卸载就断开了。所以放在带 key 的那层外面，进出时和其他标签一样横移。 */}
            {showAccess && n.online && !accessBlock && shellOpened && (
              <SlideKeep active={tab === "terminal"} index={tabs.findIndex((x) => x.value === "terminal")} current={tabs.findIndex((x) => x.value === tab)}>
                <NodeTerminal node={n} cwd={path} />
              </SlideKeep>
            )}
          </div>
        </>
      )}
    </>
  );
}

// RenameNode：修改节点在面板上显示的名称（放在对话框里）。
function RenameNode({ n, onDone }: { n: Node; onDone: () => void }) {
  const queryClient = useQueryClient();
  const [name, setName] = useState(n.name);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const trimmed = name.trim();
  const save = async () => {
    if (trimmed === n.name) return onDone();
    setBusy(true);
    setError("");
    try {
      await nodeClient.renameNode({ nodeId: n.id, name: trimmed });
      await queryClient.invalidateQueries({ queryKey: ["nodes"] });
      onDone();
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <form
      className="grid gap-4"
      onSubmit={(e) => {
        e.preventDefault();
        save();
      }}
    >
      <Field label={t.nodes.rename.label} htmlFor="node-name" hint={t.nodes.rename.hint(n.info?.hostname || "—")}>
        <Input id="node-name" value={name} onChange={(e) => setName(e.target.value)} maxLength={64} autoFocus required pattern=".*\S.*" />
      </Field>
      {error && <Alert>{error}</Alert>}
      <DialogActions>
        <Button variant="outline" readOnlyOk onClick={onDone}>
          {t.common.actions.cancel}
        </Button>
        <Button type="submit" disabled={busy}>
          {busy && <Spinner />}
          {t.common.actions.save}
        </Button>
      </DialogActions>
    </form>
  );
}

// NodeUpgrade：节点版本早于面板时的升级提示和进度。进度记在面板上，刷新页面后还在；节点用新版本回来后记录消失，提示随之消失。
function NodeUpgrade({ n, target, state, onDone }: { n: Node; target: string; state?: UpdateState; onDone: () => void }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const upgrade = async () => {
    if (!(await confirmAction(t.nodes.upgrade.confirm(n.name, target), { action: t.nodes.upgrade.action }))) return;
    setError("");
    setBusy(true);
    try {
      await nodeClient.upgradeNode({ nodeId: n.id });
      onDone();
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  const cancel = async () => {
    setError("");
    setBusy(true);
    try {
      await nodeClient.cancelNodeUpgrade({ nodeId: n.id });
      onDone();
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  if (state?.phase === "restarting") {
    return (
      <Notice tone="success" title={t.nodes.upgrade.restartingTitle(state.target)}>
        {t.nodes.upgrade.restartingText(state.source)}
      </Notice>
    );
  }
  if (state?.phase === "installing" || state?.phase === "queued") {
    const queued = state.phase === "queued";
    return (
      <>
        <Notice
          tone={queued ? "neutral" : "info"}
          title={queued ? t.nodes.upgrade.queuedTitle(state.target) : t.nodes.upgrade.installingTitle(state.target)}
          actions={
            cancelable(state, n) && (
              <Button variant="outline" onClick={cancel} disabled={busy}>
                {busy ? t.nodes.upgrade.canceling : t.nodes.upgrade.cancel}
              </Button>
            )
          }
        >
          {queued ? t.nodes.upgrade.queuedText : progressText(state) || t.nodes.upgrade.installingText}
          {!cancelable(state, n) && t.nodes.upgrade.noCancel}
          {/* 进度条放在文字下面，和文字一样宽，不伸到按钮下面。 */}
          <UpdateProgressBar state={state} className="mt-2" />
        </Notice>
        {error && <Alert>{error}</Alert>}
      </>
    );
  }
  const failed = state?.phase === "failed";
  return (
    <>
      <Notice
        tone={failed ? "danger" : "info"}
        title={failed ? t.nodes.upgrade.failedTitle(state.target) : t.nodes.upgrade.title(target)}
        actions={
          target && (
            <Button variant="outline" onClick={upgrade} disabled={busy}>
              {busy ? t.nodes.upgrade.running : failed ? t.nodes.upgrade.retry : t.nodes.upgrade.action}
            </Button>
          )
        }
      >
        {failed && state.error ? (
          state.error
        ) : (
          <>
            {t.nodes.upgrade.text(n.info?.version || "—")} <HelpTip>{t.nodes.upgrade.help}</HelpTip>
          </>
        )}
      </Notice>
      {error && <Alert>{error}</Alert>}
    </>
  );
}

function AddNode({ onClose }: { onClose: () => void }) {
  const queryClient = useQueryClient();
  const settings = useQuery({
    queryKey: ["settings"],
    queryFn: () => settingsClient.getSettings({}),
  });
  const [address, setAddress] = useState<string | null>(null);
  const [command, setCommand] = useState("");
  const [addressError, setAddressError] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  // saveAddress 保存修改过的对外地址。安装命令用的是已保存的地址，所以生成前先保存。
  const saveAddress = async () => {
    if (address === null) return true;
    setAddressError("");
    try {
      await settingsClient.updateSettings({ publicAddress: address });
      setAddress(null);
      await queryClient.invalidateQueries({ queryKey: ["settings"] });
      return true;
    } catch (err) {
      setAddressError(errorMessage(err));
      return false;
    }
  };

  const create = async () => {
    setError("");
    setBusy(true);
    try {
      if (!(await saveAddress())) return;
      const res = await nodeClient.createEnrollCommand({});
      setCommand(res.command);
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  const s = settings.data?.settings;
  if (settings.isPending) return <RowsSkeleton count={1} />;
  if (settings.error) return <QueryError error={errorMessage(settings.error)} onRetry={() => settings.refetch()} />;
  return (
    // 在地址框里按 Enter：还没生成或改了地址时生成，否则等于「完成」。
    <form
      className="grid grid-cols-[minmax(0,1fr)] gap-4"
      onSubmit={(e) => {
        e.preventDefault();
        if (command && address === null) onClose();
        else create();
      }}
    >
      <Field label={t.nodes.add.publicAddress} help={t.nodes.add.publicAddressHelp} htmlFor="public-address" hint={s?.port ? t.nodes.add.portHint(String(s.port)) : undefined} error={addressError}>
        <Input id="public-address" value={address ?? s?.publicAddress ?? ""} onChange={(e) => setAddress(e.target.value)} autoComplete="off" autoCapitalize="none" spellCheck={false} />
      </Field>
      {command && (
        <>
          <CodeBlock copy nowrap>{command}</CodeBlock>
          <p className="flex items-center gap-1 leading-5 text-muted-foreground">
            {t.nodes.add.commandHint}
            <HelpTip>{t.nodes.add.commandHelp}</HelpTip>
          </p>
        </>
      )}
      {error && <Alert>{error}</Alert>}
      <DialogActions>
        {command ? (
          <>
            <Button variant="outline" onClick={create} disabled={busy}>
              {busy && <Spinner />}
              {t.nodes.add.regenerate}
            </Button>
            <Button type="submit" readOnlyOk>
              {t.nodes.add.finish}
            </Button>
          </>
        ) : (
          <>
            <Button variant="outline" readOnlyOk onClick={onClose}>
              {t.common.actions.cancel}
            </Button>
            <Button type="submit" disabled={busy}>
              {busy && <Spinner />}
              {t.nodes.add.generate}
            </Button>
          </>
        )}
      </DialogActions>
    </form>
  );
}

// NodeSettings：节点「设置」标签。和设置页一样用设置行：一行状态加一个按钮，表单放进对话框（docs/ui.md「节点详情」）。
function NodeSettings({ n }: { n: Node }) {
  // 修改节点设置要「节点管理」，路径要「查看节点详情」，项目根目录和副本的存放位置要「节点终端和文件」。
  const { can } = useRole();
  const isAdmin = can("node.manage");
  const details = can("node.details");
  const canRoot = can("node.root");
  const panelVersion = usePanelVersion();
  const reclaim = useRun("");
  const moving = useRun("");
  const [editing, setEditing] = useState<"root" | "replicaDir" | "mirrors" | null>(null);
  const queryClient = useQueryClient();
  const root = n.info?.projectsRoot || "/srv/nagi";
  const mirrors = useQuery({ queryKey: ["node-mirrors", n.id], queryFn: () => nodeClient.getNodeMirrors({ nodeId: n.id }), enabled: isAdmin });
  const denied = !isAdmin || (mirrors.error instanceof ConnectError && mirrors.error.code === Code.PermissionDenied);
  const m = t.nodes.reclaim;
  const startReclaim = async () => {
    if (!(await confirmAction(m.confirm, { action: m.action }))) return;
    await reclaim.run(() => nodeClient.reclaimNodeSnapshots({ nodeId: n.id }));
  };
  return (
    <>
      <SettingRows>
        {/* 非管理员：有值的行只显示值、不放按钮；没有值可显示的行写原因（只有管理员能操作）。各行一致。 */}
        {details && (
        <SettingRow label={t.nodes.settings.root} help={t.nodes.settings.rootHelp} description={<span className="font-mono">{root}</span>}>
          {canRoot && (
            <Button variant="outline" onClick={() => setEditing("root")}>
              {t.common.actions.edit}
            </Button>
          )}
        </SettingRow>
        )}
        {details && (
        <SettingRow
          label={t.nodes.replicaDir.title}
          help={t.nodes.replicaDir.help}
          description={
            <span className="flex min-w-0 items-center gap-1">
              <span className={cn("truncate", n.info?.replicaDir && "font-mono")} title={n.info?.replicaDir || undefined}>
                {n.info?.replicaDir || t.nodes.replicaDir.default}
              </span>
              {isAdmin && n.info && !n.info.replicaDirs && (
                <>
                  <span className="shrink-0">·</span>
                  <span className="shrink-0">{t.nodes.replicaDir.outdated}</span>
                </>
              )}
            </span>
          }
        >
          {canRoot && n.info?.replicaDirs && (
            <Button variant="outline" disabled={moving.busy || !n.online} onClick={() => setEditing("replicaDir")}>
              {moving.busy && <Spinner />}
              {t.common.actions.edit}
            </Button>
          )}
        </SettingRow>
        )}
        <SettingRow
          label={t.nodes.mirrors.title}
          help={t.nodes.mirrors.description}
          description={denied ? t.nodes.mirrors.adminOnly : mirrors.isPending ? <LineSkeleton /> : mirrors.error ? <span className="text-destructive">{errorMessage(mirrors.error)}</span> : <MirrorsSummary mirrors={mirrors.data} />}
        >
          {denied || mirrors.isPending ? null : mirrors.error ? (
            <Button variant="outline" readOnlyOk onClick={() => mirrors.refetch()}>
              {t.common.actions.retry}
            </Button>
          ) : (
            <Button variant="outline" onClick={() => setEditing("mirrors")}>
              {t.common.actions.edit}
            </Button>
          )}
        </SettingRow>
        {/* 面板自带的节点随面板更新，没有自己的渠道；旧面板没有这一项。 */}
        {!n.info?.embedded && n.updateChannel && (
          <UpdateChannelRow
            value={n.updateChannel}
            help={isPrerelease(panelVersion) && n.updateChannel !== "pre" ? `${t.nodes.channelHelp} ${t.nodes.channelPanelPre}` : t.nodes.channelHelp}
            canEdit={isAdmin}
            onChange={async (channel) => {
              await nodeClient.setNodeUpdateChannel({ nodeId: n.id, channel });
              await queryClient.invalidateQueries({ queryKey: ["nodes"] });
            }}
          />
        )}
        <AlertRulesLink scope="node" nodeId={n.id} />
        <NodeQUIC nodeId={n.id} online={n.online} />
        <NodeRelay nodeId={n.id} online={n.online} />
        <NodeRelayPool node={n} />
        {/* 面板自带的节点和面板在同一台机器上，直连没有意义。 */}
        {!n.ownEmbedded && <NodeDirectDownload node={n} />}
        <SettingRow label={m.title} help={m.description} description={!isAdmin ? m.adminOnly : undefined}>
          {isAdmin && (
            <Button variant="outline" disabled={reclaim.busy || !n.online} onClick={startReclaim}>
              {reclaim.busy && <Spinner />}
              {m.action}
            </Button>
          )}
        </SettingRow>
      </SettingRows>
      {/* 移动副本、清理快照仓库的输出接在设置行下面。 */}
      {moving.hasOutput && <div className="mt-4">{moving.output}</div>}
      {reclaim.hasOutput && <div className="mt-4">{reclaim.output}</div>}
      <Dialog open={editing === "root"} onClose={() => setEditing(null)} title={t.nodes.settings.root}>
        <RootForm nodeId={n.id} root={root} onDone={() => setEditing(null)} />
      </Dialog>
      <Dialog open={editing === "replicaDir"} onClose={() => setEditing(null)} title={t.nodes.replicaDir.title} description={t.nodes.replicaDir.help}>
        <ReplicaDirForm
          nodeId={n.id}
          dir={n.info?.replicaDir ?? ""}
          onCancel={() => setEditing(null)}
          onSave={async (dir) => {
            if (!(await requireElevation(t.nodes.replicaDir.elevate))) return;
            setEditing(null);
            await moving.run(() => nodeClient.setNodeReplicaDir({ nodeId: n.id, dir }));
            // 新的目录随节点下一次上报到面板，过一会再取一次。
            const refresh = () => {
              queryClient.invalidateQueries({ queryKey: ["nodes"] });
              queryClient.invalidateQueries({ queryKey: ["node-replicas", n.id] });
            };
            refresh();
            setTimeout(refresh, 2000);
          }}
        />
      </Dialog>
      <Dialog open={editing === "mirrors" && !!mirrors.data} onClose={() => setEditing(null)} title={t.nodes.mirrors.title} description={t.nodes.mirrors.description} className="max-w-[520px]">
        {mirrors.data && <MirrorsForm nodeId={n.id} mirrors={mirrors.data} onDone={() => setEditing(null)} />}
      </Dialog>
    </>
  );
}

// LineSkeleton：设置行第二行的占位，和文字一样高。
function LineSkeleton() {
  return (
    <span className="flex h-5 items-center">
      <Skeleton className="h-3 w-24" />
    </span>
  );
}

// RootForm：编辑项目根目录（新放到这个节点的容器，目录默认是 <项目根目录>/<网络名>/<容器名>）。
function RootForm({ nodeId, root, onDone }: { nodeId: string; root: string; onDone: () => void }) {
  const queryClient = useQueryClient();
  const [value, setValue] = useState(root);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const save = async () => {
    if (value === root) return onDone();
    if (!(await requireElevation(t.nodes.settings.rootElevate))) return;
    setBusy(true);
    setError("");
    try {
      await nodeClient.setNodeProjectsRoot({ nodeId, root: value });
      await queryClient.invalidateQueries({ queryKey: ["nodes"] });
      onDone();
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <form
      className="grid gap-4"
      onSubmit={(e) => {
        e.preventDefault();
        save();
      }}
    >
      <Field label={t.nodes.settings.root} htmlFor={`root-${nodeId}`} help={t.nodes.settings.rootHelp}>
        <Input id={`root-${nodeId}`} value={value} onChange={(e) => setValue(e.target.value)} placeholder={t.nodes.settings.rootHint} className="font-mono" autoFocus autoComplete="off" autoCapitalize="none" spellCheck={false} required pattern=".*\S.*" />
      </Field>
      {error && <Alert keepFocus>{error}</Alert>}
      <DialogActions>
        <Button variant="outline" readOnlyOk onClick={onDone}>
          {t.common.actions.cancel}
        </Button>
        <Button type="submit" disabled={busy}>
          {busy && <Spinner />}
          {t.common.actions.save}
        </Button>
      </DialogActions>
    </form>
  );
}

// ReplicaDirForm：编辑节点保存副本的默认目录（见 docs/snapshot.md#副本的存放位置）。保存后由调用方确认身份、
// 关掉对话框，移动的输出显示在设置行下面。
function ReplicaDirForm({ nodeId, dir, onCancel, onSave }: { nodeId: string; dir: string; onCancel: () => void; onSave: (dir: string) => void }) {
  const [value, setValue] = useState(dir);
  const m = t.nodes.replicaDir;
  return (
    <form
      className="grid gap-4"
      onSubmit={(e) => {
        e.preventDefault();
        if (value.trim() === dir) return onCancel();
        onSave(value.trim());
      }}
    >
      <Field label={m.label} htmlFor={`replica-dir-${nodeId}`} hint={m.hint}>
        <Input id={`replica-dir-${nodeId}`} value={value} onChange={(e) => setValue(e.target.value)} placeholder={m.placeholder} className="font-mono" autoFocus autoComplete="off" autoCapitalize="none" spellCheck={false} />
      </Field>
      <DialogActions>
        <Button variant="outline" readOnlyOk onClick={onCancel}>
          {t.common.actions.cancel}
        </Button>
        <Button type="submit">{t.common.actions.save}</Button>
      </DialogActions>
    </form>
  );
}

// Docker 会给加速地址补上末尾的 /，比较时忽略。
const trimSlash = (s: string) => s.replace(/\/+$/, "");

function sameMirrors(a: string[], b: string[]) {
  return a.length === b.length && a.every((m, i) => trimSlash(m) === trimSlash(b[i]));
}

// MirrorsSummary：镜像加速那一行的状态：当前的加速地址；daemon.json 里的和 Docker 正在用的不一样时（Docker 没能重新加载配置，或者旧版本的节点），后面写「重启 Docker 后生效」。
function MirrorsSummary({ mirrors }: { mirrors: Mirrors }) {
  const pending = !sameMirrors(mirrors.mirrors, mirrors.active);
  const list = t.common.list(mirrors.mirrors) || t.nodes.mirrors.empty;
  return (
    <span className="flex min-w-0 items-center gap-1">
      <span className="truncate" title={list}>
        {list}
      </span>
      {pending && (
        <>
          <span className="shrink-0">·</span>
          <span className="shrink-0 text-warning-text">{t.nodes.mirrors.pendingTitle}</span>
          <HelpTip>
            <span className="break-all">{t.nodes.mirrors.pendingText(t.common.list(mirrors.active) || t.nodes.mirrors.none)}</span>
          </HelpTip>
        </>
      )}
    </span>
  );
}

// MirrorsForm：编辑节点的 Docker 镜像加速地址（见 docs/agent.md 的「镜像加速」），放在对话框里。保存后节点让 Docker 重新加载配置；
// 没能重新加载时留在对话框里说明原因，要重启 Docker 才生效。「使用默认加速」填入面板给的默认地址（和安装脚本的一样）。
function MirrorsForm({ nodeId, mirrors, onDone }: { nodeId: string; mirrors: Mirrors; onDone: () => void }) {
  const queryClient = useQueryClient();
  const m = t.nodes.mirrors;
  const [value, setValue] = useState(mirrors.mirrors.join("\n"));
  const [error, setError] = useState("");
  const [reloadError, setReloadError] = useState("");
  const [busy, setBusy] = useState(false);
  const id = `mirrors-${nodeId}`;
  const save = async () => {
    setBusy(true);
    setError("");
    try {
      const list = value
        .split("\n")
        .map((s) => s.trim())
        .filter(Boolean);
      const res = await nodeClient.setNodeMirrors({ nodeId, mirrors: list });
      queryClient.setQueryData(["node-mirrors", nodeId], res);
      if (res.reloadError) setReloadError(res.reloadError);
      else onDone();
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  if (reloadError) {
    return (
      <div className="grid gap-4">
        <Notice tone="warning" title={m.reloadFailedTitle}>
          {m.reloadFailedText(reloadError)}
        </Notice>
        <DialogActions>
          <Button readOnlyOk onClick={onDone} autoFocus>
            {t.common.actions.done}
          </Button>
        </DialogActions>
      </div>
    );
  }
  return (
    <form
      className="grid gap-4"
      onSubmit={(e) => {
        e.preventDefault();
        save();
      }}
    >
      <Field label={m.label} htmlFor={id} hint={m.hint} help={m.help}>
        <Textarea id={id} rows={4} value={value} onChange={(e) => setValue(e.target.value)} placeholder="https://mirror.example.com" autoFocus spellCheck={false} className="py-2" />
      </Field>
      {error && <Alert keepFocus>{error}</Alert>}
      <DialogActions>
        {mirrors.defaults.length > 0 && (
          <Button
            type="button"
            variant="ghost"
            className="mr-auto"
            title={mirrors.defaults.join("\n")}
            onClick={() => {
              setValue(mirrors.defaults.join("\n"));
              document.getElementById(id)?.focus();
            }}
          >
            {m.useDefaults}
          </Button>
        )}
        <Button variant="outline" readOnlyOk onClick={onDone}>
          {t.common.actions.cancel}
        </Button>
        <Button type="submit" disabled={busy}>
          {busy && <Spinner />}
          {t.common.actions.save}
        </Button>
      </DialogActions>
    </form>
  );
}

// NodeReplicas：节点作为备份节点或热备保存的副本。已经没有容器使用的副本可以删除。
function NodeReplicas({ nodeId, nodes }: { nodeId: string; nodes: Node[] }) {
  const queryClient = useQueryClient();
  const q = useQuery({ queryKey: ["node-replicas", nodeId], queryFn: () => nodeClient.listNodeReplicas({ nodeId }) });
  const [error, setError] = useState("");
  const remove = async (projectId: string, container: string, label: string) => {
    const m = t.nodes.replicas;
    const answer = await ask(m.deleteConfirm(label), { action: m.deleteAction, danger: true, checkDefault: true, typeToConfirm: { label: m.deleteType(container), value: container } });
    if (!answer) return;
    setError("");
    try {
      await nodeClient.deleteNodeReplica({ nodeId, projectId, container });
      queryClient.invalidateQueries({ queryKey: ["node-replicas", nodeId] });
    } catch (err) {
      setError(errorMessage(err));
    }
  };
  return (
    <Section title={t.nodes.replicas.title} help={t.nodes.replicas.intro}>
      {error && <Alert>{error}</Alert>}
      {q.isPending ? (
        <RowsSkeleton />
      ) : q.error ? (
        <QueryError error={errorMessage(q.error)} onRetry={() => q.refetch()} />
      ) : q.data.replicas.length === 0 ? (
        <EmptyRow>{t.nodes.replicas.empty}</EmptyRow>
      ) : (
        <List>
          {q.data.replicas.map(({ replica: r, inUse }) => {
            const label = `${r?.projectName || r?.projectId} / ${r?.container}`;
            const source = nodes.find((x) => x.id === r?.sourceNodeId)?.name || r?.sourceName;
            const detail = [source && t.nodes.replicas.source(source), r?.lastSync ? t.nodes.replicas.synced(timeAgo(toDate(r.lastSync))) : t.nodes.replicas.neverSynced].filter(Boolean).join(" · ");
            // 副本所在的目录（旧版本的节点不报），单独指定了位置的注明。
            const where = r?.dir ? r.dir + (r.customDir ? ` · ${t.nodes.replicas.customDir}` : "") : "";
            const tip = [detail, where].filter(Boolean).join("\n");
            return (
              <Row
                key={`${r?.projectId}-${r?.container}`}
                title={<span className="truncate">{label}</span>}
                sub={
                  !inUse ? (
                    <span className="text-warning-text" title={tip}>
                      {t.nodes.replicas.unused}
                    </span>
                  ) : (
                    <span className="wrap-anywhere" title={tip}>
                      {detail}
                      {r?.dir && <span className="font-mono"> · {r.dir}</span>}
                    </span>
                  )
                }
                cols={[{ content: <Roll value={fmtBytes(Number(r?.bytes ?? 0))} n={Number(r?.bytes ?? 0)} />, num: true }]}
                actions={
                  inUse ? null : (
                    <Button size="row" variant="ghost" onClick={() => remove(r!.projectId, r!.container, label)}>
                      {t.common.actions.delete}
                    </Button>
                  )
                }
              />
            );
          })}
        </List>
      )}
    </Section>
  );
}

// StaleProjects：节点报告配置由别的面板写过的项目。以节点为准要删掉面板上的记录，节点又可能被攻破，所以由管理员确认。
function StaleProjects({ nodeId, list, onDone }: { nodeId: string; list: StaleProject[]; onDone: () => void }) {
  const [error, setError] = useState("");
  // 以节点为准重建项目要「特权配置」权限，没有时只显示说明。
  const canAdopt = useRole().can("project.privileged");
  const adopt = async (p: StaleProject) => {
    if (!(await confirmAction(t.nodes.stale.adoptConfirm(p.projectName), { action: t.nodes.stale.adopt, danger: true }))) return;
    setError("");
    try {
      await withPrivilegedElevation(() => nodeClient.adoptStaleProject({ nodeId, projectId: p.projectId }));
      onDone();
    } catch (err) {
      setError(errorMessage(err));
    }
  };
  return (
    <div className="grid gap-4">
      <Notice tone="warning" title={t.nodes.stale.title}>
        {t.nodes.stale.text}
      </Notice>
      {error && <Alert>{error}</Alert>}
      <List>
        {list.map((p) => (
          <Row
            key={p.projectId}
            title={<span className="truncate">{p.projectName}</span>}
            actionsWidth="w-auto"
            actions={
              canAdopt && (
                <Button size="row" variant="ghost" onClick={() => adopt(p)}>
                  {t.nodes.stale.adopt}
                </Button>
              )
            }
          />
        ))}
      </List>
    </div>
  );
}

// UnknownContainers：节点上有、面板却不认识的容器（所属项目是在面板上建的，所以不自动加进去，防止节点冒充）。
function UnknownContainers({ nodeId, list, onDone }: { nodeId: string; list: UnknownContainer[]; onDone: () => void }) {
  const [error, setError] = useState("");
  const adopt = async (u: UnknownContainer) => {
    if (!(await confirmAction(t.nodes.unknown.adoptConfirm(u.container, u.projectName), { action: t.nodes.unknown.adopt }))) return;
    setError("");
    try {
      await withPrivilegedElevation(() => nodeClient.adoptNodeContainer({ nodeId, projectId: u.projectId, container: u.container }));
      onDone();
    } catch (err) {
      setError(errorMessage(err));
    }
  };
  return (
    <div className="grid gap-4">
      <Notice tone="warning" title={t.nodes.unknown.title}>
        {t.nodes.unknown.text}
      </Notice>
      {error && <Alert>{error}</Alert>}
      <List>
        {list.map((u) => (
          <Row
            key={u.projectId + "/" + u.container}
            title={<span className="truncate">{u.container}</span>}
            sub={u.projectName}
            actionsWidth="w-auto"
            actions={
              <Button size="row" variant="ghost" onClick={() => adopt(u)}>
                {t.nodes.unknown.adopt}
              </Button>
            }
          />
        ))}
      </List>
    </div>
  );
}

// toggleIsolation 隔离或解除隔离节点（见 docs/mesh.md#隔离）：先验证身份，再输入节点名确认。
async function toggleIsolation(n: Node, done: () => void) {
  const m = t.nodes.isolation;
  const on = !n.isolated;
  if (!(await requireElevation(on ? m.elevate : m.elevateUndo, { suggestTotp: false }))) return;
  const ok = await ask(on ? m.confirm(n.name) : m.confirmUndo(n.name), {
    action: on ? m.isolate : m.unisolate,
    danger: on,
    checkDefault: true,
    typeToConfirm: { label: m.typeName(n.name), value: n.name },
  });
  if (!ok) return;
  try {
    if (on) await nodeClient.isolateNode({ nodeId: n.id, confirmName: n.name });
    else await nodeClient.unisolateNode({ nodeId: n.id, confirmName: n.name });
    // 结果在页面上看得到（隔离的提示），不再弹成功提示；失败用确认框写清原因，不会一闪而过。
    done();
  } catch (err) {
    await notify(errorMessage(err));
  }
}
