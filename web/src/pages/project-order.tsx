import { createContext, useContext, useEffect, useMemo, useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { ChevronRight, GripVertical } from "lucide-react";
import { closestCenter, DndContext, KeyboardSensor, MeasuringStrategy, MouseSensor, pointerWithin, rectIntersection, TouchSensor, useDroppable, useSensor, useSensors, type CollisionDetection } from "@dnd-kit/core";
import { SortableContext, sortableKeyboardCoordinates, useSortable, verticalListSortingStrategy, type SortingStrategy } from "@dnd-kit/sortable";
import { CSS } from "@dnd-kit/utilities";
import { Collapse } from "@/components/ui";
import { authClient, errorMessage, nodeClient, projectClient } from "@/lib/api";
import { groupOfKey, layoutOrder, moveSection, moveTo, moveWithin, sameLayout, sectionOf, type Section } from "@/lib/reorder";
import { cn } from "@/lib/utils";
import { t } from "@/i18n";

// 项目页、节点页的排序：排序方式，以及「自定义」时分组和项目（节点）的顺序（拖动调整）。存在面板上，每个成员各自一份，
// 换浏览器、换设备都一样（见 docs/panel.md#分组和标签）。分组的标题行、拖动也在这里，两页共用。
// 项目（节点）的顺序是一份全局列表，分组内、筛选后都按它排，所以在哪一组里拖都只改这一份；拖到另一个分组时另外改它的分组。
// sort 为 "created" 是默认顺序：项目是最近创建在前，节点是加入时间。
export type ProjectSort = "created" | "name" | "custom";

type Saved = { sort: ProjectSort; groups: string[]; items: string[] };
// Moved：拖到了另一个分组的一项和它的新分组（"" 是未分组）。
type Moved = { id: string; group: string };

const orderQueryKey = ["projectOrder"];
const nodeOrderQueryKey = ["nodeOrder"];

const toSort = (s: string): ProjectSort => (s === "name" || s === "custom" ? s : "created");

// 以前只记在浏览器里（nagi.projects.order）：面板上还没有时搬过去，然后删掉。
const legacyKey = "nagi.projects.order";

function readLegacy(): Omit<Saved, "sort"> | undefined {
  try {
    const raw = localStorage.getItem(legacyKey);
    if (raw === null) return undefined;
    const v = JSON.parse(raw);
    const strings = (x: unknown) => (Array.isArray(x) ? x.filter((s): s is string => typeof s === "string" && s !== "") : []);
    return { groups: strings(v?.groups), items: strings(v?.projects) };
  } catch {
    return undefined;
  }
}

function dropLegacy() {
  try {
    localStorage.removeItem(legacyKey);
  } catch {
    // 删不了也没关系：面板上有了以后不再读它。
  }
}

// 排序由列表接口执行，保存成功后重新读取列表，不在渲染时重排（拖动松手到读回之间由 ReorderBoard 显示新的布局）。
// setGroup：把一项改到另一个分组（拖到别的分组时）。
function useOrder({
  queryKey,
  load,
  store,
  setGroup,
  listKey,
}: {
  queryKey: string[];
  load: () => Promise<Saved>;
  store: (o: Saved) => Promise<unknown>;
  setGroup: (id: string, group: string) => Promise<unknown>;
  listKey: string;
}) {
  const qc = useQueryClient();
  const query = useQuery({ queryKey, queryFn: load, staleTime: Infinity });
  const saved: Saved = query.data ?? { sort: "created", groups: [], items: [] };
  // 同一个 scope 的保存按顺序发出，连续拖动时后一次不会被前一次覆盖。先改分组：改不了（例如没有权限）就不保存顺序。
  // 成功后等列表读回来再结束，失败时提示原因并重新读取。
  const mutation = useMutation({
    scope: { id: queryKey[0] },
    mutationFn: async ({ order, moved }: { order: Saved; moved?: Moved }) => {
      if (moved) await setGroup(moved.id, moved.group);
      await store(order);
    },
    onSuccess: () => qc.invalidateQueries({ queryKey: [listKey] }),
    onError: (e) => {
      toast.error(errorMessage(e));
      qc.invalidateQueries({ queryKey });
      qc.invalidateQueries({ queryKey: [listKey] });
    },
  });
  const save = (next: Saved, moved?: Moved) => {
    qc.setQueryData(queryKey, next);
    return mutation.mutateAsync({ order: next, moved });
  };
  const setSort = (sort: ProjectSort) => {
    if (sort !== saved.sort) save({ ...saved, sort }).catch(() => {});
  };
  // commit：拖动松手后的布局。allIds、allGroups 是列表接口现在的顺序，只调换显示出来的那些所占的位置。
  const commit = (allIds: string[], allGroups: string[], layout: Section[], moved?: Moved) => save({ sort: "custom", ...layoutOrder(allIds, allGroups, layout) }, moved);
  return { sort: saved.sort, loaded: query.isSuccess && !mutation.isPending, data: query.data, save, setSort, commit };
}

export function useProjectOrder() {
  const o = useOrder({
    queryKey: orderQueryKey,
    load: async () => {
      const r = await authClient.getProjectOrder({});
      return { sort: toSort(r.sort), groups: r.groups, items: r.projects };
    },
    store: (o) => authClient.setProjectOrder({ sort: o.sort === "created" ? "" : o.sort, groups: o.groups, projects: o.items }),
    setGroup: (projectId, group) => projectClient.setProjectGroup({ projectId, group }),
    listKey: "projects",
  });
  useEffect(() => {
    if (!o.data) return;
    const legacy = readLegacy();
    if (!legacy) return;
    if (o.data.groups.length === 0 && o.data.items.length === 0 && (legacy.groups.length > 0 || legacy.items.length > 0)) {
      // 拖动过就是想按自定义顺序看。
      o.save({ ...o.data, ...legacy, sort: o.data.sort === "created" ? "custom" : o.data.sort }).catch(() => {});
    }
    dropLegacy();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [o.data]);
  return o;
}

// useNodeOrder：节点页的排序。默认按加入时间，没排过的节点（新加入的）放在最后。
export function useNodeOrder() {
  return useOrder({
    queryKey: nodeOrderQueryKey,
    load: async () => {
      const r = await authClient.getNodeOrder({});
      return { sort: toSort(r.sort), groups: r.groups, items: r.nodes };
    },
    store: (o) => authClient.setNodeOrder({ sort: o.sort === "created" ? "" : o.sort, groups: o.groups, nodes: o.items }),
    setGroup: (nodeId, group) => nodeClient.setNodeGroup({ nodeId, group }),
    listKey: "nodes",
  });
}

type Board = { enabled: boolean; strategy: SortingStrategy };
const BoardContext = createContext<Board>({ enabled: false, strategy: verticalListSortingStrategy });

// ReorderBoard：一页「调整顺序」的拖动，分组和其中的项目（节点）在同一个拖动范围里，可以把一项直接拖进另一个分组。
// layout 是列表接口现在显示的分段（见 lib/reorder.ts），children 按传回的分段渲染：拖动中和松手后到保存、
// 列表重新读回之间显示新的布局，所以松手后不会先回到原位；保存失败时回到列表接口的顺序，原因用 Toast 显示。
// moveGroupBlocked：不能改分组时（没有权限）的提示，这时只能在分组内拖动，拖到别的分组上松手时显示它。
// 鼠标移动 6 像素、触屏按住 250ms 才开始拖，所以点击和滚动不受影响；键盘用空格拿起和放下，方向键移动，Esc 取消
// （回车留给链接本身）。收起的分组不接收拖进来的项目。
export function ReorderBoard({
  layout,
  name,
  enabled,
  strategy,
  moveGroupBlocked,
  onCommit,
  children,
}: {
  layout: Section[];
  name: (id: string) => string;
  enabled: boolean;
  strategy: SortingStrategy;
  moveGroupBlocked?: string;
  onCommit: (layout: Section[], moved?: Moved) => Promise<unknown>;
  children: (sections: Section[]) => React.ReactNode;
}) {
  const sensors = useSensors(
    useSensor(MouseSensor, { activationConstraint: { distance: 6 } }),
    useSensor(TouchSensor, { activationConstraint: { delay: 250, tolerance: 6 } }),
    useSensor(KeyboardSensor, {
      coordinateGetter: sortableKeyboardCoordinates,
      keyboardCodes: { start: ["Space"], cancel: ["Escape"], end: ["Space", "Enter"] },
    }),
  );
  // draft：拖动中、以及松手后等保存的布局；为空时显示 layout。
  const [draft, setDraft] = useState<Section[] | null>(null);
  const shown = draft ?? layout;
  const current = useRef(shown);
  current.current = shown;
  const origin = useRef<string | undefined>(undefined);
  const blocked = useRef(false);
  const seq = useRef(0);
  const board = useMemo(() => ({ enabled, strategy }), [enabled, strategy]);
  const m = t.projects.reorder;

  // 拖分组时只和分组比；拖项目时先看指针在哪个分组里，再在那一组的项目里找最近的，空的分组就落在分组上。
  const collide: CollisionDetection = (args) => {
    const of = (type: string) => args.droppableContainers.filter((c) => c.data.current?.type === type);
    if (args.active.data.current?.type === "group") return closestCenter({ ...args, droppableContainers: of("group") });
    const home = sectionOf(current.current, String(args.active.id));
    const sections = of("section");
    const hit = sections.length > 0 ? (args.pointerCoordinates ? pointerWithin : rectIntersection)({ ...args, droppableContainers: sections }) : [];
    let key = (hit[0]?.data?.droppableContainer as { data: { current?: { key?: string } } } | undefined)?.data.current?.key ?? home;
    blocked.current = !!moveGroupBlocked && key !== home;
    if (blocked.current) key = home;
    const items = of("item").filter((c) => c.data.current?.sortable?.containerId === key && (c.rect.current?.width ?? 0) > 0);
    if (items.length === 0) return hit.filter((c) => c.id === `in:${key}`);
    return closestCenter({ ...args, droppableContainers: items });
  };

  return (
    <DndContext
      sensors={sensors}
      collisionDetection={collide}
      measuring={{ droppable: { strategy: MeasuringStrategy.Always } }}
      accessibility={{
        screenReaderInstructions: { draggable: m.instructions },
        announcements: {
          onDragStart: ({ active }) => m.picked(name(String(active.id))),
          onDragOver: ({ active, over }) => (over ? m.over(name(String(active.id)), name(String(over.data.current?.key ?? over.id))) : undefined),
          onDragEnd: ({ active }) => m.dropped(name(String(active.id))),
          onDragCancel: ({ active }) => m.cancelled(name(String(active.id))),
        },
      }}
      onDragStart={({ active }) => {
        blockNextClick();
        blocked.current = false;
        origin.current = sectionOf(current.current, String(active.id));
        setDraft(current.current);
      }}
      onDragOver={({ active, over }) => {
        if (!over || active.data.current?.type === "group") return;
        const id = String(active.id);
        const to = over.data.current?.type === "section" ? (over.data.current.key as string) : (over.data.current?.sortable?.containerId as string | undefined);
        if (!to || to === sectionOf(current.current, id)) return;
        // 落在另一组的某一项上：拖动的这一块中心过了那一项的中心就放在它后面。
        const r = active.rect.current.translated;
        const o = over.rect;
        const cx = r ? r.left + r.width / 2 : 0;
        const cy = r ? r.top + r.height / 2 : 0;
        const after = strategy === verticalListSortingStrategy ? cy > o.top + o.height / 2 : cy > o.top + o.height || (cy >= o.top && cx > o.left + o.width / 2);
        setDraft(moveTo(current.current, id, to, over.data.current?.type === "item" ? String(over.id) : undefined, after));
      }}
      onDragCancel={() => setDraft(null)}
      onDragEnd={({ active, over }) => {
        const id = String(active.id);
        let next = current.current;
        if (active.data.current?.type === "group") {
          if (over && over.data.current?.type === "group") next = moveSection(next, id, String(over.id));
        } else if (over?.data.current?.type === "item") {
          next = moveWithin(next, id, String(over.id));
        }
        // 不能改分组时松在别的分组上：不移动，说明原因。
        if (blocked.current && moveGroupBlocked) {
          toast.error(moveGroupBlocked);
          setDraft(null);
          return;
        }
        if (sameLayout(next, layout)) {
          setDraft(null);
          return;
        }
        // 和 dnd-kit 撤掉拖动位移在同一次渲染里换成新的布局，松手的这一块从松手处移到新位置，不经过原位。
        setDraft(next);
        const key = sectionOf(next, id);
        const group = key === origin.current || key === undefined ? undefined : groupOfKey(key);
        const n = ++seq.current;
        onCommit(next, group === undefined ? undefined : { id, group })
          .catch(() => {})
          .finally(() => {
            if (seq.current === n) setDraft(null);
          });
      }}
    >
      <SortableContext items={shown.filter((s) => s.key.startsWith("g:")).map((s) => s.key)} strategy={verticalListSortingStrategy} disabled={!enabled}>
        <BoardContext.Provider value={board}>{children(shown)}</BoardContext.Provider>
      </SortableContext>
    </DndContext>
  );
}

// ReorderList：一个分组里的项目（节点），按 section.ids 的顺序渲染 children。分组拖空时留一块虚线框，可以再拖回来。
export function ReorderList({ section, children }: { section: Section; children: React.ReactNode }) {
  const { enabled, strategy } = useContext(BoardContext);
  return (
    <SortableContext id={section.key} items={section.ids} strategy={strategy} disabled={!enabled}>
      {section.ids.length > 0 ? children : enabled && <div className="min-h-13 rounded-md outline-1 -outline-offset-1 outline-border outline-dashed" />}
    </SortableContext>
  );
}

// blockNextClick：拖完松手时浏览器还会补发一次点击。dnd-kit 在 document 上拦下它的传播，但没有取消默认行为：
// 落在按钮上没事，落在项目卡片（链接）上，界面的处理函数收不到，浏览器却照常打开链接（整页刷新）。
// 所以拖动期间在 window 上（比 document 更早）取消这次点击的默认行为，松手后一小会儿撤掉。
function blockNextClick() {
  const block = (e: MouseEvent) => e.preventDefault();
  const stop = () => {
    window.removeEventListener("mouseup", stop, true);
    window.removeEventListener("touchend", stop, true);
    window.removeEventListener("keyup", stop, true);
    setTimeout(() => window.removeEventListener("click", block, true), 250);
  };
  window.addEventListener("click", block, true);
  window.addEventListener("mouseup", stop, true);
  window.addEventListener("touchend", stop, true);
  window.addEventListener("keyup", stop, true);
}

// useReorderItem：ReorderBoard 里的一个元素（type 为 item 是项目或节点，group 是分组；fixed 的不能拖，也不接收）。ref 给整块元素，handle 给按住拖动的部分（项目卡片是整张卡片，分组是标题行）。
// 不用 dnd-kit 加的 role 和 tabIndex：卡片本身是链接、标题本身是按钮，焦点和角色保持原样。
export function useReorderItem(id: string, type: "item" | "group" = "item", fixed = false) {
  const { enabled } = useContext(BoardContext);
  const s = useSortable({ id, data: { type }, disabled: fixed ? { draggable: true, droppable: true } : undefined });
  const { role: _role, tabIndex: _tabIndex, ...attributes } = s.attributes;
  return {
    ref: s.setNodeRef,
    style: { transform: CSS.Translate.toString(s.transform), transition: s.transition } as React.CSSProperties,
    // handle 展开到按住拖动的元素上；它和 ref 不是同一个元素时，再把 handleRef 给它。
    handle: enabled && !fixed ? { ...attributes, ...s.listeners } : {},
    handleRef: s.setActivatorNodeRef,
    enabled: enabled && !fixed,
    dragging: s.isDragging,
  };
}

// useCollapsed：收起的分组，记在这个浏览器里（storageKey 每页一个）。
export function useCollapsed(storageKey: string) {
  const [collapsed, setCollapsed] = useState<string[]>(() => {
    try {
      const v = JSON.parse(localStorage.getItem(storageKey) ?? "[]");
      return Array.isArray(v) ? v.filter((x) => typeof x === "string") : [];
    } catch {
      return [];
    }
  });
  const toggle = (key: string) => {
    const next = collapsed.includes(key) ? collapsed.filter((k) => k !== key) : [...collapsed, key];
    setCollapsed(next);
    try {
      localStorage.setItem(storageKey, JSON.stringify(next));
    } catch {
      // 存不了就只在这次有效。
    }
  };
  return { collapsed, toggle };
}

// GroupSection：一个分组：标题行和里面的卡片（行）。调整顺序时按住标题行上下拖动调整分组的顺序；整个分组（展开时）也接收从别的分组拖进来的项目。
// 未分组（id 为 "-"）固定在最后，不能拖动。
export function GroupSection({ id, name, open, onToggle, children }: { id: string; name: string; open: boolean; onToggle: () => void; children: React.ReactNode }) {
  const r = useReorderItem(id, "group", id === "-");
  const { enabled } = useContext(BoardContext);
  const drop = useDroppable({ id: `in:${id}`, data: { type: "section", key: id }, disabled: !enabled || !open });
  return (
    <section
      ref={(el) => {
        r.ref(el);
        drop.setNodeRef(el);
      }}
      style={r.style}
      className={cn("min-w-0", r.dragging && "relative z-10 rounded-lg bg-background shadow-lg")}
    >
      <GroupHeader name={name} open={open} onToggle={onToggle} handle={r.handle} handleRef={r.handleRef} sortable={r.enabled} />
      {/* 展开、收起时高度和透明度一起过渡，下面的分组跟着移动（ui.md 的 Collapse）。间距放在里面，收起后不留空。 */}
      <Collapse open={open}>
        <div className="pt-2">{children}</div>
      </Collapse>
    </section>
  );
}

// GroupHeader：整行可点击的分组标题，名称在左、折叠箭头在最右。
function GroupHeader({
  name,
  open,
  onToggle,
  handle,
  handleRef,
  sortable,
}: {
  name: string;
  open: boolean;
  onToggle: () => void;
  handle?: React.HTMLAttributes<HTMLElement>;
  handleRef?: (el: HTMLElement | null) => void;
  sortable?: boolean;
}) {
  return (
    <button
      type="button"
      ref={handleRef}
      {...handle}
      aria-expanded={open}
      aria-label={open ? t.labels.collapse(name) : t.labels.expand(name)}
      className={cn(
        "flex min-h-9 w-full cursor-pointer items-center gap-2 rounded-md bg-transparent px-3 text-left outline-none hover:bg-accent focus-ring",
        sortable && "cursor-grab touch-manipulation active:cursor-grabbing",
      )}
      onClick={onToggle}
    >
      {sortable && <GripVertical className="size-4 shrink-0 text-muted-foreground" aria-hidden />}
      <span className="min-w-0 flex-1 truncate font-medium">{name}</span>
      <ChevronRight className={cn("size-4 shrink-0 text-muted-foreground transition-transform duration-240", open && "rotate-90")} />
    </button>
  );
}
