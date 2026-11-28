# 交接说明（给本地会话的 Agent）

> 把这份文件放在项目根目录，本地会话里让 Agent 先读它，可以省掉大量重复解释。

---

## 1. 项目是什么

- **路径**：本仓库根目录（含 `dev.ps1` 的那一层）。仓库地址：https://github.com/Hefangbing-lab/redis-operator
- **内容**：简化版 Redis Operator（Kubebuilder v3+ / controller-runtime v0.18 / Go 1.22+）
- **CRD**：`cache.example.com/v1alpha1` 的 `RedisCluster`，namespaced
- **语义**：`spec.replicas` = 总实例数 = 1 主（pod-0）+ N-1 从（pod-1..N）
- **模块路径**：`github.com/example/redis-operator`

## 2. 当前状态（截至交接时）

| 项 | 状态 |
|---|---|
| `go build` | ✅ 通过 |
| `go test ./...` | ✅ 通过（internal/controller 22.8%、pkg/redis 57.1%） |
| controller-gen v0.16.4 生成 CRD/RBAC | ✅ 通过（Windows 需用 import path） |
| CRD 安装 | ✅ `redisclusters.cache.example.com configured` |
| 集群运行 | ✅ `CONNECTED=2 / PHASE=Running`，3 个 Pod `1/1 Running` |
| **验收三条场景** | ✅ **全部通过**（2026-11-28，报告见 `docs/acceptance-report.md`） |
| **operator 部署进集群** | ✅ 集群内 Deployment，镜像 `kind-registry:5000/redis-operator:v1`（本地 registry） |

## 3. 环境事实（很重要，别再猜错）

- **Windows + PowerShell 5.1**（不是 PowerShell 7），无 `make`
- **Go 1.27**（`go env GOVERSION` 实测），GOPATH = `D:\GoWorks`
- **集群是 Docker Desktop 内置 Kubernetes**（底层是 **kind** 集群），控制面节点名 `desktop-control-plane`。
  节点镜像为 `kindest/node` 系，CNI 是 kindnetd，容器运行时 containerd 2.3.1。
  kind / k3d **CLI 没装**，但 `docker exec desktop-control-plane ctr -n k8s.io images import` 可用（等价于 kind load）
- **Docker Desktop 必须开着**，否则 API Server（`https://127.0.0.1:61753`）直接拒绝连接，operator 会随之退出
- 集群里跑不起来 `redis:7-alpine`（拉不到 docker.io），CR 的 `spec.image` 已改成 `docker.m.daocloud.io/library/redis:7-alpine`
- 节点的 containerd 只认一个入口 `http://registry-mirror:1273`，**任何 docker.io / gcr.io 的镜像都拉不到**，镜像必须走本地仓库

## 4. 已经踩过的坑（**别重复踩**）

| # | 现象 | 根因 | 解法 |
|---|---|---|---|
| 1 | `kubectl patch -p '{...}'` 报 `invalid character 's'` | PowerShell 5.1 传给原生命令时**吃掉双引号** | 双引号写成 `\"`，或 `--patch-file`，或 `.\dev.ps1 set-image` |
| 2 | `.ps1` 报"表达式或语句中包含意外的标记 }" | PS 5.1 读**无 BOM 的 UTF-8** 按 GBK 解码，中文把引号/括号吃掉 | `.ps1` 必须**纯 ASCII + UTF-8 BOM**（当前 dev.ps1 已满足） |
| 3 | `controller-gen` 装不上：`invalid array length -delta * delta` | Go 1.25 与 `x/tools ≤ v0.25.0` 不兼容（golang/go#74462） | controller-tools 用 **v0.16.4+**（依赖 x/tools v0.26.0） |
| 4 | `controller-gen` 报 `-: no Go files in <根目录>` | Windows 上 `filepath.Abs` 吃掉结尾的 `...`（controller-tools#1484） | 必须用 **import path**：`paths=github.com/example/redis-operator/...`（脚本已自动从 go.mod 读） |
| 5 | 探测 exec 一直 `Timeout occurred` | kubectl ≥1.30 默认走 **WebSocket**，SPDY 握手过不去 | exec 改 WebSocket 优先、SPDY 兜底 |
| 6 | operator 不纠正任何篡改，窗口无新日志 | 单 worker 被一次**永久阻塞**的 exec 占住 | v14 起：exec 15s 硬超时 + 整体探测 45s 上限 |
| 7 | `127.0.0.1:<port>` 连接被拒 | Docker/Rancher Desktop 没开 | 先开运行时 |
| 8 | CRD 里 `description: xxx: yyy` 导致 YAML 解析失败 | 明文标量含 `: ` | 全部改折叠块标量 `>-`；`yamlcheck.js` 可查 |

## 5. 剩下的三件事

### ① 跑验收三条（`docs/acceptance.md` 有完整判据）

```powershell
# ① 删从 Pod → 自动重建并重新加入
kubectl delete pod mycache-2
kubectl exec mycache-0 -- redis-cli -p 6379 info replication | Select-String "slave2"
kubectl get rediscluster mycache -o jsonpath="{.status.connectedReplicas}"    # 期望 2

# ② 篡改 StatefulSet replicas → 被纠正
kubectl patch sts mycache --type=merge -p '{\"spec\":{\"replicas\":1}}'
kubectl get sts mycache -o jsonpath="{.spec.replicas}"                        # 期望几秒内回到 3

# ③ 篡改 ClusterIP Service selector → 被纠正
kubectl patch svc mycache-client --type=json `
  -p '[{\"op\":\"replace\",\"path\":\"/spec/selector\",\"value\":{\"foo\":\"bar\"}}]'
