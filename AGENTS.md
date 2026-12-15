# S-UI Custom 发布规则

本仓库参与 T3 Code 多 Agent 协作。在 ip_api 工作区内，角色分工与跨对话交接见[工作区协作约定](../AGENTS.md)。

发布仓库为 `beacon8/s-ui-custom`，默认分支为 `main`。这里的 `frontend/` 是随主仓库提交的普通目录。首次发布为 `v1.6.9`。

## 发行范围

只发布适用于 Debian 等 Linux 系统的两个静态 ELF 安装包。32 位 x86 使用 `linux/386`，64 位 x86 使用 `linux/amd64`。每个正式 Release 的自定义附件必须恰好为以下四项（GitHub 自动生成的源码下载除外）：

- `s-ui-linux-386.tar.gz`
- `s-ui-linux-amd64.tar.gz`
- `install.sh`
- `SHA256SUMS`

## 本地安装测试约定

- 隔离 Linux 测试 install.sh 时，本地发布夹具必须严格匹配脚本期望的包名与校验项：`s-ui-linux-<arch>.tar.gz`（注意是 `s-ui-` 不是 `sui-`），`SHA256SUMS` 条目同名。先在容器/虚拟机里确认 `curl -sI http://127.0.0.1:<port>/s-ui-linux-<arch>.tar.gz` 为 200，再跑安装；404 先核对请求路径与本地服务实际文件名，不要反复盲试。
- 在远程主机上用 `pkill -f <模式>` 时，模式不要出现在当前 SSH 命令行本身（会杀掉自己的会话）；用 `pkill -x python3` 或脚本文件封装。
- PTY 安装测试：复装会跳过选库提示，必须独立匹配“是否继续修改设置”提示，不得依赖 `sent_choice` 状态；等待循环要有截止时间并在超时后退出，只清理本次自己启动的子进程/服务（记录 PID，不按宽泛名称误杀）。
- 修改 `service/upgrade.go`、`install.sh`、`entrypoint.sh`、`s-ui.sh` 或 `s-ui.service` 后，除 `go test ./...` 外还要在隔离 Linux（systemd 或 OpenRC）实跑对应安装/重启路径，并在交付中区分实测与未测。

## 提交和推送

1. 先核对 `git status -sb`、`git remote -v` 和 `gh repo view --json nameWithOwner`。推送目标应为上述仓库。若从开发仓库同步，请同时核对其前端子模块提交，保留发布仓库自己的安装器、升级地址、工作流和本规则。提交前检查暂存区，排除数据库、密钥、环境文件、本机日志和构建缓存。
2. 从最新正式版递增版本，使用 `v主.次.修订` 标签。更新 `config/version`、前端 package.json / package-lock.json 的项目版本，以及 README 的固定版本安装命令。确认远端尚无同名标签。
3. 在 frontend 目录执行 `npm ci && npm test && npm run build`，将新 dist 同步到主仓库的 web/html 后执行 `go test ./...`。对安装器和菜单分别执行 `bash -n install.sh`、`bash -n s-ui.sh`。安装启动测试在 Linux 测试机进行，macOS 只做静态检查和构建。
4. 审核差异后将发布提交推到 main，再推带注释标签。已有标签保持原样，在已有版本上修复代码应发新版本。

```bash
tag="v$(cat config/version)"
git diff --cached --stat
git commit -m "release: S-UI Custom $tag"
git push origin main
git tag -a "$tag" -m "S-UI Custom $tag"
git push origin "refs/tags/$tag"
```

## 构建和验收

标签触发 `.github/workflows/release.yml`。用 `gh run list --workflow release.yml --commit "$(git rev-parse HEAD)"` 定位，再用 `gh run watch RUN_ID --exit-status` 跟到结束。若标签推送没有触发，先确认没有在跑的发布任务，再执行 `gh workflow run release.yml --ref "$tag"`。重试失败任务可用 `gh run rerun RUN_ID --failed`。

工作流构建前端并嵌入两个 Linux 二进制，验证 ELF 架构、归档和校验清单，在草稿中检查四个附件及 SHA256 后正式发布。若任一步失败，先处理失败原因再发布。发布后用 `gh release view "$tag" --json url,isDraft,assets` 核对正式状态和附件，并匿名验证公开的 SHA256SUMS 与两个包的下载地址。草稿附件对匿名用户返回 404，公开下载通过后再给用户安装命令。安装命令中的脚本和安装包应固定到同一标签：

```bash
SUI_LANG=zhcn bash <(curl -fsSL "https://raw.githubusercontent.com/beacon8/s-ui-custom/${tag}/install.sh") "$tag"
```
