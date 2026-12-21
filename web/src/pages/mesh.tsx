import { useEffect, useState } from "react";
import { useQuery, useQueryClient, type UseQueryResult } from "@tanstack/react-query";
import { confirmAction, notify } from "@/components/confirm";
import { Code, ConnectError } from "@connectrpc/connect";
import { errorMessage, nodeClient, settingsClient, toDate } from "@/lib/api";
import type { MeshPeerStatus, MeshStatus } from "@/gen/nagi/v1/common_pb";
import type { Node } from "@/gen/nagi/v1/api_pb";
import { fmtBytes, fmtMs, fmtRate } from "@/components/metrics";
import { Alert, Button, ButtonLink, Dialog, DialogActions, EmptyRow, Field, Input, List, Notice, QueryError, Roll, Row, RowMenu, RowsSkeleton, Section, SettingRow, SettingRows, Skeleton, Spinner, Table, Td, Th } from "@/components/ui";
import { useRole } from "@/components/role";
import { cn, timeAgo } from "@/lib/utils";
import { locale, t } from "@/i18n";

// ---- mesh 状态 ----

export const pathLabel: Record<string, string> = {
  direct: t.mesh.path.direct,
  link: t.mesh.path.link,
  "node-relay": t.mesh.path.nodeRelay,
  "udp-relay": t.mesh.path.udpRelay,
  "tls-relay": t.mesh.path.tlsRelay,
  none: t.mesh.path.none,
};

// pathShort：列表第二行的路径。完整的路径（UDP、TLS）在悬停提示里。
const pathShort: Record<string, string> = {
  direct: t.mesh.pathShort.direct,
  link: t.mesh.path.link,
  "node-relay": t.mesh.pathShort.nodeRelay,
  "udp-relay": t.mesh.pathShort.relay,
  "tls-relay": t.mesh.pathShort.relay,
  none: t.mesh.path.none,
};

// pathClass：路径文字的颜色，和组网图的连线一致：直连灰，中转黄，不可达红。
function pathClass(path: string) {
  if (path === "direct" || path === "link") return undefined;
  return path === "node-relay" || path === "udp-relay" || path === "tls-relay" ? "text-warning-text" : "text-destructive";
}

// meshSummary：本端在 mesh 中的地址、端口和直连地址，写在区块标题右边。标题旁只写第一个直连地址（面板不写），全部在悬停提示里。
function meshSummary(status: MeshStatus, endpoints: string[]) {
  return [status.address, status.port > 0 && `UDP ${status.port}`, endpoints.length > 0 && `${t.mesh.endpoints} ${t.common.list(endpoints)}`].filter(Boolean).join(" · ");
}

type Ping = { text: string; failed?: boolean; detail?: string };

function pingFailure(err: unknown): Ping {
  const detail = errorMessage(err);
  if (err instanceof ConnectError && err.code === Code.DeadlineExceeded) return { text: t.mesh.pingTimeout, failed: true };
  return { text: t.mesh.pingFailed, failed: true, detail };
}

// ---- 测速（见 docs/mesh.md#测速） ----

// SpeedStep：测速的一步。path 走平时的路；wireguard 经 WireGuard 隧道，平时走 QUIC 时用来对比。
type SpeedStep = { via: "path" | "wireguard"; state: "wait" | "run" | "done" | "fail"; quic?: boolean; up?: number; down?: number; error?: string; started?: number };
// SpeedRun：和一个成员的一次测速，关掉对话框也接着测，列表里留最近一次的结果。
type SpeedRun = { steps: SpeedStep[]; quicOffHere?: boolean; quicOffPeer?: boolean };

const speedRunning = (r?: SpeedRun) => !!r && r.steps.some((s) => s.state === "run" || s.state === "wait");

// speedTip：有更快的走法时提示怎么改：经面板中转、有一端关了 QUIC、WireGuard 隧道比 QUIC 快 20% 以上。
// settings：要改的是本节点的 QUIC 设置，提示旁给出到节点设置的链接。
function speedTip(p: MeshPeerStatus, r: SpeedRun, port: number): { text: string; settings?: boolean } | undefined {
  if (p.path === "udp-relay" || p.path === "tls-relay") return { text: t.mesh.tipRelay(port) };
  if (r.quicOffHere) return { text: t.mesh.tipQuicOffHere, settings: true };
  if (r.quicOffPeer) return { text: t.mesh.tipQuicOffPeer };
  const [a, b] = r.steps;
  if (a?.quic && a.state === "done" && b?.state === "done" && b.up! + b.down! > 1.2 * (a.up! + a.down!)) return { text: t.mesh.tipWireGuard, settings: true };
  return undefined;
}


