# 生产就绪清单

本清单记录 MCPGuard 首版生产发布前的配置与运维要求。外部 Secret 管理器（External Secrets / Vault）暂不可用时，先按本清单执行。

## 密钥与权限

- [ ] K8s Secret 至少使用 RBAC 限制读取，仅允许 `zhiqi` 命名空间内的工作负载和发布身份
- [ ] 开启 etcd 静态加密（Secret 不以明文落盘）
- [ ] `zhiqi-postgres` 只保存 PG 运行账号密码，key 为 `password`；可用 `scripts/bootstrap-zhiqi.sh` 创建
- [ ] `zhiqi-runtime` 的 `encryptionKey` 与 `planKey` 必须是两把不同的 32 字节随机值
- [ ] Nacos 登录账号为只读配置账号，不使用全局管理员
- [ ] 迁移 DSN 使用独立高权限账号，仅迁移 Job 使用
- [ ] 制定密钥轮换周期与轮换步骤，轮换前备份旧密钥

## Nacos

- [ ] Namespace `zhiqi`、Group `ZHIQI`、Data ID `metadata-pg.json` 已创建
- [ ] 配置内容包含 `host`、`port`、`database`、`username`，不包含密码
- [ ] Nacos 侧开启历史版本与变更审计，重要变更走审批
- [ ] 应用启动对 Nacos 失败进行有限重试（当前 3 次，200ms/400ms 退避）
- [ ] 后续评估本地缓存或降级启动，避免 Nacos 抖动导致 Pod 反复重启

## 数据库

- [ ] 运行账号仅具备所需 schema 权限，审计表只允许追加和读取
- [ ] PG 使用 `verify-ca`，CA 来自 `zhiqi-postgres-ca`
- [ ] 发布前完成备份与恢复预检
- [ ] 迁移按 `plan` → `apply` 顺序执行，每次使用唯一 `runId`
- [ ] 明确回退触发阈值、回退责任人与数据库恢复步骤

## 部署与 GitOps

- [ ] Helm values 保存在 Git，环境差异通过 values 文件区分
- [ ] 生产发布优先使用镜像 digest（流水线 `IMAGE_DIGEST`），tag 仅作回退
- [ ] 仓库不保存密码、kubeconfig、令牌或真实 Secret
- [ ] 发布窗口、审批人、回退责任人已记录

## 网络与可观测性

- [ ] 到 Nacos、PG、Jenkins 的出口路径已确认，NetworkPolicy 按目标收窄
- [ ] 集群内 TLS 或 `verify-ca` 覆盖 PG/Nacos 连接
- [ ] 日志采集、探针和告警已接入
- [ ] 当前没有 Prometheus 指标端点，首版以日志、探针和审计为主

## 验收与证据

- [ ] 客户端回执、网关审计、原生结果可关联
- [ ] 健康检查 `/readyz` 与部署状态可读回
- [ ] 脱敏证据归档到 `main`，并与候选提交对应
- [ ] 回退、备份恢复和恢复保护已完成演练