kubectl get svc mycache-client -o jsonpath="{.spec.selector}"                  # 期望含 pod-name=mycache-0
kubectl get endpointslices -l kubernetes.io/service-name=mycache-client
```

### ② 把 operator 部署进集群（作业推荐形态）—— ✅ 已完成

探测走集群内 DNS，不需要 exec 回退，也是生产真实形态。
节点拉不到 docker.io / gcr.io，所以镜像走**本地 registry**：

```powershell
# 1) 构建（Dockerfile 已支持镜像站 build arg）
docker build --build-arg GO_BUILDER_IMAGE=docker.m.daocloud.io/library/golang:1.22 `
             --build-arg BASE_IMAGE=m.daocloud.io/gcr.io/distroless/static:nonroot `
             --build-arg GOPROXY=https://goproxy.cn,direct `
             -t localhost:5000/redis-operator:v1 .
# 2) 本地 registry 挂到 kind 网络
docker run -d --name kind-registry --restart=always --network kind -p 5000:5000 `
  docker.m.daocloud.io/library/registry:2
docker push localhost:5000/redis-operator:v1
# 3) 节点 containerd 认这个明文仓库（certs.d 改完必须重启 containerd）
#    hosts.toml: server = "http://kind-registry:5000"
#                [host."http://kind-registry:5000"] capabilities = ["pull","resolve","push"]
# 4) config/manager/manager.yaml 的 image 改成 kind-registry:5000/redis-operator:v1
# 5) apply 顺序：manager.yaml（建命名空间）-> rbac（建 ServiceAccount）
```

完整步骤与实测输出见 `docs/acceptance-report.md` 第 6 节、`docs/runbook.md` D 节。

### ③ 写报告 —— ✅ 已完成

- `docs/design.md` —— 设计说明、契约对照表、决策记录、已知限制
- `docs/acceptance.md` —— 9 条契约的验证命令 / 期望输出 / 判据（清单）
- `docs/acceptance-report.md` —— **实测验收报告**（2026-11-28，含原始输出、结论、限制说明）
- `docs/runbook.md` —— 完整运行手册 + 排错速查表

## 6. 9 条技术契约（实现必须保持）

1. Reconcile 用 `controllerutil.CreateOrUpdate` 管理 StatefulSet + 两个 Service，mutate 只写期望状态
2. 一个 StatefulSet 模板；Pod 启动脚本用 `HOSTNAME##*-` 判序号，0 为主，其余 `--replicaof ${MASTER_HOST} 6379`
3. Headless Service：`clusterIP: None` + `publishNotReadyAddresses: true`
4. ClusterIP Service 选择器必须含 `statefulset.kubernetes.io/pod-name: <sts>-0`（锁定主节点）
5. `MASTER_HOST = <sts>-0.<headless>.<ns>.svc.cluster.local`
6. 注入 `POD_IP`（status.podIP，Downward API）并传给 `--replica-announce-ip`
7. `status.connectedReplicas` 来自主节点 `INFO replication`（`slaveN` 中 `state=online` 的数量），**不能**抄 StatefulSet 的 `readyReplicas`
8. 连不上 Redis 不是 Reconcile 错误：写 Unknown 条件 + RequeueAfter，不返回 error
9. 所有子资源 `SetControllerReference`

## 7. 已知限制（写报告时要写进限制说明）

- emptyDir 模式下**主节点重建会丢数据**，从节点会被 full sync 清空。自愈范围限定为"**从节点**故障后自动重建并重新加入"，不要写成"任意 Pod 故障自愈"
- 无认证（`--protected-mode no`），生产需补 `requirepass`/`masterauth` 或 NetworkPolicy
- `volumeClaimTemplates` 不可变：从 emptyDir 切到 PVC 需要删 StatefulSet（operator 会打 `StorageModeMismatch` 事件）
- RedisCluster 名字最长 54 字符（`+"-headless"` 要放进 63 字符的 DNS-1123 label）
- 复制关系只在 Pod 启动时建立；运行中手工 `replicaof no one` 摘除的节点需要重启 Pod 才回来

## 8. 关键文件

| 文件 | 作用 |
|---|---|
| `dev.ps1` | Windows 版开发脚本（Makefile 的等价物），任务：`tidy/fmt/vet/build/test/generate/manifests/install/uninstall/deploy/undeploy/run/docker-build/sample/status/set-image/demo` |
| `docs/design.md` | 设计说明 v2：契约对照、决策记录、探测回退链 |
| `docs/acceptance.md` | 验收清单：每条契约的验证命令与判据 |
| `docs/runbook.md` | 运行手册 + 排错速查表 |
| `internal/controller/` | Reconcile 主循环、期望状态构建、INFO 解析、exec 探测回退 |
| `pkg/redis/client.go` | 极简 RESP 客户端（只需 INFO，零第三方依赖） |