// fmtLoss：丢包率（百万分之几）写成百分数，1% 以下保留两位小数。
export const fmtLoss = (ppm: number) => (ppm === 0 ? "0%" : `${(ppm / 10000).toFixed(ppm >= 10000 ? 1 : 2)}%`);

// lossText：两个方向的丢包率，↑ 是发给对方的包，↓ 是对方发来的包；都没测到时为空。
function lossText(p: MeshPeerStatus) {
  const parts = [p.txLossKnown && `↑ ${fmtLoss(p.txLossPpm)}`, p.rxLossKnown && `↓ ${fmtLoss(p.rxLossPpm)}`].filter(Boolean);
  return parts.length > 0 ? t.mesh.loss(parts.join(" ")) : "";
}

// PeerSub：第二行写路径、QUIC、预共享密钥（PSK，见 docs/mesh.md#预共享密钥）、纠错（FEC，见 docs/mesh.md#抗丢包）和最近握手；Ping 失败的原因也写在这里，定宽的列放不下。
// 完整的地址、丢包率在 title。
function PeerSub({ peer: p, ping }: { peer: MeshPeerStatus; ping?: Ping }) {
  const handshake = toDate(p.lastHandshake);
  const fecDetail = p.fec && t.mesh.fecDetail(p.fecRecovered.toLocaleString(locale));
  const loss = lossText(p);
  const where = [pathLabel[p.path] ?? p.path, p.path === "direct" && fmtMs(p.rttMs), p.address, p.endpoint || p.via, p.localPort > 0 && t.mesh.localPort(p.localPort), p.quic && t.mesh.quicHint, p.psk && t.mesh.pskHint, fecDetail, loss && t.mesh.lossHint]
    .filter(Boolean)
    .join(" · ");
  const path = [pathShort[p.path] ?? p.path, p.quic && t.mesh.quic, p.psk && t.mesh.psk, p.fec && p.fecParity > 0 && t.mesh.fec(p.fecParity), loss].filter(Boolean).join(" · ");
  const color = pathClass(p.path);
  const rest = handshake ? t.mesh.lastHandshakeAgo(timeAgo(handshake)) : t.mesh.noHandshake;
  return (
    <span title={where}>
      {color ? (
        <>
          <span className={color}>{path}</span>
          {" · "}
          <Roll value={rest} />
        </>
      ) : (
        <>
          {`${path} · `}
          <Roll value={rest} />
        </>
      )}
      {ping?.detail && (
        <>
          {" · "}
          <span className="text-destructive">{ping.detail}</span>
        </>
      )}
    </span>
  );
}

