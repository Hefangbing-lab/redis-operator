# RedisCluster Operator 设计说明 v2

> 状态：已按 review 意见修订，作为代码实现的依据。
> 技术栈：Kubebuilder v3+ / controller-runtime v0.18 / Go 1.22
> API：`cache.example.com/v1alpha1`，RedisCluster，Namespaced

角色约定：`pod-0` 永远是主节点（master），`pod-1..N-1` 是它的从节点（replica）。

---

## 1. 四个决策的最终结论

| # | 决策点 | 结论 | 落地位置 |
|---|---|---|---|
| 1 | Headless Service 类型漂移 | **不自动修复**，打 Warning Event + 写 Unknown 条件 + RequeueAfter，不返回 error | `rediscluster_controller.go: headlessServiceDrift()` / `Reconcile()` Guard 2 |
| 2 | `PodManagementPolicy` | **Parallel**，从节点自己在 entrypoint 里等主节点 | `statefulset.go: desiredStatefulSet()` |
| 3 | 从节点等待主节点的机制 | **去掉 `nslookup`**，改用 `redis-cli -t 2 ... ping` 重试 30 次；`redis-cli` 是官方镜像自带工具，debian / alpine 都有 | `resources.go: startupScript` |
| 4 | 主节点重建后的数据行为 | **明确写进文档与注释**：emptyDir 下主节点重建数据丢失，从节点会被 sync 清空；自愈范围限定为"从节点重建并重新加入" | 本文档 §6 / `resources.go` 的 `StorageSpec` 注释 |

### 关于决策 3 的两个细节

- `redis-cli -t <timeout>` 是官方文档里的**连接超时（秒）**，默认 0 表示不限制。加了 `-t 2` 之后，DNS 解析不出来或端口不通时 2 秒内返回，不会把容器挂死。
- 等待循环最多 30 次（约 60 秒）。**超时后仍然 exec redis-server**：`--replicaof` 指向的主节点不可达时，Redis 7 自身会每秒重试复制握手而不会退出。所以这个循环是"锦上添花"，不是"生死攸关"——最坏情况只是多等 60 秒。

### 关于决策 1 的边界

`spec.clusterIP` 是不可变字段。如果有人把 headless Service 删掉、手工建了一个普通 ClusterIP Service，operator **无法原地修复**（改字段会被 API Server 拒绝，形成永久错误循环）。

两种兜底里选了"报告而不自愈"：

- ❌ delete + recreate：operator 表现得像激进的自动修复器，而且误删 Service 会打断正在运行的 Pod 的 subdomain DNS，风险大于收益。
- ✅ Warning Event + Unknown 条件 + `kubectl describe rediscluster` 可见：把决定权交还给人。

---

## 2. 契约 → 代码 对照表

| 契约 | 实现 | 位置 |
|---|---|---|
| 1. CreateOrUpdate 管理 STS + 两个 Service，mutate 只写期望状态 | 三个 `ensure*()` 函数，mutate 内只有赋值，无读操作、无网络调用 | `rediscluster_controller.go: ensureHeadlessService / ensureClientService / ensureStatefulSet` |
| 2. 一个 STS 模板，`HOSTNAME##*-` 判序号，0 为主，其余 `--replicaof` | `startupScript` 常量 | `resources.go: startupScript` |
| 3. Headless：`clusterIP: None` + `publishNotReadyAddresses: true` | mutate 内赋值 | `ensureHeadlessService` |
| 4. ClusterIP Service 选择器含 `statefulset.kubernetes.io/pod-name: <sts>-0` | `clientSelectorLabels()` | `resources.go: clientSelectorLabels` |
| 5. `MASTER_HOST = <sts>-0.<headless>.<ns>.svc.cluster.local` | `buildNames()` 写死为 env value | `resources.go: buildNames` |
| 6. 注入 `POD_IP`（status.podIP）并传给 `--replica-announce-ip` | Downward API + 脚本 | `resources.go: redisContainer / startupScript` |
| 7. `connectedReplicas` 来自 `INFO replication`，不抄 `readyReplicas` | `parseReplication()` + `ReplicaCount()` | `redis_status.go` |
| 8. 连不上不是 Reconcile 错误：Unknown 条件 + RequeueAfter | `Reconcile()` 的 probe 分支 | `rediscluster_controller.go` |
| 9. 所有子资源 `SetControllerReference` | 三个 mutate 函数的最后一行 | `rediscluster_controller.go` |

