[English](../en/case-study-gitea-runner.md) | **中文**

# 把 Incus 集群变成 CI 机队：incus-fleet × Gitea Actions 实战

> 本文是 incus-fleet 的社区案例。文中地址、主机名、组织名与凭据均为示例值
> （RFC 5737 文档地址与 `example.com`），截图已脱敏。

## 一句话

用 incus-fleet 的插件系统，把一台 Gitea Actions runner（含 Go/Rust/Node
工具链）作为集群里的普通服务实例一键部署；再用同一套 runner 与状态页在
Raspberry Pi 400 上补一台 arm64 节点。两个架构的 CI 都在自建 Gitea 上跑通。

## 背景

工作室的代码托管在自建 Gitea 上，日常 CI 需要两类机器：

- **x86_64**：跑 Go/Rust/Node 的常规构建、单元测试与打包；
- **arm64**：验证交叉编译产物、在真实 ARM 设备上跑冒烟。

过去 CI runner 是一台办公 Windows 机上的容器，机器一关机 CI 就排队；树莓派
上的 runner 则是手工装的，升级和排障都靠 SSH。我们希望把 runner 变成
**集群里的一类受管服务**：能一键部署、有健康状态、能在 fleet 的 UI 里看到，
并且在主机重启后自己恢复。

incus-fleet 的插件契约正好覆盖这件事：部署一个实例、注入配置、探测
`/healthz`、把页面挂到同源代理下。runner 本身不需要改 fleet 核心。

## 架构

```mermaid
flowchart LR
  subgraph Gitea["Gitea (example.com)"]
    Q[Job queue]
    R[Runner registry]
  end
  subgraph Fleet["incus-fleet"]
    C[Catalog / install task]
    H[Health probe]
    U[/plugin-ui/gitea-runner/]
  end
  subgraph C62["Incus cluster (amd64)"]
    A["gitea-runner container<br/>host mode · Go/Rust/Node"]
    S["status sidecar :8080"]
    A --- S
  end
  P["Raspberry Pi 400 (arm64)<br/>native runner + sidecar :8081"]
  C -->|create + inject| A
  H -->|GET /healthz| S
  H -->|GET /healthz| P
  A -->|register + poll| Gitea
  P -->|register + poll| Gitea
  U --> S
```

设计要点：

- **runner 与 sidecar 分离**：runner 只做 Gitea 协议；sidecar 负责 fleet 的
  `/healthz`、Prometheus 代理和面向人的状态页，避免把 fleet 逻辑塞进 runner。
- **host 模式**：runner 直接在执行环境里跑 job，镜像可以预装工具链，不需要
  Docker daemon、特权容器或嵌套虚拟化；当前插件契约创建的是系统容器，host
  模式是与之最匹配的形态。
- **一次性注册，长期复用**：注册 token 只在首次注册时使用；`.runner` 落在
  持久目录，服务重启不重新注册。
- **多架构同协议**：容器与树莓派都使用同一版本 runner、同一份 bootstrap、
  同一套标签约定。

## 插件实现

### 镜像

`build-image.sh` 在 Incus 节点上构建一次镜像：

| 层 | 内容 |
| --- | --- |
| 基础 | Debian 13 系统容器 |
| 工具链 | Git、curl、jq、build-essential、make、cmake、Python 3、Node 22、Bun 1.4.3、protoc |
| 语言 | Go（构建时最新稳定版）、Rust（rustup minimal + rustfmt/clippy） |
| runner | `gitea-runner` v6.2.0（原 act_runner 的新一代） |
| sidecar | 约 9 MB 的静态 Go 程序 |
| 启动 | `gitea-runner-bootstrap` + 两个 systemd unit（已 enable） |

镜像以集群本地别名发布（`gitea-runner-amd64`），不经 OCI registry；fleet
安装时按别名解析，缺失时可从其他在线 fleet 集群导入。

### 安装链

fleet 的任务式安装分十步：validate → placement → image → data_disk →
format_mount → create_instance → inject_config → health → activate_wiring →
publish。这个插件不需要数据盘（避免多一步格式化的故障面），也不声明任何
fleet 核心接线：

- `inject_config` 把 manifest 的 `templates` 写进
  `/etc/fleet-plugin/config.env`；
- 镜像里的 bootstrap 在该文件出现后生成 `config.yaml`、执行一次
  `gitea-runner register`，再以非特权用户启动 daemon；
- `health` 探测 sidecar 的 `/healthz`，只有 runner 注册成功且自身
  `/readyz` 为 200 才返回 200；
