import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Check, ChevronDown } from "lucide-react";
import { DropdownMenu as Primitive } from "radix-ui";
import { toast } from "sonner";
import { useContext } from "react";
import { authClient, errorMessage, nodeClient } from "@/lib/api";
import { t } from "@/i18n";
import { Button, ReadOnlyReasonContext, Roll } from "@/components/ui";
import { DropdownMenu, DropdownMenuContent, DropdownMenuTrigger } from "@/components/ui/dropdown-menu";
import { lacksLogService } from "@/pages/update";
import type { Node } from "@/gen/nagi/v1/api_pb";
import { fmtRate } from "@/components/metrics";
import { networkByNode, type NodeNetwork } from "@/lib/node-network";

export type { NodeNetwork };

export const nodeColumns = ["cpu", "memory", "disk", "network", "diskIO", "containers"] as const;
export type NodeColumn = (typeof nodeColumns)[number];
const queryKey = ["nodeColumns"];

export function nodeColumnLabel(column: NodeColumn) {
  return column === "cpu" ? "CPU" : column === "memory" || column === "disk" ? t.metrics[column] : t.nodes.columns[column];
}

// 和排序一样按当前成员存到面板。首屏等偏好返回，不先显示默认列再隐藏。
export function useNodeColumns(enabled = true) {
  const qc = useQueryClient();
  const query = useQuery({ queryKey, queryFn: async () => (await authClient.getNodeColumns({})).hidden, staleTime: Infinity, enabled });
  const mutation = useMutation({
    mutationFn: (hidden: string[]) => authClient.setNodeColumns({ hidden }),
    onError: (error) => {
      toast.error(errorMessage(error));
      qc.invalidateQueries({ queryKey });
    },
  });
  const shown = (column: NodeColumn) => !query.data?.includes(column);
  return {
    query, shown, busy: mutation.isPending,
    visible: nodeColumns.filter(shown),
    toggle(column: NodeColumn) {
      const hidden = shown(column) ? [...(query.data ?? []), column] : (query.data ?? []).filter(x => x !== column);
      qc.setQueryData(queryKey, hidden);
      mutation.mutate(hidden);
    },
  };
}

export function NodeColumnPicker({ columns }: { columns: ReturnType<typeof useNodeColumns> }) {
  const reason = useContext(ReadOnlyReasonContext);
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button variant="outline" readOnlyOk={reason !== "standby"} disabled={!columns.query.isSuccess}>{t.nodes.columns.select}<ChevronDown className="size-4" /></Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent>
        {nodeColumns.map(column => (
          <Primitive.CheckboxItem key={column} checked={columns.shown(column)} disabled={columns.busy}
            onCheckedChange={() => columns.toggle(column)} onSelect={event => event.preventDefault()}
            className="relative flex min-h-10 cursor-pointer items-center rounded-sm py-2 pr-8 pl-2 text-sm outline-none select-none data-[disabled]:pointer-events-none data-[disabled]:opacity-60 data-[highlighted]:bg-accent">
            {nodeColumnLabel(column)}
            <Primitive.ItemIndicator className="absolute right-2 flex items-center"><Check className="size-3.5" /></Primitive.ItemIndicator>
          </Primitive.CheckboxItem>
        ))}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

// 两张节点表取同一套真实网卡指标，↑ 上传、↓ 下载；没有采样不当成 0。
// 各节点分别查，一个节点查询失败只影响它自己那一行（networkByNode）。
export function useNodeNetwork(nodes: Node[]) {
  const readable = nodes.filter(n => n.online && !n.pending && !lacksLogService(n.info?.version));
  return useQuery({
    queryKey: ["node-network", readable.map(n => n.id).join(",")],
    queryFn: async () => {
      const parts = await Promise.allSettled(readable.map(n => nodeClient.queryNodeMetrics({ nodeId: n.id, prefix: "node:net_", from: { seconds: BigInt(Math.floor(Date.now() / 1000) - 60), nanos: 0 } })));
      return networkByNode(readable.map(n => n.id), parts, errorMessage);
    },
    enabled: readable.length > 0,
    refetchInterval: 10_000,
  });
}

export function NetworkValue({ net, stacked }: { net?: NodeNetwork; stacked?: boolean }) {
  if (net?.error !== undefined) return <span className="truncate text-muted-foreground" title={net.error}>{t.nodes.networkError}</span>;
  const tx = net?.tx === undefined ? "—" : fmtRate(net.tx);
  const rx = net?.rx === undefined ? "—" : fmtRate(net.rx);
  return <span className={stacked ? "grid min-w-0 leading-5 tabular-nums" : "whitespace-nowrap tabular-nums"} title={`${t.nodes.columns.upload} ${tx} · ${t.nodes.columns.download} ${rx}`}>
    <span className="truncate">{net?.tx === undefined ? "↑ —" : <Roll value={`↑ ${tx}`} n={net.tx} />}</span>
    {!stacked && " "}
    <span className="truncate text-muted-foreground">{net?.rx === undefined ? "↓ —" : <Roll value={`↓ ${rx}`} n={net.rx} />}</span>
  </span>;
}