// MeshPeers：与各节点、面板之间的连接；nodeId 不为空时可以从该节点测试延迟和速度（测速只有管理员能用）。
function MeshPeers({ status, nodeId }: { status: MeshStatus; nodeId?: string }) {
  // 测速归「节点管理」。
  const isAdmin = useRole().can("node.manage");
  const [ping, setPing] = useState<Record<string, Ping>>({});
  const [speed, setSpeed] = useState<Record<string, SpeedRun>>({});
  const [open, setOpen] = useState<string | null>(null);
  // 测过之后才多一列结果，平时不留空列。
  const pinged = Object.keys(ping).length > 0;
  const tested = Object.keys(speed).length > 0;
  // 同一时间只测一个：对方同时只接受一个测速。
  const testing = Object.values(speed).some(speedRunning);
  const canSpeed = !!nodeId && isAdmin;
  // runSpeed 先走平时的路测；走的是 QUIC 再经 WireGuard 隧道测一次对比。每一步测完就显示。
  const runSpeed = async (key: string, p: MeshPeerStatus) => {
    if (!nodeId) return;
    const set = (fn: (r: SpeedRun) => SpeedRun) => setSpeed((x) => ({ ...x, [key]: fn(x[key]) }));
    const first: SpeedStep = { via: "path", state: "run", quic: p.quic, started: Date.now() };
    setSpeed((x) => ({ ...x, [key]: { steps: p.quic ? [first, { via: "wireguard", state: "wait" }] : [first] } }));
    let r;
    try {
      r = await nodeClient.testNodeMeshSpeed({ nodeId, publicKey: p.publicKey, speedVia: "path" });
    } catch (err) {
      set(() => ({ steps: [{ via: "path", state: "fail", quic: p.quic, error: speedFailure(err) }] }));
      return;
    }
    const done: SpeedStep = { via: "path", state: "done", quic: r.quic, up: r.upload, down: r.download };
    const base = { quicOffHere: r.quicOffHere, quicOffPeer: r.quicOffPeer };
    // v0.20.0 以前的节点不分步，一次就带着对比的结果。
    if (r.wireguardTested) {
      set(() => ({ ...base, steps: [done, { via: "wireguard", state: "done", up: r.wireguardUpload, down: r.wireguardDownload }] }));
      return;
    }
    if (!r.quic) {
      set(() => ({ ...base, steps: [done] }));
      return;
    }
    set(() => ({ ...base, steps: [done, { via: "wireguard", state: "run", started: Date.now() }] }));
    let last: SpeedStep;
    try {
      const w = await nodeClient.testNodeMeshSpeed({ nodeId, publicKey: p.publicKey, speedVia: "wireguard" });
      last = { via: "wireguard", state: "done", up: w.upload, down: w.download };
    } catch (err) {
      last = { via: "wireguard", state: "fail", error: speedFailure(err) };
    }
    set(() => ({ ...base, steps: [done, last] }));
  };
  if (status.peers.length === 0) return <EmptyRow>{t.mesh.noPeers}</EmptyRow>;
  // 按公钥区分成员：非管理员拿不到 mesh 地址（见 docs/panel.md#访问范围）。
  const peerKey = (p: MeshPeerStatus) => Array.from(p.publicKey, (x) => x.toString(16).padStart(2, "0")).join("");
  const openPeer = status.peers.find((p) => peerKey(p) === open);
  return (
    <>
      <List>
        {status.peers.map((p) => {
          const key = peerKey(p);
          const result = ping[key];
          return (
            <Row
              key={key}
              title={<span className="truncate">{p.name}</span>}
              sub={<PeerSub peer={p} ping={result} />}
              cols={[
                { content: <span title={t.mesh.rxTx}>{`↓ ${fmtBytes(Number(p.rxBytes))}`}</span>, num: true },
                { content: <span title={t.mesh.rxTx}>{`↑ ${fmtBytes(Number(p.txBytes))}`}</span>, num: true },
                ...(nodeId && pinged ? [{ content: result && <span className={cn(result.failed && "text-destructive")}>{result.text}</span>, num: true, phone: true }] : []),
                ...(canSpeed && tested ? [{ content: speed[key] && <SpeedSummary run={speed[key]} />, num: true, phone: true, width: "w-40" }] : []),
              ]}
              // 测速和 Ping 收进行末的更多菜单，一行只留一个操作位。
              actionsWidth="w-8"
              actions={
                nodeId ? (
                  <RowMenu
                    title={p.name}
                    items={[
                      ...(canSpeed
                        ? [
                            {
                              label: t.mesh.speedTest,
                              disabled: testing && !speedRunning(speed[key]),
                              onSelect: () => {
                                setOpen(key);
                                if (!speedRunning(speed[key])) void runSpeed(key, p);
                              },
                            },
                          ]
                        : []),
                      {
                        label: t.mesh.ping,
                        readOnlyOk: true,
                        onSelect: async () => {
                          setPing((x) => ({ ...x, [key]: { text: "…" } }));
                          try {
                            const r = await nodeClient.pingNodeMesh({ nodeId, publicKey: p.publicKey });
                            setPing((x) => ({ ...x, [key]: { text: fmtMs(r.rttMs) } }));
                          } catch (err) {
                            setPing((x) => ({ ...x, [key]: pingFailure(err) }));
                          }
                        },
                      },
                    ]}
                  />
                ) : undefined
              }
            />
          );
        })}
      </List>
      {openPeer && speed[peerKey(openPeer)] && nodeId && (
        <SpeedDialog nodeId={nodeId} port={status.port} peer={openPeer} run={speed[peerKey(openPeer)]} onRetry={() => runSpeed(peerKey(openPeer), openPeer)} onClose={() => setOpen(null)} />
      )}
    </>
  );
}

