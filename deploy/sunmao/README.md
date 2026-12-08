# SunMao 发布流水线

`mcpguard-cce-release.yaml` 是 MCPGuard 在本地 SunMao（`http://127.0.0.1:8888/`）上的首版生产发布流水线，配合 [CCE Helm Chart](../helm/zhiqi/README.md) 使用。

## 前置条件

在 SunMao 中先准备：

| 类型 | 名称 | 用途 |
| --- | --- | --- |
| 项目 | `MCPGuard` | 仓库 `https://gitee.com/Forget-Me-Not/MCPGuard.git`，默认分支 `main` |
| 凭据 | `gitee` | 私有仓库检出（全局凭据已存在） |
| 凭据 | `swr-auth` | 推送 `swr.cn-east-2.myhuaweicloud.com/dx_x2era/zhiqi`（全局凭据已存在） |
| 基础镜像 | `dx_x2era/golang:1.26.8` | 已推送到 SWR，供 `Dockerfile.cce` 构建使用 |
| 凭据 | `mcpguard-kubeconfig` | 目标 CCE 集群 kubeconfig（项目级，需新建） |
| RBAC | `sunmao-deployment-reader` | SunMao runner 读取 `zhiqi` Deployment；应用 [`sunmao-zhiqi-reader.yaml`](sunmao-zhiqi-reader.yaml) |
| Secret | `zhiqi-nacos` | Nacos 只读登录 |
| Secret | `zhiqi-postgres` | PG 运行账号密码（key `password`） |
| Secret | `zhiqi-postgres-ca` | 元数据库 CA |
| Secret | `zhiqi-runtime` | `encryptionKey` / `planKey` |
| Secret | `zhiqi-console` | 控制台登录 `console.json` |
| Secret | `zhiqi-migration` | 迁移专用 DSN |

并把 `deploy/helm/zhiqi/values-cce.yaml` 中的 `REPLACE_*` 占位替换为目标环境实际值。

首次发布前应用只读 RBAC，否则 `health_check` 会因 SunMao 服务账号无权读取 Deployment 而失败：

```bash
kubectl --kubeconfig <zhiqi-kubeconfig> apply -f deploy/sunmao/sunmao-zhiqi-reader.yaml
```

构建使用 [`Dockerfile.cce`](Dockerfile.cce)：SWR 的 `golang:1.26.8` 作为构建阶段，`scratch` 作为运行阶段，因此 SWR 只需要 golang 基础镜像。

## Nacos 与数据库配置

- Nacos 地址：`http://infra-core-nacos-headless.infra.svc.cluster.local:8848/nacos`
- Namespace：`zhiqi`，Group：`ZHIQI`，Data ID：`metadata-pg.json`
- 服务通过 `zhiqi-nacos` Secret 的 `username` / `password` 读取配置

`metadata-pg.json` 内容（`host` 支持集群内 DNS 名或 IP）：

```json
{
  "host": "infra-core-postgres.infra.svc.cluster.local",
  "port": 5432,
  "database": "zhiqi",
  "username": "zhiqi_runtime"
}
```

数据库密码不写入 Nacos，由 `zhiqi-postgres` Secret 的 `password` 字段注入。

## 导入与触发

1. SunMao → 项目 → `MCPGuard` → 新建管道
2. 切到 **YAML** 页签，粘贴 `mcpguard-cce-release.yaml` 内容并保存
3. 推送 `main` 或手动触发，`DEPLOY=false` 只执行：检出 → 构建镜像 → `helm template` 渲染校验
4. 需要发布时手动触发并传 `DEPLOY=true`：人工审批 → 迁移 `plan` → 迁移 `apply` → Helm `upgrade` → 网关/控制台健康检查
5. 生产发布可额外传 `IMAGE_DIGEST=sha256:...` 固定镜像；留空时回退到 `IMAGE_TAG`

## 迁移与回退

- 迁移使用独立 Release `zhiqi-migrate`，`runId` 为 `plan${BUILD_NUMBER}` / `apply${BUILD_NUMBER}`，不覆盖主 Release `zhiqi`
- `migration.yaml` 的 Job 增加 `ttlSecondsAfterFinished: 3600`，迁移完成后自动清理
- 回退时把 `image.tag` 指向上一版镜像重新触发 `DEPLOY=true`；数据库回退按 [迁移回退手册](../../docs/migration-rollback-local.md) 执行

## 安全边界

- 仓库只保存非秘密值和 Secret 名称，不保存密码、kubeconfig 或令牌
- 生产身份、目标库名、Nacos 地址和允许网段属于环境输入，需在 `values-cce.yaml` 或流水线环境变量中确认后填写
- 首版不做旧版本/旧数据兼容，兼容与增量迁移回退在后续波次再评估
