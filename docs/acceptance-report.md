# 验收报告（2026-11-28）

> 结论：**验收三条全部通过**，operator 以集群内 Deployment 形态运行，RedisCluster `mycache` 稳态 `REPLICAS=3 / CONNECTED=2 / PHASE=Running`。
> 原始输出见各场景的「实测输出」小节，全部为本次实际执行的终端回显（未做美化）。
> 判据来源：[`acceptance.md`](./acceptance.md)（清单与期望值），本文件是它的**执行结果**。

---

## 0. 验收环境

| 项 | 实测值 |
|---|---|
| 集群 | **Docker Desktop 内置 Kubernetes**（底层是 kind 集群，节点 `desktop-control-plane`） |
| API server / kubelet | v1.36.1 / v1.36.1（kubectl 客户端 v1.32.3，版本偏差告警可忽略） |
| 节点容器运行时 | containerd 2.3.1，CNI 为 kindnetd |
| 操作系统 | Windows + PowerShell 5.1，Go 1.27.0，GOPATH `D:\GoWorks` |
| operator 部署形态 | 集群内 Deployment `redis-operator-controller-manager`（namespace `redis-operator-system`） |
| operator 镜像 | `kind-registry:5000/redis-operator:v1`（本地 registry，详见第 6 节） |
| 目标 CR | `default/mycache`，`spec.replicas=3`，`spec.image=docker.m.daocloud.io/library/redis:7-alpine` |

> ⚠️ **环境事实更正**：交接文档写的是"Rancher Desktop 内置 K8s"，实测**不是** Rancher Desktop。
> 证据：kubeconfig context 为 `docker-desktop`、API server 在 `127.0.0.1:61753`、节点容器可
> `docker exec desktop-control-plane` 进入且被 Docker Desktop 从 `docker ps` 隐藏、CNI 镜像为
> `kindest/kindnetd`、节点里存在 `kindest/node` 系列镜像、`wsl -l` 中**没有** rancher-desktop 发行版、
> 进程列表中**没有** Rancher Desktop 进程。
> 这个区别很关键：kind 集群的 `kind load` 路径（等价于 `docker exec <node> ctr -n k8s.io images import`）
> 在这里其实是可用的；另外节点默认只通过 `http://registry-mirror:1273` 拉镜像，拉不到 docker.io。

---

## 1. 基线：1 主 2 从

```
=== rediscluster ===
NAME      REPLICAS   CONNECTED   PHASE     AGE
mycache   3          2           Running   13h

=== pods ===
NAME        READY   STATUS    RESTARTS      AGE   IP            NODE
mycache-0   1/1     Running   1 (34m ago)   13h   10.244.0.18   desktop-control-plane
mycache-1   1/1     Running   1 (34m ago)   12h   10.244.0.19   desktop-control-plane
mycache-2   1/1     Running   1 (34m ago)   12h   10.244.0.20   desktop-control-plane

=== master replication BEFORE ===
# Replication
role:master
connected_slaves:2
slave0:ip=10.244.0.19,port=6379,state=online,offset=2772,lag=0
slave1:ip=10.244.0.20,port=6379,state=online,offset=2772,lag=1
```

| 检查项 | 期望 | 实测 | 契约 |
|---|---|---|---|
| `kubectl get rediscluster mycache` | `REPLICAS=3 CONNECTED=2 PHASE=Running` | ✅ 一致 | 1、7 |
| Pod 数量与状态 | 3 个 `1/1 Running` | ✅ 一致 | 1 |
| `mycache-headless` | `CLUSTER-IP=None` | ✅ `None publishNotReadyAddresses=true` | 3 |
| `mycache-client` | ClusterIP，`10.96.147.18` | ✅ | 4 |
| `mycache-0` 的 `INFO replication` | `role:master`、`connected_slaves:2` | ✅ | 2、5、6 |
| `slave0/slave1` 的 `ip` | 等于 Pod IP | ✅ `10.244.0.19` / `10.244.0.20` 与 Pod IP 一致 | 6 |

---

## 2. 场景一：删除从 Pod → 自动重建并重新加入 ✅

**命令**

```powershell
kubectl delete pod mycache-2
```

**实测输出**

