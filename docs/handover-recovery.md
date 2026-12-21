# 移交恢复接口

恢复页跟踪旧配置、目标配置和节点实际生效情况。确认按钮只提交行标识和版本，不能用来提交新配置，也不能确认需要单独授权的动作。

## 浏览器接口

接口在 `NodeService`；网页使用现有 `nodeClient`，类型从 `nagi/v1/api_pb` 导入。生成之前可以按下表和示例做 fixture。接口使用项目现有的 Connect 传输。

| 方法 | 请求 | 返回 |
| --- | --- | --- |
| `exportHandoverManifest` | `{ nodeIds }` | `HandoverManifest`。在旧面板独立导出，不换绑。 |
| `prepareHandover` | `{ manifest }` | `{ batchId, invite, expiresAt }`。新面板管理员验证来源并确认导入后签发绑定该批次的接入码；接入码仍可用于原「移交给其他面板」。 |
| `prepareHandover`（历史对账） | `{ manifest, reviewOnly: true }`，或 `{ reviewOnly: true, legacyNodeIds }` | `{ batchId }`，不发接入码、不下发旧值。没有可信清单时只能显示未知。 |
| `listHandoverBatches` | `{}` | `{ batches }`；摘要不返回 `items`。 |
| `getHandoverBatch` | `{ batchId }` | `{ batch }`；每次读取目标值、实际状态及等待依赖。 |
| `confirmHandoverItems` | `{ batchId, items: [{ itemId, revision }] }` | `{ results, batch }`。结果逐项对应，`outcome` 为 `confirmed`、`unchanged`、`stale`、`blocked` 或 `failed`；`error` 为可显示原因。 |

`HandoverBatch` 有 `id`、`sourcePanel`、`createdAt`、`items`、`reviewOnly`。`HandoverItem` 的 `id` 在批次内稳定，`revision` 是不可解释的对账版本。`nodeId`、`projectId`、`container`、`otherProjectId`、`routeName` 可链接到已有详情；`dependencyNodeIds` 是等待对象，`label` 和 `reason` 是展示文本。`source`、`target`、`effective` 为可选消息，缺整个消息不是默认值；`isolated` 也是可选，缺值不代表 `false`。不能用 `status` 自行推断行可勾选：以 `action === "confirm"` 为准，`action === "open"` 只导航，不代为授权。

`kind` 目前包括 `node`、`project`、`container`、`egress`、`project_link`、`route`、`backup`、`failover`、`witness`、`alert_policy`。节点名称随节点登记恢复；便携项目设置随 `project` 项恢复。`status` 为 `waiting`（依赖未满足）、`pending`（待确认）、`saved`（已入库）、`applied`（节点已接收）、`verified`（已核对实际结果）、`failed`、`unknown`、`conflict`（目标已有不同配置）或 `manual`（需另行授权）。新种类一律默认只读。没有运行证据的记录不会标成 `applied` 或 `verified`。

```json
{
  "batch": {
    "id": "move-sample",
    "sourcePanel": "old-panel-id",
    "items": [
      { "id": "node:n1", "revision": "r1", "kind": "node", "status": "pending", "action": "confirm", "nodeId": "n1", "source": { "isolated": false }, "target": { "summary": "已登记，待批准" } },
      { "id": "node:n2", "revision": "r2", "kind": "node", "status": "manual", "action": "open", "nodeId": "n2", "source": { "isolated": true }, "target": { "isolated": true }, "reason": "保留隔离，不纳入批量批准" },
      { "id": "egress:p1", "revision": "r3", "kind": "egress", "status": "saved", "projectId": "p1", "source": { "egress": { "mode": "block", "allow": ["192.168.1.20:5432"] } }, "target": { "egress": { "mode": "block", "allow": ["192.168.1.20:5432"] } }, "reason": "等待节点报告实际规则" },
      { "id": "project_link:p1:p2", "revision": "r4", "kind": "project_link", "status": "waiting", "projectId": "p1", "otherProjectId": "p2", "dependencyNodeIds": ["n3"], "reason": "另一端项目尚未重建" },
      { "id": "legacy:egress:p3", "revision": "r5", "kind": "egress", "status": "unknown", "projectId": "p3", "target": { "egress": { "mode": "log" } }, "reason": "没有可信旧值" }
    ]
  }
}
```

## 安全与重试

- 导出不含账号、令牌、渠道凭据、容器密钥或 raw compose。清单内会有节点名、项目名、映射和内网地址；只在两端管理员之间交接。导入界面应显示来源面板并提醒核对来源；文件上的名称本身不构成身份认证。接入码泄露者或节点自报不能写入旧隔离和策略。
- 实时批次最多 20 个节点，与接入码和旧面板单次移交上限一致。较大的历史核查批次最多 500 个节点，不签发邀请。导入要求密码级高权限确认；审计只保存操作、批次 ID 和数量，不保存清单内容、节点列表或接入码。
- 使用批次接入码时，源面板在换绑前核对所选节点和当前配置是否仍与清单一致。若已改动，请重新导出清单并在目标面板生成新接入码。普通接入码不绑定清单；两端都要升级才可使用这项检查。
- 只对本批次身份匹配、未隔离的节点提供批量批准，批准前检查策略保护条件。已隔离的节点不能借普通批准加入 mesh；解除隔离仍走节点页的独立身份确认。
- 接入后的新项目保留可信的旧拦截和放行配置；不能把目标较严配置降级，也不能覆盖已有项目。已存在对象、重连身份冲突、权限扩大、旧值缺失均需要单独处理。对项目互联，只有两端都证实从本批次重建、依赖齐全且没有冲突时才允许确认；不能把既有项目接进来。受批次管控的本机和跨节点入口都不会从节点缓存启用；恢复清单中已启用的映射仍走正常端口与能力检查。
- 备份目录的 `PendingHA.backupReplicaDirs` 由容器详情负责。缺 key 表示未知，空字符串表示使用默认目录，非空表示自定义父目录。恢复页跳到容器详情，不代为移动、删除或顶替，不复用该字段写入批次接口。
- 重试用相同确认接口。读最新批次，重新提交失败行的当前 `revision`；不要自动提交过时的 diff。已确认的同一意图重发返回 `unchanged`。服务端仍重新检查隔离、身份和依赖，不接受客户端传入动作。`saved` 与 `applied` 都不表示业务探测已经通过；没有运行证据时 `effective` 留空。
