# Redis Operator

一个简化版 Redis Operator：用一条 `RedisCluster` 资源描述一个 Redis 集群，
operator 负责把它变成「1 主 + N-1 从」的 StatefulSet，并把**真实的**复制关系
（从主节点的 `INFO replication` 读出来的）写回 status。

```yaml
apiVersion: cache.example.com/v1alpha1
kind: RedisCluster
metadata:
  name: mycache
spec:
  replicas: 3        # 1 主(pod-0) + 2 从(pod-1, pod-2)
```

## 验收结果

三条验收场景在本地集群（Docker Desktop 内置 Kubernetes，kind）上实测通过，
完整原始输出见 [docs/acceptance-report.md](docs/acceptance-report.md)：

| 场景 | 判据 | 实测结果 |
|---|---|---|
| 删除从 Pod | 自动重建并重新加入复制拓扑，`connectedReplicas` 回到 2 | ✅ 35 秒（含 full sync） |
| 篡改 StatefulSet `replicas` | 被 operator 纠正回 3 | ✅ 0.42 秒 |
| 篡改 ClusterIP Service `selector` | 被恢复成只选主节点 pod-0 | ✅ 0.25 秒 |

9 条技术契约的逐条对照在 [docs/design.md](docs/design.md)，
运行手册与排错速查表在 [docs/runbook.md](docs/runbook.md)。

## 快速开始

### Windows（PowerShell 5.1，没有 make）

```powershell
# 1. 解析依赖并生成 go.sum（克隆后首次必须执行）
go mod tidy

# 2. 编译 + 跑单元测试
.\dev.ps1 build
.\dev.ps1 test

# 3. 生成 CRD / RBAC 并安装
.\dev.ps1 manifests
.\dev.ps1 install

# 4. 本地跑 controller（另开一个窗口）
.\dev.ps1 run

# 5. 创建集群
kubectl apply -f config\samples\cache_v1alpha1_rediscluster.yaml

# 6. 看状态
kubectl get rediscluster mycache
#   NAME      REPLICAS   CONNECTED   PHASE     AGE
#   mycache   3          2           Running  30s
```

`dev.ps1` 是 Makefile 的等价物，支持 `tidy / fmt / vet / build / test / generate /
manifests / install / uninstall / deploy / undeploy / run / docker-build`，
`.\dev.ps1 help` 看完整列表。

> 不想用脚本的话，等价的原生命令就是：
> `go build -o bin\manager.exe .\cmd\main.go`、`go test ./...`、
> `kubectl apply -f config/crd/bases/`、
> `kubectl apply -f config/manager/manager.yaml`、`kubectl apply -k config/rbac/`。
>
> ⚠️ **apply 顺序和 `-k` 都不能省**：
> `config/manager/manager.yaml` 里带着 `redis-operator-system` 命名空间，
> 必须**先于** `config/rbac/` 应用 —— 否则 ServiceAccount 建不出来
> （`namespaces "redis-operator-system" not found`），operator Pod 会卡在
> `serviceaccount "redis-operator-controller-manager" not found`。
> RBAC 目录要用 `-k`（kustomize），`kubectl apply -f config/rbac/` 会把目录里的
> `kustomization.yaml` 当成资源，报 `no matches for kind "Kustomization"`。

Windows 上的三个前置条件：

| 依赖 | 说明 |
|---|---|
| Go ≥ 1.22 | `go version` 能跑起来即可 |
| kubectl | 要在 `PATH` 里，并且能连上一个集群（kind / minikube / 远程集群都行） |
| controller-gen | `dev.ps1 manifests` 会自动 `go install`。脚本依次尝试 **v0.16.4 → v0.17.2 → v0.15.0**：v0.15.0 依赖的 `x/tools v0.20.0` 在 **Go 1.25** 上会编译失败（`invalid array length -delta * delta`，golang/go#74462），v0.16.4 依赖的 `x/tools v0.26.0` 是第一个能在 Go 1.25 上编译的版本，同时兼容 Go 1.22 |

