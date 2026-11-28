# 验收清单

> 环境：Windows + PowerShell 5.1 + Docker Desktop 内置 Kubernetes（底层是 kind 集群，控制面节点 `desktop-control-plane`）
> 目标集群：`default` 命名空间，RedisCluster 名为 `mycache`
>
> 📄 **实测执行结果见 [`acceptance-report.md`](./acceptance-report.md)**（2026-11-28，场景一二三全部通过）。
>
> ⚠️ PowerShell 5.1 会吃掉传给原生命令的双引号，`kubectl patch -p '{...}'` 会变成非法 JSON。
> 三种安全写法：`转义\"` / `--patch-file` / `.\dev.ps1 set-image`（脚本内部已处理）。

---

## 0. 前置

```powershell
cd <repo>            # 换成你自己的路径，含 dev.ps1 的那一层
.\dev.ps1 build      # 编译
.\dev.ps1 run        # 启动 controller（另开窗口保持运行）
```

或者把 controller 部署进集群（探测走集群内 DNS，更接近生产形态）：

```powershell
# 节点拉不到 docker.io / gcr.io，必须走本地镜像仓库。
# 完整可复现步骤见 acceptance-report.md 第 6 节 / runbook.md D 节。
docker build `
  --build-arg GO_BUILDER_IMAGE=docker.m.daocloud.io/library/golang:1.22 `
  --build-arg BASE_IMAGE=m.daocloud.io/gcr.io/distroless/static:nonroot `
  --build-arg GOPROXY=https://goproxy.cn,direct `
  -t localhost:5000/redis-operator:v1 .

docker run -d --name kind-registry --restart=always `
  --network kind -p 5000:5000 docker.m.daocloud.io/library/registry:2
docker push localhost:5000/redis-operator:v1

# 节点 containerd 需要知道这个明文 HTTP 仓库（certs.d 改完要重启 containerd）
docker exec desktop-control-plane mkdir -p '/etc/containerd/certs.d/kind-registry:5000'
docker cp .\hosts.toml 'desktop-control-plane:/etc/containerd/certs.d/kind-registry:5000/hosts.toml'
docker exec desktop-control-plane systemctl restart containerd

# image 字段改成仓库地址（config/manager/manager.yaml）
# 注意 apply 顺序：manager.yaml 先建命名空间，rbac 后建 ServiceAccount
kubectl apply -f config\manager\manager.yaml
kubectl apply -k config\rbac\
kubectl -n redis-operator-system rollout status deployment/redis-operator-controller-manager
```

---

## 1. 基线：1 主 2 从

```powershell
kubectl apply -f config\samples\cache_v1alpha1_rediscluster.yaml
.\dev.ps1 status
```

**期望**

| 检查项 | 期望输出 | 证明的契约 |
|---|---|---|
| `kubectl get rediscluster mycache` | `REPLICAS=3 CONNECTED=2 PHASE=Running` | 1、7 |
| `kubectl get pod -l app.kubernetes.io/instance=mycache` | 3 个 Pod 全部 `1/1 Running` | 1 |
| `kubectl get svc -l app.kubernetes.io/instance=mycache` | `mycache-headless` 的 `CLUSTER-IP=None`；`mycache-client` 是 ClusterIP | 3、4 |
| `kubectl exec mycache-0 -- redis-cli -p 6379 info replication` | `role:master`、`connected_slaves:2`、两个 `state=online` | 2、5、6 |
| `kubectl exec mycache-1 -- redis-cli -p 6379 info replication` | `role:slave`、`master_link_status:up` | 2 |
| `kubectl exec mycache-2 -- redis-cli -p 6379 info replication` | `role:slave`、`master_link_status:up` | 2 |

**关键证据**（来自实际运行）：

```
role:master
connected_slaves:2
slave0:ip=10.244.0.22,port=6379,state=online,offset=462,lag=1
slave1:ip=10.244.0.23,port=6379,state=online,offset=462,lag=0
```

`slave0:ip` 与 Pod IP 完全一致 → 证明 `--replica-announce-ip` + Downward API 注入 `POD_IP` 生效（契约 6）。

---

## 2. 场景一：删除从 Pod → 自动重建并重新加入

```powershell
kubectl delete pod mycache-2
kubectl get pod -l app.kubernetes.io/instance=mycache -w     # 观察自动重建

kubectl exec mycache-0 -- redis-cli -p 6379 info replication | Select-String "slave2"
#   slave2:ip=<新的 Pod IP>,state=online

kubectl get rediscluster mycache -o jsonpath="{.status.connectedReplicas}"
#   2
```

**期望**：`mycache-2` 被 StatefulSet 重建（名字相同、IP 变化），主节点上的 `slave2` 记录换成新 IP 且 `state=online`，`connectedReplicas` 回到 2。

**证明了**：从节点故障后能自愈并重新加入复制拓扑。**注意**：这是"从节点"的自愈，见第 5 节的限制说明。

---

## 3. 场景二：篡改 StatefulSet replicas → 被 operator 纠正