- `publish` 把实例登记为插件，签发只含 `read:plugins` 的插件 token，并挂出
  `/plugin-ui/gitea-runner/`。

### 为什么 sidecar 要知道 runner 的状态

runner v6 自带 `/metrics`、`/healthz` 和 `/readyz`，但它监听在 loopback，
且 Prometheus 文本不适合直接给人看。sidecar 做三件事：

1. 轮询 runner 的 `/readyz`，把 fleet 的健康检查翻译成 200/503；
2. 读取 `.runner` 的 name/labels/address **但不读 token**；
3. 渲染一个状态页（运行中/空闲、容量、累计 job、最近注册时间），并代理
   `/metrics`。

## 部署

### 1. 构建镜像

```bash
cd plugins/examples/gitea-runner
sudo RUNNER_VERSION=6.2.0 ./build-image.sh
# image alias: gitea-runner-amd64
```

构建脚本会验证 `gitea-runner --version`、`go version`、`cargo --version`、
`node --version`，然后停容器并 `incus publish`。

<!-- screenshot: 01-plugin-store -->
![插件商店中的 Gitea Actions Runner](images/case-runner/01-plugin-store.png)

### 2. 在 fleet 里安装

在插件商店选择 **Gitea Actions Runner**，填写：

| 字段 | 示例 |
| --- | --- |
| Gitea URL | `http://gitea.example.com:3000` |
| Registration token | 一次性 token（1 小时有效） |
| Runner name | `fleet-runner-amd64` |
| Labels | `fleet-linux-amd64:host` |
| Capacity | `2` |

选择集群、成员、`incusbr0` 网络；本次用 CPU 4 / 内存 4 GiB / 根盘 40 GiB。状态页固定监听 `:8080`，与插件的同源代理端口一致。

<!-- screenshot: 02-install-form -->
![安装向导](images/case-runner/02-install-form.png)

安装是任务式、带检查点的：

```text
validate → placement → image → data_disk → format_mount
→ create_instance → inject_config → health → activate_wiring → publish
```

本次任务在 image 步遇到跨集群 alias 冲突；手工建 alias 后 resume，后续步骤一次通过。

### 3. 安装结果

安装完成后，插件列表里显示健康；runner 在 Gitea 的 *Admin → Actions →
Runners* 里显示为 online。

<!-- screenshot: 03-installed-health -->
![fleet 插件列表中的健康状态](images/case-runner/03-installed-health.png)

### 4. 状态页与健康探针

<!-- screenshot: 04-runner-status -->
![runner 状态页](images/case-runner/04-runner-status.png)

状态页的字段全部来自本地 runner：`/readyz`、`/metrics` 和 `.runner`。它不会
显示注册 token，也不依赖 Gitea 的管理员凭据。

## arm64：树莓派 400

树莓派 400（4 GB，Debian 13 aarch64）是 Reach 项目的 LAN E2E 被控机，不能
为了 CI 把它拖垮。因此原生 runner 做了三件事：

- 专用系统用户 `gitea-runner`，无 sudo；
- systemd 资源限制：`CPUQuota=300%`、`MemoryHigh=1500M`、
  `MemoryMax=1800M`、`Nice=5`；
- 状态页在 `:8081`，与容器版同款。

安装脚本（`install-native-arm64.sh`）安装 Debian 包、Go、Rust（可选）、
runner 与 sidecar，写入 0600 的 `/etc/gitea-runner/runner.env`，启用两个
unit。注册 token 只在首次注册时需要。

<!-- screenshot: 05-gitea-runners -->
![Gitea 中的两个 runner](images/case-runner/05-gitea-runners.png)

## 双架构冒烟

demo 仓里的 workflow 只有两个 job：

```yaml
name: runner-smoke
on: workflow_dispatch
jobs:
  fleet-linux-amd64:
    runs-on: fleet-linux-amd64
    steps:
      - run: |
          uname -a
          go version
          node --version
          rustc --version || true
          echo "SMOKE_OK amd64"
  fleet-linux-arm64:
    runs-on: fleet-linux-arm64
    steps:
      - run: |
          uname -a
          go version
          node --version
          rustc --version || true
          echo "SMOKE_OK arm64"
```

<!-- screenshot: 06-workflow-green -->
![双架构 workflow 全绿](images/case-runner/06-workflow-green.png)

## 用自己的项目验收：fleet 的 Gitea CI

最后，把 incus-fleet 自己推到新 Gitea 的内部镜像，在 `gitea-ci` 分支挂一份 Gitea Actions workflow，五个 job 全部落在 `fleet-linux-*` 上：