```
T0 = 10:32:31
pod "mycache-2" deleted
T1 = 10:32:32  (deleted)

=== pods right after delete ===        （删除后第 5 秒）
NAME        READY   STATUS    RESTARTS      AGE   IP            NODE
mycache-0   1/1     Running   1 (34m ago)   13h   10.244.0.18   desktop-control-plane
mycache-1   1/1     Running   1 (34m ago)   12h   10.244.0.19   desktop-control-plane
mycache-2   0/1     Running   0             5s    10.244.0.24   desktop-control-plane

=== connectedReplicas right after delete ===
1

=== master replication right after delete ===
role:master
connected_slaves:2
slave0:ip=10.244.0.19,port=6379,state=online,offset=2786,lag=1
slave1:ip=10.244.0.24,port=6379,state=wait_bgsave,offset=0,lag=0
```

```
T2 = 10:32:41  (waiting for full sync)

=== pods ===
mycache-0   1/1     Running   1 (34m ago)   13h   10.244.0.18   desktop-control-plane
mycache-1   1/1     Running   1 (34m ago)   12h   10.244.0.19   desktop-control-plane
mycache-2   1/1     Running   0             34s   10.244.0.24   desktop-control-plane

=== master replication AFTER ===
role:master
connected_slaves:2
slave0:ip=10.244.0.19,port=6379,state=online,offset=2828,lag=0
slave1:ip=10.244.0.24,port=6379,state=online,offset=2828,lag=0

=== connectedReplicas AFTER ===
2

=== rediscluster row ===
NAME      REPLICAS   CONNECTED   PHASE     AGE
mycache   3          2           Running   13h
T3 = 10:33:07
```

**判据对照**

| 判据 | 结果 |
|---|---|
| `mycache-2` 被 StatefulSet 以**同名**重建，IP 变化 `10.244.0.20` → `10.244.0.24` | ✅ 5 秒内重建 |
| 主节点上的 `slave1` 记录换成新 IP 并 `state=online` | ✅ 期间短暂 `wait_bgsave`（full sync），34 秒后 `online` |
| `status.connectedReplicas` 回到 2 | ✅ 删除瞬间为 1，35 秒后回到 2 |
| Pod 名字不变、序号不变（仍然是从节点） | ✅ `mycache-2` 仍以 `--replicaof` 启动 |

**证明了**：从节点故障后能自愈并重新加入复制拓扑。**自愈范围仅限"从节点"**，见第 7 节限制说明。

---

## 3. 场景二：篡改 StatefulSet replicas → 被 operator 纠正 ✅

**命令**

```powershell
kubectl patch sts mycache --type=merge -p '{\"spec\":{\"replicas\":1}}'
```

**实测输出**（每 500ms 采样一次 `sts.spec.replicas`）

```
T0 = 10:33:12.530  before: replicas=3
statefulset.apps/mycache patched
T1 = 10:33:12.813  patched
  0.42s  sts.spec.replicas = 3
==> restored to 3 after 0.42s

=== sts now ===
NAME      READY   AGE     CONTAINERS   IMAGES
mycache   3/3     13h     redis        docker.m.daocloud.io/library/redis:7-alpine
```

**判据对照**

| 判据 | 结果 |
|---|---|
| `spec.replicas` 迅速回到 3 | ✅ **0.42 秒** |
| 纠正不是等 30 秒周期触发的 | ✅ 篡改事件本身触发 reconcile（`Owns(&StatefulSet{})`） |
| 第三个 Pod 仍然存在/被重建 | ⚠️ 见下方"连带效应" |

**连带效应（如实记录）**：`replicas=1` 生效后，StatefulSet 控制器**已经开始缩容**，
在 operator 把副本数改回 3 之前，`mycache-1` 和 `mycache-2` 已被删除并重建（新 IP
`10.244.0.26` / `10.244.0.25`）：

```
=== pods after test 2 ===
mycache-0   1/1     Running   1 (34m ago)   13h   10.244.0.18
mycache-1   0/1     Running   0             5s    10.244.0.26
mycache-2   0/1     Running   0             5s    10.244.0.25
```

这属于 Kubernetes 侧的正常行为：**operator 纠正的是期望状态（STS 的 replicas 字段），
已经发生的 Pod 删除不会回滚**，两个从节点会重新拉起并重新加入复制。恢复后：

