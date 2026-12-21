# 开发规划

代码层面的约定：仓库结构、依赖库、各开发阶段的完成标准。整体开发顺序见 [README.md](README.md#开发顺序)。

## 基本信息

- Go module：`github.com/SIPC/nagi`
- 许可证：Apache-2.0
- Go 版本：1.26（见 `go.mod`）
- 运行平台：Linux（amd64 / arm64），以 systemd 服务运行

## 仓库结构

按角色划分：`server` 和 `agent` 互不引用。两边都要用的通用代码放在 `internal/pkg`，这里不放业务逻辑。

```
cmd/nagi/             入口，cobra 子命令
internal/
├── proto/            proto 定义及生成代码（面板、节点、浏览器共用）
├── pkg/              通用代码，不含业务逻辑
│   ├── tlsutil/      证书生成、公钥指纹
│   ├── db/           SQLite 打开、迁移
│   ├── tunnel/       TLS + yamux 连接、反向 gRPC
│   ├── alert/        告警发送（webhook、Telegram），面板和节点共用
│   ├── safehttp/     按别人给的网址发请求的 HTTP 客户端：只连允许的地址（防 SSRF）
│   ├── invite/       面板接入码的编码与解析
│   ├── lease/        顶替的租约投票（面板和节点共用）
│   └── mesh/         WireGuard mesh：收发层（直连 / UDP 中转 / TLS 中转）、进程内网络栈、MeshService
├── server/           面板（证书签发在 pkg/tlsutil）
│   ├── api/          Connect-RPC 接口、安装脚本、上传、webhook、终端
│   ├── auth/         登录、TOTP、安全入口
│   ├── nodes/        节点连接管理、上报、mesh、见证人
│   ├── projects/     项目和容器的数据、草稿与版本、部署编排、代理名单、从节点缓存拼回项目
│   ├── sealer/       面板主密钥加密
│   └── store/        面板数据库（sqlc）
└── agent/            节点：连接面板、信任列表、mesh、副本同步、顶替
    ├── project/      容器的部署与删除、配置缓存、项目内网和代理、版本文件、快照、端口映射、override 生成
    ├── compose/      调用 docker compose
    ├── docker/       Docker Engine API：状态、日志、终端、事件、网络、代理容器
    ├── proxy/        内嵌 Caddy
    ├── snapshot/     kopia
    ├── store/        节点数据库（nodestore）和项目数据库（projectstore），sqlc
    ├── metrics/      指标采集与存储
    └── alerts/       告警规则判断、发送、代发与补发
web/                  前端
```

## 依赖库

**后端**

| 用途 | 选择 | 说明 |
| --- | --- | --- |
| 命令行 | cobra | 子命令、帮助、补全；便于以后加重置密码、修改信任列表等本地命令 |
| 面板 ↔ 节点 | gRPC + hashicorp/yamux | 反向 gRPC，见 [control-plane.md](control-plane.md#接口设计) |
| 浏览器 ↔ 面板 | Connect-RPC（connectrpc.com/connect） | 与节点共用 proto |
| proto 工具链 | buf | 生成 Go 与 TypeScript 代码、检查不兼容的改动 |
| SQLite | modernc.org/sqlite + sqlc | 写 SQL，生成强类型 Go 代码；配合简单的迁移脚本 |
| Docker | `docker compose` 命令 + Docker Engine Go SDK | 部署、停止调用 compose 命令，与用户手动操作完全一致；状态、日志、终端、监控、事件用 Engine API |
| 解析 compose | compose-spec/compose-go | compose 官方的解析库，生成 override 前用它读懂用户的 compose |
| 反向代理 | Caddy（作为库内嵌）+ caddy-l4 | 见 [exposure.md](exposure.md) |
| 快照 | kopia（作为库内嵌） | 见 [snapshot.md](snapshot.md) |
| WireGuard | wireguard-go（用户态），自己实现底层收发 | 见 [mesh.md](mesh.md) |
| 日志 | 标准库 log/slog | |

**前端**

- Vite + React + TypeScript，纯静态输出，构建产物通过 `embed` 打包进二进制
- TanStack Router（类型安全路由）+ TanStack Query（接口缓存与刷新）
- Tailwind + shadcn/ui（源码在 `web/src/components/ui/`，基于 `radix-ui`），图表用 shadcn Charts（Recharts），字体用 MiSans（见 [ui.md](ui.md)），支持深浅色，适配移动端
- 接口客户端由 buf 从 proto 生成

## 本地开发

需要 Go、Node.js + pnpm、Docker（含 compose 插件）。

```bash
# 生成 proto 代码（Go 与 TypeScript），需要先 go install buf 和 protoc-gen-go / -go-grpc / -connect-go
buf generate

# 生成数据库代码（用 Docker 运行 sqlc，不需要本地安装）
docker run --rm -v "$PWD:/src" -w /src sqlc/sqlc generate

# 构建前端，产物会被打包进二进制
pnpm -C web install && pnpm -C web build

# 构建并运行（单机：面板 + 内嵌节点）
CGO_ENABLED=0 go build -o bin/nagi ./cmd/nagi
./bin/nagi server --data-dir .nagi-dev --port 28443
```

在没法监听 80/443 的开发机上（例如 Windows），可以加 `--no-proxy`，内嵌节点不启动 Caddy。

nagi 要静态编译（`CGO_ENABLED=0`）：项目内网的代理容器用空镜像，运行的是挂进去的 nagi 本身。不加参数编译的二进制约 110MB，其中约 40MB 是调试信息；发布构建（`-ldflags "-s -w"`）约 73MB。剩下的主要是 Go 运行时的函数表（约 28MB，和代码量成正比）以及 Caddy、kopia、SQLite、gVisor 等依赖的代码。Caddy 只引入 `internal/agent/proxy` 生成的配置实际用到的模块，不要改回引入 `modules/standard`（会多出约 8MB 用不到的模块：让 Caddy 充当证书机构的 ACME 服务端、模板、tracing 等；自动 HTTPS 用的 ACME 客户端在 caddytls 里，不受影响）。

前端开发时可以用 `pnpm -C web dev`，它会把接口请求转发到 `https://127.0.0.1:28443`（可用 `NAGI_PANEL` 环境变量修改），浏览器打开 `http://localhost:5173`。

界面规范见 [ui.md](ui.md)。改界面时别漏了各文档里写到的这些提示：

- 网络名默认由项目名生成（中文名要自己填）；改网络名时提示连接了本项目的项目要跟着改；"网络"页列出各容器在连接方看到的地址（[agent.md](agent.md#项目连接)）
- 不在快照范围内的 volume（`external` 或自定义 driver，接口里是容器的 `unmanaged_volumes`）和 `network_mode: host` 的服务（`host_network_services`）醒目提示（[agent.md](agent.md#部署方式)）
- 首页提醒开启两步验证；提醒单独备份面板主密钥文件（设置里的 `master_key_path`，见 [panel.md](panel.md)）
- 端口映射旁给出访问地址（节点列表里的 `address`，见 [exposure.md](exposure.md#端口映射)）；修改容器时对外端口在映射里改，不在容器配置里改
- 顶替和备份节点可以同时设置；选不了的节点（容器所在的、顶替节点、已有的备份节点）不出现在选项里；设了顶替时迁移、从备份节点恢复先说明要取消顶替（[failover.md](failover.md)）
- 版本文件已经不在了的版本标出不能回滚（[agent.md](agent.md#版本与回滚)）
- 面板自己的设置（账号安全、告警、接入码、面板的 mesh）放在单独的设置页，不和节点列表混在一起

### 在 Docker Desktop 里构建 Web 和 Android

Linux 宿主机需要 Bash、`flock` 和 Docker Desktop，不需要在宿主机运行 Node 或 Gradle。先在 `desktop-linux` 准备 `node:24.14.1`（Web）和 `golang:1.26.12`（Android）镜像。Android 还需要可供同架构 Linux 容器使用的 JDK 21、Android SDK 的 API 36 平台及构建工具，通过 `JAVA_HOME` 和 `ANDROID_HOME` 指定宿主机目录。如果 Debian OpenJDK 的配置通过绝对符号链接指向 `/etc/java-21-openjdk`，用 `NAGI_JAVA_CONFIG` 指定该配置在宿主机的目录。SDK 和 JDK 只读挂载；如果工作树的 `android/local.properties` 包含 `sdk.dir`，该路径也必须在容器中可用（SDK 挂载在 `/sdk`）。

```bash
bash scripts/docker-build.sh web
JAVA_HOME=/path/to/jdk-21 ANDROID_HOME=/path/to/android-sdk bash scripts/docker-build.sh android
```

脚本只使用 `desktop-linux`，用 `/tmp/nagi-desktop-linux-validation.lock` 与其他验证串行。每次仅启动一个容器，限制为 2 CPU、4 GiB 内存（不另给 swap）；Android 用 `--no-parallel --max-workers=1` 构建 debug APK 并运行 JVM 单元测试。镜像不在本地、共享锁被占用或无法落实限额时直接退出。首次填充依赖卷通常需要联网；缓存齐全后可加 `--offline`，脚本会断开容器网络。以前的宿主机缓存不会自动导入。

源码通过只读挂载进入容器，未提交的改动也会参与构建。Corepack、pnpm store 与 Gradle 依赖缓存跨工作树复用。Web 的 `node_modules` 和 Android 的项目缓存、编译目录及本地构建缓存各按工作树的实际路径分卷。宿主机上的 `web/node_modules` 只是挂载点，不能是符号链接；原有的目录内容不会被覆盖或导入。移动工作树会使用新的项目卷，旧卷不会自动回收。读取源码和 Android 工具链仍会经过文件共享，Web 每次仍会运行类型检查和 Vite 打包。

成功后，脚本会打印本次产物路径：`dist/docker/web.*/dist/` 或 `dist/docker/android.*/app-debug.apk`。每次导出到新目录，不会混入旧文件；若要编译内嵌前端的 Go 二进制，将对应 Web 产物同步到 `web/dist/`，并移除该目录中上一次构建留下的资源。这个脚本不替代发布流程。

## 提交

提交信息的第一行写成 `类型(范围): 摘要`，摘要用中文。

- **类型**：`feat` 新功能、`fix` 修复、`perf` 性能、`refactor` 重构、`test` 测试、`docs` 文档、`build` 构建、`ci` 持续集成、`chore` 其他。
- **范围**：改动所在的模块或功能，例如 `server`、`web`、`android`、`agent`、`mcp`、`spec`、`auth`、`backup`、`i18n`。跨多个模块时省略。
- **安全修复**：修复漏洞（包括审查发现的问题）一律只写一行 `fix: 修复已知漏洞，提升安全性`，不写范围、审查编号和正文，不透露漏洞的位置、成因和利用方式。几处漏洞一起修时也只写这一行。

摘要的写法：

- 用书面语，不用口语。避免「马上」「小改」「弄」「搞」「一下」「看不到的」「能测到它」这类说法。
- 以动词开头，写改了什么：新功能用「新增」「支持」，修复用「修复……的问题」或直接写修正后的行为，其他用「移除」「调整」「优化」「限制」等。
- 一次提交只做一件事。几件无关的改动分开提交，不用分号或冒号罗列。
- 只写结果，不写实现过程和原因。需要说明时写在正文里。
- 不超过 50 个字，句末不加句号，不用感叹号和表情。

正文可省略。需要时空一行再写，每条一句，同样用书面语。合并提交保留默认的 `Merge branch '<分支>'`。

| 不要这样写 | 改为 |
| --- | --- |
| `fix(web): 角色的权限勾选不再套一层滚动` | `fix(web): 移除角色权限列表的嵌套滚动` |
| `fix(backup): 点「立即同步」「停止同步」后界面马上显示状态` | `fix(backup): 立即同步和停止同步后即时更新状态` |
| `fix(server): 看不到的节点上的容器监控、审计参数里的节点 ID` | `fix(server): 隐藏无权访问节点的容器监控和审计节点 ID` |
| `fix(server): 吊销列表的三处小改：复查通知的测试能测到它，……` | 拆成三条，例如 `test(server): 补充吊销列表复查通知的测试` |
| `feat(android): 动效、本机缓存、扫码跟踪和添加流程打磨` | `feat(android): 新增本地缓存`、`feat(android): 优化扫码和添加流程` |

## 发布

版本号从 v0.1.0 开始，按语义化版本号（`v<主>.<次>.<修订>`）打标签：修复问题加修订号，新增功能加次版本号。正式版之前先发预发布版（`v<主>.<次>.<修订>-pre.<序号>`，见[预发布版本](#预发布版本)）。`nagi version` 和面板显示的版本就是标签名，本地构建显示 `dev`。

从 v0.1.0 起，已安装的面板和节点会直接升级到新版本，改动要兼容已有数据：

- 数据库只新增迁移脚本，不修改已发布的迁移。
- 面板和节点可能暂时不是同一版本（面板先升级，节点随后在界面上升级），proto 只新增字段，不删除、不改编号。
- 节点上缓存的配置、状态文件要能被新版本读取。

发版前先在 `CHANGELOG.md` 和 `CHANGELOG.en.md` 顶部写好这个版本的说明（`## v<版本>`，写法见下），提交后再打标签：Release 的正文由 `scripts/release-notes.sh` 从 `CHANGELOG.md` 取，两份都作为发布文件上传，面板的「关于」按界面语言显示（见 [panel.md](panel.md#更新面板)），哪一份没写都会发布失败。之后修改 `CHANGELOG.md`，`release-notes.yml` 会把改动同步到已发布的 Release。

更新日志参考 Apple 的更新说明，面向用户，简短正式：

- 按「新功能」「改进」「修复」「行为变更」「升级说明」分组，没有内容的组不写。英文分别是 New features、Improvements、Fixes、Behavior changes、Upgrade notes，条目和中文一一对应，界面名称用英文界面里的文字。
- 每条一到两句，写用户能做什么、有什么变化，不写实现方式、内部字段和设计理由。细节放在文档里。
- 用书面语，句子完整，句末加句号。不用口语，不用加粗小标题，不分多级列表，括号只用于必要的限定（例如「仅限管理员」）。
- 用「支持」「新增」「修复」「移至」等动词开头，例如「支持删除快照。」「修复面板重启后 MCP 客户端无法获取工具列表的问题。」
- 升级说明只写用户需要做的事，例如「需将节点升级到 v0.14.1。」
- 漏洞修复不逐条列出，在「修复」里只写一条「修复已知漏洞，提升安全性。」，英文写「Fixed known vulnerabilities and improved security.」，不透露漏洞的位置、成因和利用方式。
- 预发布版的写法见[预发布版本](#预发布版本)。

提交更新日志后，main 和标签一起推送（`git push origin main v<版本>`），不用等 main 上的 CI：推送 `v*` 标签时，`.github/workflows/release.yml` 自己运行 `go test ./...` 和 govulncheck（`scripts/vulncheck.sh`：代码会调用到的漏洞都算失败，只放过脚本里列出的、暂时没有修复版本的几个，有了修复版本也失败），构建前端，取最新的证明证书吊销列表放进面板（`scripts/attestation-status.sh`，见 [android.md](android.md#吊销列表)），编译 `nagi-linux-amd64`、`nagi-linux-arm64`（`-s -w`，`main.version` 为标签名），连同 `scripts/install.sh`、`scripts/uninstall.sh`、`SHA256SUMS` 和两份更新日志上传到 GitHub Release。

同一个流程里的 `android` 任务编译安卓 App（见 [android.md](android.md)），和面板同一个版本号，产出 `nagi-android.apk`，加进 `SHA256SUMS` 一起上传，签名证书的 SHA-256 写在发布正文末尾。App 的自动更新从 `releases/latest/download/nagi-android.apk` 下载，文件名不要改。

- **版本号**：`-PnagiVersion=<标签名>`，`versionName` 是去掉 `v` 的版本号，`versionCode` 是 (主版本 × 1000000 + 次版本 × 1000 + 修订号) × 100，正式版加 99，预发布版 `-pre.N` 加 N（见[预发布版本](#预发布版本)）。本地编译是 `dev`。
- **混淆和压缩**：release 构建开启 R8 的代码裁剪和混淆（`isMinifyEnabled`）和资源裁剪（`isShrinkResources`），规则在 `android/app/proguard-rules.pro`。
- **签名**：用仓库 Secrets 里的签名密钥（`NAGI_KEYSTORE_BASE64` 是密钥库文件的 base64，`NAGI_KEYSTORE_PASSWORD`、`NAGI_KEY_ALIAS`、`NAGI_KEY_PASSWORD`），解出到临时文件、用完删除。签名密钥一旦发布就不能换：换了以后已安装的 App 无法升级，只能卸载重装，所以密钥库要另外备份。
- **失败时**：没配签名密钥时跳过这一步（不发未签名的包），面板照常发布。配了签名密钥时 App 编译失败整个发布就停下（App 的自动更新要找这个版本的 APK），修好后重新运行流程。
- **日常构建**：`.github/workflows/android.yml` 在 `main` 上 `android/` 或 proto 有改动时编译 debug 包、跑单元测试。

`scripts/install.sh` 是面板的一键安装脚本，从 `releases/latest/download/`（或 `--version` 指定的版本、`--channel pre` 时发布列表里最新的版本、`--download-url` 指定的镜像）下载上述文件并校验 SHA-256，安装到 `/usr/local/bin/nagi`，写入 systemd 服务 `nagi-server` 并启动，然后从日志中取出面板地址、公钥指纹和初始化链接。文件名是脚本和发布流程之间的约定，改名时两边一起改。

节点安装脚本（面板生成的 `/install.sh`）和面板上节点的一键升级也从 GitHub Release 下载同样的文件（和面板同一版本，地址见 `internal/pkg/release`），面板不提供二进制。本地编译的面板（`dev`）加入的节点会装上最新发布的版本；要在测试环境里用本地编译的 nagi，把 `nagi-linux-<架构>` 和对应的 `SHA256SUMS`（要看「关于」里的更新日志，再放上两份更新日志）放到一个 HTTP 目录下，安装命令加 `--download-url <该地址>`。

面板安装脚本的其他要点：

- 用了 `--download-url` 时把地址记在 `<数据目录>/panel/download-url`，面板一键更新时也从这里下载（见 [panel.md](panel.md#更新面板)）。
- 检测到中国大陆网络时经 GitHub 加速代理下载文件，安装脚本的校验值必须直连官方取得，失败即停止；compose 的备用下载固定 v2.40.3 并校验官方 `.sha256`，Docker 安装脚本不经代理回退。显式 `--download-url` 则由用户信任该镜像。用上的代理记在 `<数据目录>/panel/github-proxy`，一键更新先经它下载，不行再换别的地址（更新的既有信任策略见 [panel.md](panel.md#更新面板)，安装见 [guide/install.md](guide/install.md#中国大陆服务器)）。代理列表 `GH_PROXIES` 和 Docker Hub 镜像加速地址 `REGISTRY_MIRRORS` 在 Go 里各有一份（`release.GitHubProxies`、`api.DefaultRegistryMirrors`），改动时一起改，`TestInstallConstants` 会检查。
- 已安装时再次执行即为升级，只更换二进制并重启；端口、数据目录、是否带内嵌节点不允许在升级时修改（已加入的节点按原端口连接面板）。
- 环境变量 `NAGI_STANDBY`（`curl … | NAGI_STANDBY=<配对码> sh`，以 root 执行）安装备用面板；旧的 `--standby <配对码>` 仍然接受，但会提示配对码出现在进程参数里，建议改用环境变量。配对码写进只有 root 能读的 `<数据目录>/standby.env`（先删掉原有的文件再以 0600 新建），服务配置用 `EnvironmentFile` 引用它，面板从环境变量 `NAGI_STANDBY` 读到，不出现在进程参数和服务配置里；配对成功（数据目录出现 `panel/paired`）后删掉这个文件，并从服务配置中去掉；安装出错退出时，还没配上对就停下面板、删掉这个文件。要装的 nagi 低于 v0.35.0 时停下（旧版本不读 `NAGI_STANDBY`，会在空的数据目录里装成一个新的主面板），提示改用该版本的安装脚本或更新镜像：`--version` 指定的版本在下载前检查，镜像在下载后按下载到的版本检查。
- 本机已有节点（`nagi-agent` 服务）时拒绝安装带内嵌节点的面板；只装面板时需 `--no-agent` 并使用另一个数据目录。
- 带内嵌节点时确保 Docker 和 compose 插件可用，没有就自动安装；安装后把 nagi 注册为命令（`/usr/bin/nagi` 链接、bash 补全）。这些函数和节点安装脚本共用，源头是 `internal/server/api/install.go` 的 `sharedScript`，改动时两边一起改，`go test ./internal/server/api` 会检查。
- 没有 systemd 时只安装二进制，并打印需要自行运行的命令。

`scripts/uninstall.sh` 是面板和节点通用的卸载脚本。安装脚本或节点运行时新增了东西（服务、文件、容器标签、网络、镜像），要同步更新它：

- 默认：停止并删除 `nagi-server`、`nagi-agent` 服务，删除 `/usr/local/bin/nagi`、`/usr/bin/nagi` 链接和 bash 补全，删除代理容器（`nagi.link` 标签）和它们的镜像 `nagi-link:empty`。
- `--purge`：另外按 `nagi.project` 标签删除项目容器及其 compose 网络和 volume 对象、项目内网，以及服务配置里 `--data-dir` 指向的数据目录。
- 容器目录（含运行数据和快照）任何情况下都不删，只列出位置；Docker 和 `/etc/docker/daemon.json` 不动。

### 预发布版本

正式版之前先发预发布版，在自己的机器上运行一段时间，没有问题再发同号的正式版。先读的实现在 `internal/pkg/release`（版本比较、渠道）和 `internal/server/api/channels.go`（面板和节点的渠道）。

**版本号**：`v<主>.<次>.<修订>-pre.<序号>`，例如 `v0.38.0-pre.1`、`v0.38.0-pre.2`，最后发 `v0.38.0`。序号从 1 开始，最大 98（安卓 App 的 `versionCode` 给每个修订号留了 100 个位置），没有前导 0。其他写法（`-rc.1`、`-beta`、构建信息）不发布，`release.yml` 的 `tag` 任务用 `scripts/release-tag.sh` 检查。

**比较**：按语义化版本号（`release.Older`、`web/src/pages/update.tsx` 的 `isOlder`、安装脚本的 `newest_version`，三处一致）：先比主、次、修订号；相同时预发布版早于正式版（`v0.38.0-pre.2 < v0.38.0`）；两个预发布版逐段比较，数字段按数值（`pre.2 < pre.10`）。所以从预发布版可以一键升级到同号正式版，`v0.37.0` 的节点也能升级到 `v0.38.0-pre.1`。

**同一版本号不重新发布**：面板和节点按版本号判断要不要更新，同号的新包装不上（v0.37.0 重新发布时就是这样）。`tag` 任务发现 GitHub 上已经有同名 Release 时停下，查询失败也停下；要修正就发下一个序号或修订号。

**发布流程**：和正式版完全一样（测试、govulncheck、两个架构的编译、签名的安卓 App、`SHA256SUMS`、两份更新日志），只是 GitHub 上标成 prerelease、不设为 latest（`make_latest: false`）：`releases/latest` 和它的下载地址仍然指向上一个正式版，正式版渠道的面板、节点和不带参数的安装脚本都看不到预发布版。

**更新渠道**：面板和每个节点各有一个，正式版（`stable`，默认）或预发布（`pre`）。

- **面板**：「设置 → 关于」的「更新渠道」，只有管理员能改（`SettingsService.SetPanelUpdateChannel`），记入审计。存在 settings 表的 `update_channel`，每个面板自己一份，不随备用面板同步（`standby.LocalSettings`）：主、备用面板分别选、分别更新。正式版渠道查 `releases/latest` 的重定向；预发布渠道读发布列表 `releases.atom`（最近的十几个版本，含预发布版，同样不占 GitHub API 的限额），取版本号最大、已经发布的一个，正式版发布后也会更新到正式版。发布列表也列出没有 Release 的标签（推了标签、发布流程失败的版本）：从大到小查 `releases/download/<版本>/SHA256SUMS`，404 就跳过，退回到下一个已经发布的版本；查不了（其他错误）时当作查询失败，不退回旧版本。查到的版本不属于当前渠道时当作查询失败（经加速代理查到的结果由代理决定）。改渠道后清掉缓存的最新版本，下次检查按新渠道查。
- **节点**：节点「设置」里的「更新渠道」，要「节点管理」权限（`NodeService.SetNodeUpdateChannel`），记入审计。存在 settings 表的 `node_update_channel:<节点 ID>`，随备用面板同步；节点离线也能改，节点本身不知道自己的渠道。移除节点时删掉，重新加入时回到正式版。面板自带的节点随面板更新，没有自己的渠道。见证人是节点时同样按这台节点的渠道处理；见证人是面板时随面板。
- **节点升级的目标**仍然是面板正在运行的版本，渠道只决定能不能升级（`nodeUpgradeTarget`）：面板是正式版时所有节点都能升级到它；面板是预发布版时只有预发布渠道的节点能升级，正式版渠道的节点留在原来的正式版。单个升级（`UpgradeNode`）、批量升级（`UpgradeAllNodes`，可以用 `channel` 只升级某个渠道的节点）、MCP 的 `upgrade_nodes` 都在面板上按这条规则判断，排队的节点开始下载前再核对一次（期间渠道改回正式版就不升级），请求和界面都绕不过去。`ListNodes` 返回每个节点的 `update_channel` 和 `upgrade_target`。

**面板是预发布版、节点是正式版**：这是预发布渠道的常见用法（先只升级面板和少数节点观察），兼容范围按现有规则：

- 面板兼容比自己旧一个次版本的节点（见 [control-plane.md](control-plane.md) 的「版本兼容」）。`v0.38.0-pre.N` 的面板必须能正常管理 `v0.37.x` 的节点：查看、部署、快照、顶替、见证、升级到同号正式版。这是发预发布版前的必要检查，发版测试流程要覆盖。
- 新功能需要新节点时，按已有做法在界面上提示「节点版本过低」，不能让旧节点出错。proto 只新增字段，数据库只新增迁移。
- 预发布版之间（`pre.1` 到 `pre.2`）可以改预发布版新增的内容，已发布正式版的数据和接口不能改：正式版渠道的节点和备用面板可能一直停在上一个正式版。
- 预发布版的面板加入的新节点：节点安装脚本下载面板的版本，所以新节点也是预发布版，记得把它的渠道改为「预发布」，否则它不会被一键升级到之后的预发布版（能升级到下一个正式版）。
- 面板不会退回正式版：预发布版的面板改回正式版渠道后，要等下一个正式版（同号或更新）才有更新；要立刻回到旧版本，用安装脚本 `--version` 并恢复备份的数据库（和正式版一样，新版本启动时会迁移数据库；恢复的前提和步骤见 [panel.md](panel.md#从备份恢复)）。

**安装脚本**：默认装最新的正式版。`--channel pre`（或环境变量 `NAGI_CHANNEL=pre`）装发布列表里版本号最大、已经发布的版本（没有发布文件的标签跳过，规则同面板），`--version vX.Y.Z-pre.N` 装指定版本，`--version` 优先。取不到发布列表时停下，不退回正式版。渠道参数只决定这次装哪个版本，之后一键更新的渠道在面板上选。

**安卓 App**：预发布版也编译、签名和上传 `nagi-android.apk`，和正式版同一个签名。App 现在没有自动更新，用户手动安装。`versionCode` 是 (主 × 1000000 + 次 × 1000 + 修订) × 100，正式版加 99，`-pre.N` 加 N，所以 `pre.1 < pre.2 < 正式版`，装了预发布版的手机能直接装上同号正式版；v0.37.0 及以前按旧公式算出的值都比它小，已安装的 App 照常升级。以后做 App 的自动更新时，只跟随 `releases/latest`（正式版），不提示预发布版。

**更新日志**：每个预发布版在 `CHANGELOG.md`、`CHANGELOG.en.md` 顶部写自己的 `## v0.38.0-pre.N`，只写比上一个预发布版新增的改动，写法和正式版相同；第一个预发布版可以在开头用一句提示说明这是预发布版。发正式版时写完整的 `## v0.38.0`，汇总各预发布版的条目（用户从上一个正式版直接升级时只看这一节），预发布版的小节保留在它下面。`scripts/release-notes.sh` 按标签取对应的小节；预发布版的 Release 正文末尾写安装这个版本的命令（`--version`），不写 `releases/latest` 的命令。面板「关于」里的更新日志：更新到预发布版时列出之间的各预发布版，更新到正式版时只列正式版的小节（`release.Sections`）。`release-notes.yml` 照常同步预发布版的正文。

## 改为项目在面板、容器分节点

2026-10 改了项目模型（见 [README.md](README.md#核心概念)）：项目存在面板上，容器各自指定节点；同一项目的容器跨节点互通；项目之间单独连接；顶替、迁移、备份、快照按容器；只保留面板移交。当时还没有发布，不需要兼容旧数据和旧接口。按下面的顺序分步改，每一步都在界面上实际操作验证后再进行下一步：

1. **项目数据搬到面板**（已完成）：面板数据库加项目、容器、草稿、版本记录、部署记录、端口映射；草稿、部署、回滚、回到某次部署、删除改由面板指挥，节点只按下发的配置执行，并把配置缓存在 `node.db`。节点上去掉 `project.db` 和项目目录，改为容器目录；节点加"项目根目录"设置。这一步所有容器还在同一个节点上，跑通创建、部署、回滚、端口映射、上传、git、日志、终端、镜像更新。
2. **容器分节点**（已完成）：添加容器时选节点；项目内网的跨节点部分（代理名单由面板下发，代理连接时按"所在节点 → 顶替节点"查找）；去掉"关闭项目内网"。面板在每次节点上报后给各节点重算代理计划（`LinkPlan`，端口取节点上报的声明端口加项目设置的内部端口），变了才经 `SetLinks` 下发，节点存在 `links.pb`；候选节点目前只有所在节点，顶替节点在第 5 步加入。
3. **项目连接**（已完成）：网络名在面板上唯一；连接、断开两个项目；去掉节点上的共享网络和它的跨节点连接。连接存在面板的 `project_links` 表里，代理计划里为已连接项目的每个容器放"容器.网络名"的代理（对方在本节点上时直接转发）；连接、添加容器组、改网络名时检查撞名。
4. **按容器的快照、备份节点和迁移**（已完成）：每个容器一个 kopia 仓库；快照、恢复、同步、在备份节点上恢复、迁移、重新部署到其他节点都按容器；副本只带数据，配置由面板下发；去掉"副本特权配置"检查。备份节点写在下发给源节点的 `ContainerSpec.backup` 里，同步状态随容器状态上报；迁移、从备份节点恢复、重新部署到其他节点由面板按顺序指挥节点；原节点回来时，面板在它上报后让它停止已换到别处的容器（`DeleteContainer` 带 `retire`，目录改名保留；逐个处理，每个都在调用节点之前按当时的记录核对，核对时拿项目锁、调用时不拿；请求带上节点上报的修订号 `revision`，节点上缓存的比它新时拒绝）。界面在容器页的"数据"标签页。
5. **按容器的顶替和自动切回**（已完成）：租约按容器，同一对节点之间的续约合并发送（`MeshService.LeaseVotes`：发给同一个成员的投票等 30 毫秒一起发；续约时间对齐到 1/3 租约时长的整数倍，同样租约时长的容器在同一秒续约）。设置、取消、更换见证人、确认顶替在容器页的"数据"标签页；节点把参与的顶替状态随上报一起发给面板，面板据此更新容器的所在节点、补推热备的配置。
6. **面板丢失和移交**（已完成）：节点连上新面板时上报配置缓存，面板据此拼回项目；移交按整个项目检查节点，见证人先换成新面板；去掉共同管理。实现：面板发现节点上报了不知道的容器时调用 `GetCache` 拼回；移交改为一次提交一组节点（`HandoverNodes`），按项目相关的所有节点检查；新面板在节点上报时把见证人是别的面板的顶替换成自己；节点在新面板批准之前保留旧的 mesh 成员列表。
7. **界面**（已完成）：项目页的容器列表加"节点"列，添加容器选节点；容器页的"数据"标签页列出这个容器的快照、备份节点、顶替、迁移（最初放在项目的"数据"标签页，2026-10 界面改版时移到容器页）；"网络"标签页改为端口映射加项目连接；节点页去掉共享网络。最后在测试环境里按真实用户把跨节点通信、顶替、自动切回、迁移、面板丢失后恢复都走一遍。另外加了：移交时按项目勾选（自动带上相关节点）、节点页的"副本"标签（列出本节点保存的副本，没有容器使用的可以删除）。

## 主备面板

2026-10 加主备面板（见 [standby.md](standby.md)）。分步做，每一步在界面上实际操作验证：

1. **配对和同步**（已完成）：主面板生成配对码，`NAGI_STANDBY=<配对码> nagi server` 配对（主密钥、CA、数据库），主面板变化后几秒内把数据库快照发给备用面板，保留各自的本地设置和会话；设置页列出备用面板和同步状态，可以移除。
2. **节点连接备用面板和任期**（已完成）：主面板把备用面板加进节点的信任列表；面板连上节点时带上任期和主备身份，节点只执行任期最大的主面板发来的修改；备用面板的接口拒绝修改，界面只读。
3. **提升和降级**（已完成）：备用面板手动提升（任期加一，通知节点，其他备用面板改为从它同步，见证人换成它）；旧主面板回来发现任期落后自动降为备用。最后在测试环境里走一遍：配对、主面板改东西备用面板看到、停掉主面板、提升、继续修改和部署、旧主面板回来降为备用。

## 后续计划

### 节点访问：终端和文件（已完成）

设计见 [node-access.md](node-access.md)。分步做，每一步在界面上实际操作验证：

1. **补权限**（已完成）：操作员不能保存带特权的 compose，也不能把容器目录放到项目根目录以外；容器终端的打开记入活动记录。
2. **节点终端**（已完成）：高权限确认、节点终端、活动记录和告警、节点本地开关。验证：管理员能用，操作员、只读账号和备用面板被拒绝；踢掉会话后 30 秒内断开；`cat` 大文件不影响节点心跳；节点本地关闭后面板打不开；systemd 下重启节点不杀 `tmux`。
3. **只读文件**（已完成）：浏览、下载、路径规则。验证：禁止访问的路径打不开，符号链接逃不出规则。
4. **写文件**（已完成）：编辑、上传、新建目录、删除、备份恢复。验证：冲突检测、一键恢复、容器目录只读。

### DNS 自动管理（未开始）

补上顶替后对外流量的切换（[failover.md](failover.md#有状态容器) 里的"暂不处理"）。可选功能：不连接 DNS 服务商时，一切和现在一样。动代码前先写进 [exposure.md](exposure.md) 并确认设计。分两步：

1. **添加映射时自动解析**：用户连接一次 DNS 服务商，之后给端口映射绑定域名时，自动创建指向入口节点的解析记录。
2. **顶替后自动切换**：B 拿到租约并启动容器、面板确认接管后，把解析改到 B；自动切回 A 后再改回来。以租约结果为准，不因为节点离线就改解析：面板连不上节点，不代表外面也连不上。

设计要点：

- **有状态容器**：人工确认顶替之后才切换，不单独自动切换。
- **证书**：连接了 DNS 的域名改用 DNS-01，热备可以在切换之前拿到证书。
- **面板不在时**：第一版不改解析，面板恢复后补上。面板和容器所在的节点是同一台机器时，界面上说明这种部署切换不了解析。
- **令牌**：权限限制到指定域名，用面板主密钥加密，不下发给节点，否则一个节点被攻破就能改解析。
- **已有记录**：只管理 Nagi 创建的记录；已有同名记录时先让用户确认；不改变 Cloudflare 的代理开关。
- **节点地址**：面板看到的地址不一定是公网地址，允许手动填写，切换前校验。
- **多入口节点**：第一版只跟随"容器所在的节点"。固定的入口节点挂了要不要摘除，需要从外部探测才能可靠判断，以后再做。
- **界面说明**：切换不是瞬时的，要等 DNS 缓存过期，期间连接会断开；顶替可能丢失的数据也不会因此减少。

服务商先做 Cloudflare，再做阿里云 DNS 和 DNSPod。第 1 步可以单独发布，第 2 步依赖顶替，和"一键高可用"（如果做）配合才完整。

## 第 1 步的完成标准

**目标：单机跑通一条完整链路。** 每一层都有最简实现，之后每一步往里填。

1. `nagi server` 启动：随机选面板端口并持久化，生成自签 CA，日志里打印带一次性令牌的初始化链接。
2. 网页上完成初始化，设置管理员账号，用密码登录（含登录限速）。
3. 内嵌 agent 在本机自动加入：走 mTLS + yamux，反向 gRPC 打通，面板上能看到这个节点在线。
4. 在网页上新建项目：填项目名、项目目录，粘贴一份 compose。agent 生成项目 ID，创建项目目录，解析 compose 并生成 override（本地网段、标签、日志轮转、重启策略），记录第一个版本。
5. 点部署：agent 调用 `docker compose up`，面板上能看到每个服务的容器状态，并实时查看日志。

**这一步不做**：Caddy 出口（第 1 步暂时保留 compose 里的 `ports`，第 2 步接入 Caddy 后再由 override 去掉）、草稿、镜像表单、容器的环境变量、文件来源、终端、TOTP、快照、远程节点、mesh。修订号从这一步起就要有。