> 🪟 **Windows 上 controller-gen 必须用 import path，不能用 `./...`**
> 这是 controller-tools 的上游 bug（[kubernetes-sigs/controller-tools#1484](https://github.com/kubernetes-sigs/controller-tools/issues/1484)、[#823](https://github.com/kubernetes-sigs/controller-tools/issues/823)）：
> 它先用 `filepath.Abs()` 把路径转绝对路径、**之后**才检查结尾是不是 `...`，而 Windows 的 `GetFullPathNameW` 会把结尾的点吃掉，
> 于是根目录被当成单个目录，生成器只看到根包 —— 报错就是 `-: no Go files in <项目根目录>`。
> 解法是传 import path：`paths=github.com/example/redis-operator/...`。
> `dev.ps1` 和 `Makefile` 都**自动从 go.mod 读模块路径**再拼 `...`，所以你不用管，抄改模块名也不会坏。

> 📦 **`go.sum` 已经包含在仓库里**，克隆后可以直接编译。
> 如果它被删掉或者改坏了，跑一次 `go mod tidy` 就能重新生成；
> 直接跑 `.\dev.ps1 build` 也可以 —— 脚本发现 `go.sum` 缺失会自动补跑一次；
> 如果 `go.sum` 存在但不完整，脚本会识别 `missing go.sum entry` 报错并自动 tidy 后重试。

> ⚠️ **`dev.ps1` 是纯 ASCII + UTF-8 BOM 文件，请勿改动这两点。**
> Windows PowerShell 5.1 读取**没有 BOM** 的脚本时，会按系统 ANSI 代码页（中文 Windows = GBK/936）解码。GBK 是双字节贪心解码，会连同后面的 ASCII 字节（引号、反斜杠）一起吞掉，字符串边界错乱，解析器随后在一个毫不相干的位置报 `表达式或语句中包含意外的标记" }"`。
> 现在脚本正文全为 ASCII、BOM 兜底，双保险。**要改就用英文**，或者另存为「UTF-8 带 BOM」。

仓库带了 `.gitattributes`，强制源码用 LF 换行 —— 启动脚本是 Go 里的 raw string，
如果被转成 CRLF，容器里的 `/bin/sh` 会读到 `set -e\r` 直接退出。operator 内部
也做了 CRLF 归一化，双保险。

### Linux / macOS（Makefile）

```bash
# 1. 解析依赖并生成 go.sum（克隆后首次必须执行）
go mod tidy

# 2. 生成 CRD / RBAC 并安装
make manifests
make install

# 3. 本地跑 controller（另开终端）
make run

# 4. 创建集群
kubectl apply -f config/samples/cache_v1alpha1_rediscluster.yaml

# 5. 看状态
kubectl get rediscluster mycache
#   NAME      REPLICAS   CONNECTED   PHASE     AGE
#   mycache   3          2           Running  30s
```

部署到集群里：

```bash
make docker-build docker-push IMG=<your-registry>/redis-operator-controller-manager:v1
make deploy IMG=<your-registry>/redis-operator-controller-manager:v1
```

Windows 上对应：

```powershell
.\dev.ps1 docker-build -Image <your-registry>/redis-operator-controller-manager:v1
docker push <your-registry>/redis-operator-controller-manager:v1
.\dev.ps1 deploy -Image <your-registry>/redis-operator-controller-manager:v1
```

> 🧱 **节点拉不到 docker.io / gcr.io 时的完整流程**（本地 registry + containerd 配置，
> 配置文件在 `hack/local-registry-hosts.toml`）见 [docs/runbook.md](docs/runbook.md) 的 D 节，
> 或 [docs/acceptance-report.md](docs/acceptance-report.md) 第 6 节。

## 目录结构

```
api/v1alpha1/          RedisCluster 类型定义、Scheme 注册、DeepCopy
cmd/main.go            manager 启动入口
internal/controller/
  rediscluster_controller.go   Reconcile 主循环、事件、状态写回
  statefulset.go               StatefulSet 期望状态构建
  resources.go                  名称/标签/容器/启动脚本
  redis_status.go               INFO replication 解析
  exec_prober.go                探测回退链（DNS → Pod IP → API server exec）
pkg/redis/client.go   极简 RESP 客户端（只需 INFO，无第三方依赖）
config/               Kustomize 清单：CRD、RBAC、manager、samples
hack/                 代码生成模板、本地镜像仓库的 containerd 配置
docs/design.md            设计说明：契约对照、决策记录、验证步骤
docs/acceptance.md        验收清单：每条契约的验证命令与判据
docs/acceptance-report.md 实测验收报告：原始输出、结论、限制说明
docs/runbook.md           运行手册 + 排错速查表
```

## 设计要点

| 要点 | 做法 |
|---|---|
| 声明式收敛 | StatefulSet + 两个 Service 全部用 `controllerutil.CreateOrUpdate`，mutate 只写期望状态 |
| 主从角色 | Pod 启动脚本用 `${HOSTNAME##*-}` 取序号，0 启动为主，其余带 `--replicaof ${MASTER_HOST}` |
| 主节点入口 | ClusterIP Service 的 selector 含 `statefulset.kubernetes.io/pod-name: <sts>-0`，只打到主节点 |
| Pod DNS | Headless Service（`clusterIP: None` + `publishNotReadyAddresses: true`）+ Pod `subdomain`，主节点没 Ready 时从节点也能解析到它 |
| 真实副本数 | `status.connectedReplicas` 来自主节点 `INFO replication` 的 `state=online` 从节点数，不抄 StatefulSet 的 `readyReplicas` |
| 探测回退 | 依次尝试：ClusterIP Service DNS → 主节点 DNS → 主节点 Pod IP → **通过 API server 在主节点 Pod 里 exec `redis-cli info replication`**。最后这一条让 operator 跑在集群外（本地开发）时也能拿到真实副本数 |
| 容错 | 连不上 Redis 不是 Reconcile 错误：写 Unknown 条件 + RequeueAfter，不返回 error |
| 漂移纠正 | 监听 Owned 的 StatefulSet/Service，手工篡改会被下一次 reconcile 立即纠正 |

## 已知限制

- emptyDir 模式下**主节点重建会丢数据**，从节点会被 full sync 清空。自愈范围是「从节点故障后自动重建并重新加入」。
- 无认证（`--protected-mode no`），生产环境需要补 `requirepass`/`masterauth` 或 NetworkPolicy。
- `volumeClaimTemplates` 不可变：从 emptyDir 切到 PVC 需要删掉 StatefulSet。
- RedisCluster 名字最长 54 字符（`+"-headless"` 要放进 63 字符的 DNS-1123 label）。
- 复制关系只在 Pod 启动时建立，运行中手工 `replicaof no one` 摘除的节点需要重启 Pod 才会重新加入。

完整说明见 [docs/design.md](docs/design.md)。

## 验证

```bash
make test    # 单元测试：INFO 解析、期望状态构建、RESP 客户端
```

GitHub Actions（`.github/workflows/ci.yml`）会在每次 push 和 PR 上跑
`gofmt` → `go vet` → `go build` → `go test`，仓库首页的 CI 徽章是实时的。

手工验证步骤（删从 Pod、篡改 replicas、篡改 Service selector）见
[docs/acceptance.md](docs/acceptance.md)，实测结果与原始输出见
[docs/acceptance-report.md](docs/acceptance-report.md)。
