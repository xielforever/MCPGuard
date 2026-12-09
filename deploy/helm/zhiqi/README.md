# 执契（MCPGuard）Kubernetes Helm Chart

执契在目标命名空间拆分为两个 Deployment：`zhiqi-console` 提供控制台静态页面和同源反向代理，`zhiqi` 运行 Go 网关（MCP、控制台 API、审批、资源、用户管理、通知渠道与连接器）。网关只监听 Pod 回环，`gateway-ingress` sidecar 在集群内暴露一个仅前端可访问的入口；控制台与客户端可通过受控网关或经 Kubernetes 鉴权的 port-forward 访问 `zhiqi-console`。

## 参数化与占位文件

Chart 仓库内的 `values.yaml` 与 `values-dev.yaml`、`values-staging.yaml`、`values-prod.yaml` 均不包含私网地址、私有镜像仓库或集群内固定 Secret 名称，部署时通过 `--set` / `--set-string` 或本地私有 values 文件注入。可参考 [Helm 参数示例](examples/values-xyc.yaml)、[Nacos 正文示例](examples/metadata-pg.json) 和 [Secrets 示例](examples/secrets-xyc.yaml)，复制到 Git 忽略的 `.dev/` 后按目标环境编辑。

| 位置 | 填写内容 |
| --- | --- |
| Helm 参数 | 镜像仓库 `image.repository` 与 `image.digest`（或 `image.tag`）、`image.pullSecrets`。根据 `metadata.source` 选择 `nacos`（默认）或 `env` 模式并填写对应 Secret 名称。按需配置 `consoleSecret` 与 `connectorAllowedCIDRs`。 |
| Nacos 配置（`metadata.source=nacos`） | 将 JSON 发布到 Helm 所指的配置，填写 PostgreSQL `host`、`port`、`database` 和专用运行用户名。Nacos 登录账号需要该配置的读取权限。 |
| 直连 DSN（`metadata.source=env`） | 创建包含 `dsn` 键（可通过 `metadata.dsnKey` 覆盖）的 Secret 并赋给 `metadata.dsnSecret`；若数据库使用自签 CA，可额外配置 `metadata.caSecret`。 |
| Kubernetes Secrets | 按所选模式准备 `runtimeSecret`（`encryptionKey`、`planKey`）、数据库凭据 / CA、独立迁移 DSN（`migration.dsnSecret`）以及可选的 `consoleSecret`（`console.json`）。 |

### 元数据库配置模式

- `metadata.source=nacos`（默认）：注入 `ZHIQI_METADATA_SOURCE=nacos`、`ZHIQI_NACOS_*`、`ZHIQI_METADATA_PASSWORD`（来自 `metadata.passwordSecret`）与 `ZHIQI_METADATA_CA_FILE`（来自 `metadata.caSecret`）。配置变更后重启 Pod 生效。
- `metadata.source=env`：注入 `ZHIQI_METADATA_SOURCE=env` 与 `MCPGUARD_METADATA_DSN`（来自 `metadata.dsnSecret`），无需 Nacos 依赖；若同时填写 `metadata.caSecret`，会额外挂载 `/etc/zhiqi/postgres/ca.crt` 并设置 `ZHIQI_METADATA_CA_FILE`。

### 可选与可覆盖参数

- `consoleSecret` 与 `connectorAllowedCIDRs` 均为可选：未配置 `consoleSecret` 时不挂载 `console.json`；配置了 `connectorAllowedCIDRs` 时必须同时提供 `consoleSecret`。
- `gateway.replicas`、`gateway.listen`、`gateway.containerPort`、`gateway.authMode`、`gateway.legacyDemo`、`gateway.resourceCatalog` 与 `console.containerPort` 均可通过 values 覆盖。
- `jenkinsProxy.enabled` 默认为 `false`、`jenkinsProxy.target` 默认为空；仅在隔离验收且目标 Jenkins 仍为集群内 HTTP 服务时显式开启并填写 `target`。
- 迁移 Job（`migration.mode=plan|apply`）中的 `metadata.caSecret` 现为可选，仅在目标数据库需要自定义 CA 时挂载。