function speedFailure(err: unknown) {
  return err instanceof ConnectError && err.code === Code.DeadlineExceeded ? t.mesh.speedTimeout : errorMessage(err);
}

// SpeedSummary：列表里的测速结果：测速中，或者平时那条路最近一次的上传（↑，和丢包率的箭头一致）、下载。
function SpeedSummary({ run }: { run: SpeedRun }) {
  const a = run.steps[0];
  if (speedRunning(run)) return <span className="text-muted-foreground">{t.mesh.speedTesting}</span>;
  if (a.state !== "done") return <span className="text-destructive">{t.mesh.speedFailed}</span>;
  return <span title={t.mesh.speedLast}>{ratePair(a.up!, a.down!)}</span>;
}

// ratePair：↑ 31.9 MB/s ↓ 31.5 MB/s，两边都写单位，免得前一个数看着没有单位。
export function ratePair(up: number, down: number) {
  return `↑ ${fmtRate(up)} ↓ ${fmtRate(down)}`;
}

// useSeconds：测速进行中时每秒刷新一次，显示已经测了几秒。
function useSeconds(active: boolean) {
  const [, tick] = useState(0);
  useEffect(() => {
    if (!active) return;
    const id = setInterval(() => tick((n) => n + 1), 1000);
    return () => clearInterval(id);
  }, [active]);
}

// SpeedDialog：测速的进度和结果。一行一种走法，测完一步就显示；下面是这条连接的路径、延迟、丢包和建议。
function SpeedDialog({ nodeId, port, peer: p, run, onRetry, onClose }: { nodeId: string; port: number; peer: MeshPeerStatus; run: SpeedRun; onRetry: () => void; onClose: () => void }) {
  const busy = speedRunning(run);
  useSeconds(busy);
  const tip = busy ? undefined : speedTip(p, run, port);
  const facts = [pathLabel[p.path] ?? p.path, p.path === "direct" && fmtMs(p.rttMs), lossText(p)].filter(Boolean).join(" · ");
  const label = (s: SpeedStep) => (s.via === "wireguard" ? t.mesh.viaWireGuardCompare : `${s.quic ? t.mesh.viaQuic : t.mesh.viaWireGuardShort}${t.mesh.speedCurrent}`);
  const status = (s: SpeedStep) => {
    switch (s.state) {
      case "run":
        return (
          <span className="inline-flex items-center gap-2">
            <Spinner />
            {t.mesh.speedRunning(Math.floor((Date.now() - (s.started ?? Date.now())) / 1000))}
          </span>
        );
      case "wait":
        return t.mesh.speedWaiting;
      default:
        return s.via === "wireguard" ? t.mesh.speedCompareFailed : t.mesh.speedFailed;
    }
  };
  const errors = run.steps.filter((s) => s.state === "fail" && s.error);
  return (
    <Dialog open onClose={onClose} title={t.mesh.speedTitle(p.name)} description={t.mesh.speedDescription} className="max-w-[520px]">
      <Table>
        <thead>
          <tr>
            <Th>{t.mesh.speedVia}</Th>
            <Th className="w-28 text-right max-md:w-auto">{t.mesh.speedUp}</Th>
            <Th className="w-28 text-right max-md:w-auto">{t.mesh.speedDown}</Th>
          </tr>
        </thead>
        <tbody>
          {run.steps.map((s) => (
            <tr key={s.via} className="whitespace-nowrap">
              <Td>{label(s)}</Td>
              {s.state === "done" ? (
                <>
                  <Td className="text-right tabular-nums">{fmtRate(s.up!)}</Td>
                  <Td className="text-right tabular-nums">{fmtRate(s.down!)}</Td>
                </>
              ) : (
                <Td colSpan={2} className={cn("text-right tabular-nums", s.state === "fail" ? "text-destructive" : "text-muted-foreground")}>
                  {status(s)}
                </Td>
              )}
            </tr>
          ))}
        </tbody>
      </Table>
      <p className="text-muted-foreground">{facts}</p>
      {errors.map((s) => (
        <Alert key={s.via}>{s.error}</Alert>
      ))}
      {tip && (
        <Notice
          tone="warning"
          title={tip.text}
          actions={
            tip.settings && (
              <ButtonLink to="/nodes/$nodeId" params={{ nodeId }} search={{ tab: "settings" }} variant="outline" readOnlyOk>
                {t.mesh.openSettings}
              </ButtonLink>
            )
          }
        />
      )}
      <DialogActions>
        <Button variant="outline" onClick={onClose} readOnlyOk>
          {t.common.actions.close}
        </Button>
        <Button onClick={onRetry} disabled={busy}>
          {busy && <Spinner />}
          {busy ? t.mesh.speedTesting : t.mesh.speedRetest}
        </Button>
      </DialogActions>
    </Dialog>
  );
}

