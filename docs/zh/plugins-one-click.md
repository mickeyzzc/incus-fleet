# 插件一键安装（官方定制服务）

[English](../en/plugins-one-click.md) | **中文**

插件商店里的 `vm`（VictoriaMetrics）和 `vmlogs`（VictoriaLogs）是**官方定制的服务
插件**。点击一键安装后，Fleet 会真正创建服务实例、执行安装脚本并自动接线，而不是只
登记一个已有地址。自定义插件的清单规范与打包方式见 [插件规范](plugin-spec.md)。

> **脱敏说明**：截图中的主机地址替换为 `x.x.x.x`，账户名替换为 `<user>`，口令类信息
> 一律以 `<redacted>` 表示。仓库和文档中不包含任何口令明文。

## 前置条件：导入官方 OCI 镜像

`vm` / `vmlogs` 使用官方 OCI 镜像，需先在集群中导入一次（整个 Fleet 导一份即可：
安装时会从有该镜像的集群复制到目标集群）：

```bash
incus remote add quay https://quay.io --protocol=oci --public
incus image copy quay:victoriametrics/victoria-metrics:latest local: --alias vm-oci
incus image copy quay:victoriametrics/victoria-logs:latest local: --alias vmlogs-oci
```

镜像本身不含数据目录卷；当前版本把数据写在实例根盘内（20GiB 默认值）。生产环境可再
挂载独立数据卷。

### 固定镜像指纹

`:latest` 是浮动标签：重新导入一次就可能悄悄换掉实际运行的服务。为每个内置别名
在 Fleet 配置中固定指纹：

```yaml
plugins:
  pinned_images:
    vm-oci: <64 位十六进制指纹>
    vmlogs-oci: <64 位十六进制指纹>
```

用 `incus image list vm-oci -c f`（或 `incus image info vm-oci`）读取指纹。也可用
环境变量 `INCUS_FLEET_PLUGINS_PINNED_IMAGES=vm-oci=<指纹>,vmlogs-oci=<指纹>`。
安装时若别名解析到另一个指纹会失败，错误信息会列出两个指纹；调用方可以显式批准
`image.digest` 接受变更。需要主动升级时：把新镜像复制到该别名，读取新指纹，更新
固定值并重启 Fleet。社区包也可以在 `artifact.image.digest` 中声明同样的固定值。
### VictoriaLogs 认证

安装 VictoriaLogs 时会把 HTTP Basic 认证写入 OCI entrypoint：用户名 `fleet`，
密码每次安装随机生成（`-httpAuth.username` / `-httpAuth.password`）。Fleet UI 与
`GET /api/v1/logs/query` 会从实例 entrypoint 读取凭据并代为认证。局域网客户端
直连时需要带 `-u fleet:<密码>`，密码可通过
密码在创建实例时生成，只保存在实例 entrypoint 中，不进入任务计划或插件配置；
可通过 `incus config get fleet-vmlogs oci.entrypoint` 查看。查询、UI 与删除接口会
拒绝未认证请求，从而关闭“局域网内任何设备都能读日志”的口子；`/health` 保持开放
供探针使用。旧安装不会自动变化，需手动更新 entrypoint。

## 安装时发生了什么

1. 选择集群；节点留空时按“内存/存储压力取较大值，最小者胜出”的轻量调度算法自动选择；
2. 在目标集群解析目录镜像别名（`vm-oci` / `vmlogs-oci`），缺失时从其它
   Fleet 集群复制；
3. 用清单默认值创建容器：`2 vCPU / 2GiB / 20GiB`，网卡 `incusbr0`；
4. 等待实例拿到 IPv4；
5. 官方 OCI 镜像自带入口，VictoriaMetrics / VictoriaLogs 自动在 8428 / 9428 启动；
6. 生成上游地址 `http://<实例IP>:8428`（日志为 `:9428`），签发插件作用域令牌；
7. 侧边栏出现插件菜单，指标查询自动改走该实例。

任何一步失败都会删除实例并撤销令牌，不会留下半成品。

## 指标接管与 Web 图表

`vm` 安装成功后：

- Fleet 每 30 秒把集群与成员汇总写入该 VictoriaMetrics（`fleet_cluster_*`、
  `fleet_member_*`、`fleet_host_memory_bytes`），无需 agent 或手写 remote write；
- 节点详情的“主机指标”在中心遥测为空时自动改用 VictoriaMetrics，不再要求手动切换；
- 集群概览新增“最近一小时资源走势”，直接展示内存与存储曲线。

![集群资源走势](images/plugins/04-trend.jpg)

> CPU 使用率与负载仍依赖 `incus-fleet-agent` 的实际采样；当前内置推送只包含 Fleet 能
> 直接读取的容量与用量汇总。

## 多副本部署注意

安装器默认把上游写成实例的 `incusbr0` 地址（`http://<vm-bridge-ip>:8428`），该地址
只有托管该实例的成员可达。如果多个 Fleet 副本共享同一数据库，其他副本的图表查询和
指标推送都会超时。请在托管成员上把服务映射到所有副本都能访问的地址，并把已安装插件
的上游改为该地址：

```bash
incus config device add fleet-vm fleet-http proxy \
  listen=tcp:<fleet-reachable-ip>:8428 connect=tcp:<vm-bridge-ip>:8428
```

上游保存在 `installed_plugins.upstream`（也可通过插件 wiring 的 `metrics.query_url`
覆盖）；修改后无需重启，下一轮推送与查询立即生效。

## 操作步骤

1. 打开「插件 → 商店」，选择 `VictoriaMetrics` 或 `VictoriaLogs`。

   ![插件商店](images/plugins/01-catalog.jpg)

2. 点击「一键安装」。对话框会预填资源、网卡与实例名；可以直接改，也可以全部保留默认值
   （节点选“自动”）。

   如需让 Incus 网桥之外的设备共用该服务，勾选「在局域网共用」，选择宿主地址
   （会预填集群端点的 192.168.6x 地址）和端口。Fleet 会在该宿主上添加代理设备，安装
   完成后插件概览页会显示 `http://<地址>:<端口>`。

3. 安装完成后在「已安装」页看到状态，侧边栏出现对应菜单。点击菜单仍在 Fleet 内，
   插件页面嵌在同源 iframe 中。

   ![已安装插件](images/plugins/02-installed.jpg)

   ![侧边栏插件菜单](images/plugins/03-sidebar.jpg)

## 官方 vm 插件的额外能力

- 安装完成后，Fleet 的 PromQL 查询代理自动指向该 VictoriaMetrics，无需再写
  `metrics.query` 配置、无需重启；
- 节点详情页在中心遥测没有数据时，会自动切换到 VictoriaMetrics 查询，不再要求用户手动
  点“使用 Prometheus/VM”；
- 后续可基于该数据源在集群/节点页面直接画资源趋势图（当前先复用现有指标面板）。

## 卸载与停用

- 「停用」只关闭代理和菜单，不删除实例；
- 「卸载」删除服务实例、撤销令牌并移除条目；
- 外部服务模式下卸载不影响原服务（官方定制插件会删除由 Fleet 创建的实例）。

## 相关文档

- [插件规范与打包](plugin-spec.md)
- [插件系统设计](plugins.md)
- [用户手册](user-guide.md)
