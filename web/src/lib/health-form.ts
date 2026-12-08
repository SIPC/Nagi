// keepLegacyHealth：没有 health_mode 的旧配置，用户没改健康检查时原样保留旧写法（health_command 和原来的间隔），
// 生成的 compose 和以前一样，旧版本的节点也照常能用；改了方式或任何时间参数时返回 null，改用新写法。
// 旧配置没有命令时是继承，原来的间隔不生效（v0.37.6 只在有命令时写 healthcheck），但仍要原样保存：
// 当成新写法的继承会把它写进 compose，盖掉镜像自带的间隔。
export function keepLegacyHealth(
  initial: { healthMode?: number; healthCommand?: string; healthIntervalSeconds?: number } | undefined,
  s: { mode: string; command: string; interval: number; timeout: number; retries: number; start: number },
): { healthCommand: string; healthIntervalSeconds: number } | null {
  if (initial?.healthMode) return null;
  const shell = !!initial?.healthCommand?.trim();
  if (s.mode !== (shell ? "cmd-shell" : "inherit") || s.timeout || s.retries || s.start) return null;
  if (!shell && s.interval !== (initial?.healthIntervalSeconds ?? 0)) return null;
  return { healthCommand: shell ? s.command.trim() : "", healthIntervalSeconds: s.interval };
}
