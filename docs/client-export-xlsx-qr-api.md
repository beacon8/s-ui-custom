# 用户管理「导出 Excel 和二维码 ZIP」接口与文件契约

日期：2026-11-28
相关实现：`frontend/src/layouts/modals/ClientNodesExport.vue`、
`frontend/src/utils/{clientExport,xlsx,zip,qrCard}.ts`、
`service/setting.go`、`service/import_nodes.go`

## 1. 是否有新增 HTTP 接口

**没有新增导出接口。** 导出包完全在管理员浏览器内生成：前端读取现有管理接口得到
与导出前表格确认的导出行，再用 Canvas 绘制 PNG、用内置写入器生成 XLSX，最后在
浏览器中打包为 ZIP 并下载。

这样做的原因：

- 表格和最终图片共用同一批 `rows`，不会出现服务端重新解析导致的行数/顺序不一致；
- 二维码无需在服务端嵌入中文字体；
- 导出行里包含 UUID/密码和 SOCKS 凭据，不在服务端新增一个可能被日志记录的
  凭据导出端点。

因此本文档的“API”包括两部分：导出读取的现有接口，以及下载文件的格式契约。
> 2026-11-28 调整：按用户要求，前端**不再展示二维码预览卡片**；弹窗只保留导出行表格和底部按钮。下载 ZIP 时仍逐张在隐藏的离屏画布上生成 PNG；下载 HTML 也从同一离屏渲染器逐张取图。表格与下载文件继续共用同一批 `rows`。


## 2. 读取的现有接口

所有请求都使用管理员会话（Cookie）或等价的管理员 API Token。

| 用途 | 方法 | 路径 | 参数 | 说明 |
|---|---|---|---|---|
| 客户端及本地链接 | GET | `{base}/api/clients` | `id=1,2,3`（逗号分隔，可省略） | 返回 `obj.clients[]`，其中 `links[]` 是已保存的最终分享链接（`type=local`）；`config` 是当前生效凭据。 |
| IP 列 / 落地地址 | GET | `{base}/api/outboundAddresses` | `users=["A","B"]`（JSON 字符串） | 与用户管理「出站地址」列同源。`ok` 时取 `address`，其余状态转成「直连/多出口/按规则分流/未绑定/—」。 |
| 服务编号 | GET | `{base}/api/settings` | — | 读取面板级 `serviceCode`（例如 `JP-01`）。 |
| 保存服务编号 | POST | `{base}/api/save` | `object=settings`、`action=set`、`data={"serviceCode":"JP-01"}` | 弹窗失焦/回车或点击导出时保存；只写这一个键，不影响其它设置。 |
| 中转地址库 | GET/POST | 同上 | `relayAddresses` | 面板级 JSON 字符串数组 `[{address,remark,lastUsedAt}]`；导出时自动记录，弹窗可增删改备注。 |

`{base}` 是面板实际的 API 前缀，例如 `http://127.0.0.1:2095/app`。批量读取示例：

```bash
curl -sS -b cookie.txt -H 'X-Requested-With: XMLHttpRequest' \
  --get --data-urlencode 'users=["LN1127-JP-001","LN1127-JP-002"]' \
  http://127.0.0.1:2095/app/api/outboundAddresses
```

```json
{
  "success": true,
  "msg": "",
  "obj": {
    "users": {
      "LN1127-JP-001": {
        "status": "ok",
        "outbound": "out-LN1127-JP-001",
        "address": "43.230.55.68",
        "port": 443,
        "type": "socks"
      },
      "LN1127-JP-002": {
        "status": "ok",
        "outbound": "out-LN1127-JP-002",
        "address": "45.115.32.47",
        "port": 443,
        "type": "socks"
      }
    }
  }
}
```

## 3. 导出行解析规则

一组最终节点链接对应一行 Excel、一张 PNG。前端按客户端表中「已选」或「筛选
结果」的显示顺序遍历，再按 `client.inbounds` 顺序和每个入站的 `addrs` 顺序遍历
`client.links[]`；**不去重**，因此同一客户端、同一入站、同一协议的多条对外地址
会逐条保留。

