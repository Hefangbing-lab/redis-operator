# 运行手册（Windows / PowerShell 5.1）

> 下文的 `<repo>` 代表**项目根目录**（包含 `dev.ps1` 的那一层），所有命令都在那里执行。
> 仓库地址：https://github.com/Hefangbing-lab/redis-operator
>
> 集群：本地 Kubernetes（实测为 **Docker Desktop 内置集群**，底层是 kind，控制面节点 `desktop-control-plane`；
> kind / k3d 也适用）。命名空间 `default`。
>
> 怎么确认自己用的是哪种？`kubectl get nodes -o wide` 看节点名：
> `desktop-control-plane` 是 Docker Desktop 内置集群（kind），`kind-*` 是 kind，`xxx-control-plane` 是 k3d。

---

## A. 一次性准备（换机器 / 重新解压后做一次）

```powershell
cd <repo>

go mod tidy           # 生成 go.sum（压缩包里没有这个文件）
.\dev.ps1 build       # 编译 bin\manager.exe
.\dev.ps1 manifests   # 用 controller-gen 重新生成 CRD + RBAC（会自动装 controller-gen v0.16.4）
.\dev.ps1 install     # 安装 CRD
kubectl apply -f config\rbac\role.yaml     # RBAC（含 pods/exec，部署进集群时需要）
```

---

## B. 日常启动（每次演示前）

**窗口 1 —— 起 operator**

```powershell
cd <repo>
.\dev.ps1 run
```

保持这个窗口开着。

**窗口 2 —— 建集群**

```powershell
cd <repo>

# 1) 应用示例 CR（1 主 2 从）
.\dev.ps1 sample

# 2) 换镜像源（国内拉 docker.io 会 ImagePullBackOff）
.\dev.ps1 set-image -Image docker.m.daocloud.io/library/redis:7-alpine
#
#    如果节点已经缓存了 redis:7-alpine（Pod 能起来就说明有），这一步可以跳过。
#    kind / k3d 还可以直接把镜像塞进节点：
#    docker pull docker.m.daocloud.io/library/redis:7-alpine
#    docker tag  docker.m.daocloud.io/library/redis:7-alpine redis:7-alpine
#    kind load docker-image redis:7-alpine --name <集群名>     # kind
#    k3d image import redis:7-alpine -c <集群名>                # k3d
#    不想装 kind/k3d CLI 时（Docker Desktop 内置集群本身就是 kind）：
#    docker save redis:7-alpine -o redis.tar
#    docker exec -i desktop-control-plane ctr -n k8s.io images import - < redis.tar

# 3) 等 1~2 分钟，看状态
kubectl get rediscluster mycache -w

# 4) 一屏看完
.\dev.ps1 status
```

**期望**

```
NAME      REPLICAS   CONNECTED   PHASE     AGE
mycache   3          2           Running   30s
```

---

## C. 三条验收场景

> ⚠️ PowerShell 5.1 会吃掉传给原生命令的双引号，patch 参数必须转义 `\"`，
> 否则报 `invalid character 's' looking for beginning of object key string`。

### ① 删除从 Pod → 自动重建并重新加入

```powershell
kubectl delete pod mycache-2
kubectl get pod -l app.kubernetes.io/instance=mycache -w

kubectl exec mycache-0 -- redis-cli -p 6379 info replication | Select-String "slave2"
#   slave2:ip=<新 IP>,state=online

kubectl get rediscluster mycache -o jsonpath="{.status.connectedReplicas}"   # 2
```

### ② 篡改 StatefulSet replicas → 被纠正

```powershell
kubectl patch sts mycache --type=merge -p '{\"spec\":{\"replicas\":1}}'

kubectl get sts mycache -o jsonpath="{.spec.replicas}"        # 几秒内回到 3
kubectl get pod -l app.kubernetes.io/instance=mycache         # mycache-2 重新出现
```

### ③ 篡改 ClusterIP Service selector → 被纠正

```powershell
# 必须整体替换 selector。merge patch 会把 foo=bar 合并进旧 selector，
# 旧的 pod-name 标签还在，依然选得到 Pod，测不出问题。
kubectl patch svc mycache-client --type=json `
  -p '[{\"op\":\"replace\",\"path\":\"/spec/selector\",\"value\":{\"foo\":\"bar\"}}]'

kubectl get svc mycache-client -o jsonpath="{.spec.selector}"
#   恢复为含 statefulset.kubernetes.io/pod-name=mycache-0

kubectl get endpointslices -l kubernetes.io/service-name=mycache-client
#   只指向 mycache-0
```

### ④ 补充：证明 connectedReplicas 来自 INFO 而非 StatefulSet

```powershell
kubectl exec mycache-1 -- redis-cli -p 6379 replicaof no one

kubectl get rediscluster mycache -o jsonpath="{.status.connectedReplicas}"   # 1
kubectl get rediscluster mycache -o jsonpath="{.status.stsReadyReplicas}"    # 仍是 2

