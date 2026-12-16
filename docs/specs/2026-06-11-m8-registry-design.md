# M8 设计:registry 拉取(阶段二镜像)

日期:2026-06-11
里程碑:M8(basalt 的最后一个里程碑)
依赖:M2(image 包:Store/import/overlay)、M4(prepareRootfs 消费镜像层)

## 1. 目标与范围

让 basalt 能从真实 OCI registry 拉取镜像并运行,补齐 spec(`2026-06-10-basalt-design.md`)第 4.3 节"阶段二:registry 拉取"。

**范围内:**
- `pull` 任意符合 OCI v2 的 registry(Docker Hub、ghcr.io、私有 registry)。
- 私有镜像认证:`login`/`logout` 凭据落盘 + `pull` 时 flag/env 临时覆盖。
- 多架构 manifest list / OCI index:默认按宿主架构选,`--platform` 可覆盖。
- 多层镜像:按 manifest 顺序叠加成多 lowerdir overlay。
- 内容寻址 layer 存储,跨镜像共享相同层。
- `images`(列出本地镜像)、`rmi`(删除)命令。
- **强制前置**:修复 `extractTar` 的 symlink 目录穿越安全漏洞(registry 引入不可信 tar)。

**范围外(列为已知局限):**
- whiteout(`.wh.` 跨层删除标记)不解释——多数基础镜像不依赖,可正常跑。
- 镜像 GC / 引用计数:`rmi` 删 image 记录,不回收可能仍被引用的共享 layer(后续可加 prune)。
- 凭据加密:config.json 用 base64(非加密),仅靠文件权限 0600 保护,与 docker 同。
- 跨架构**运行**:`--platform` 可拉到异架构 layer,但宿主无对应 binfmt 时运行会失败——拉取支持,运行不保证。

## 2. 关键技术取舍

### 2.1 复用 go-containerregistry(ggcr)处理 registry 协议

不自己写 HTTP/token 流程,复用 `github.com/google/go-containerregistry`(ggcr)。它封装了 ref 解析、Bearer token 认证(WWW-Authenticate 发现)、manifest list 平台选择、blob 下载 + digest 校验。

**版本锁定 `v0.20.0`。** 理由:ggcr ≥ v0.20.6 要求 Go ≥ 1.24/1.25,会强制升级本项目 go.mod 的 go 指令并自动下载新工具链;`v0.20.0` 是兼容当前 Go 1.22 的最高版本(已在 Lima 用 `GOTOOLCHAIN=local go get @v0.20.0` 验证不触发工具链升级)。

basalt 教学价值高的部分(overlay 组装、namespace、内容寻址存储、tar 解包)仍自己实现;registry 协议是体力活,复用成熟库降低风险,与项目已用 netlink/cobra/yaml 等第三方库的务实基调一致。

### 2.2 内容寻址多层存储(替换 M2 单层布局)

M2 的 `images/<name>/<tag>/layer/`(单目录单层)退役,统一改为内容寻址。`image import`(M2)也归一到新布局——当作单层写入,**不保留新旧两套**。

## 3. 架构

### 3.1 磁盘布局

```
/var/lib/basalt/
├── layers/sha256/<diffID>/           解压后的 layer rootfs(内容寻址,跨镜像共享)
├── images/<name>/<tag>/manifest.json basalt 自有 manifest:有序 layer diffID 列表 + 元数据
└── containers/<id>/{upper,work,merged}  容器可写层(不变)

~/.basalt/config.json             registry 凭据(base64,0600)
```

- layer 目录名用该层的 **diffID**(解压后 tar 的 sha256,ggcr 的 `layer.DiffID()`)。相同内容的层只存一份。
- 原始压缩 blob 不长期缓存:ggcr 流式给出 `layer.Uncompressed()`,边解边写,解完即得 layer 目录,无需落原始 tar.gz。
- `images/<name>/<tag>/manifest.json` 是 basalt 自有的精简记录,**不是** OCI manifest:

```json
{
  "name": "alpine", "tag": "latest",
  "registry": "docker.io", "platform": "linux/arm64",
  "layers": ["sha256:<diffID-bottom>", "...", "sha256:<diffID-top>"],
  "pulled_at": "2026-06-11T..."
}
```

### 3.2 包结构

**新增 `internal/registry`(薄封装 ggcr):**
- `Pull(ref, platform string, creds Credentials) (*PulledImage, error)`:
  1. `name.ParseReference(ref)` 解析(默认 registry docker.io、默认 tag latest、library/ 前缀补全由 ggcr 处理)。
  2. `remote.Image(ref, remote.WithAuth(auth), remote.WithPlatform(plat))` 拿 `v1.Image`;platform 默认 `runtime.GOARCH`+linux,可被 `--platform` 覆盖。
  3. `img.Layers()` 拿有序 `[]v1.Layer`,逐层 `layer.DiffID()` + `layer.Uncompressed()`。
  4. 对每层:若 `layers/sha256/<diffID>/` 已存在则跳过(共享复用);否则解压 tar 流到该目录(经**已加固的** extractTar)。
  5. 写 basalt manifest(有序 diffID 列表)。
- `PulledImage{Name, Tag, Registry, Platform, Layers []string}`。
- `Credentials` + 自定义 `authn.Authenticator`:把 basalt 的凭据接到 ggcr 的认证接口。

**新增 `internal/auth`(凭据管理):**
- `config.json` 读写:`Load()/Save()`,结构 `{"auths": {"<registry>": {"auth": "<base64(user:pass)>"}}}`(兼容 docker 习惯但独立文件)。
- `Resolve(registry string, override Credentials) Credentials`:优先级 flag/env 覆盖 > config.json > 匿名空凭据。
- env:`BASALT_REGISTRY_USER` / `BASALT_REGISTRY_PASS`。