| 行字段 | 取值 |
|---|---|
| 名称 | 客户端 `name`。 |
| IP | `outboundAddresses` 的展示文本；`ok` 为地址，其它为对应状态文案，`none` 为 `—`。 |
| SOCKS链接 | 该客户端某个 SOCKS 入口的 `地址:端口:用户名:密码`；没有入口时留空。 |
| UUID/Password | 从该行**最终链接**反解出的真实凭据（见下）。 |
| 节点链接 | 弹窗当前行「中转地址/中转端口」重写后的完整分享链接，与二维码内容完全相同。 |

### 3.1 凭据反解

凭据与 `util/genLink.go` 使用同一来源（客户端 `config` 生成链接时写入的
userinfo），因此历史客户端和自定义密码不会漂移：

| 链接 | 取值 |
|---|---|
| `vless://`、`tuic://` | UUID（`url.username`） |
| `vmess://` | base64 JSON 的 `id` |
| `trojan://`、`anytls://`、`hysteria2://`、`socks5://`、`http(s)://` | 密码（无密码时退回用户名） |
| `hysteria://` | 查询参数 `auth` |
| `ss://` | base64userinfo 去掉 `method:` 后的密码；SS 2022 为 `入站密码:客户端密码` |
| `http2://` | base64 的 `用户名:密码@地址:端口` 中的密码 |

### 3.2 中转地址历史与备注

弹窗把用过的中转地址保存在面板设置 `relayAddresses` 中，所有管理员共享：

```json
[
  { "address": "relay-hk.example.com", "remark": "香港中转", "lastUsedAt": 1795945681736 },
  { "address": "relay-jp.example.com", "remark": "日本中转", "lastUsedAt": 1795945681736 }
]
```

- 每次点击「下载 Excel 和二维码 ZIP」或「下载 HTML」时，当前可见行的中转地址自动
  写入/更新历史（`lastUsedAt` 为 Unix 毫秒）；已有备注不会被覆盖。
- 表格的「中转地址」输入框是带历史建议的 AutoComplete；选项显示
  `备注 · 地址`，选中后地址下方显示「备注: …」。
- 工具栏「中转地址库」打开管理员面板：新增地址+备注、修改备注、删除、查看最近
  使用时间；地址按主机名校验，重复地址合并（大小写、方括号、`:端口` 归一化）。
- 最多保留 100 条，按最近使用排序；地址和备注都按纯文本处理，不参与链接生成，
  不写入客户端配置。

### 3.3 SOCKS 入口

SOCKS 入口独立于行协议，从该客户端的 `socks5://` 本地链接反解：

- 地址：弹窗「本次 SOCKS 地址」，默认取 `settings.webDomain` 的主机名；为空时取
  浏览器当前主机名。去掉协议、端口和路径；IPv6 自动写成 `[IPv6]`。
- 端口：链接里的对外导出端口（入站 `addrs` 的自定义端口，否则是入站监听端口）。
- 用户名/密码：链接 userinfo 中的实际 SOCKS 账号。
- 同一客户端有多个入口或多个端口时，在弹窗的「选择 SOCKS 入口」区按客户端选择，
  选项显示「入站标签 · 端口」；只有一个时自动选中；没有绑定时该列留空，导出继续。
- SOCKS 值与行节点端口互不影响。例如 SOCKS 单元格用 `31768`，同一客户端的
  VLESS 链接和二维码仍用 `30206`。

## 4. ZIP 文件契约

根目录一个 XLSX，`二维码/` 目录内每个导出行一张 PNG：

```text
s-ui-nodes-YYYY-MM-DD.zip
├── s-ui-nodes-YYYY-MM-DD.xlsx
└── 二维码/
    ├── <客户端名称>.png
    ├── <客户端名称>-<协议>.png
    └── ...
```

- 文件名先删除 `/ \ : * ? " < > |`、控制字符和结尾的 `.`/空格；空名回退为
  `client`；Windows 保留名（`CON`、`PRN` 等）前加 `_`。
- 重名依次追加 `-<协议>`、`-<入站标签>`、稳定序号；比较不区分大小写，清理后
  仍保证唯一。
