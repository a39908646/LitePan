# 上游同步手册

LitePan 的独立演进版（源自 [Ponphil/LitePan](https://github.com/Ponphil/LitePan)）：功能增强 +
bug 修复，向上游取用而不向上游回馈。

> 许可证为 **PolyForm Noncommercial 1.0.0**：仅限非商业用途。
> 涉及售卖 / 闭源商业分发前，必须先取得上游授权。

---

## 1. 分支模型：单分支

```
main            ← 唯一开发主线，二开提交直接落这里
upstream/main   ← 只读引用，git fetch upstream 更新，永不写
origin/main     ← 自己的 GitHub 备份
```

**不需要"跟随上游"的分支**：上游状态由 `upstream/main` 这个远端引用表示，随时可 diff / merge。
冲突量与分支数量无关，只取决于同步频率和改动量。

发版从 `main` 打 tag，命名 `v<上游版本>.<序号>`，如 `v0.5.7-beta.1`（CI 靠这个推镜像 tag）。

---

## 2. 每次同步（推荐 1–2 周一次，或上游发版时）

```bash
make sync              # = bash scripts/sync-upstream.sh，交互式：报告 → 确认 → 合并 → 测试
make sync-check        # 只看上游更新了什么，不做任何改动
```

脚本内部做的事，也可以用纯 git 手工完成：

```bash
git fetch upstream --tags                       # ① 拉取（只读，不动工作区）
git log  --oneline HEAD..upstream/main          # ② 看规模
git diff --stat     HEAD...upstream/main
git tag pre-sync-$(date +%Y%m%d-%H%M%S)         # ③ 打退路
git merge --no-ff upstream/main                 # ④ 合并
make test && make build                         # ⑤ 验证
git push origin main                            # ⑥ 备份（tag 另外单独推，见下）
git push origin v0.5.8-beta.1                   # 发布时才推自己的 tag
```

> **别用 `git push --tags`。** `git fetch upstream --tags` 会把上游的 `v0.5.5-beta`…
> `v0.5.8-beta` 一并拉进本地，`--tags` 就会把它们全推到自己的 fork。这些 tag 指着的
> 是上游提交（不带二开改动），而 GHCR 流水线的触发规则是 `on.push.tags: v*`，
> 一旦命中就会把 `latest` 覆盖成纯上游镜像。
>
> 2026-12-04 实际踩到：推完没触发构建（那些 tag 指向的 commit 里根本没有
> `docker-ghcr.yml`），已 `git push origin --delete` 清掉。但别赌第二次。

**别攒。** 上游改动活跃，攒 2 个月冲突会从几行涨到几十个文件——因为上游改过的行和你
改过的行重叠概率随时间上升。

**回退**：未 push 用 `git reset --hard pre-sync-xxx`；已 push 用 `git revert -m 1 <merge-sha>`。

### 一点提示

GitHub 网页的 "Sync fork" 按钮在单分支下会建议 "Discard commits"，误点等于丢掉未 push 的
本地提交。用不用它随你，但别在没 push 的时候点。

`upstream` 的 push 地址已设为 `DISABLED`，物理上推不上去：

```bash
git remote set-url --push upstream DISABLED
```

---

## 3. 冲突处理

没有预设原则。**当成两个独立产品合并来看：哪个版本的行为更对，就留哪个。**
大多是逐个 hunk 看，而不是整套选边。

| 类型 | 典型文件 | 常见做法 |
|---|---|---|
| **生成物** | `internal/api/web/**` | 不看内容。取任意一侧后重新 `npm run build` |
| **上游重构了结构** | 上游拆/并包、改签名 | 想跟就重贴，懒得跟就把自己的删了重写 |
| **同文件不同行** | `internal/api/router.go` | 两边都留 |
| **同文件同一块** | `CrossDriveTransfer.vue` 这类上游热文件 | 按功能取舍，不保证保留上游写法 |

生成物冲突的具体操作：

```bash
git checkout --ours -- internal/api/web
(cd web && npm run build)      # 重新生成
git add -A && git commit --no-edit
```

---

## 4. 改动落点：不设约束

**这个 fork 是独立产品，不是上游的补丁队列。** 上游保留为「参考上游」，只为偶尔取用它的
新功能或修 bug，不承诺与本 fork 长期保持可合并。

所以没有落点纪律：新功能该塞进现有包就塞，该重构上游文件就重构，该删上游文件就删，
`go.mod` 的 `module` 想改就改，想跑 `gofmt` / prettier 就跑。合并上游时冲突多，那是合并
那一刻要付的成本，不是写代码时要预支的枷锁。

实践上的唯一建议（不是规则，是省钱）：能放新文件就放新文件。这样将来真要 merge，冲突面的
大小由「你自己产品的结构」决定，而不是由上游的结构决定。

### 提交信息约定

```
fork: feat 新增 XXX 面板
fork: fix 修正 YYY 在 ZZZ 下的误判
upstream: 合并 upstream/main (v0.5.8)
```

常用查询：

```bash
git log --oneline --grep="^fork:"          # 全部二开面
git log --oneline upstream/main..HEAD      # 同上，按提交图
git diff upstream/main --stat              # 我改了哪些文件（合并前扫一眼）
```

---

## 5. 前端构建产物

`internal/api/web/` 是 `web/vite.config.ts` 的构建输出目录（`outDir` + `emptyOutDir: true`），
191 个文件入库（164 个带内容 hash 的资源、160 个 `.gz` 预压缩文件），经 `//go:embed web`
编进二进制。上游发版时 `Dockerfile` 会重新构建并覆盖，即上游自己也无视仓库里这份产物。

**处理方式**：`.gitattributes` 标记 `internal/api/web/** merge=ours -diff` —— 合并时冲突
一律取本地、不做文本 diff。需要每个 clone 跑一次 driver 配置：

```bash
make setup      # = git config merge.ours.driver true
```

**机制说明**：`merge=ours` 只在**双方都改了同一文件**时才生效（静默取本地）；只有上游改时
正常合入上游版本。两种结果都无需人工介入。另一个后果：该目录在 diff 里显示为
`Bin N -> M bytes`（由 `-diff` 控制），不会输出几百行压缩产物文本。

**日常规矩**：本地构建后不要提交这些产物。

```bash
(cd web && npm run build) && git restore internal/api/web
make restore-web        # 等价，且额外删除未跟踪的新 hash 文件（git clean -fdq）
make build-web          # 构建 + 自动还原，一步到位
```

---

## 6. 验证

```bash
make test          # go test -race ./...  ← 上游测试 + 你的测试一起跑，最有效的合并验证
make lint          # golangci-lint v2.12.2
make build         # go build -tags fuse ./...
make build-nofuse
```

**给二开功能补测试。** `make test` 是唯一能发现"编译通过了但功能被上游改了行为"的手段——
这类静默失效比编译错误危险得多。

### Windows 上的测试基线（2026-12-04 实测）

本机跑 `go test ./...` 有 14 个用例必定失败，**都是环境问题，不是代码问题**：

| 包 | 用例 | 原因 |
|---|---|---|
| `internal/config` | `TestLoadStrmDirDefaultsBesideData`<br>`TestLoadStrmDirDefaultsBesideCustomDataDir` | 硬编码 `/` 路径分隔符 |
| `internal/strm` | `TestMetadataSubdirectorySyncPolicies`<br>`TestRemovableSystemMetadataNames`<br>`TestLocalRelPathKeepsExistingNamingWhenISOCompatibilityDisabled`<br>`TestLocalRelPathUsesISOSuffixWhenCompatibilityEnabled`<br>`TestAlignMetadataItemsForISO`<br>`TestAlignMetadataItemsKeepsCompleteDottedISOStem`<br>`TestAlignISOMetadataInSubdirectory` | 硬编码 `/`；`Icon` 是 Windows 保留名 |
| `internal/offlinedownload` | `TestBuiltinMagnet*`（3 个） | TempDir 清理时 `.torrent.db` 仍被占用 |
| `internal/strmdelete` | `TestReconcileOnlyScansNewOrReplacedRoots`<br>`TestNativeWatcherAddsSubtreeAndQueuesDirectoryDeletion` | rename 被打开句柄拒绝；真实 fsnotify 事件不按时到 |

判据：**合并前后逐条比对失败清单**，只要没有新增，就是干净合并。
在 Linux 跑一遍才是真正的门禁。

---

## 7. 同步台账

每次同步追加一行。三个月后靠它才知道"某处为什么和上游不同"。

| 同步日期 | 上游版本 / tag | 上游提交数 | 冲突文件 | 处理取舍 | 验证 |
|---|---|---|---|---|---|
| 2026-12-04 | v0.5.7-Beta → v0.5.8-Beta（`upstream/main` @ `0a5fd49`，tag `v0.5.8-beta`） | 11 | `go.mod`<br>`go.sum` | 取上游新依赖版本为基线，重贴二开独有的 `halalcloud/golang-sdk-lite`、`ipfs/go-cid`、`go-varint v0.1.0`；`go.sum` 整体取上游后 `go mod tidy` 重算。<br>其余 6 个重叠文件（`Makefile`、`drivers/WebDAV/driver.go`、`internal/driver/driver.go`、`internal/file/service.go`、`internal/strmdelete/service_test.go`、`internal/upload/manager_test.go`）自动合并无冲突 | `go build ./...` ✅<br>`GOOS=linux go build -tags fuse` ✅<br>`go vet ./...` ✅<br>`go test ./...`：仅剩 14 个 Windows 环境用例失败（与合并前基线逐条比对，无新增，见下）|
| 2026-12-17 | v0.5.8-Beta → v1.0.0（`upstream/main` @ `97cfbe9`，tag `v1.0.0`） | 33 | `web/src/components/admin/CrossDriveTransfer.vue`<br>`web/src/components/admin/CrossDrivePlainTransfer.vue` | 两文件取上游新 UI（topbar 布局 / 内联星图面板 / 记住上次线路），再把 fork 的选文件能力移植上去：`allow-files`、树勾选与全选/全不选、`is_file` 透传、`dstLanding` 落点提示；`CrossDriveTransferPage.vue` 回上游（去掉 `:active`）。`go.mod`/`go.sum`/`Dockerfile` 上游未改，其余 7 个重叠文件自动合并 | `go build ./...` ✅<br>`go vet ./...` ✅<br>`GOOS=linux go build -tags fuse` ✅<br>`go test ./...`：仅剩 14 个 Windows 环境基线失败（无新增）<br>SFC parse/compileScript/compileTemplate ✅（3 个改动 .vue）|
| （示例）2025-01-15 | v0.5.7-Beta → v0.5.8 | 42 | `internal/api/router.go`（双加路由）<br>`internal/api/web/**`（产物） | 路由两边都留；产物取本地后 rebuild | `make test` ✅ |

---

## 8. 已知不划算的做法

| 不做 | 原因 |
|---|---|
| 把上游当 Go module 依赖 | 单体应用 + `//go:embed`，拆不动 |
| patch 队列（quilt / stgit） | 维护成本远高于收益 |

其余（PR 上游、rebase、改 module path、用不用网页 Sync fork）都不做规定，按当次需要决定。

## 9. Docker 镜像（GHCR）

上游镜像在 Docker Hub（`ponphil/litepan:beta`），是**纯上游代码**，不含任何二开。
二开镜像由 `.github/workflows/docker-ghcr.yml` 构建并推到 GHCR：

| 项 | 值 |
|---|---|
| 镜像 | `ghcr.io/a39908646/litepan` |
| 触发 | 推 tag（`v*`）→ `latest` + tag 名 + `sha-xxxxxxx`；手动 `workflow_dispatch` → `edge` + `sha-xxxxxxx` |
| 架构 | `linux/amd64`（要 arm64 改 workflow 里 `platforms` 一行，并给 web 阶段加 `--platform=$BUILDPLATFORM`） |
| 版本注入 | 构建前把版本号 sed 进 `web/src/version.ts`（UI 显示）和 `internal/buildinfo/version.go`（`/api` 返回），只在 runner 工作区改，不提交；sed 后断言校验，上游改了文件结构会直接失败 |

**为什么不改 Dockerfile 加 ldflags**：`Dockerfile` 是上游改动频繁的文件，改它只会让合并更痛；
sed + 断言在 CI 里做同样的事，不动它。

### 部署（fnOS）

仓库只有一份 `docker-compose.yml`，就是实际部署用的，指向 `ghcr.io/a39908646/litepan:latest`。
没有覆盖层，也没有变体文件——**fnOS 只认项目目录下这一个文件，`-f` 叠加不存在**，所以历史上
那套 base + override 结构在目标平台上压根跑不起来，已删。

升级（以实际部署目录为准）：

```bash
cd /vol1/1000/Docker/litepan
P=$(docker inspect litepan --format '{{index .Config.Labels "com.docker.compose.project"}}')
docker compose -p "$P" pull
docker compose -p "$P" up -d

docker image inspect ghcr.io/a39908646/litepan:latest \
  --format '{{index .Config.Labels "org.opencontainers.image.version"}}'
```

`-p` 必须取已有容器标签里的 project 名：目录名推出来的项目名可能和当初创建时不一致（比如
目录 `litepan`、项目 `liepan`），不一致就报 `container name "/litepan" is already in use`。

回滚：`image:` 换成上一次的 `v0.5.7-beta.<n>` 或 `sha-xxxxxxx`（Actions 页面能看到全部 tag），
或本地先把旧镜像 `docker tag <旧镜像ID> ghcr.io/a39908646/litepan:rollback` 存下再换。


### 三个必踩的坑

1. **GHCR 包默认 private**，即使仓库是 public。NAS `docker pull` 报 `401 Unauthorized` 时的解法：
   - 公共镜像：GitHub → 你的头像 → Packages → `litepan` → Settings → Danger Zone → Change visibility → Public
   - 保持私有：NAS 上 `docker login ghcr.io -u a39908646 -p <PAT>`（PAT 勾 `read:packages`）
2. **fork 的 Actions 要手动 enable 一次**（仓库 Actions 页面），否则推 tag 后什么都不发生。
3. **别只依赖 `latest`**：NAS 上 `pull` 完不记版本号，出问题只能靠 `sha-xxxxxxx` 回滚。