// MeshSection：一端（节点或面板）的 mesh 状态区块。
function MeshSection({ q, nodeId, title, top }: { q: UseQueryResult<MeshStatus>; nodeId?: string; title: string; top?: React.ReactNode }) {
  return (
    <Section title={title} actions={q.data && <span title={meshSummary(q.data, q.data.endpoints)}>{meshSummary(q.data, nodeId ? q.data.endpoints.slice(0, 1) : [])}</span>}>
      {top}
      {q.isPending ? <RowsSkeleton /> : q.error ? <QueryError error={errorMessage(q.error)} onRetry={() => q.refetch()} /> : <MeshPeers status={q.data} nodeId={nodeId} />}
    </Section>
  );
}

// NodeMesh：节点页里一个节点的 mesh 状态。
export function NodeMesh({ nodeId }: { nodeId: string }) {
  const q = useQuery({
    queryKey: ["node-mesh", nodeId],
    queryFn: () => nodeClient.getNodeMesh({ nodeId }),
    refetchInterval: 5000,
  });
  return <MeshSection q={q} nodeId={nodeId} title={t.mesh.title} />;
}

// meshOptions：接口每次提交全部设置，这里取出当前的（MeshStatus 或 MeshOptions）。
function meshOptions(s: { quicOff: boolean; relayOff: boolean; directDownloadOff: boolean; directHttpPort: number }) {
  return { quicOff: s.quicOff, relayOff: s.relayOff, directDownloadOff: s.directDownloadOff, directHttpPort: s.directHttpPort };
}