**改造 `internal/image`:**
- `store.go`:加 `LayerPath(diffID)`、`ImageManifestPath(name,tag)`;旧 `LayerDir` 单层语义移除。
- `import.go`:`Import` 改为写内容寻址 layer + basalt manifest(单层)。`extractTar` **安全加固**(见 §4)。导出 `ExtractTar` 供 registry 包复用。
- 新增 `manifest.go`:basalt manifest 模型 + 读写。
- `overlay.go`:`MountOverlay` 改签名支持多 lowerdir(`lowers []string`),内部直接 `strings.Join(lowers, ":")`。**层序约定:`lowers` 的调用方按 overlayfs 语义传(左=顶/高优先级,右=底)**;MountOverlay 不做反转,顺序责任在调用方。

**改造 `internal/runtime/rootfs.go`:**
- `prepareRootfs` 从 basalt manifest 读有序 layer 列表,解析成多个 `LayerPath`,组多 lowerdir 调新 `MountOverlay`。单层镜像退化为单 lowerdir(行为兼容)。

**改造 `cmd/`:**
- 新增 `cmd/pull.go`、`cmd/login.go`(login/logout)、`cmd/images.go`(images/rmi)。

### 3.3 数据流(pull alpine:latest)

```
cmd/pull → auth.Resolve(registry, flagOverride)
         → registry.Pull(ref, platform, creds)
            → ggcr: parse ref → token auth → 选 arch manifest → []v1.Layer
            → 逐层: diffID 已存在? 跳过 : ExtractTar(layer.Uncompressed() → layers/sha256/<diffID>/)
            → 写 images/<name>/<tag>/manifest.json
         → 打印 "Pulled alpine:latest (N layers)"

后续 run --image alpine:latest:
prepareRootfs → 读 manifest.layers(底→顶)→ 反转为顶→底 → [LayerPath(d)...] → MountOverlay(lowers, upper, work, merged)
```

## 4. 安全:修复 extractTar symlink 目录穿越(强制前置)

按安全债务清单第 1 条:registry 引入**不可信 tar**,现有词法前缀检查挡不住 symlink 目录穿越(`evil -> /` 后 `evil/passwd` 跟随软链写真实 `/passwd`)。

**修复方案:** extractTar 解每个条目前,对 target 的**每一级父目录逐段 lstat**,若某段已是 symlink 则拒绝(不跟随已存在的 symlink 进入)。等价于 `openat2(RESOLVE_BENEATH)` 语义的用户态实现。写文件用 `O_CREATE|O_EXCL` 或先 `os.Remove` 避免覆盖跟随。

**测试用例(必须):** 一个含 `evil -> /`(symlink)+ `evil/x`(reg file)两条目的 tar 必须被拒绝,断言真实 `/x` 未被创建。

## 5. 错误处理

- ref 解析失败 / 不支持的媒体类型 → 明确报错。
- 401 / 凭据错 → 提示 `basalt login <registry>` 或检查 --username/--password。
- digest 不符 → ggcr 内部校验失败,直接透传错误,**不写入 layer 存储**。
- 网络失败 / 中途中断 → 部分解压的 layer 目录用临时目录 + 解完 rename 原子落地;失败删临时目录,不污染内容寻址存储(避免半个 layer 被后续误判为"已存在"跳过)。
- `rmi` 删不存在的镜像 → 报错;`rmi` 只删 image manifest 记录,不动共享 layer。

## 6. 测试策略

- **registry 包**:`httptest.Server` mock OCI v2(token 端点 + manifest + blob 三段),**离线**测 Pull 全流程(不依赖真 Docker Hub)。覆盖:单层、多层、manifest list 选架构、401 带凭据重试。
- **auth 包**:config.json 读写、Resolve 优先级(flag > env > config > 匿名)。
- **extractTar 安全**:symlink 穿越拒绝用例(§4)。
- **overlay**:多 lowerdir 拼接顺序单测(底层在右)。
- **manifest**:basalt manifest 读写往返。
- **端到端(Lima 内 sudo 实跑)**:`pull alpine:latest` → `run --image alpine:latest -- cat /etc/os-release` 确认是 Alpine;多层镜像(如 `nginx` 或 `python:alpine`)验证多 lowerdir 正确叠加;`pull` 私有镜像走 login(若有测试 registry,否则 mock 覆盖)。

## 7. 验收标准

1. `basalt pull alpine:latest` 从 Docker Hub 匿名拉取成功,layer 内容寻址落盘。
2. `basalt run --image alpine:latest -- cat /etc/os-release` 输出 Alpine(经多/单层 overlay)。
3. 拉多层镜像后 `run` 能看到所有层叠加的文件系统。
4. `basalt login <registry>` 后能拉私有镜像;`--username/--password` 与 env 覆盖生效。
5. `--platform linux/amd64` 能拉到 amd64 manifest(运行不保证)。
6. `images` 列出本地镜像、`rmi` 删除。
7. extractTar 拒绝 symlink 穿越 tar(安全测试通过)。
8. `go build` 不触发 Go 工具链升级(ggcr v0.20.0 + Go 1.22 保持)。

## 8. 已知局限(承接 spec 与安全债务)

- whiteout 不解释(§1 范围外)。
- 共享 layer 无引用计数,`rmi` 不回收(后续 prune)。
- 凭据 base64 非加密(仅文件权限)。
- 跨架构拉取支持、运行不保证。
