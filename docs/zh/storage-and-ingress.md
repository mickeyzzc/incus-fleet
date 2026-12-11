# 存储护栏与统一入口

状态：设计记录，2026-12-10。#46-#51 已实现，统一入口（#52）仍待推进。

## 存储：当前真正生效的限制

| 控制项 | 是否强制 | 说明 |
|---|---|---|
| `limits.cpu`、`limits.memory` | 是 | Incus cgroups |
| 根盘 `size` | **仅在支持配额的存储池上** | `dir` 驱动不支持；Web 已明确提示 |
| 插件磁盘上限 / 保留期 | VictoriaLogs 已生效 | 写入 `oci.entrypoint`，可在插件页编辑 |
| 宿主路径暴露 | 是 | 绝对路径必须位于 `storage.allowed_host_paths` 之下 |

`storage.allowed_host_paths`（默认 `/var/lib/incus`，环境变量
`INCUS_FLEET_STORAGE_ALLOWED_HOST_PATHS`）同时约束存储池 source、磁盘设备 source
和创建实例的磁盘 source；校验前会解析符号链接，相对值仍视为卷名。

同一白名单也约束加入集群成员时的存储源：加入对话框只提供批准的根目录，
旧默认值 `/srv/incus` 只有在运维显式加入白名单后才被接受。

剩余存储工作：

- #49 存储容量 80% / 90% 告警；
- #50 OCI 镜像按 digest 固定；
- #51 真正的每实例配额方案（project quota 或 LVM thin）。

## 代理设备：监听策略

代理设备的 `listen` 是宿主上的一扇门，因此不再允许自由填写（#47）：

- 宿主地址必须是具体的单播 IP，拒绝 `0.0.0.0` 与 `::`；
- 地址必须属于实例所在集群成员（取自成员 API URL），或位于
  `instances.proxy_managed_vips`；
- `instances.proxy_reserved_ports` 中的端口（默认 SSH、DNS、DHCP、HTTP、HTTPS、
  Fleet 8080/8443/8444，以及当前 `server.listen` 端口）一律拒绝；
- 同一成员上已被其它代理设备占用的端口会被拒绝；Fleet 所在宿主还会读取
  `/proc/net` 检查已有监听；
- Web UI 改为「协议 + 成员地址 + 端口」选择，不再填原始字符串。

回环地址仍然允许（局域网不可达）；非集群的独立 Incus 无法核验地址归属，
只保留通配地址与保留端口两道限制。
## 存储容量告警

每五分钟重新读取各集群的存储池，并与 `storage.warn_percent`（默认 80）和
`storage.critical_percent`（默认 90；环境变量 `INCUS_FLEET_STORAGE_WARN_PERCENT` /
`..._CRITICAL_PERCENT`）比较。跨越阈值时按「集群/存储池」发布一次
`storage.threshold` 事件，降回警告线以下时发布恢复事件。状态只保存在内存中，
因此稳定在 91% 的池不会反复打扰通知通道。

投递复用现有通知接线：安装 **bell** 插件，或把 `notifications.sink_url` 指向任意
接收 Fleet 事件的 webhook。集群概览里的存储条也读取同一组阈值，保证 UI 与告警
口径一致。
## 每实例配额决策（#51）

现有存储池继续使用 `dir` 驱动。要在 1.7T 卷上启用 ext4 project quota，需要
`tune2fs` + remount 的维护窗口，而且只能把记录的根盘大小变成配额，挡不住通过
绑定挂载或第二块磁盘写入的实例。测试平台选择的取舍是：

- 保留 `dir`，把 `size` 当作提示值；
- 依靠 80% / 90% 容量告警和 VictoriaLogs 的应用层上限；
- 将来需要硬性每实例限制时，新建 `lvm`（thin）或 `zfs` 池，由 Incus 强制执行
  `size`；
- API 为每个池返回 `quota_supported` 与 `quota_reason`，UI 在存储表和实例表单
  中显示同一标志。

不计划对现有池做在线迁移。

## 统一入口：现状

每个对外共用的服务都在宿主上挂一个 `IP:端口` 代理设备，例如
`tcp:192.0.2.21:9428 -> tcp:127.0.0.1:9428`；Fleet 自身的 UI 则在登录会话后反代
`/plugin-ui/<id>/`。

问题：

- 每个服务占一个宿主端口，端口规划随插件增长；
- 路由绑定在单台宿主，实例迁移后不跟随；
- 没有 TLS、认证和域名；
- 每个成员的网桥网段不同（`10.62.0.0/24` 与 `10.63.0.0/24`），Fleet 节点无法直接
  访问另一成员的容器，这正是健康检查和外部共用都必须走宿主代理的原因。

## 统一入口：目标

类似 Kubernetes 的分层：

- **Service**：一个插件后端的稳定名字，与运行位置无关；
- **Ingress**：每宿主一个入口（或 VIP），按域名/路径路由，终止 TLS 并施加认证；
- **路由表**：由 Fleet 拥有，根据已安装插件生成。

## 方案对比

| 方案 | 优点 | 缺点 |
|---|---|---|
| A. Fleet 托管 L7 网关（Caddy/Traefik） | 域名路由、TLS、认证、每宿主一个端口 | 需要设计跨成员可达性 |
| B. 每服务一个 macvlan 地址 | 简单直接 | 消耗 DHCP 地址、无 TLS/认证、宿主隔离 |
| C. OVN + 负载均衡 | 最接近 Kubernetes | 需要把 `incusbr0` 迁到 OVN |
| D. 仅 Fleet UI 反代 | 已有登录认证 | 只适合 Web 控制台，不适合日志/指标/agent 协议 |

推荐 **A**，B 作为局部兜底。

## 分阶段计划（#52）

1. **路由表 + 每宿主单监听。** 插件只声明协议和端口，Fleet 分配宿主监听并生成路由。
2. **DNS 与 TLS。** 通配 `*.fleet.example.com`（内部 CA），UI 展示 URL，服务描述里不再出现 IP:端口。
3. **后端寻址。** 同成员走网桥 IP；跨成员走对端 ingress 或 macvlan 地址；健康检查与真实客户端走同一条路。
4. **认证/ACL。** 按服务类别（写入 vs 查询）签发 Fleet 令牌。
5. **迁移。** 旧代理设备保持可用，逐步切换到路由。

## 入口工作的验收标准

- 新增插件不需要选择宿主 IP 或端口；
- 同一 URL 在任意局域网客户端可用，且实例迁移后不变；
- 健康检查、Fleet UI 代理和外部客户端共用一条路由；
- 任何服务暴露都必须有明确的认证策略。