| Job | Runner | 耗时 |
| --- | --- | --- |
| Secret scan | `fleet-linux-amd64` | 20s |
| Go build, test, coverage | `fleet-linux-amd64` | 49s |
| Go build, test | `fleet-linux-arm64`（rpi400） | 1m53s |
| Vue lint, typecheck, test, build | `fleet-linux-amd64` | 2m10s（77 个测试文件 / 787 个用例） |
| Rust agent fmt, clippy, test | `fleet-linux-amd64` | 1m8s |

**Run #7：5 个任务、2 个依赖项、100% 成功，4m20s。**

<!-- screenshot: 07-fleet-ci -->
![fleet 项目的 Gitea CI 全绿](images/case-runner/07-fleet-ci.png)

这次 dogfood 暴露了三个只有真实 CI 才看得见的环境差异：

1. Gitea 的 `REQUIRE_SIGNIN_VIEW=true` 让 checkout 必须带 run token（`secrets.GITHUB_TOKEN` / `GITEA_TOKEN`），不能匿名 clone。
2. Vitest 5 的 worker 在 Node 20.19 下报 `Cannot read properties of undefined (reading 'bind')`；换 Node 22 后 77 个测试文件、787 个用例全过。
3. Go `internal/remotewrite` 的 `TestWriterCloseWithQueuedBatch` 暴露了 writer `Close` 的真实竞态：`stop` 先被 select 命中时，队列里还没取走的 spool 项不会 flush。先把 amd64 的 backend → frontend → agent 用 `needs` 串行化绕过，随后修复 writer（stop/取消时先 drain 队列，PR #36）。

host-mode 容器的 Go 覆盖率是 **89.5%**，比 GitHub CI 的 90% 门槛低 0.5%——容器里少数特权/环境相关测试会跳过。Gitea workflow 为该环境使用 89% 门槛，GitHub CI 仍保持 90%。

## 长期运维

- **重启**：两个 unit 都是 `Restart=always`；容器随主机启动，fleet 的 health
  探针会把状态回到 healthy。
- **升级 runner**：用新的 `RUNNER_VERSION` 重建镜像、重新发布别名，再重装/
  重启插件实例。`.runner` 保留则不需要新 token。
- **升级工具链**：重建镜像即可；job 的 Go/Rust/Cargo 缓存位于 runner home，
  实例不删就一直在。
- **标签**：不要给 host runner 标 `ubuntu-latest`；本案例用 `fleet-linux-amd64` / `fleet-linux-arm64` 命名空间，避免与已有的 `linux-amd64` 仓库级 runner 抢 job。host 模式没有 Docker，
  使用 `container:` 的 workflow 应显式失败，而不是悄悄跑在错误的环境里。
- **日志**：`journalctl -u gitea-runner`；每个 job 的副本在
  `/var/lib/gitea-runner/logs/`（7 天保留）。
- **监控**：`/metrics` 暴露 runner 自带的计数器；sidecar 的 `/healthz` 可以
  被 fleet 或其他探针直接使用。

## 限制与下一步

- **host 模式没有 Docker**：`container:`、Docker action、需要嵌套虚拟化的
  构建要等 VM runner。
- **信任边界**：runner 执行仓库代码，只应接入可信的内部仓库/贡献者；公开
  PR 需要一次性、隔离网络、无 fleet/LAN 凭据的 runner。
- **镜像分发**：目前用集群本地别名；跨集群安装依赖 fleet 的按别名导入。
- **下一步**：把插件契约扩展到 VM（或带 `security.nesting` 的容器），做
  Docker-capable / ephemeral runner，并用同一套状态页和标签。

## 复现清单

1. 在 Incus 节点构建镜像：`build-image.sh`。
2. 打包并放入 `plugins.dir`：`build.sh` → 解压到
   `/home/incus/data/plugins/gitea-runner/`。
3. 在 Gitea 创建 runner registration token。
4. 在 fleet 插件商店安装，填 URL/token/name/labels/capacity。
5. 在 arm64 主机运行 `install-native-arm64.sh`。
6. 在 demo 仓运行 `runner-smoke`，确认两个 job 都落在预期架构上。

> 所有示例地址均为文档值；实际部署时替换为你的 Gitea 与网络地址。

## 变体：一次性 runner（runner manager）

上面的常驻 runner 适合可信的内部队列。若任务不可信，或希望空闲时缩到零，可改装 runner-manager 插件：它只保留一个管理器实例，每个排队任务租一个 worker。Worker 以 `--ephemeral` 注册，只跑一个任务就退出，由 fleet 删除。参见
[插件 README](../plugins/examples/runner-manager/README.md) 与
[实例租约](plugins.md#12-实例租约)。