```
=== master replication ===
role:master
connected_slaves:2
slave0:ip=10.244.0.25,port=6379,state=online,offset=2856,lag=1
slave1:ip=10.244.0.26,port=6379,state=online,offset=2856,lag=1
=== rediscluster ===
mycache   3          2           Running   13h
```

**顺带证明了契约 8**：副本被重建期间，operator 日志写的是
`"connectedReplicas": 0, "phase": "Pending"` 而不是报错退出，controller 存活且持续 reconcile。

---

## 4. 场景三：篡改 ClusterIP Service selector → 被 operator 纠正 ✅

**命令**（必须整体替换 selector；merge 会把 `foo=bar` 合并进旧 selector，测不出问题）

```powershell
kubectl patch svc mycache-client --type=json `
  -p '[{\"op\":\"replace\",\"path\":\"/spec/selector\",\"value\":{\"foo\":\"bar\"}}]'
```

**实测输出**

```
=== selector BEFORE ===
{"app.kubernetes.io/instance":"mycache","app.kubernetes.io/name":"redis","statefulset.kubernetes.io/pod-name":"mycache-0"}

=== endpointslices BEFORE ===
NAME                   ADDRESSTYPE   PORTS   ENDPOINTS     AGE
mycache-client-h92t9   IPv4          6379    10.244.0.18   13h

service/mycache-client patched
T1 = 10:33:28.886  patched
  0.25s  selector = {"app.kubernetes.io/instance":"mycache","app.kubernetes.io/name":"redis","statefulset.kubernetes.io/pod-name":"mycache-0"}
==> selector restored after 0.25s
```

**判据对照**

| 判据 | 结果 |
|---|---|
| selector 被恢复成"只选 pod-0" | ✅ **0.25 秒**，含 `statefulset.kubernetes.io/pod-name: mycache-0` |
| EndpointSlice 只包含 `mycache-0` 的 IP | ✅ `10.244.0.18`（= mycache-0），未出现 pod-1/pod-2 |
| 纠正同样由事件触发，而不是等周期 | ✅ `Owns(&Service{})` |

---

## 5. 补充验证：connectedReplicas 不是抄 StatefulSet

**命令**

```powershell
kubectl exec mycache-1 -- redis-cli -p 6379 replicaof no one
```

**实测输出**

```
=== master INFO ===
connected_slaves:1
slave0:ip=10.244.0.25,port=6379,state=online,offset=2898,lag=1

=== waiting 35s for operator status refresh (healthyRequeue=30s) ===
=== status.connectedReplicas ===
1
=== status.stsReadyReplicas ===
3
=== pods (all still running) ===
mycache-0   1/1     Running   1 (36m ago)   13h
mycache-1   1/1     Running   0             72s
mycache-2   1/1     Running   0             72s
```

**证明了**：`connectedReplicas` 来自主节点 `INFO replication` 中 `state=online` 的从节点数，
与 StatefulSet 的 `readyReplicas` 是两个独立的量（契约 7 的核心）。

**恢复**

```powershell
kubectl exec mycache-1 -- redis-cli -p 6379 replicaof mycache-0.mycache-headless.default.svc.cluster.local 6379
```

```
=== master INFO ===
connected_slaves:2
slave0:ip=10.244.0.25,port=6379,state=online,offset=2954,lag=0
slave1:ip=10.244.0.26,port=6379,state=online,offset=2954,lag=0
=== connectedReplicas ===
2
```

---

## 6. operator 部署记录（本地镜像仓库 → 集群）

### 6.1 为什么需要"镜像仓库"这一步

节点（kind + containerd 2.3.1）的默认 registry 配置只有一个入口
`http://registry-mirror:1273`（Docker Desktop 自带的拉取代理），**docker.io / gcr.io 都拉不动**。
所以 operator 镜像必须落到一个节点能访问的仓库。

### 6.2 五个步骤（全部实测通过）

**① 构建镜像**（项目自带 Dockerfile，基础镜像与 GOPROXY 改成镜像站参数）