# 恢复
kubectl exec mycache-1 -- redis-cli -p 6379 replicaof mycache-0.mycache-headless.default.svc.cluster.local 6379
```

---

## D. operator 部署进集群（可选，作业推荐）

这样探测走集群内 DNS，不需要 exec 回退，也是生产真实形态。

节点的 containerd 只认一个入口 `http://registry-mirror:1273`，docker.io / gcr.io 都拉不动，
所以镜像必须落到节点能访问的仓库。下面是实测通过的完整流程。

```powershell
cd <repo>

# 1) 构建镜像（基础镜像与 GOPROXY 走镜像站；Dockerfile 默认值仍是官方地址）
docker build `
  --build-arg GO_BUILDER_IMAGE=docker.m.daocloud.io/library/golang:1.22 `
  --build-arg BASE_IMAGE=m.daocloud.io/gcr.io/distroless/static:nonroot `
  --build-arg GOPROXY=https://goproxy.cn,direct `
  -t localhost:5000/redis-operator:v1 .

# 2) 起本地 registry，挂到 kind 网络上（节点用容器名访问）
docker run -d --name kind-registry --restart=always `
  --network kind -p 5000:5000 docker.m.daocloud.io/library/registry:2
docker push localhost:5000/redis-operator:v1

# 3) 告诉节点 containerd 这个明文 HTTP 仓库
#    配置文件在仓库里：hack\local-registry-hosts.toml
docker exec desktop-control-plane mkdir -p '/etc/containerd/certs.d/kind-registry:5000'
docker cp hack\local-registry-hosts.toml `
  'desktop-control-plane:/etc/containerd/certs.d/kind-registry:5000/hosts.toml'
docker exec desktop-control-plane systemctl restart containerd

# 4) 改 config\manager\manager.yaml 的 image 字段
#      image: kind-registry:5000/redis-operator:v1
#      imagePullPolicy: IfNotPresent

# 5) apply 顺序：manager.yaml（含 Namespace）在前，rbac 在后
kubectl apply -f config\crd\bases\
kubectl apply -f config\manager\manager.yaml
kubectl apply -k config\rbac\
kubectl -n redis-operator-system rollout status deployment/redis-operator-controller-manager

# 停掉本地那个 .\dev.ps1 run，避免两个 controller 抢着写 status
```

**验证镜像真的从仓库拉下来了**

```powershell
kubectl -n redis-operator-system get events | Select-String 'Pulled'
# Normal  Pulled  ...  Successfully pulled image "kind-registry:5000/redis-operator:v1" in 994ms
```

**两个容易踩的坑**

| 现象 | 原因 | 处理 |
|---|---|---|
| `ctr images pull` 报 `server gave HTTP response to HTTPS client` | `ctr` 不读 CRI 的 `config_path`，用的是 daemon 默认配置 | 假象，别管；用真 Pod（kubelet）验证 |
| 改了 `certs.d` 没生效 | containerd 启动时才扫描该目录，SIGHUP 不行 | `systemctl restart containerd` |
| Pod 卡在 `serviceaccount ... not found` | RBAC 先于命名空间 apply | 先 `config\manager\manager.yaml` 再 `config\rbac\` |
| `kubectl apply -f config\rbac\` 报 `no matches for kind "Kustomization"` | 目录里的 `kustomization.yaml` 被当成资源 | 改用 `kubectl apply -k config\rbac\` |

---

## E. 清理

```powershell
kubectl delete -f config\samples\cache_v1alpha1_rediscluster.yaml   # 删集群（级联删 STS 和 Service）
kubectl delete -f config\manager\manager.yaml                      # 删 operator
kubectl delete -f config\crd\bases\                                # 删 CRD
kubectl delete -f config\rbac\role_binding.yaml                    # 删 RBAC 绑定
```

---

## F. 排错速查

| 现象 | 原因 | 处理 |
|---|---|---|
| `the path ... does not exist` | 在别的目录下用了相对路径 | `cd <repo>` 或用 `.\dev.ps1 sample` |
| `invalid character 's'` | patch 的 JSON 引号被 PowerShell 吃掉 | 双引号写成 `\"`，或用 `--patch-file` / `.\dev.ps1 set-image` |
| Pod `ImagePullBackOff` | 拉不到 docker.io | `.\dev.ps1 set-image -Image docker.m.daocloud.io/library/redis:7-alpine` |
| Pod `0/1` 一直不 Ready | 从节点在等主节点（最多 60s） | 等一会儿；超过 2 分钟看 `kubectl logs mycache-1` |
| `status` 里 CONNECTED 为空 | operator 跑在集群外且 exec 探测失败 | 改用 D 节部署进集群 |
| operator 窗口没日志了 | 单 worker 被一次永久阻塞的探测卡住 | 已修（v14 起探测有硬超时），升级后重启 |
| `127.0.0.1:<端口>` 连接被拒 | Docker Desktop 没开，集群整个停了 | 打开 Docker Desktop，等 API Server 起来 |
| `make` 找不到 | Windows 没有 make | 用 `.\dev.ps1 <任务>` |
| PowerShell 报脚本解析错误 | .ps1 被存成无 BOM 的 UTF-8，中文被按 GBK 解码 | 脚本已是纯 ASCII + BOM，不要用记事本另存 |