- ZIP 使用 UTF-8 文件名（general purpose bit 11），中文客户端名和 `二维码/`
  目录可直接在 Finder、Explorer 和 Python `zipfile` 中展开。
- 文件采用 STORE（不压缩）；PNG 已压缩，XLSX 体积很小。

## 5. XLSX 契约

工作表名「节点」，首行表头，冻结首行并启用筛选：

| 列 | 表头 | 说明 |
|---|---|---|
| A | 名称 | 客户端名称 |
| B | IP | 出站地址或状态文案 |
| C | SOCKS链接 | `地址:端口:用户名:密码`，整串在一个单元格 |
| D | UUID/Password | 本行协议的真实凭据 |
| E | 节点链接 / 链接(VLESS) | 单协议时为 `链接(<大写协议>)`；多协议时为「节点链接」 |

- 所有单元格都是文本（`inlineStr` + 文本格式 `@`），前导零、`+`、`/`、`=`、
  `#` 等不会被表格软件改写。
- 列宽按内容自适应，中文按 2 个字符宽度计算：名称 12–30、IP 8–24、SOCKS
  24–60、凭据 18–40；节点链接固定 110，允许显示截断但**单元格始终保存完整值**。
- 同一协议多行时，每行都是该行自己的最终链接；不会合并或省略。

实测样例（4 个客户端，VLESS）：

```text
名称              IP              SOCKS链接                                  UUID/Password                        链接(VLESS)
LN1127-JP-001     43.230.55.68    127.0.0.1:31768:LN1127-JP-001:demoPass     00000001-1bef-4fbd-942a-09adf9575ff5 vless://…@as-pro.example.com:30206?…
LN1127-JP-002     45.115.32.47    127.0.0.1:31768:LN1127-JP-002:demoPass     00000002-1bef-4fbd-942a-09adf9575ff5 vless://…@as-pro.example.com:30206?…
LN1127-JP-003     43.231.190.193  127.0.0.1:31768:LN1127-JP-003:demoPass     00000003-1bef-4fbd-942a-09adf9575ff5 vless://…@as-pro.example.com:30206?…
LN1127-JP-004     45.115.32.148   127.0.0.1:31768:LN1127-JP-004:demoPass     00000004-1bef-4fbd-942a-09adf9575ff5 vless://…@as-pro.example.com:30206?…
```

列宽实测：A 15、B 16、C 40、D 38、E 110（`openpyxl` 读取；中文名称 7 字时为
15，按双宽计算）。

## 6. PNG 卡片契约

- 尺寸 720×860 设计稿，导出为 2 倍（1440×1720）PNG。
- 顶部墨绿 `#00361E`（约 20% 高）：左侧亮红 `#FF4345` 客户端名称，下一行浅绿
  `#D4EAD3` 协议大写。
- 中间白底 `#FCFCFC`：黑色二维码，保留至少 4 模块白边。
- 底部浅绿 `#C2E2C1` 双栏，中线 `#B8DCBA`：左「服务编号」+ 面板 `serviceCode`
  （空值显示 `—`），右「客户端端口」+ 本行最终节点端口；标签深灰绿 `#3F5A49`，
  数值深墨绿 `#063C2B`。
- 图上只有上述文字，没有编号、入站、IP、落地地址等额外内容。
- 二维码内容 = 该行写入 XLSX 的完整「节点链接」原字符串。

## 7. 兼容与边界

- 需要浏览器支持 Canvas、`toBlob`、`TextEncoder` 和 Blob 下载；面板当前浏览器
  目标均支持。
- ZIP 的目录名按需求固定为中文 `二维码/`。macOS 自带的 Info-ZIP `unzip` 6.0
  不识别 UTF-8 文件名标记，命令行解压会报 `Illegal byte sequence`；Finder、
  Python `zipfile`、7-Zip 和 Windows Explorer 均正常。自动化验收使用 Python
  `zipfile`。
- `serviceCode` 为空时 PNG 显示 `—`，不阻止导出；建议在设置页或导出弹窗填写
  一次后复用。
- 导出只读当前 `client.links` 和配置，不会重建链接、不会重启核心、不会修改
  客户端凭据。
