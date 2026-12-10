-- 按节点查容器（节点列表的容器数、节点每次上报时的 ListNodeContainers、ContainerDirOwner）不再扫全表。
-- 带上 project_id、position：ListNodeContainers 按它们排序，不用再临时排一遍。
-- 只加索引：回滚到旧版本时旧的面板照常读写（旧版本不认识更高的 user_version，跳过所有迁移）。
CREATE INDEX IF NOT EXISTS containers_node ON containers (node_id, project_id, position);
