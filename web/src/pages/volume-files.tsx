// 卷里的文件管理：浏览、下载、上传（分块、断点续传）、删除、编辑小文本，多选后复制、剪切、粘贴、压缩，改名、解压，
// 目录大小；以及查看快照里的文件并恢复单个文件。在存储标签里就地换内容（地址的 volume 参数），不开对话框。
// 规则在节点上执行（只读角色看不到入口，接口也拒绝；有顶替的容器只在持有租约时能写）。
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { File, Folder, Link as LinkIcon } from "lucide-react";
import { Fragment, useEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";
import { ask, confirmAction } from "@/components/confirm";
import { ElevationRequiredError, isElevationRequired, requireElevation, responseNeedsElevation } from "@/components/elevate";
import { useDownloads } from "@/components/download-links";
import { ClipboardBar, DirSizeText, formatModified, useDirSizes, type FileOpsAdapter, freeName, isArchive, PendingUploads, SelectBox, SelectionBar, streamOp, UploadList, useFileOps, useSelection, useUploads } from "@/components/file-manager";
import type { UploadTarget } from "@/lib/chunked-upload";
import { volumeCrumbs } from "@/lib/volume-crumbs";
import { Alert, Button, Collapse, EmptyRow, HelpTip, Input, List, Menu, Notice, QueryError, Row, RowMenu, RowsSkeleton, Select, Spinner, Textarea } from "@/components/ui";
import { MobileBar, mobileBarText } from "@/pages/layout";
import { fmtBytes } from "@/components/metrics";
import { useUnsaved } from "@/components/unsaved";
import type { VolumeFileEntry } from "@/gen/nagi/v1/agent_pb";
import type { Container, DirectDownload, Project } from "@/gen/nagi/v1/common_pb";
import { locale, t } from "@/i18n";
import { errorMessage, projectClient, toDate } from "@/lib/api";
import { cn, eachLimit, formatClock, formatMonthDay, uploadConcurrency } from "@/lib/utils";

// 目录一次显示的条数，内容多时点「显示更多」。
const pageSize = 200;

const maxEditBytes = 1 << 20;
const maxUploadBytes = 8 * 1024 ** 3;

// snapshotTime：快照的绝对时间，短到能放进一行：今天 10:08、11/02 10:08，不是今年的带年份。
export function snapshotTime(date: Date | undefined): string {
  if (!date) return "";
  const time = formatClock(date);
  if (date.toDateString() === new Date().toDateString()) return t.projectData.snapshots.today(time);
  return `${formatMonthDay(date)} ${time}`;
}

type Crumb = { label: string; onClick: () => void };

// Crumbs：面包屑。最后一级是当前位置，不能点。
export function Crumbs({ parts, current }: { parts: Crumb[]; current: string }) {
  return (
    <nav aria-label={t.projectData.files.pathLabel} className="flex min-h-8 min-w-0 flex-wrap items-center gap-x-2 wrap-anywhere">
      {parts.map((p, i) => (
        <Fragment key={i}>
          <button type="button" className="cursor-pointer rounded-sm text-muted-foreground outline-none hover:text-foreground focus-ring" onClick={p.onClick}>
            {p.label}
          </button>
          <span className="text-muted-foreground" aria-hidden>
            /
          </span>
        </Fragment>
      ))}
      <span className="font-medium" aria-current="page">
        {current}
      </span>
    </nav>
  );
}

type Props = {
  project: Project;
  container: Container;
  volume: string;
  label: string;
  // onClose：回到存储标签的列表。
  onClose: () => void;
  // unmount：这个卷能取消挂载时才有。
  unmount?: { onSelect: () => void; disabled?: boolean };
  // fileOps：容器所在的节点支持改名、复制、压缩解压、目录大小和断点续传（旧版本的节点不支持）。
  fileOps?: boolean;
  // direct：容器所在节点的直连下载状态，决定菜单里有没有复制下载链接、下载命令。
  direct?: DirectDownload;
};

export function VolumeFiles({ project, container, volume, label, onClose, unmount, fileOps = false, direct }: Props) {
  const m = t.projectData.files;
  const fm = t.fileManager;
  const queryClient = useQueryClient();
  const [path, setPath] = useState("");
  const [snapshot, setSnapshot] = useState("");
  const [creating, setCreating] = useState(false);
  const [dirName, setDirName] = useState("");
  // 点过「创建」以后才提示目录名为空。
  const [dirChecked, setDirChecked] = useState(false);
  const dirError = dirChecked && !dirName.trim() ? m.dirNameRequired : "";
  const [editing, setEditing] = useState<{ path: string; text: string } | null>(null);
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");
  const inputRef = useRef<HTMLInputElement>(null);
  const dirRef = useRef<HTMLInputElement>(null);
  const ref = { projectId: project.id, container: container.name, volume, snapshotId: snapshot };
  const base = { projectId: project.id, container: container.name, volume };
  const scope = `v:${project.id}/${container.name}/${volume}`;
  // 新功能只用于当前文件，快照里的只能浏览、下载、恢复。
  const ops = fileOps && !snapshot;

  const files = useQuery({
    queryKey: ["volume-files", project.id, container.name, volume, snapshot, path],
    queryFn: () => projectClient.listVolumeFiles({ ...ref, path }),
    retry: false,
  });
  const snapshots = useQuery({
    queryKey: ["snapshots", project.id, container.name, "files"],
    queryFn: () => projectClient.listSnapshots({ projectId: project.id, container: container.name }),
  });
  const choices = (snapshots.data?.snapshots ?? []).filter((s) => s.kind !== "version");
  const entries = files.data?.entries ?? [];
  const names = useMemo(() => entries.map((e) => e.name), [entries]);
  // 目录大小在列表出来以后再统计，不拖慢列表。
  const dirNames = entries.filter((e) => e.isDir && !e.isSymlink).map((e) => e.name);
  const dirSize = useDirSizes(["volume-dir-sizes", project.id, container.name, volume, path], dirNames, ops && !!files.data, (names, full, maxBytes, signal) =>
    projectClient.listVolumeDirSizes({ ...base, path, names, full, maxBytes: BigInt(maxBytes) }, { signal }),
  );
  const refresh = () => {
    queryClient.invalidateQueries({ queryKey: ["volume-files", project.id, container.name, volume] });
    queryClient.invalidateQueries({ queryKey: ["volume-dir-sizes", project.id, container.name, volume] });
    queryClient.invalidateQueries({ queryKey: ["volumes", project.id, container.name] });
  };
  const [shown, setShown] = useState(pageSize);
  useEffect(() => {
    setShown(pageSize);
    setError("");
  }, [path, snapshot]);
  // 从菜单打开时，菜单关闭后会把焦点还给按钮，所以稍后再聚焦。
  useEffect(() => {
    if (!creating) return;
    const id = setTimeout(() => dirRef.current?.focus(), 50);
    return () => clearTimeout(id);
  }, [creating]);
  const join = (name: string) => (path ? `${path}/${name}` : name);
  const parts = path ? path.split("/") : [];

  const fileURL = (p: string) => {
    const q = new URLSearchParams({ project: project.id, container: container.name, volume, path: p });
    if (snapshot) q.set("snapshot", snapshot);
    return `/api/volume-file?${q}`;
  };
  // 先确认能下载：浏览器直接打开出错的地址会离开面板，只显示一段 JSON。下载的方式见 components/download-links.tsx：
  // 经面板（签名链接）、直接从节点（HTTPS），或者打开下载命令（只有加密 HTTP 时）。
  const checkDownload = async (p: string) => {
    const res = await fetch(`${fileURL(p)}&check=1`, { headers: { "Accept-Language": locale } });
    if (!res.ok) throw new Error((await res.json().catch(() => null))?.message || `HTTP ${res.status}`);
  };
  const links = useDownloads({ direct, url: fileURL, check: checkDownload, onError: setError });
  // 特权容器的文件要先验证身份才能修改：面板拒绝时弹出验证框，验证后再操作一次。
  const needsElevation = (err: unknown) => {
    if (!isElevationRequired(err)) return false;
    void requireElevation(t.common.privilegedElevate);
    return true;
  };
  const uploadFailure = async (res: Response) => {
    const message = (await res.json().catch(() => null))?.message || t.common.errors.http(String(res.status));
    return responseNeedsElevation(res) ? new ElevationRequiredError(message) : new Error(message);
  };
  const download = (p: string) => {
    run(`download:${p}`, () => links.download(p));
  };

  // 操作前可选先做一份快照，改错了能找回来。
  const snapshotFirst = async () => {
    for await (const ev of projectClient.createSnapshot({ projectId: project.id, container: container.name })) {
      if (ev.event.case === "result" && !ev.event.value.success) throw new Error(ev.event.value.error || m.snapshotFailed);
    }
    queryClient.invalidateQueries({ queryKey: ["snapshots", project.id] });
  };

  // run 返回是否成功：失败时表单留着，错误显示在页面上。
  const run = async (key: string, fn: () => Promise<unknown>, done?: string) => {
    setBusy(key);
    setError("");
    try {
      await fn();
      if (done) toast.success(done);
      refresh();
      return true;
    } catch (err) {
      if (!needsElevation(err)) setError(errorMessage(err));
      return false;
    } finally {
      setBusy("");
    }
  };

  const adapter: FileOpsAdapter = {
    scope,
    join: (dir, name) => (dir ? `${dir}/${name}` : name),
    rename: (p, name) => projectClient.renameVolumeFile({ ...base, paths: [p], destDir: p.includes("/") ? p.slice(0, p.lastIndexOf("/")) : "", newName: name }),
    transfer: (paths, destDir, copy, o) => streamOp((copy ? projectClient.copyVolumeFiles : projectClient.moveVolumeFiles)({ ...base, paths, destDir, conflict: o.conflict }, { signal: o.signal }), o),
    compress: (paths, dest, format, o) => streamOp(projectClient.compressVolumeFiles({ ...base, paths, dest, format, conflict: o.conflict }, { signal: o.signal }), o),
    extract: (p, destDir, intoNewDir, o) => streamOp(projectClient.extractVolumeFile({ ...base, path: p, destDir, intoNewDir, conflict: o.conflict }, { signal: o.signal }), o),
    snapshotFirst: { label: m.snapshotFirst, run: snapshotFirst },
    onError: needsElevation,
  };
  const fops = useFileOps(adapter, { dir: path, entries, refresh, setError });
  const sel = useSelection(names, `${snapshot}|${path}`);
  const uploads = useUploads(scope);
  const target: UploadTarget = {
    url: (p, params) => `${fileURL(p)}&${new URLSearchParams(params)}`,
    fail: async (res) => {
      if (!responseNeedsElevation(res)) return undefined;
      const err = await uploadFailure(res);
      needsElevation(err);
      return err;
    },
  };

  const uploadFile = async (p: string, body: Blob) => {
    const res = await fetch(fileURL(p), { method: "POST", headers: { "X-Nagi-Upload": "1", "Accept-Language": locale }, body });
    if (!res.ok) throw await uploadFailure(res);
  };

  // upload：节点支持时分块上传（断点续传，不限大小）；旧版本的节点整个文件一次传，最大 8 GB。
  const upload = async (list: File[]) => {
    if (!ops) {
      const tooLarge = list.filter((f) => f.size > maxUploadBytes).map((f) => f.name);
      if (tooLarge.length > 0) {
        setError(m.tooLarge(t.common.list(tooLarge)));
        return;
      }
    }
    const taken = new Set(names);
    const clash = list.filter((f) => taken.has(f.name)).map((f) => f.name);
    let picked = list.map((file) => ({ file, name: file.name }));
    let first = false;
    if (clash.length > 0 && ops) {
      const answer = await fops.askConflict(clash);
      if (!answer) return;
      first = answer.checked;
      if (answer.choice === "skip") picked = picked.filter((x) => !taken.has(x.name));
      if (answer.choice === "rename") {
        picked = picked.map((x) => {
          if (!taken.has(x.name)) return x;
          const name = freeName(x.name, taken);
          taken.add(name);
          return { ...x, name };
        });
      }
    } else if (clash.length > 0) {
      const answer = await ask(m.overwriteConfirm(t.common.list(clash)), { action: m.overwrite, danger: true, check: m.snapshotFirst, checkDefault: true });
      if (!answer) return;
      first = answer.checked;
    }
    if (picked.length === 0) return;
    if (!ops) {
      await run(
        "upload",
        async () => {
          if (first) await snapshotFirst();
          await eachLimit(picked, uploadConcurrency, (x) => uploadFile(join(x.name), x.file));
        },
        m.uploaded(picked.length),
      );
      return;
    }
    if (first && !(await run("snapshot", snapshotFirst))) return;
    setError("");
    await uploads.queue.add(
      picked.map((x) => ({ file: x.file, path: join(x.name) })),
      target,
    );
    refresh();
  };

  const remove = async (e: VolumeFileEntry) => {
    const answer = await ask(m.deleteConfirm(e.name, e.isDir), { action: t.common.actions.delete, danger: true, check: m.snapshotFirst, checkDefault: true });
    if (!answer) return;
    await run(`del:${e.name}`, async () => {
      if (answer.checked) await snapshotFirst();
      await projectClient.deleteVolumeFile({ ...ref, snapshotId: "", path: join(e.name) });
    });
  };

  const removeSelected = async (list: string[]) => {
    const answer = await ask(fm.deleteMany(list.length), { action: t.common.actions.delete, danger: true, check: m.snapshotFirst, checkDefault: true });
    if (!answer) return;
    await run("del", async () => {
      if (answer.checked) await snapshotFirst();
      for (const n of list) await projectClient.deleteVolumeFile({ ...ref, snapshotId: "", path: join(n) });
    });
    sel.clear();
  };

  const restore = async (name: string) => {
    const answer = await ask(m.restoreConfirm(name), { action: m.restore, danger: true, check: m.snapshotFirst, checkDefault: true });
    if (!answer) return;
    await run(
      `restore:${name}`,
      async () => {
        if (answer.checked) await snapshotFirst();
        await projectClient.restoreVolumeFile({ ...ref, path: join(name) });
      },
      m.restored,
    );
  };

  const edit = async (e: VolumeFileEntry) => {
    await run(`edit:${e.name}`, async () => {
      const res = await fetch(fileURL(join(e.name)), { headers: { "Accept-Language": locale } });
      if (!res.ok) throw new Error((await res.json().catch(() => null))?.message || `HTTP ${res.status}`);
      const bytes = await res.arrayBuffer();
      if (new Uint8Array(bytes).includes(0)) throw new Error(m.binary);
      setEditing({ path: join(e.name), text: new TextDecoder().decode(bytes) });
    });
  };

  // 面包屑。guard：编辑页有未保存的修改时先确认。回到列表走路由，由 useUnsaved 拦截。
  const trail = (guard: (fn: () => void) => void = (fn) => fn(), dirs = parts): Crumb[] => [
    { label: m.storage, onClick: onClose },
    ...volumeCrumbs(label, dirs).map((c) => ({
      label: c.label,
      onClick: () =>
        guard(() => {
          setEditing(null);
          setPath(c.path);
        }),
    })),
  ];

  if (editing) {
    return (
      <EditFile
        key={editing.path}
        path={editing.path}
        initial={editing.text}
        trail={trail}
        busy={busy === "save"}
        error={error}
        onCancel={() => {
          setError("");
          setEditing(null);
        }}
        onSave={async (text) => {
          if (await run("save", () => uploadFile(editing.path, new Blob([text])), t.common.feedback.saved)) setEditing(null);
        }}
      />
    );
  }

  const crumbs = trail();
  const current = crumbs.pop();
  // 说明放进问号；手机上面包屑换成了标题栏，问号放到右边的工具栏里。
  const help = <HelpTip>{snapshot ? m.snapshotMode : `${m.description} ${m.symlinkHint}`}</HelpTip>;
  const closeCreate = () => {
    setDirName("");
    setDirChecked(false);
    setCreating(false);
  };
  const moreItems = [
    { label: m.newDir, onSelect: () => setCreating(true) },
    { label: m.downloadDir, onSelect: () => download(path) },
    ...links.items(path),
    ...(unmount ? [{ label: t.projectData.volumes.remove, danger: true, disabled: unmount.disabled, onSelect: unmount.onSelect }] : []),
  ];
  const selected = names.filter((n) => sel.selected.has(n));
  const bar = ops && selected.length > 0 ? "select" : ops && fops.clipboard ? "clip" : null;
  const working = !!busy || fops.busy;

  return (
    <section className="grid gap-4">
      <MobileBar
        back={() => (path ? setPath(parts.slice(0, -1).join("/")) : onClose())}
        title={path ? (current?.label ?? label) : label}
        right={snapshot ? undefined : <Menu ghost title={path ? (current?.label ?? label) : label} items={moreItems} />}
      />
      <header className="flex min-h-8 flex-wrap items-center justify-between gap-x-4 gap-y-2">
        <div className="flex min-w-0 items-center gap-2 max-md:hidden">
          <Crumbs parts={crumbs} current={current?.label ?? label} />
          {help}
        </div>
        <div className="flex flex-wrap items-center gap-2 max-md:w-full max-md:flex-nowrap">
          <Select
            aria-label={m.source}
            className="h-8 w-auto max-md:h-10 max-md:min-w-0 max-md:flex-1"
            value={snapshot || "live"}
            onChange={(e) => {
              setSnapshot(e.target.value === "live" ? "" : e.target.value);
              setPath("");
              closeCreate();
            }}
          >
            <option value="live">{m.live}</option>
            {choices.map((s) => (
              <option key={s.id} value={s.id}>
                {m.snapshotOption(snapshotTime(toDate(s.time)))}
              </option>
            ))}
          </Select>
          {snapshot ? (
            <Button variant="outline" onClick={() => download(path)}>
              {m.downloadDir}
            </Button>
          ) : (
            <>
              <Button variant="outline" disabled={busy === "upload"} onClick={() => inputRef.current?.click()}>
                {busy === "upload" && <Spinner />}
                {m.upload}
              </Button>
              <input
                ref={inputRef}
                type="file"
                multiple
                hidden
                onChange={(e) => {
                  // 先复制一份：清空 value 会让 FileList 也变空。
                  const list = [...(e.target.files ?? [])];
                  e.target.value = "";
                  if (list.length > 0) upload(list);
                }}
              />
              <div className="max-md:hidden">
                <Menu items={moreItems} />
              </div>
            </>
          )}
          <span className="flex md:hidden">{help}</span>
        </div>
      </header>

      {snapshots.error && <QueryError error={errorMessage(snapshots.error)} onRetry={() => snapshots.refetch()} />}

      <Collapse open={creating && !snapshot} gap={4}>
        {creating && !snapshot && (
          <form
            className="grid gap-2"
            onSubmit={(e) => {
              e.preventDefault();
              setDirChecked(true);
              const name = dirName.trim();
              if (!name) return;
              run("mkdir", () => projectClient.createVolumeDir({ ...ref, snapshotId: "", path: join(name) })).then((ok) => {
                if (ok) closeCreate();
              });
            }}
          >
            <div className="flex items-center gap-2">
              <Input
                ref={dirRef}
                aria-label={m.dirName}
                aria-invalid={!!dirError}
                aria-describedby={dirError ? "new-dir-error" : undefined}
                // 占位符写示例，字段名留给读屏（和节点文件一致）。
                placeholder="data"
                value={dirName}
                onChange={(e) => setDirName(e.target.value)}
                autoComplete="off"
                autoCapitalize="none"
                spellCheck={false}
                className="min-w-0 flex-1"
              />
              <Button type="submit" disabled={busy === "mkdir"}>
                {busy === "mkdir" && <Spinner />}
                {t.common.actions.create}
              </Button>
              <Button variant="ghost" onClick={closeCreate}>
                {t.common.actions.cancel}
              </Button>
            </div>
            {dirError && (
              <p id="new-dir-error" role="alert" className="leading-5 text-destructive">
                {dirError}
              </p>
            )}
          </form>
        )}
      </Collapse>

      {error && <Alert>{error}</Alert>}
      {ops && <PendingUploads scope={scope} dir={path} inDir={(p) => (p.includes("/") ? p.slice(0, p.lastIndexOf("/")) : "") === path} items={uploads.items} target={target} />}
      <UploadList queue={uploads.queue} items={uploads.items} />
      {fops.elements}
      <Collapse open={!!bar} gap={4}>
        {bar === "select" && (
          <SelectionBar
            count={selected.length}
            total={names.length}
            onAll={sel.setAll}
            onClear={sel.clear}
            actions={[
              { label: fm.copy, onSelect: () => (fops.copy(selected), sel.clear()) },
              { label: fm.cut, onSelect: () => (fops.cut(selected), sel.clear()) },
              { label: fm.compress, disabled: working, onSelect: () => fops.compress(selected) },
              { label: t.common.actions.delete, danger: true, disabled: working, onSelect: () => removeSelected(selected) },
            ]}
          />
        )}
        {bar === "clip" && fops.clipboard && <ClipboardBar clip={fops.clipboard} busy={fops.busy} disabled={!!busy} onPaste={fops.paste} />}
      </Collapse>

      {files.isPending ? (
        <RowsSkeleton />
      ) : files.error ? (
        <QueryError error={errorMessage(files.error)} onRetry={() => files.refetch()} />
      ) : entries.length === 0 ? (
        <EmptyRow
          action={
            snapshot ? undefined : (
              <Button variant="outline" disabled={busy === "upload"} onClick={() => inputRef.current?.click()}>
                {m.upload}
              </Button>
            )
          }
        >
          {m.empty}
        </EmptyRow>
      ) : (
        <List>
          {entries.slice(0, shown).map((e) => {
            const kind = e.isDir ? <Folder className="-mr-1" strokeWidth={2.25} /> : e.isSymlink ? <LinkIcon className="-mr-1" strokeWidth={2.25} /> : <File className="-mr-1" strokeWidth={2.25} />;
            return (
              <Row
                key={e.name}
                icon={
                  ops ? (
                    <span className="flex items-start gap-3">
                      <SelectBox name={e.name} checked={sel.selected.has(e.name)} onToggle={(range) => sel.toggle(e.name, range)} />
                      {kind}
                    </span>
                  ) : (
                    kind
                  )
                }
                title={
                  e.isDir ? (
                    <button type="button" className="min-w-0 cursor-pointer truncate rounded-sm text-left outline-none hover:underline focus-ring" onClick={() => setPath(join(e.name))}>
                      {e.name}
                    </button>
                  ) : (
                    <span className="truncate" title={e.isSymlink ? m.symlinkHint : undefined}>
                      {e.name}
                    </span>
                  )
                }
                cols={[
                  {
                    content: e.isSymlink ? "" : e.isDir ? ops && <DirSizeText {...dirSize(e.name)} /> : fmtBytes(Number(e.size)),
                    num: true,
                  },
                  { content: <span className="tabular-nums">{formatModified(toDate(e.modified))}</span> },
                ]}
                // 快照里一行两个按钮（下载、恢复），英文要 140 左右，操作列放宽；同一列表的各行同宽。
                // 能复制下载链接、命令时后面再加一个更多。
                actionsWidth={snapshot ? (links.available ? "w-48" : "w-40") : "w-28"}
                actions={
                  snapshot ? (
                    e.isSymlink ? null : (
                      <>
                        <Button variant="ghost" size="row" onClick={() => download(join(e.name))}>
                          {m.download}
                        </Button>
                        <Button variant="ghost" size="row" disabled={!!busy} onClick={() => restore(e.name)}>
                          {m.restore}
                        </Button>
                        {links.available && <RowMenu title={e.name} items={links.items(join(e.name))} />}
                      </>
                    )
                  ) : (
                    <RowMenu
                      title={e.name}
                      items={[
                        ...(e.isSymlink ? [] : [{ label: m.download, onSelect: () => download(join(e.name)) }, ...links.items(join(e.name))]),
                        ...(!e.isDir && !e.isSymlink && Number(e.size) <= maxEditBytes ? [{ label: t.common.actions.edit, disabled: working, onSelect: () => edit(e) }] : []),
                        ...(ops
                          ? [
                              { label: fm.rename, disabled: working, onSelect: () => fops.rename(e.name) },
                              ...(e.isSymlink ? [] : [{ label: fm.copy, onSelect: () => fops.copy([e.name]) }]),
                              { label: fm.cut, onSelect: () => fops.cut([e.name]) },
                              ...(e.isSymlink ? [] : [{ label: fm.compress, disabled: working, onSelect: () => fops.compress([e.name]) }]),
                              ...(!e.isDir && !e.isSymlink && isArchive(e.name) ? [{ label: fm.extract, disabled: working, onSelect: () => fops.extract(e.name) }] : []),
                            ]
                          : []),
                        { label: t.common.actions.delete, danger: true, disabled: working, onSelect: () => remove(e) },
                      ]}
                    />
                  )
                }
              />
            );
          })}
        </List>
      )}
      {entries.length > shown && (
        <div>
          <Button readOnlyOk variant="ghost" className="-ml-3" onClick={() => setShown(shown + pageSize)}>
            {m.showMore(entries.length - shown)}
          </Button>
        </div>
      )}
      {files.data?.truncated && <Notice tone="warning" title={m.truncated} />}
      {links.dialogs}
    </section>
  );
}

// EditFile：整页编辑一个小文本文件。有未保存的修改时，离开前确认。
function EditFile({
  path,
  initial,
  trail,
  busy,
  error,
  onCancel,
  onSave,
}: {
  path: string;
  initial: string;
  trail: (guard: (fn: () => void) => void, dirs: string[]) => Crumb[];
  busy: boolean;
  error: string;
  onCancel: () => void;
  onSave: (text: string) => void;
}) {
  const m = t.projectData.files;
  const [text, setText] = useState(initial);
  const dirty = useUnsaved(text);
  const guard = async (fn: () => void) => {
    if (dirty && !(await confirmAction(t.common.unsaved.confirm, { action: t.common.unsaved.leave, danger: true }))) return;
    fn();
  };
  const segments = path.split("/");
  const name = segments.pop() ?? path;
  return (
    <form
      id="edit-file"
      className="grid gap-4 max-md:-mb-12"
      onSubmit={(e) => {
        e.preventDefault();
        onSave(text);
      }}
    >
      <MobileBar
        left={
          <Button variant="ghost" className={mobileBarText} onClick={() => guard(onCancel)}>
            {t.common.actions.cancel}
          </Button>
        }
        title={name}
        right={
          <Button type="submit" form="edit-file" variant="ghost" className={cn(mobileBarText, "font-medium")} disabled={busy}>
            {busy && <Spinner />}
            {t.common.actions.save}
          </Button>
        }
      />
      <p className="leading-5 text-muted-foreground md:hidden">{m.editHint}</p>
      <header className="flex min-h-8 flex-wrap items-center justify-between gap-x-4 gap-y-2 max-md:hidden">
        <Crumbs parts={trail(guard, segments)} current={name} />
        <div className="flex flex-wrap items-center gap-2">
          <span className="text-muted-foreground max-md:hidden">{m.editHint}</span>
          <Button variant="outline" onClick={() => guard(onCancel)}>
            {t.common.actions.cancel}
          </Button>
          <Button type="submit" disabled={busy}>
            {busy && <Spinner />}
            {t.common.actions.save}
          </Button>
        </div>
      </header>
      {error && <Alert>{error}</Alert>}
      <Textarea aria-label={m.content} value={text} onChange={(e) => setText(e.target.value)} spellCheck={false} className="h-[600px] resize-none border-0 bg-muted p-3 font-mono text-[13px] leading-5 max-md:h-[calc(100dvh-7.75rem)] max-md:text-base max-md:leading-6" />
    </form>
  );
}
