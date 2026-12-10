# mptp 发布流程

本文说明 mptp 怎么打 tag、CI 怎么发版、产物长什么样，以及出问题时怎么回滚。
发布目标是：改完选路/探测逻辑 → 打一个 tag → 流水线自动产出多架构二进制并挂到
GitLab Release 上。

---

## 1. 版本号规则

| 场景 | 版本号来源 | 结果示例 |
| --- | --- | --- |
| 正式发布 | git tag | `v0.3.0` → 二进制里是 `0.3.0` |
| 本地 `make build` | `git describe --tags --always --dirty` | `0.3.0` / `1e24bc2` / `1e24bc2-dirty` |
| 非 git 仓库 / 无 tag | `internal/version/version.go` 里的常量 | `0.2.0` |
| 本地预演（snapshot） | tag 版本号 + `-snapshot` | `0.3.0-snapshot` |

规则细节：

- **tag 命名**：`vMAJOR.MINOR.PATCH`，例如 `v0.3.0`；带预发布后缀的（`v0.3.0-rc1`）
  会被 GoReleaser 自动标记成 GitLab 的预发布（Pre-release）。
- **注入位置**：版本常量在 `internal/version` 包里，链接期用 `-X` 覆盖：
  ```
  -X 'github.com/akmikolas/mptp/internal/version.Version=<版本号>'
  ```
  注意是 `模块路径/包路径.变量名`，**不是** `main.version`（mptp 是 `package main`
  在 `cmd/mptp` 下，但版本常量不在 main 包里）。
- **`internal/version.Version` 必须是 `var`，不能是 `const`**：`const` 会被编译器
  直接内联，链接期改不掉。源码里的 `0.2.0` 只是「没注入时的兜底值」。
- **GoReleaser 与 make 的版本号一致**：两者都会去掉 tag 的 `v` 前缀，所以
  `v0.3.0` 这个 tag 在两边都是 `0.3.0`。
- **改版本时不用改 `internal/version/version.go`**：发布用的版本号来自 tag，
  那个常量只在没打 tag 时兜底。

---

## 2. 打 tag（正式发布）

```bash
# 1. 确认在最新代码上，且工作区干净（goreleaser 会拒绝脏工作区）
git checkout main
git pull --ff-only
git status

# 2. 打 tag（带说明，方便 changelog 回溯）
git tag -a v0.3.0 -m "release v0.3.0"

# 3. 推 tag（推送 tag 才会触发流水线）
git push origin v0.3.0
```

推完 tag 之后，GitLab 会自动跑 `goreleaser-release` 这个 job：

```
CI/CD > Pipelines > v0.3.0
```

job 依次做四件事：

1. `go vet ./...`
2. `go test ./...`
3. `goreleaser check`（校验 `.goreleaser.yaml` 合法）
4. `goreleaser release --clean`（构建 + 打包 + 上传 + 创建 GitLab Release）

> 发版的 commit / tag 推送由 Lead 统一执行，CI 侧不需要任何人手工操作。

### CI 里需要配置的变量

`Settings > CI/CD > Variables` 里加一个：

| 变量 | 类型 | 说明 |
| --- | --- | --- |
| `GITLAB_TOKEN` | 隐藏（Masked） | Project/Group Access Token，scope 至少要有 `api` |

没有这个变量，带 tag 的流水线会直接失败（脚本里会明确报「缺少 GITLAB_TOKEN」）。

---

## 3. CI 触发规则

`.gitlab-ci.yml` 里有两个 job：

| job | stage | 触发方式 | 说明 |
| --- | --- | --- | --- |
| `build-and-test` | `test` | 手动 | 保留原有行为：`go vet` + `go test` + `make build` |
| `goreleaser-release` | `release` | 打 `vX.Y.Z` tag 自动触发；也可以手动触发 | 正式发布 |

手动触发：`CI/CD > Pipelines > Run pipeline`，选分支或 tag：

- 选 **tag**（如 `v0.3.0`）→ 走正式发布分支，会真的创建/更新 GitLab Release。
- 选 **分支** → 走 `--snapshot` 预演分支，只在 `dist/` 里出产物，**不会**上传、
  不会创建 Release。用来验证「这个提交能不能构建出全部架构」。

> job 名故意不叫 `release`：GitLab 里叫 `release` 的 job 会自动启用 `release:`
> 关键字，流水线结束时 GitLab 会自己再建一个同名 Release，和 GoReleaser 创建的
> Release 撞车。

---

## 4. 产物清单

每次发布产出 5 个架构 + 1 个校验和文件：

| 平台 | 包名 |
| --- | --- |
| linux/amd64 | `mptp_<版本号>_linux_amd64.tar.gz` |
| linux/arm64 | `mptp_<版本号>_linux_arm64.tar.gz` |
| darwin/amd64 | `mptp_<版本号>_darwin_amd64.tar.gz` |
| darwin/arm64 | `mptp_<版本号>_darwin_arm64.tar.gz` |
| windows/amd64 | `mptp_<版本号>_windows_amd64.zip` |
| 校验和 | `checksums.txt`（sha256） |

压缩包内容（解压后）：