---

## 3. Reconcile 主流程

```
0. Get CR → NotFound 直接返回
   DeletionTimestamp 非空 → 返回（无 finalizer，靠 ownerRef GC）

1. Guard 1：派生名长度 > 63 → Warning Event + Unknown 条件 + RequeueAfter 30s
2. Guard 2：headless Service 类型漂移 → Warning Event + Unknown 条件 + RequeueAfter 30s
3. ensure headless Service   （clusterIP=None, publishNotReadyAddresses=true）
4. ensure client Service     （selector 含 pod-name=<sts>-0；绝不写 spec.clusterIP）
5. ensure StatefulSet        （replicas 直写期望值；immutable 字段仅在创建时设置）
6. 探测主节点（按顺序回退）
   ├─ ClusterIP Service DNS   （集群内最快，锁定 pod-0）
   ├─ 主节点 DNS              <sts>-0.<headless>.<ns>.svc.cluster.local
   ├─ 主节点 Pod IP           （网络可达时）
   └─ 通过 API server exec    （operator 跑在集群外时唯一可行的路径）
   ├─ 成功 → connectedReplicas = INFO replication 里 state=online 的从节点数
   │         Ready=True/False + phase
   └─ 失败 → Ready=Unknown(RedisUnreachable) + RequeueAfter 10s，**不返回 error**
7. Status().Patch（merge patch，避免与并发的 spec 修改冲突）
```

> **为什么要有 exec 这条回退？**
> operator 通常在集群内运行，这时集群 DNS 能解析，前三条就够了。
> 但开发时常用 `dev.ps1 run` 把 operator 跑在笔记本上——此时集群内的
> `*.svc.cluster.local` 域名**根本解析不了**（kind 的 CoreDNS 在节点容器里）。
> 没有 exec 回退，本地跑的时候 `status.connectedReplicas` 会永远是 Unknown。
> exec 走 API server，宿主机到集群的可达性就够了（`kubectl exec` 能用，它就能用）。
> 代价是 RBAC 需要 `pods/exec` 的 create 权限。

事件源：`For(&RedisCluster{}).Owns(&StatefulSet{}).Owns(&Service{})`
→ 手工篡改 STS / Service 会**立刻**触发 reconcile 纠正，而不是等 30s 周期。

---

## 4. Pod 启动脚本（最终版）

```sh
set -e

ORDINAL="${HOSTNAME##*-}"
PORT="${REDIS_PORT:-6379}"

if [ "${ORDINAL}" = "0" ]; then
  # pod-0 is always the master of the cluster.
  exec redis-server \
    --port "${PORT}" \
    --bind 0.0.0.0 \
    --dir /data \
    --appendonly yes \
    --protected-mode no
else
  # pod-1 .. pod-N are replicas.
  attempt=0
  while [ "${attempt}" -lt 30 ]; do
    if redis-cli -t 2 -h "${MASTER_HOST}" -p "${PORT}" ping 2>/dev/null | grep -q '^PONG'; then
      break
    fi
    attempt=$((attempt + 1))
    sleep 2
  done

  exec redis-server \
    --port "${PORT}" \
    --bind 0.0.0.0 \
    --dir /data \
    --appendonly yes \
    --protected-mode no \
    --replica-announce-ip "${POD_IP}" \
    --replica-announce-port "${PORT}" \
    --replicaof "${MASTER_HOST}" "${PORT}"
fi
```

说明：