数据库管理员在同一个目标库核验两套账号。迁移账号用于版本预检和应用迁移（含最新 Wave 5 迁移 `010` 用户管理与 `011` 通知渠道），运行账号需要 schema 使用权及受限的业务读写权限，并且审计表对运行账号只允许追加和读取。可按目标角色逐项核对 [隔离测试采用的授权](../../../scripts/fixtures/grants.sql) 与 [Jenkins App 配置及权限](../../../docs/jenkins-integration.md)。

## 控制台/网关拆分

- `zhiqi-console`：同镜像的 `console` 子命令，提供 `/console/`、`/web/` 静态资源，并把 `/console/login`、`/console/api/`、`/mcp`、`/healthz`、`/readyz` 原样反向代理到 `zhiqi-gateway:18082`；保留浏览器 `Host` 和 `Origin`，因此网关的会话、CSRF 和同源校验不变。
- `zhiqi`：原 Go 网关，默认监听 `127.0.0.1:18082`；`gateway-ingress` sidecar 监听集群内 `0.0.0.0:18080`，只转发到该回环端口；`zhiqi-gateway` Service 只暴露给 `zhiqi-console` Pod，NetworkPolicy 拒绝其他来源。
- `jenkins-proxy` 默认关闭；启用时仅监听 `127.0.0.1:18083`，不暴露 Service。
- 本机访问可转发前端：`deployment/zhiqi-console 18082:8080`。`/console/` 与 `/mcp` 仍在同一 `127.0.0.1:18082` 源上。

## 发布顺序

1. 固定候选提交并完成回归，按目标节点架构构建镜像并推送到镜像仓库。
2. 核对目标集群 kubeconfig、命名空间权限、元数据库账号与 Secret 引用。
3. 完成专库备份后，用相同镜像分别渲染 `migration.mode=plan` 和 `migration.mode=apply`（每次运行使用唯一 `migration.runId`）。
4. 对独立 Job 和常驻 Deployment 分别做服务端 dry-run；迁移完成后执行 `helm upgrade --install`。

以下示例从仓库根目录运行。预先设置 `KUBECONFIG`、`KUBE_CONTEXT`、`NAMESPACE` 和私有 `VALUES` 路径。`RUN_ID` 使用 1 至 20 位小写字母或数字。

```bash
helm lint --strict deploy/helm/zhiqi -f "$VALUES"
helm template zhiqi deploy/helm/zhiqi -n "$NAMESPACE" -f "$VALUES" \
  --set-string migration.mode=plan --set-string migration.runId="$RUN_ID" |
  kubectl --context "$KUBE_CONTEXT" -n "$NAMESPACE" create --dry-run=server -f -
helm template zhiqi deploy/helm/zhiqi -n "$NAMESPACE" -f "$VALUES" |
  kubectl --context "$KUBE_CONTEXT" -n "$NAMESPACE" apply --dry-run=server -f -
```

迁移 Job 完成并核对备份后，再发布网关：

```bash
helm upgrade --install zhiqi deploy/helm/zhiqi --kube-context "$KUBE_CONTEXT" \
  -n "$NAMESPACE" -f "$VALUES" --wait --timeout 3m
kubectl --context "$KUBE_CONTEXT" -n "$NAMESPACE" port-forward --address 127.0.0.1 deployment/zhiqi-console 18082:8080
```

## 验收与回退

- 存活失败与元库未就绪分别通过 `mcpguard probe live` 和 `mcpguard probe ready` 诊断；前端存活使用 `/livez`，就绪使用经网关代理的 `/readyz`。
- 回退时暂停接入并核对在途动作。首次发布失败时将 Deployment 缩为零副本，保留迁移回执与备份；后续升级回退到已核对架构兼容的上一版镜像及配置。
- 发布条件和生产验收分别由 [#24](https://github.com/xielforever/MCPGuard/issues/24) 和 [#25](https://github.com/xielforever/MCPGuard/issues/25) 管理。