```
mptp        # 二进制（windows 是 mptp.exe）
README.md   # 仓库里目前没有 LICENSE 文件，所以包里只放 README
```

二进制特征：

- `CGO_ENABLED=0` 静态编译，不依赖 glibc 版本，扔到任何 Linux 上都能跑；
- `-trimpath`，不泄漏构建机的目录结构；
- `-s -w` 去符号表，体积更小；
- `mod_timestamp` 取提交时间，同样的源码构建出来的包是可复现的。

### 校验

```bash
sha256sum -c checksums.txt          # 下载完先校验完整性
./mptp version                      # 确认版本号对得上
```

`goreleaser` 在每个平台构建完成后会自动跑一次 `scripts/verify-version.sh`，
真的执行一遍产物（只在本机目标上执行，交叉编译的产物跳过），确认 `mptp version`
输出里包含注入的版本号。**校验不过流水线直接失败**，避免把版本号错误的二进制发出去。

---

## 5. 本地预演（本地跑 goreleaser）

不用等 CI，本地就能把整条发布流水线跑一遍（只出产物，不上传）：

```bash
# 0. 装 goreleaser（固定 v2.5.1，带 sha256 校验）
export GORELEASER_VERSION=v2.5.1
export GORELEASER_SHA256=dfdbde64f57a7667bdcf5906c5df8ceaf19fb3175c1b352534ed22ca78b7a4c7
./scripts/install-goreleaser.sh

# 1. 只校验配置
make release-check          # 等价于 goreleaser check

# 2. 完整预演：出全部架构的包 + checksums，但不发布
make release-snapshot       # 等价于 goreleaser release --snapshot --clean
```

产物在 `dist/` 下：

```
dist/mptp_0.0.0-snapshot_linux_amd64.tar.gz
dist/mptp_0.0.0-snapshot_linux_arm64.tar.gz
dist/mptp_0.0.0-snapshot_darwin_amd64.tar.gz
dist/mptp_0.0.0-snapshot_darwin_arm64.tar.gz
dist/mptp_0.0.0-snapshot_windows_amd64.zip
dist/checksums.txt
```

预演版本号 = `git describe` 得到的版本号 + `-snapshot`（没有 tag 时是
`0.0.0-snapshot`），不会污染真实版本号。

其它常用命令：

```bash
make build                  # 只编当前平台，产物在 bin/mptp
make build && ./bin/mptp version
make release                # 保留的老目标：手工打 linux 两个架构的 tar.gz
make clean                  # 清掉 bin/ 和 dist/
```

---

## 6. 回滚

### 6.1 只是二进制坏了 / 选路效果变差

直接换回上一个版本的二进制即可，不用动代码：

```bash
# 在 GitLab Release 页面下载旧版本产物
curl -LO "<release 下载地址>/mptp_0.2.0_linux_amd64.tar.gz"
sha256sum -c checksums.txt
tar xzf mptp_0.2.0_linux_amd64.tar.gz
sudo install -m 0755 mptp /usr/local/bin/mptp
systemctl restart mptp-client   # 或 mptp-server
```

### 6.2 代码有问题，需要撤掉这次改动

```bash
# 1. 在 main 上做一个 revert 提交
git revert <有问题的那次提交>
git push origin main

# 2. 用新的 patch 版本号重新发一个 tag（比如上一个是 v0.3.0，就发 v0.3.1）
git tag -a v0.3.1 -m "revert v0.3.0 的选路改动"
git push origin v0.3.1
```

**不要**把已经发布过的 tag 删掉后复用同一个版本号（`v0.3.0` 发布过就不能再发
一次 `v0.3.0`），否则用户手里的校验和会对不上。

### 6.3 发错了 Release

- Release 内容不对（说明文字、产物不对）：重新跑一次流水线即可。
  `.goreleaser.yaml` 里 `release.mode: replace`，同 tag 重跑会用新的说明覆盖旧的。
- 整个 tag 发错了：删掉远端 tag 和对应的 Release，再按 6.2 用新版本号重发。

```bash
# 删远端 tag（GitLab 上同时把 Release 删掉）
git push origin :refs/tags/v0.3.0
```

---

## 7. 常见问题

| 现象 | 原因 / 处理 |
| --- | --- |
| `goreleaser` 报 `git doesn't contain any tags` | 当前提交没有 tag。正式发布要先打 tag；只想看产物就用 `--snapshot`。 |
| `git describe` 取不到版本 | 不在 git 仓库里（源码包），会自动回退到 `internal/version` 里的常量。 |
| 构建时提示工作区脏 | `goreleaser` 默认拒绝在有未提交改动时发正式版。先 commit 或 stash。 |
| CI 里找不到 tag / changelog 是空的 | GitLab 默认浅克隆。流水线里已经设了 `GIT_DEPTH: "0"`，别删掉。 |
| 上传失败 / 401 | `GITLAB_TOKEN` 没配、过期，或 scope 不够（需要 `api`）。 |
| `make build` 出来的版本号是 `1e24bc2-dirty` | 正常：本地没有 tag，`git describe` 退化成短 commit 号，`-dirty` 表示工作区有未提交改动。 |
