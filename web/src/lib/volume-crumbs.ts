// 卷文件管理的面包屑「存储 / 卷名 / 目录」里卷和各级目录这几项（pages/volume-files.tsx）。
// 单个容器的卷用容器内路径做标题（例如 /data），面包屑的分隔符本身就是「/」，所以去掉开头的斜杠，
// 写成「存储 / data / attachments」，和节点文件页「根目录 / etc / nginx」一致。
// path 是点这一项要去的目录（相对卷根，卷根是 ""）。

export type VolumeCrumb = { label: string; path: string };

export function volumeCrumbs(label: string, dirs: string[]): VolumeCrumb[] {
  return [label.replace(/^\/+/, "") || label, ...dirs].map((text, i) => ({ label: text, path: dirs.slice(0, i).join("/") }));
}