```powershell
kubectl patch sts mycache --type=merge -p '{\"spec\":{\"replicas\":1}}'

kubectl get sts mycache -w -o jsonpath="{.spec.replicas}"
#   1 → 3（几秒内被改回）

kubectl get pod -l app.kubernetes.io/instance=mycache
#   mycache-2 重新出现
```

**期望**：`spec.replicas` 迅速回到 3，第三个 Pod 重新被创建。

**证明了**：
- 期望状态由 CR 的 `spec.replicas` 决定，StatefulSet 只是被 reconcile 的对象（契约 1）；
- 纠正**不是等 30 秒周期**触发的 —— controller `Owns(&StatefulSet{})`，篡改事件本身立即触发 reconcile。

---

## 4. 场景三：篡改 ClusterIP Service selector → 被纠正

```powershell
# 必须整体替换 selector。用 merge patch 会把 foo=bar 合并进旧 selector，
# 而旧的 pod-name 标签还在，selector 依然能选中 Pod，测不出问题。
kubectl patch svc mycache-client --type=json `
  -p '[{\"op\":\"replace\",\"path\":\"/spec/selector\",\"value\":{\"foo\":\"bar\"}}]'

kubectl get svc mycache-client -o jsonpath="{.spec.selector}"
#   恢复为：app.kubernetes.io/instance=mycache, app.kubernetes.io/name=redis,
#           statefulset.kubernetes.io/pod-name=mycache-0

kubectl get endpointslices -l kubernetes.io/service-name=mycache-client
#   只有 mycache-0 的 IP
```

**期望**：selector 被立刻恢复成"只选 pod-0"。

**证明了**：
- ClusterIP Service 永远锁定主节点（契约 4）；
- 篡改 Service 同样会被立即纠正（`Owns(&Service{})`）。

---

## 5. 补充验证

### 5.1 扩缩容

```powershell
kubectl patch rediscluster mycache --type=merge -p '{\"spec\":{\"replicas\":5}}'
kubectl get pod -l app.kubernetes.io/instance=mycache          # 5 个
kubectl exec mycache-0 -- redis-cli -p 6379 info replication | Select-String connected_slaves   # 4
```

### 5.2 证明 connectedReplicas 不是抄 StatefulSet

```powershell
kubectl exec mycache-1 -- redis-cli -p 6379 replicaof no one    # 把 mycache-1 从主节点摘掉

kubectl exec mycache-0 -- redis-cli -p 6379 info replication | Select-String "slave1|connected_slaves"
kubectl get rediscluster mycache -o jsonpath="{.status.connectedReplicas}"   # 1
kubectl get rediscluster mycache -o jsonpath="{.status.stsReadyReplicas}"    # 仍是 2
```

**证明了**：`connectedReplicas` 来自 `INFO replication`，与 StatefulSet 的 `readyReplicas` 是两个独立的量（契约 7 的核心）。

恢复：

```powershell
kubectl exec mycache-1 -- redis-cli -p 6379 replicaof mycache-0.mycache-headless.default.svc.cluster.local 6379
```

### 5.3 主节点重建（注意数据丢失）

```powershell
kubectl delete pod mycache-0
kubectl exec mycache-0 -- redis-cli -p 6379 info replication | Select-String role   # role:master
```

序号 0 永远以主节点身份重建（契约 2）。

> ⚠️ **emptyDir 模式下主节点重建会丢数据**，从节点会被 full sync 清空。
> 自愈能力应表述为"**从节点**故障后自动重建并重新加入"，不要写成"任意 Pod 故障自愈"。
> 需要持久化时给 CR 加 `spec.storage.size`，PVC 模板在 StatefulSet 创建时确定，
> 中途切换需要删掉 StatefulSet（`volumeClaimTemplates` 不可变，operator 会打
> `StorageModeMismatch` 警告事件）。

---

## 6. 契约对照总表

| # | 契约 | 验证方式 | 结果 |
|---|---|---|---|
| 1 | CreateOrUpdate 管理 STS + 2 个 Service，mutate 只写期望状态 | 场景二、三 | ✅ |
| 2 | 一个 STS 模板，`HOSTNAME##*-` 判主从 | `info replication` 的 role | ✅ |
| 3 | Headless：`clusterIP: None` + `publishNotReadyAddresses: true` | `kubectl get svc` + 从节点能解析主节点 | ✅ |
| 4 | ClusterIP Service 选择器含 `pod-name: <sts>-0` | `kubectl get svc -o yaml` | ✅ |
| 5 | `MASTER_HOST = <sts>-0.<headless>.<ns>.svc.cluster.local` | 从节点成功连接 | ✅ |
| 6 | 注入 `POD_IP` 并传给 `--replica-announce-ip` | `slave0:ip=` == Pod IP | ✅ |
| 7 | `connectedReplicas` 来自 `INFO replication` | 场景 5.2 | ✅ |
| 8 | 连不上不是 Reconcile 错误：Unknown 条件 + RequeueAfter | 观察 Pod 未起来时 status 仍被更新、controller 不退出 | ✅ |
| 9 | 所有子资源 `SetControllerReference` | `kubectl get sts,svc -o yaml` 的 `ownerReferences` | ✅ |