```powershell
docker build `
  --build-arg GO_BUILDER_IMAGE=docker.m.daocloud.io/library/golang:1.22 `
  --build-arg BASE_IMAGE=m.daocloud.io/gcr.io/distroless/static:nonroot `
  --build-arg GOPROXY=https://goproxy.cn,direct `
  -t localhost:5000/redis-operator:v1 .
```

> `Dockerfile` 已改为支持这三个 build arg，**默认值仍是上游官方地址**，
> 普通 `docker build .` 行为不变。

**② 起一个本地 registry，并挂到 kind 网络上**

```powershell
docker run -d --name kind-registry --restart=always `
  --network kind -p 5000:5000 docker.m.daocloud.io/library/registry:2
```

节点与 registry 在同一个 docker 网络里，节点用容器名直接访问：

```
=== node -> registry ===
$ docker exec desktop-control-plane curl -s -o /dev/null -w "%{http_code}" http://kind-registry:5000/v2/
200
```

**③ 推送镜像**

```powershell
docker push localhost:5000/redis-operator:v1
# v1: digest: sha256:c8c5deb3cf2b35250c259fe984d780b618d92bafde694defa7e56f94989eb409

$ curl -s http://kind-registry:5000/v2/_catalog
{"repositories":["alpine","redis-operator"]}
```

**④ 让节点 containerd 认这个仓库**（明文 HTTP，需要显式声明）

```powershell
docker exec desktop-control-plane mkdir -p '/etc/containerd/certs.d/kind-registry:5000'
# hosts.toml 内容见仓库里的 hack/local-registry-hosts.toml：
#   server = "http://kind-registry:5000"
#
#   [host."http://kind-registry:5000"]
#     capabilities = ["pull", "resolve", "push"]
docker cp hack\local-registry-hosts.toml `
  'desktop-control-plane:/etc/containerd/certs.d/kind-registry:5000/hosts.toml'
docker exec desktop-control-plane systemctl restart containerd
```

> 两个必须注意的点：
> 1. containerd **启动时**扫描 `certs.d` 目录，改完必须重启 containerd 才生效（SIGHUP 不行）。
> 2. `ctr images pull` 走的是 daemon 自己的 registry 配置，**不读** CRI 的 `config_path`，
>    所以用 `ctr` 测会一直报 `server gave HTTP response to HTTPS client`——那是假象，
>    要用真 Pod 测（kubelet 走 CRI 路径，才会读 `certs.d`）。

**⑤ 改 image 字段并部署**

`config/manager/manager.yaml`：

```yaml
      containers:
      - name: manager
        image: kind-registry:5000/redis-operator:v1
        imagePullPolicy: IfNotPresent
```

```powershell
kubectl apply -f config\crd\bases\
kubectl apply -f config\manager\manager.yaml        # 先建命名空间
kubectl apply -k config\rbac\                        # 再建 SA / RoleBinding
kubectl -n redis-operator-system rollout status deployment/redis-operator-controller-manager --timeout=180s
```

> ⚠️ **apply 顺序坑**：`config/rbac/role_binding.yaml` 里的 ServiceAccount 位于
> `redis-operator-system` 命名空间，而该命名空间是由 `config/manager/manager.yaml` 创建的。
> 先 apply RBAC 会报 `namespaces "redis-operator-system" not found`，
> Pod 会卡在 `Error creating: ... serviceaccount ... not found`。
> 顺序：**manager.yaml（含 Namespace）→ rbac**，且 RBAC 目录要用 `-k`（kustomize），
> 用 `-f config\rbac\` 会把 `kustomization.yaml` 也当资源报 `no matches for kind "Kustomization"`。

**部署结果**

```
=== operator deployment ===
NAME                                                READY   UP-TO-DATE   AVAILABLE   AGE     IMAGES
deployment.apps/redis-operator-controller-manager   1/1     1            1           5m41s   kind-registry:5000/redis-operator:v1

NAME                                                     READY   STATUS    RESTARTS   AGE
pod/redis-operator-controller-manager-7db9dbcc5c-4xsq4   1/1     Running   0          3m21s

