import { useContext, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { fromJsonString, toJsonString } from "@bufbuild/protobuf";
import { confirmAction } from "@/components/confirm";
import { withElevation } from "@/components/elevate";
import {
  Alert, Button, Check, CodeBlock, Dialog, DialogActions, EmptyRow, Field, Input, Notice,
  QueryError, ReadOnlyContext, RowsSkeleton, Section, Select, Spinner, Status, Textarea, checkListClass, textLink,
} from "@/components/ui";
import { HandoverManifestSchema, type HandoverItem, type HandoverItemResult, type HandoverManifest, type HandoverValue } from "@/gen/nagi/v1/api_pb";
import { t } from "@/i18n";
import { errorMessage, nodeClient, projectClient, toDate } from "@/lib/api";
import { canConfirmHandoverItem, compareHandoverValues, handoverKind, handoverRefs } from "@/lib/handover";
import { formatDateTime } from "@/lib/utils";
import { Breadcrumb, PageHeader } from "@/pages/layout";

const m = t.handover;
const batchesKey = ["handover-batches"] as const;
const maxConfirmItems = 50;

export function HandoverPage({ batchId, onBatch }: { batchId?: string; onBatch: (id: string) => void }) {
  const batches = useQuery({ queryKey: batchesKey, queryFn: () => nodeClient.listHandoverBatches({}) });
  const [dialog, setDialog] = useState<"export" | "prepare" | "review">();
  const readOnly = useContext(ReadOnlyContext);
  const list = batches.data?.batches ?? [];
  const current = batchId ?? list[0]?.id;
  const close = () => setDialog(undefined);

  return (
    <>
      <Breadcrumb items={[{ label: t.nodes.title, to: "/nodes" }, { label: m.title }]} />
      <PageHeader title={m.title} description={m.description} actions={!readOnly && <>
        <Button variant="outline" onClick={() => setDialog("export")}>{m.export}</Button>
        <Button variant="outline" onClick={() => setDialog("review")}>{m.review}</Button>
        <Button variant="outline" onClick={() => setDialog("prepare")}>{m.prepare}</Button>
      </>} />
      <div className="grid gap-6">
        {batches.isPending ? <RowsSkeleton /> : batches.error ? (
          <QueryError error={errorMessage(batches.error)} onRetry={() => batches.refetch()} />
        ) : list.length || current ? (
          <div className="max-w-full sm:max-w-lg">
            <Field label={m.batch} htmlFor="handover-batch">
              <Select id="handover-batch" className="w-full min-w-0" value={current ?? ""} onChange={(e) => onBatch(e.target.value)}>
                {current && !list.some((batch) => batch.id === current) && <option value={current}>{current}</option>}
                {list.map((batch) => (
                  <option key={batch.id} value={batch.id}>
                    {[batch.reviewOnly ? m.reviewOnly : batch.sourcePanel || m.unknown, formatDateTime(toDate(batch.createdAt)), batch.id].filter(Boolean).join(" · ")}
                  </option>
                ))}
              </Select>
            </Field>
          </div>
        ) : <div><EmptyRow><span>{m.noBatches}</span><span className="mt-1 block">{m.noBatchesHelp}</span></EmptyRow></div>}
        {current && <HandoverBatchView key={current} batchId={current} />}
      </div>
      {dialog === "export" && <ExportManifest onClose={close} />}
      {(dialog === "prepare" || dialog === "review") && <PrepareHandover reviewOnly={dialog === "review"} onClose={close} onBatch={onBatch} />}
    </>
  );
}

function itemName(item: HandoverItem) {
  return item.label || item.container || item.routeName || item.projectId || item.nodeId || item.id;
}

function HandoverBatchView({ batchId }: { batchId: string }) {
  const queryClient = useQueryClient();
  const queryKey = ["handover-batch", batchId];
  const batchQuery = useQuery({ queryKey, queryFn: ({ signal }) => nodeClient.getHandoverBatch({ batchId }, { signal }) });
  const projects = useQuery({ queryKey: ["projects"], queryFn: () => projectClient.listProjects({}) });
  const nodes = useQuery({ queryKey: ["nodes"], queryFn: () => nodeClient.listNodes({}) });
  const readOnly = useContext(ReadOnlyContext);
  const [selected, setSelected] = useState<Map<string, string>>(new Map());
  const [results, setResults] = useState<Map<string, HandoverItemResult>>(new Map());
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  if (batchQuery.isPending) return <RowsSkeleton />;
  if (batchQuery.error) return <QueryError error={errorMessage(batchQuery.error)} onRetry={() => batchQuery.refetch()} />;
  const batch = batchQuery.data.batch;
  if (!batch) return <EmptyRow>{m.missingBatch}</EmptyRow>;
  const failures = new Set([...results.values()].filter((result) => result.outcome === "failed").map((result) => result.itemId));
  const eligible = readOnly ? [] : batch.items.filter((item) => item.status === "pending" && !failures.has(item.id) && canConfirmHandoverItem(batch, item));
  const refs = readOnly ? [] : handoverRefs(batch, selected, false, failures);
  const selectFirst = eligible.slice(0, maxConfirmItems);
  const nodesById = new Map(nodes.data?.nodes.map((node) => [node.id, node.name]));
  const projectsById = new Map(projects.data?.projects.flatMap(({ project }) => project ? [[project.id, project] as const] : []));

  const submit = async (reviewed: ReadonlyMap<string, string>, retryItem?: HandoverItem) => {
    if (readOnly || busy || !reviewed.size) return;
    if (reviewed.size > maxConfirmItems) return setError(m.limit(maxConfirmItems));
    const action = retryItem ? m.retry : m.confirm;
    setBusy(true);
    setError("");
    try {
      if (!(await confirmAction(retryItem ? m.retryPrompt(itemName(retryItem)) : m.confirmPrompt(reviewed.size), { action }))) return;
      const fresh = await batchQuery.refetch({ throwOnError: true });
      const items = fresh.data?.batch ? handoverRefs(fresh.data.batch, reviewed, !!retryItem, failures) : [];
      if (items.length !== reviewed.size) {
        setSelected(new Map());
        setError(m.stale);
        return;
      }
      const response = await withElevation(() => nodeClient.confirmHandoverItems({ batchId, items }), m.elevateConfirm);
      await queryClient.cancelQueries({ queryKey });
      if (response.batch) queryClient.setQueryData(queryKey, { ...fresh.data, batch: response.batch });
      const changes = new Map(response.results.map((result) => [result.itemId, result]));
      setResults((prev) => new Map([...prev, ...changes]));
      setSelected(new Map());
      if (!response.batch || items.some(({ itemId }) => !changes.has(itemId))) {
        setError(m.incomplete);
        await batchQuery.refetch();
      }
      void queryClient.invalidateQueries({ queryKey: ["nodes"] });
      void queryClient.invalidateQueries({ queryKey: ["projects"] });
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  const priority = batch.items.filter(({ kind }) => kind === "node" || kind === "egress");
  const remaining = batch.items.filter(({ kind }) => kind !== "node" && kind !== "egress");
  const renderItems = (items: HandoverItem[]) => (
    <ul className="grid gap-6">
      {items.map((item) => {
        const kind = handoverKind(item.kind);
        const name = itemName(item);
        const confirmable = !readOnly && canConfirmHandoverItem(batch, item);
        const project = projectsById.get(item.projectId);
        const other = projectsById.get(item.otherProjectId);
        const result = results.get(item.id);
        const failed = item.status === "failed" || (item.status === "pending" && failures.has(item.id));
        const hasContainer = project?.containers.some((container) => container.name === item.container);
        const ha = kind === "backup" || kind === "failover" || kind === "witness";
        const open = item.action === "open" && kind && (
          kind === "alert_policy" ? (
            <Link className={textLink} to="/settings" search={{ tab: "alerts" }}>{m.openResource}</Link>
          ) : hasContainer ? (
            <Link className={textLink} to="/projects/$projectId/c/$container" params={{ projectId: item.projectId, container: item.container }} search={{ view: ha ? "ha" : kind === "route" ? "network" : undefined }}>
              {ha ? m.openHA : m.openResource}
            </Link>
          ) : ha || item.container ? null : project ? (
            <Link className={textLink} to="/projects/$projectId" params={{ projectId: project.id }} search={{ tab: kind === "project_link" || kind === "route" ? "network" : kind === "egress" || kind === "project_settings" ? "settings" : undefined }}>
              {m.openResource}
            </Link>
          ) : nodesById.has(item.nodeId) ? (
            <Link className={textLink} to="/nodes/$nodeId" params={{ nodeId: item.nodeId }} search={{ tab: "settings" }}>{m.openResource}</Link>
          ) : null
        );
        const status = failed ? "failed" : item.status;
        const tone = status === "verified" ? "success" : status === "failed" ? "danger" : status === "conflict" || status === "manual" ? "warning" : "neutral";
        return (
          <li key={item.id} className="grid min-w-0 gap-2 text-sm">
            <div className="flex flex-wrap items-start justify-between gap-x-4 gap-y-2">
              <div className="min-w-0">
                <p className="text-[13px] text-muted-foreground">{kind ? m.kinds[kind] : m.otherKind}</p>
                {confirmable && !failed ? (
                  <Check className="min-h-8 max-md:min-h-10" checked={selected.get(item.id) === item.revision} disabled={busy} onChange={(checked) => setSelected((prev) => {
                    const next = new Map(prev);
                    if (checked) next.set(item.id, item.revision);
                    else next.delete(item.id);
                    return next;
                  })}>
                    <span className="sr-only">{m.selectItem(name)}</span><span aria-hidden className="font-medium break-all">{name}</span>
                  </Check>
                ) : <h3 className="font-medium break-all">{name}</h3>}
              </div>
              <Status tone={tone}>{status === "waiting" && kind === "project_link" ? m.waitForPeer : Object.hasOwn(m.statuses, status) ? m.statuses[status as keyof typeof m.statuses] : m.statuses.unknown}</Status>
            </div>
            {kind === "project_link" && (
              <p className="flex min-w-0 flex-wrap items-baseline gap-x-2 text-muted-foreground wrap-anywhere">
                <span>{m.kinds.project} {project ? <Link className={textLink} to="/projects/$projectId" params={{ projectId: project.id }}>{project.name}</Link> : item.projectId || m.unknown}</span>
                <span aria-hidden>↔</span>
                <span>{m.otherEnd} {other ? <Link className={textLink} to="/projects/$projectId" params={{ projectId: other.id }}>{other.name}</Link> : item.otherProjectId || m.unknown}</span>
              </p>
            )}
            {item.dependencyNodeIds.length > 0 && <p className="text-muted-foreground wrap-anywhere">{m.dependency}: {t.common.list(item.dependencyNodeIds.map((id) => nodesById.get(id) || id))}</p>}
            {item.reason && <p className="text-muted-foreground wrap-anywhere">{item.reason}</p>}
            <dl className="grid grid-cols-1 gap-2 lg:grid-cols-3 lg:gap-4">
              <ComparisonValue label={m.source} value={item.source} />
              <ComparisonValue label={m.target} value={item.target} />
              <ComparisonValue label={m.effective} value={item.effective} />
            </dl>
            <p className="flex flex-wrap gap-x-4 gap-y-1 text-[13px] text-muted-foreground">
              <span>{m.sourceToTarget}: {m.comparison[compareHandoverValues(item.source, item.target)]}</span>
              <span>{m.targetToEffective}: {m.comparison[compareHandoverValues(item.target, item.effective)]}</span>
            </p>
            {result && <p role="status" className="text-muted-foreground wrap-anywhere">{result.outcome === "failed" && failed ? result.error : <>{Object.hasOwn(m.outcomes, result.outcome) ? m.outcomes[result.outcome as keyof typeof m.outcomes] : m.unknown}{result.error && `: ${result.error}`}</>}</p>}
            {(open || (confirmable && failed)) && (
              <div className="flex flex-wrap items-center gap-2">
                {open}
                {confirmable && failed && (
                  <Button variant="outline" disabled={busy} onClick={() => submit(new Map([[item.id, item.revision]]), item)}>{m.retry}</Button>
                )}
              </div>
            )}
          </li>
        );
      })}
    </ul>
  );

  return (
    <div className="min-w-0">
      <Section title={m.batch} actions={<Button variant="outline" readOnlyOk disabled={busy || batchQuery.isFetching} onClick={() => {
        setError("");
        void batchQuery.refetch();
        void projects.refetch();
        void nodes.refetch();
      }}>{m.refresh}</Button>}>
        {batch.reviewOnly && <Notice>{m.reviewHint}</Notice>}
        <p className="text-sm text-muted-foreground">{m.verifiedHelp}</p>
        {error && <Alert>{error}</Alert>}
        {eligible.length > 0 && (
          <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
            <Check checked={selectFirst.every(({ id, revision }) => selected.get(id) === revision)} disabled={busy} onChange={(checked) => setSelected(new Map(checked ? selectFirst.map(({ id, revision }) => [id, revision]) : []))}>
              {eligible.length > maxConfirmItems ? m.selectFirst(maxConfirmItems) : m.selectAll}
            </Check>
            {refs.length > 0 && <>
              <span className="text-sm text-muted-foreground" role="status">{m.selected(refs.length)}</span>
              <Button disabled={busy} onClick={() => submit(new Map(refs.map(({ itemId, revision }) => [itemId, revision])))}>{busy && <Spinner />}{m.confirm}</Button>
            </>}
          </div>
        )}
        {batch.items.length === 0 && <EmptyRow>{m.emptyBatch}</EmptyRow>}
      </Section>
      {priority.length > 0 && <Section title={m.protection}>{renderItems(priority)}</Section>}
      {remaining.length > 0 && <Section title={m.otherItems}>{renderItems(remaining)}</Section>}
    </div>
  );
}

function ComparisonValue({ label, value }: { label: string; value?: HandoverValue }) {
  const egress = t.projectSettings.egress;
  const mode = value?.egress?.mode;
  return (
    <div className="grid min-w-0 content-start gap-1 wrap-anywhere">
      <dt className="text-[13px] text-muted-foreground">{label}</dt>
      <dd className="grid gap-1">
        {value?.isolated !== undefined && <span>{value.isolated ? m.isolated : m.notIsolated}</span>}
        {value?.egress && <>
          <span>{mode === "block" || mode === "log" || mode === "off" ? egress.modes[mode] : m.unknown}</span>
          {mode && <span className="text-[13px] text-muted-foreground">{egress.allow}: {value.egress.allow.length ? t.common.list(value.egress.allow) : egress.noAllow}</span>}
        </>}
        {value?.summary && <span>{value.summary}</span>}
        {!value?.summary && !value?.egress && value?.isolated === undefined && <span className="text-muted-foreground">{m.unknown}</span>}
      </dd>
    </div>
  );
}

function ExportManifest({ onClose }: { onClose: () => void }) {
  const nodes = useQuery({ queryKey: ["nodes"], queryFn: () => nodeClient.listNodes({}) });
  const [selected, setSelected] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const list = (nodes.data?.nodes ?? []).filter((node) => !node.pending);
  const run = async () => {
    const nodeIds = list.filter((node) => selected.includes(node.id)).map((node) => node.id);
    if (!nodeIds.length) return setError(m.nodesRequired);
    setBusy(true);
    setError("");
    try {
      const manifest = await nodeClient.exportHandoverManifest({ nodeIds });
      const json = toJsonString(HandoverManifestSchema, manifest, { prettySpaces: 2 });
      const href = URL.createObjectURL(new Blob([json], { type: "application/json" }));
      const a = document.createElement("a");
      a.href = href;
      a.download = "nagi-handover.json";
      a.click();
      setTimeout(() => URL.revokeObjectURL(href), 1000);
      onClose();
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Dialog open onClose={() => !busy && onClose()} dismissible={!busy} title={m.export} description={m.exportIntro}>
      <div className="grid gap-4">
        <Notice tone="warning">{m.exportPrivacy}</Notice>
        {nodes.isPending ? <RowsSkeleton /> : nodes.error ? <QueryError error={errorMessage(nodes.error)} onRetry={() => nodes.refetch()} /> : list.length > 0 ? (
          <div role="group" aria-label={m.nodes} className={checkListClass}>
            {list.map((node) => <Check key={node.id} checked={selected.includes(node.id)} disabled={busy} onChange={(checked) => setSelected((prev) => checked ? [...prev, node.id] : prev.filter((id) => id !== node.id))}>{node.name || node.id}</Check>)}
          </div>
        ) : <EmptyRow>{m.noExportNodes}</EmptyRow>}
        {error && <Alert>{error}</Alert>}
        <DialogActions>
          <Button variant="outline" onClick={onClose} disabled={busy}>{t.common.actions.cancel}</Button>
          {list.length > 0 && <Button onClick={run} disabled={busy || !!nodes.error}>{busy && <Spinner />}{m.export}</Button>}
        </DialogActions>
      </div>
    </Dialog>
  );
}

function PrepareHandover({ reviewOnly, onClose, onBatch }: { reviewOnly: boolean; onClose: () => void; onBatch: (id: string) => void }) {
  const queryClient = useQueryClient();
  const [manifest, setManifest] = useState<HandoverManifest>();
  const [verified, setVerified] = useState(false);
  const [legacyIds, setLegacyIds] = useState("");
  const [fileError, setFileError] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [invite, setInvite] = useState<{ code: string; expires?: string }>();
  const action = reviewOnly ? m.review : m.prepare;

  const load = async (file?: File) => {
    setManifest(undefined);
    setFileError("");
    setError("");
    setVerified(false);
    if (!file) return;
    setBusy(true);
    try {
      const parsed = fromJsonString(HandoverManifestSchema, await file.text());
      if (!parsed.sourcePanel.trim() || !parsed.nodes.length) throw new Error();
      setManifest(parsed);
    } catch {
      setFileError(m.invalidManifest);
    } finally {
      setBusy(false);
    }
  };
  const run = async () => {
    const legacyNodeIds = reviewOnly && !manifest ? [...new Set(legacyIds.split(/\r?\n/).map((id) => id.trim()).filter(Boolean))] : [];
    if (fileError) return;
    if (!manifest && !legacyNodeIds.length) return setError(reviewOnly ? m.legacyRequired : m.manifestRequired);
    if (manifest && !verified) return setError(m.verifySourceRequired);
    setError("");
    setBusy(true);
    try {
      const result = await withElevation(() => nodeClient.prepareHandover({ manifest, reviewOnly, legacyNodeIds }), m.elevatePrepare, { passwordOnly: true });
      if (!result.batchId) return setError(m.incomplete);
      void queryClient.invalidateQueries({ queryKey: batchesKey });
      onBatch(result.batchId);
      if (reviewOnly) onClose();
      else setInvite({ code: result.invite, expires: formatDateTime(toDate(result.expiresAt)) });
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Dialog open onClose={() => !busy && onClose()} dismissible={!busy} title={invite ? m.invite : action} description={invite ? m.inviteNext : reviewOnly ? m.reviewIntro : m.prepareIntro}>
      <div className="grid gap-4">
        {invite ? <>
          {invite.code ? <CodeBlock copy className="max-h-40">{invite.code}</CodeBlock> : <Alert>{m.incomplete}</Alert>}
          {invite.expires && <p className="text-sm text-muted-foreground">{m.expires(invite.expires)}</p>}
          <DialogActions><Button onClick={onClose}>{t.panels.handover.finish}</Button></DialogActions>
        </> : <>
          <Field label={m.manifest} htmlFor="handover-manifest" error={fileError || undefined}>
            <Input id="handover-manifest" type="file" accept=".json,application/json" disabled={busy} onChange={(e) => void load(e.target.files?.[0])} />
          </Field>
          {manifest && (
            <div className="grid gap-2 text-sm">
              <p className="wrap-anywhere">{m.sourcePanel}: <span className="font-mono text-[13px]">{manifest.sourcePanel}</span></p>
              <p className="text-muted-foreground wrap-anywhere">{m.manifestNodes(manifest.nodes.length)}: {t.common.list(manifest.nodes.map((node) => node.name || node.id))}</p>
              <Check checked={verified} disabled={busy} onChange={setVerified} help={m.verifySourceHint}>{m.verifySource}</Check>
            </div>
          )}
          {reviewOnly && !manifest && <Field label={m.legacyNodes} htmlFor="handover-legacy" hint={m.legacyNodesHint}>
            <Textarea id="handover-legacy" value={legacyIds} disabled={busy} onChange={(e) => setLegacyIds(e.target.value)} spellCheck={false} />
          </Field>}
          {error && <Alert>{error}</Alert>}
          <DialogActions>
            <Button variant="outline" onClick={onClose} disabled={busy}>{t.common.actions.cancel}</Button>
            <Button onClick={run} disabled={busy}>{busy && <Spinner />}{action}</Button>
          </DialogActions>
        </>}
      </div>
    </Dialog>
  );
}