- 主节点分支**不带** `--replica-announce-ip`：只有从节点需要向主节点上报自己的地址，master 没有上游，主节点设置它只会让人误解。
- `--protected-mode no` 是**必须的**：Redis 7 在无密码 + 非 loopback 连接时默认开启 protected mode，会拒掉来自其他 Pod 和 ClusterIP Service 的连接。代价是没有认证——生产环境需要 `requirepass` / `masterauth` 或 NetworkPolicy。
- `--dir /data` + `--appendonly yes`：数据目录挂载在 `/data`（emptyDir 或 PVC）。

---

## 5. INFO 解析口径

`INFO replication` 里有两个可用字段：

- `connected_slaves:2` —— 已建立连接的从节点数，**包含仍在 `state=sync` / `state=send_bulk` 的半连接**。
- `slave0:ip=...,state=online,offset=...` —— 每个从节点的明细。

**本实现的口径**：`status.connectedReplicas` 以 `slaveN` 中 `state=online` 的数量为准（更严格、更接近"真正可用"）；只有在完全没有 `slaveN` 行时才回退到 `connected_slaves`。

> 这是与 review 建议的**唯一分歧**：review 建议"优先用 connected_slaves 作为返回值"。这里反过来取，因为 `connected_slaves` 把还在同步中的从节点也算上了，直接当"已连接副本数"偏乐观。两个值都会打进 operator 日志，方便对照。

解析时注意：`slave_repl_offset` 也以 `slave` 开头，必须用 `^slave[0-9]+$` 过滤，否则会被误当成一个从节点。代码里用正则处理（`redis_status.go: slaveKeyPattern`）。

---

## 6. 已知限制（必须写进简历/答辩口径）

1. **emptyDir 下主节点重建会丢数据**：主节点重建后是空实例，从节点会被 full sync 清空。自愈能力限定为"**从节点**故障后自动重建并重新加入"，不要写成"任意 Pod 故障自愈"。
2. **没有认证**：`--protected-mode no` + 无 `requirepass`，集群内任意 Pod 都能读写主节点。生产需要补认证或 NetworkPolicy。
3. **存储模式不可切换**：`volumeClaimTemplates` 是 StatefulSet 的不可变字段，从 emptyDir 切到 PVC（或反之）需要删掉 StatefulSet。代码里检测到不一致会打 `StorageModeMismatch` Warning Event。
4. **名字长度**：`<name>-headless` 必须 ≤ 63 → CR 名 ≤ 54。CRD 里有 CEL 规则 `size(self.metadata.name) <= 54` 做前置校验，controller 里还有一道兜底。
5. **拓扑只在启动时配置**：operator 只在 Pod 创建时通过 `--replicaof` 建立复制关系。运行中手工 `replicaof no one` 摘除的节点，只有 Pod 重启才会重新加入。

---

## 7. 验证步骤

> ⚠️ **Windows PowerShell 5.1 提示**
> `kubectl patch ... -p '{...}'` 里的双引号会被 PowerShell 5.1 **吃掉**，kubectl 收到的是
> `{spec:{replicas:1}}`，API Server 会报 `invalid character 's' looking for beginning of object key string`。
> 三种安全写法，任选其一：
>
> ```powershell
> # A. 转义双引号（最省事）
> kubectl patch sts mycache --type=merge -p '{\"spec\":{\"replicas\":1}}'
>
> # B. 补丁文件（最稳，跨平台）
> '{"spec":{"replicas":1}}' | Set-Content -Path patch.json -Encoding ascii
> kubectl patch sts mycache --type=merge --patch-file patch.json
>
> # C. 用项目脚本（推荐，脚本内部已处理）
> .\dev.ps1 set-image -Image docker.m.daocloud.io/library/redis:7-alpine
> ```

### 0. 准备

```bash
# Linux / macOS
go mod tidy                      # 首次必须执行：生成 go.sum
make manifests                   # 生成 CRD 与 RBAC
make install                     # 安装 CRD
make run                         # 本地跑 controller（另开终端）
```

```powershell
# Windows PowerShell 5.1（没有 make，用 dev.ps1）
go mod tidy
.\dev.ps1 manifests
.\dev.ps1 install
.\dev.ps1 run
```

### 1. 基线：1 主 2 从