=== operator pod events ===
Normal  Pulled    pod/redis-operator-controller-manager-7db9dbcc5c-4xsq4   Successfully pulled image "kind-registry:5000/redis-operator:v1" in 994ms. Image size: 27122010 bytes.
Normal  LeaderElection  lease/redis-operator.cache.example.com             became leader
```

**operator 日志（确认在集群内做探测，不是 exec 回退）**

```
INFO  cluster state  {"endpoint": "mycache-client.default.svc.cluster.local:6379", "connectedReplicas": 2, "phase": "Running"}
```

---

## 7. 契约对照总表

| # | 契约 | 验证方式 | 结果 |
|---|---|---|---|
| 1 | CreateOrUpdate 管理 STS + 2 个 Service，mutate 只写期望状态 | 场景二、三 | ✅ 0.42s / 0.25s 纠正 |
| 2 | 一个 STS 模板，`HOSTNAME##*-` 判主从 | `info replication` 的 role | ✅ pod-0 始终 master |
| 3 | Headless：`clusterIP: None` + `publishNotReadyAddresses: true` | `kubectl get svc` | ✅ |
| 4 | ClusterIP Service 选择器含 `pod-name: <sts>-0` | 场景三 + EndpointSlice | ✅ 只有 `10.244.0.18` |
| 5 | `MASTER_HOST = <sts>-0.<headless>.<ns>.svc.cluster.local` | 从节点成功连接 | ✅ 环境变量实测值一致 |
| 6 | 注入 `POD_IP` 并传给 `--replica-announce-ip` | `slaveN:ip=` == Pod IP | ✅ `10.244.0.25/0.26` |
| 7 | `connectedReplicas` 来自 `INFO replication` | 第 5 节 | ✅ 1 vs `stsReadyReplicas=3` |
| 8 | 连不上不是 Reconcile 错误：Unknown 条件 + RequeueAfter | 场景二期间日志 `phase=Pending`，controller 存活 | ✅ |
| 9 | 所有子资源 `SetControllerReference` | `ownerReferences` | ✅ STS + 2 个 Service 均为 `RedisCluster/mycache` |

**关键环境变量与启动脚本（实测取自 StatefulSet）**

```
env: POD_IP      <- status.podIP (Downward API)
     MASTER_HOST = mycache-0.mycache-headless.default.svc.cluster.local
     REDIS_PORT  = 6379

script: ORDINAL="${HOSTNAME##*-}"
        if [ "${ORDINAL}" = "0" ]; then exec redis-server ... --protected-mode no; fi
        exec redis-server ... --replica-announce-ip "${POD_IP}" --replica-announce-port "${PORT}" \
                               --replicaof "${MASTER_HOST}" "${PORT}"
```

---

## 8. 限制说明

1. **emptyDir 模式下主节点重建会丢数据**，从节点会被 full sync 清空。
   自愈能力必须表述为"**从节点**故障后自动重建并重新加入"，
   不能写成"任意 Pod 故障自愈"。需要持久化时给 CR 加 `spec.storage.size`；
   PVC 模板在 StatefulSet 创建时确定，中途切换需要删掉 StatefulSet
   （`volumeClaimTemplates` 不可变，operator 会打 `StorageModeMismatch` 事件）。
2. **无认证**：Redis 以 `--protected-mode no` 启动，没有 `requirepass`/`masterauth`，
   也没有 NetworkPolicy。生产环境必须补上。
3. **`volumeClaimTemplates` 不可变**：从 emptyDir 切到 PVC 需要删 StatefulSet。
4. **RedisCluster 名字最长 54 字符**（`+"-headless"` 要放进 63 字符的 DNS-1123 label）。
5. **复制关系只在 Pod 启动时建立**：运行中手工 `replicaof no one` 摘除的节点，
   需要重启 Pod 才会按启动脚本重新建立复制关系。
6. **operator 只有 1 个 worker**：探测必须有硬超时（当前 exec 15s、整体探测 45s 上限），
   否则一次阻塞的 exec 会让整个 controller 停摆。
7. **本地 registry 的生命周期依赖 Docker Desktop**：registry 容器和节点的
   `certs.d` 配置都在容器里，Docker Desktop 重启 / 重建集群后需要重做第 6.2 节的 ②④ 两步。
8. **apply 顺序**：必须先 `config/manager/manager.yaml`（创建命名空间）再 `config/rbac/`，
   否则 ServiceAccount 建不出来，operator Pod 卡在 `serviceaccount not found`。