// MeshOption：节点设置里的一项组网开关（保存在节点上）。一行设置：状态加一个按钮。
// 接口每次提交全部开关，其他几项照原样带上。onStatus 是开着时的状态说明（不给时写「已开启」）；
// extra 是开着时开关前面的另一个按钮（管理员才有）。
function MeshOption({
  nodeId,
  online,
  field,
  title,
  help,
  confirm,
  onStatus,
  extra,
}: {
  nodeId: string;
  online: boolean;
  field: "quicOff" | "relayOff" | "directDownloadOff";
  title: string;
  help: string;
  confirm: string;
  onStatus?: React.ReactNode;
  extra?: (data: MeshStatus) => React.ReactNode;
}) {
  const isAdmin = useRole().can("node.manage");
  const queryClient = useQueryClient();
  const [busy, setBusy] = useState(false);
  const q = useQuery({ queryKey: ["node-mesh", nodeId], queryFn: () => nodeClient.getNodeMesh({ nodeId }), enabled: online });
  const off = q.data?.[field];
  // 结果直接显示在这一行，不另外提示「已保存」。
  const toggle = async () => {
    if (!q.data) return;
    if (!off && !(await confirmAction(confirm, { action: t.mesh.optionDisable }))) return;
    setBusy(true);
    try {
      const r = await nodeClient.setNodeMeshOptions({
        nodeId,
        options: { ...meshOptions(q.data), [field]: !off },
      });
      queryClient.setQueryData(["node-mesh", nodeId], (s: MeshStatus | undefined) => s && { ...s, ...meshOptions(r) });
      queryClient.invalidateQueries({ queryKey: ["node-mesh", nodeId] });
      queryClient.invalidateQueries({ queryKey: ["nodes"] });
    } catch (err) {
      await notify(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  const failed = q.error && !q.data;
  return (
    <SettingRow
      label={title}
      help={help}
      description={
        failed ? (
          <span className="text-destructive">{errorMessage(q.error)}</span>
        ) : q.data ? (
          off ? t.mesh.quicOff : (onStatus ?? t.mesh.quicOn)
        ) : (
          // 加载中：占位条，和状态文字一样高。
          <span className="flex h-5 items-center">
            <Skeleton className="h-3 w-16" />
          </span>
        )
      }
    >
      {failed ? (
        <Button variant="outline" readOnlyOk onClick={() => q.refetch()}>
          {t.common.actions.retry}
        </Button>
      ) : (
        isAdmin &&
        q.data && (
          <>
            {!off && extra?.(q.data)}
            <Button variant="outline" disabled={busy || !online} onClick={toggle}>
              {busy && <Spinner />}
              {off ? t.mesh.quicEnable : t.mesh.optionDisable}
            </Button>
          </>
        )
      )}
    </SettingRow>
  );
}

// NodeQUIC：QUIC 快速通道（见 docs/mesh.md#quic-快速通道）。
export function NodeQUIC({ nodeId, online }: { nodeId: string; online: boolean }) {
  return <MeshOption nodeId={nodeId} online={online} field="quicOff" title={t.mesh.quicTitle} help={t.mesh.quicHelp} confirm={t.mesh.quicConfirm} />;
}

// NodeRelay：替别的节点中转（见 docs/mesh.md#经节点中转）。
export function NodeRelay({ nodeId, online }: { nodeId: string; online: boolean }) {
  return <MeshOption nodeId={nodeId} online={online} field="relayOff" title={t.mesh.relayTitle} help={t.mesh.relayHelp} confirm={t.mesh.relayConfirm} />;
}

// NodeRelayPool：加入中转池（见 docs/mesh.md#中转池），默认关闭。存在面板上，节点离线也能改。
// 还要节点自己开着「中转其他节点」才生效；节点关了时写明暂不生效，不替用户去开。
export function NodeRelayPool({ node }: { node: Node }) {
  const isAdmin = useRole().can("node.manage");
  const queryClient = useQueryClient();
  const [busy, setBusy] = useState(false);
  const mesh = useQuery({ queryKey: ["node-mesh", node.id], queryFn: () => nodeClient.getNodeMesh({ nodeId: node.id }), enabled: node.online && node.relayPool });
  const on = node.relayPool;
  const toggle = async () => {
    if (on && !(await confirmAction(t.mesh.poolConfirm, { action: t.mesh.poolLeave }))) return;
    setBusy(true);
    try {
      await nodeClient.setNodeRelayPool({ nodeId: node.id, enabled: !on });
      await queryClient.invalidateQueries({ queryKey: ["nodes"] });
    } catch (err) {
      await notify(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  const status = !on ? t.mesh.poolOff : mesh.data?.relayOff ? <span className="text-warning-text">{t.mesh.poolNeedsRelay}</span> : t.mesh.poolOn;
  return (
    <SettingRow label={t.mesh.poolTitle} help={t.mesh.poolHelp} description={status}>
      {isAdmin && (
        <Button variant="outline" disabled={busy} onClick={toggle}>
          {busy && <Spinner />}
          {on ? t.mesh.poolLeave : t.mesh.poolJoin}
        </Button>
      )}
    </SettingRow>
  );
}

// NodeDirectDownload：直连下载（见 docs/agent.md#直连下载），唯一的开关。开着时写现在用 HTTPS 还是加密 HTTP、不能直连的原因；
// 开着时多一个「HTTP 端口」，设置 HTTPS 不能用时加密 HTTP 下载用的端口（见 docs/agent.md#加密-http-下载）。
export function NodeDirectDownload({ node }: { node: Node }) {
  const m = t.mesh.direct;
  const d = node.info?.directDownload;
  const queryClient = useQueryClient();
  const [editing, setEditing] = useState<MeshStatus | null>(null);
  const [busy, setBusy] = useState(false);
  let status: React.ReactNode = m.pending;
  const warn = (text: string, title: string) => (
    <span className="text-warning" title={title}>
      {text}
    </span>
  );
  if (!d) status = m.unsupported;
  // 非管理员看不到节点的地址。
  else if (d.ready) status = d.address ? m.ready(d.address) : m.readyHidden;
  // 加密 HTTP 的端口按需打开：最近一次打开失败（端口被占用）时写原因。
  else if (d.httpReady && d.httpError) status = warn(m.failed(d.httpError), [d.error, d.httpError].filter(Boolean).join("\n"));
  else if (d.httpReady) status = <span title={d.error || undefined}>{m.httpFallback(d.httpPort)}</span>;
  else if (d.error || d.httpError) status = warn(m.failed(d.error || d.httpError), [d.error, d.httpError].filter(Boolean).join("\n"));
  else if (!d.address) status = m.noAddress;
  const save = async (data: MeshStatus, port: number) => {
    setBusy(true);
    try {
      const r = await nodeClient.setNodeMeshOptions({ nodeId: node.id, options: { ...meshOptions(data), directHttpPort: port } });
      queryClient.setQueryData(["node-mesh", node.id], (s: MeshStatus | undefined) => s && { ...s, ...meshOptions(r) });
      queryClient.invalidateQueries({ queryKey: ["node-mesh", node.id] });
      queryClient.invalidateQueries({ queryKey: ["nodes"] });
      setEditing(null);
    } catch (err) {
      await notify(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <>
      <MeshOption
        nodeId={node.id}
        online={node.online}
        field="directDownloadOff"
        title={m.title}
        help={m.help}
        confirm={m.confirm}
        onStatus={status}
        extra={(data) =>
          d?.httpSupported && (
            <Button variant="outline" disabled={busy || !node.online} onClick={() => setEditing(data)}>
              {m.httpPort}
            </Button>
          )
        }
      />
      <Dialog open={editing !== null} onClose={() => setEditing(null)} title={m.portTitle} description={m.portDescription}>
        {editing && <DirectHTTPForm port={editing.directHttpPort || 80} busy={busy} onCancel={() => setEditing(null)} onSave={(p) => void save(editing, p)} />}
      </Dialog>
    </>
  );
}

function DirectHTTPForm({ port, busy, onCancel, onSave }: { port: number; busy: boolean; onCancel: () => void; onSave: (port: number) => void }) {
  const m = t.mesh.direct;
  const [value, setValue] = useState(String(port));
  const [checked, setChecked] = useState(false);
  const n = Number(value);
  const valid = /^\d+$/.test(value.trim()) && n >= 1 && n <= 65535 && n !== 443;
  return (
    <form
      className="grid grid-cols-[minmax(0,1fr)] gap-4"
      onSubmit={(e) => {
        e.preventDefault();
        setChecked(true);
        if (valid) onSave(n);
      }}
    >
      <Field label={m.port} hint={m.portHelp} htmlFor="direct-http-port" error={checked && !valid ? m.portInvalid : undefined}>
        <Input id="direct-http-port" inputMode="numeric" value={value} onChange={(e) => setValue(e.target.value)} autoComplete="off" className="w-32" />
      </Field>
      <DialogActions>
        <Button type="button" variant="outline" onClick={onCancel}>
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

// PanelMeshCard：设置页上面板自己的 mesh 状态。
export function PanelMeshCard() {
  const q = useQuery({
    queryKey: ["panel-mesh"],
    queryFn: () => nodeClient.getPanelMesh({}),
    refetchInterval: 5000,
  });
  return <MeshSection q={q} title={t.settings.tabs.mesh.label} top={<AutoRoute />} />;
}

// AutoRoute：自动切路总开关（见 docs/mesh.md#自动切路），默认关闭，存在面板上，立即下发给各节点。
// 哪些节点能当中转在节点页的「加入中转池」里设置。
function AutoRoute() {
  const queryClient = useQueryClient();
  const [busy, setBusy] = useState(false);
  const q = useQuery({ queryKey: ["settings"], queryFn: () => settingsClient.getSettings({}) });
  const on = !!q.data?.settings?.meshAutoRoute;
  const toggle = async () => {
    if (on && !(await confirmAction(t.mesh.autoConfirm, { action: t.mesh.autoDisable }))) return;
    setBusy(true);
    try {
      const r = await settingsClient.setMeshAutoRoute({ enabled: !on });
      queryClient.setQueryData(["settings"], (s: typeof q.data) => s && { ...s, settings: r.settings });
    } catch (err) {
      await notify(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  const status = q.data ? (on ? t.mesh.autoOn : t.mesh.autoOff) : q.error ? errorMessage(q.error) : <Skeleton className="h-4 w-12" />;
  return (
    <SettingRows>
      <SettingRow label={t.mesh.autoTitle} help={t.mesh.autoHelp} description={status}>
        <Button variant="outline" disabled={busy || !q.data} onClick={toggle}>
          {busy && <Spinner />}
          {on ? t.mesh.autoDisable : t.mesh.autoEnable}
        </Button>
      </SettingRow>
    </SettingRows>
  );
}
