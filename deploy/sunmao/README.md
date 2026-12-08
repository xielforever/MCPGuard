# SunMao 多环境发布流水线

一套 Chart（`deploy/helm/zhiqi`）+ 三套 values + 三条独立流水线。每条流水线把环境信息写死，不使用 `TARGET_ENV` 或 if/else 选择环境。

| 环境 | 流水线文件 | Namespace / Release | Kubeconfig 凭据 | Values |
| --- | --- | --- | --- | --- |
| dev | `mcpguard-cce-dev.yaml` | `zhiqi-dev` | `mcpguard-dev-kubeconfig` | `values-dev.yaml` |
| staging | `mcpguard-cce-staging.yaml` | `zhiqi-staging` | `mcpguard-staging-kubeconfig` | `values-staging.yaml` |
| prod | `mcpguard-cce-prod.yaml` | `zhiqi` | `mcpguard-kubeconfig` | `values-prod.yaml` |

## 前置条件

| 类型 | 名称 | 用途 |
| --- | --- | --- |
| 项目 | `MCPGuard` | 仓库 `https://gitee.com/Forget-Me-Not/MCPGuard.git`，默认分支 `main` |
| 凭据 | `gitee` | 私有仓库检出（全局） |
| 凭据 | `swr-auth` | 推送 `swr.cn-east-2.myhuaweicloud.com/dx_x2era/zhiqi`（全局） |
| 基础镜像 | `dx_x2era/golang:1.26.8` | 已推送到 SWR，供 `Dockerfile.cce` 使用 |
| 凭据 | `mcpguard-kubeconfig` | prod 集群 kubeconfig（项目级） |
| 凭据 | `mcpguard-dev-kubeconfig` | dev 集群 kubeconfig（项目级） |
| 凭据 | `mcpguard-staging-kubeconfig` | staging 集群 kubeconfig（项目级） |
| RBAC | `sunmao-deployment-reader` | SunMao runner 读取各环境 Deployment；见下方命令 |
| Secret | `zhiqi-<env>-nacos` | Nacos 只读登录（prod 为 `zhiqi-nacos`） |
| Secret | `zhiqi-<env>-postgres` | PG 运行账号密码（key `password`） |
| Secret | `zhiqi-<env>-postgres-ca` | 元数据库 CA |
| Secret | `zhiqi-<env>-runtime` | `encryptionKey` / `planKey` |
| Secret | `zhiqi-<env>-console` | 控制台登录 `console.json` |
| Secret | `zhiqi-<env>-migration` | 迁移专用 DSN |

prod 的 Secret 名称不带 `-prod`，保持 `zhiqi-nacos`、`zhiqi-postgres` 等。

为每个环境的命名空间应用只读 RBAC：

```bash
for ns in zhiqi-dev zhiqi-staging zhiqi; do
  sed "s/namespace: zhiqi/namespace: $ns/g" deploy/sunmao/sunmao-zhiqi-reader.yaml |
    kubectl --kubeconfig <对应环境-kubeconfig> apply -f -
done
```

构建使用 [`Dockerfile.cce`](Dockerfile.cce)：SWR 的 `golang:1.26.8` 作为构建阶段，`scratch` 作为运行阶段。

## Nacos 与数据库

- Nacos 地址：`http://infra-core-nacos-headless.infra.svc.cluster.local:8848/nacos`
- Namespace：dev 为 `zhiqi-dev`，staging 为 `zhiqi-staging`，prod 为 `zhiqi`
- Group：`ZHIQI`；Data ID：`metadata-pg.json`
- Nacos 登录来自各环境的 `zhiqi-<env>-nacos` Secret

`metadata-pg.json` 内容（`host` 支持 DNS 名或 IP）：

```json
{
  "host": "infra-core-postgres.infra.svc.cluster.local",
  "port": 5432,
  "database": "zhiqi",
  "username": "zhiqi_runtime"
}
```

数据库密码不写入 Nacos，由 `zhiqi-<env>-postgres` Secret 的 `password` 字段注入。

## 导入与触发

1. SunMao → 项目 → `MCPGuard` → 新建管道
2. 分别粘贴 `mcpguard-cce-dev.yaml`、`mcpguard-cce-staging.yaml`、`mcpguard-cce-prod.yaml`
3. dev/staging 默认 `BUILD=true`；prod 默认 `BUILD=false`，使用 staging 验证过的 `IMAGE_DIGEST`
4. `DEPLOY=false` 只做构建/渲染校验；`DEPLOY=true` 执行审批 → 迁移 plan/apply → Helm 发布 → 健康检查

## 迁移与回退

- 每个环境使用独立迁移 Release：`zhiqi-dev-migrate`、`zhiqi-staging-migrate`、`zhiqi-migrate`
- `migration.yaml` 的 Job 带 `ttlSecondsAfterFinished: 3600`
- 数据库回退按 [迁移回退手册](../../docs/migration-rollback-local.md) 执行

## 安全边界

- 环境信息、Namespace、Release、Kubeconfig 和 values 文件在每条流水线中硬编码
- prod 只使用 `mcpguard-kubeconfig`，其权限应限制在 `zhiqi` 命名空间
- 仓库只保存非秘密值和 Secret 名称
- 生产发布优先使用 `IMAGE_DIGEST`，避免重新构建导致内容变化