```bash
kubectl apply -f config/samples/cache_v1alpha1_rediscluster.yaml

kubectl get sts,svc,pod -l app.kubernetes.io/instance=mycache -o wide
kubectl get rediscluster mycache -o jsonpath='{.status.connectedReplicas}{"\n"}'   # 2
kubectl get rediscluster mycache                                                  # PHASE=Running, Connected=2

kubectl exec mycache-0 -- redis-cli -p 6379 info replication | head -3   # role:master, connected_slaves:2
kubectl exec mycache-1 -- redis-cli -p 6379 info replication | grep role  # role:slave
kubectl exec mycache-2 -- redis-cli -p 6379 info replication | grep role  # role:slave
```

### 2. 删除从 Pod → 自动重建并重新加入

```bash
kubectl delete pod mycache-2
kubectl get pod -w -l app.kubernetes.io/instance=mycache      # 观察重建

kubectl exec mycache-0 -- redis-cli -p 6379 info replication | grep -E 'connected_slaves|slave2'
#   slave2:ip=<新 IP>,state=online
kubectl get rediscluster mycache -o jsonpath='{.status.connectedReplicas}{"\n"}'   # 回到 2
```

### 3. 篡改 StatefulSet replicas → 被纠正

```bash
kubectl patch sts mycache --type=merge -p '{"spec":{"replicas":1}}'

kubectl get sts mycache -w -o jsonpath='{.spec.replicas}{"\n"}'   # 数秒内回到 3
kubectl get pod -l app.kubernetes.io/instance=mycache             # mycache-2 重新出现
```

因为 operator `Owns(&StatefulSet{})`，篡改会**立刻**触发 reconcile。

### 4. 篡改 ClusterIP Service selector → 被纠正

```bash
# 必须整体替换 selector。merge patch 会把 foo=bar 合并进旧 selector，
# 而旧的 pod-name 标签还在，结果 selector 依然能选中 Pod，测不出问题。
kubectl patch svc mycache-client --type=json \
  -p '[{"op":"replace","path":"/spec/selector","value":{"foo":"bar"}}]'

kubectl get svc mycache-client -o jsonpath='{.spec.selector}{"\n"}'
#   恢复成 app.kubernetes.io/instance=mycache, app.kubernetes.io/name=redis,
#           statefulset.kubernetes.io/pod-name=mycache-0

kubectl get endpointslices -l kubernetes.io/service-name=mycache-client
#   只有 mycache-0 的 IP
```

### 5. 补充验证

```bash
# 扩缩容
kubectl patch rediscluster mycache --type=merge -p '{"spec":{"replicas":5}}'
kubectl get pod -l app.kubernetes.io/instance=mycache                        # 5 个
kubectl exec mycache-0 -- redis-cli info replication | grep connected_slaves  # 4

# 摘掉一个从节点，观察 status 与 STS 视角的差异
kubectl exec mycache-1 -- redis-cli replicaof no one
kubectl exec mycache-0 -- redis-cli info replication | grep -E 'connected_slaves|slave1'
kubectl get rediscluster mycache -o jsonpath='{.status.connectedReplicas}{"\n"}'  # 1
kubectl get rediscluster mycache -o jsonpath='{.status.stsReadyReplicas}{"\n"}'    # 仍是 2
# → 证明 connectedReplicas 来自 INFO，而不是抄 StatefulSet 的 readyReplicas

# 恢复
kubectl exec mycache-1 -- redis-cli replicaof mycache-0.mycache-headless.default.svc.cluster.local 6379

# 删除主节点 Pod：序号 0 仍然以主节点身份重建
kubectl delete pod mycache-0
kubectl exec mycache-0 -- redis-cli info replication | grep role   # role:master
# 注意：emptyDir 下主节点重建会丢数据，见 §6.1

# CR 名超长会被 CEL 规则拒绝
kubectl apply -f - <<'EOF'
apiVersion: cache.example.com/v1alpha1
kind: RedisCluster
metadata:
  name: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
spec:
  replicas: 3
EOF
# → metadata.name must be at most 54 characters ...
```
